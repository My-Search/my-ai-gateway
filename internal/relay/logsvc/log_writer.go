package logsvc

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/my-search/my-ai-gateway/internal/jtime"
	"github.com/my-search/my-ai-gateway/internal/models"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// PendingRequestData holds raw request headers/body for lazy persistence,
// matching the Java RequestLogService.PendingRequestData behaviour.
type PendingRequestData struct {
	Headers  string
	Body     string
	HasRetry bool
	// createdAt is when the entry was stashed; used to expire entries whose
	// terminal write never ran (see pendingTTL).
	createdAt time.Time
}

// pendingTTL bounds how long raw request data may sit in the pending map.
//
// The entry is normally removed by the terminal write (success / fail /
// interrupted). A request that panics never reaches one of those — gin.Recovery
// writes the 500 response but does not call WriteFail — so without a TTL its
// headers and body (up to the 50MB body limit) would stay in memory for the
// life of the process.
const pendingTTL = 10 * time.Minute

// pendingMaxEntries caps the map so a burst of abandoned requests cannot grow
// it without bound. When the cap is reached the oldest entry is evicted.
const pendingMaxEntries = 512

// requestDataSaveLevel mirrors AdminConfigService KEY_REQUEST_DATA_SAVE_LEVEL.
type requestDataSaveLevel int

const (
	saveLevelInfo  requestDataSaveLevel = iota // always persist
	saveLevelWarn                              // persist only on retry or final failure
	saveLevelError                             // persist only on final failure
	saveLevelNone                              // never persist
)

// LogWriter writes request_log rows and broadcasts them via LogSseService.
type LogWriter struct {
	store      *store.Store
	sseService *LogSseService
	configSvc  ConfigReader // optional — may be nil (defaults to "info")

	// mu guards pending. The LogWriter is a single instance shared by every
	// concurrent request goroutine, so the map must never be touched unlocked.
	mu      sync.Mutex
	pending map[string]*PendingRequestData
}

// ConfigReader is the minimal interface LogWriter needs from ConfigService.
type ConfigReader interface {
	GetValue(ctx context.Context, key, def string) string
}

// NewLogWriter creates a LogWriter.  configSvc may be nil.
func NewLogWriter(st *store.Store, sse *LogSseService, cfg ConfigReader) *LogWriter {
	return &LogWriter{
		store:      st,
		sseService: sse,
		configSvc:  cfg,
		pending:    make(map[string]*PendingRequestData),
	}
}

// ---------------------------------------------------------------------------
// Public write methods (mirror RequestLogService)
// ---------------------------------------------------------------------------

// WriteStart records the initial "请求开始" entry and stashes raw request data
// in memory for later persistence according to the save level.
// api_key_name is left NULL (the gateway key id is stored instead), matching
// Java's logStartWithReasoningEffort(traceId, null, gatewayApiKeyId, ...).
//
// protocol is the inbound-protocol slug (relay.ClientProtocol*), recorded on
// this trace's start row so the UI can label which API the client used; "" → NULL.
func (w *LogWriter) WriteStart(ctx context.Context, traceID, modelName string, gwKeyID int64, headers, body, reasoningEffort, protocol string) {
	// 按保存级别短路：level=none 时原始请求数据永远不会落库，没必要把
	// headers/body（最大 50MB）留在内存里等终态写入。
	if w.saveLevel(ctx) != saveLevelNone {
		w.stashPending(traceID, headers, body)
	}

	var gwID *int64
	if gwKeyID > 0 {
		gwID = &gwKeyID
	}

	rec := &models.RequestLog{
		TraceID:         traceID,
		ModelName:       models.Str(modelName),
		GatewayAPIKeyID: gwID,
		Phase:           "start",
		Status:          models.Str("pending"),
		Message:         models.Str("请求开始"),
		RetryIndex:      models.Int(0),
		ReasoningEffort: models.Str(reasoningEffort),
		CreatedAt:       nowAPITime(),
	}
	if protocol != "" {
		rec.Protocol = models.Str(protocol)
	}
	w.insertAndPublish(ctx, rec)
}

// WriteCandidatePhase records a candidate-level phase (start / skip / retry),
// mirroring RelayLogger.logPhase.  apiKeyName is the *channel* API key name.
// responseTimeMs may be nil (most phases carry no duration).
// routeSource 标注本行候选的粘性来源（models.RouteSourceSticky /
// RouteSourceStickyFallback）；非粘性传空串，落库为 NULL。
func (w *LogWriter) WriteCandidatePhase(ctx context.Context, traceID, apiKeyName, modelName,
	channelModelName, channelName string, gwKeyID int64,
	phase, status, msg string, retryIndex int, responseTimeMs *int64, reasoningEffort, routeSource string) {

	var gwID *int64
	if gwKeyID > 0 {
		gwID = &gwKeyID
	}
	var keyName *string
	if apiKeyName != "" {
		keyName = &apiKeyName
	}

	rec := &models.RequestLog{
		TraceID:          traceID,
		APIKeyName:       keyName,
		ModelName:        models.Str(modelName),
		ChannelModelName: models.Str(channelModelName),
		ChannelName:      models.Str(channelName),
		GatewayAPIKeyID:  gwID,
		Phase:            phase,
		Status:           models.Str(status),
		Message:          models.Str(msg),
		RetryIndex:       models.Int(retryIndex),
		ReasoningEffort:  models.Str(reasoningEffort),
		CreatedAt:        nowAPITime(),
	}
	if routeSource != "" {
		rec.RouteSource = models.Str(routeSource)
	}
	if responseTimeMs != nil {
		rt := int(*responseTimeMs)
		rec.ResponseTimeMs = &rt
	}
	w.insertAndPublish(ctx, rec)
	w.markRetryIfNeeded(traceID, phase)
}

// WriteSuccess records the final success entry with channel info and token usage.
// apiKeyName is the channel API key name; message is "请求成功" (non-stream) or
// "流式请求成功" / "流式请求成功（用量为估算值）" (stream).
// firstByteMs may be nil when no byte was observed.
// routeSource labels sticky provenance (see WriteCandidatePhase); "" → NULL.
func (w *LogWriter) WriteSuccess(ctx context.Context, traceID, apiKeyName, modelName,
	channelModelName, channelName string, gwKeyID int64, msg string,
	responseTimeMs int64, firstByteMs *int64, retryIndex, promptTokens, completionTokens, totalTokens int,
	routeSource string) {

	var gwID *int64
	if gwKeyID > 0 {
		gwID = &gwKeyID
	}

	rt := int(responseTimeMs)
	rec := &models.RequestLog{
		TraceID:          traceID,
		APIKeyName:       models.Str(apiKeyName),
		ModelName:        models.Str(modelName),
		ChannelModelName: models.Str(channelModelName),
		ChannelName:      models.Str(channelName),
		GatewayAPIKeyID:  gwID,
		Phase:            "success",
		Status:           models.Str("success"),
		Message:          models.Str(msg),
		RetryIndex:       models.Int(retryIndex),
		ResponseTimeMs:   models.Int(rt),
		PromptTokens:     models.Int(promptTokens),
		CompletionTokens: models.Int(completionTokens),
		TotalTokens:      models.Int(totalTokens),
		CreatedAt:        nowAPITime(),
	}
	if routeSource != "" {
		rec.RouteSource = models.Str(routeSource)
	}
	if firstByteMs != nil {
		fb := int(*firstByteMs)
		rec.FirstByteMs = &fb
	}
	w.insertAndPublish(ctx, rec)
	w.flushPendingRequestData(ctx, traceID, "success")
}

// WriteFail records the final failure entry.  Channel info and api_key_name are
// left NULL, matching Java's final logComplete(..., null, null, "fail", "error", ...).
func (w *LogWriter) WriteFail(ctx context.Context, traceID, modelName string, gwKeyID int64,
	status, msg string, responseTimeMs int64, firstByteMs *int64, retryIndex int) {

	var gwID *int64
	if gwKeyID > 0 {
		gwID = &gwKeyID
	}

	rt := int(responseTimeMs)
	rec := &models.RequestLog{
		TraceID:         traceID,
		ModelName:       models.Str(modelName),
		GatewayAPIKeyID: gwID,
		Phase:           "fail",
		Status:          models.Str(status),
		Message:         models.Str(msg),
		RetryIndex:      models.Int(retryIndex),
		ResponseTimeMs:  models.Int(rt),
		CreatedAt:       nowAPITime(),
	}
	if firstByteMs != nil {
		fb := int(*firstByteMs)
		rec.FirstByteMs = &fb
	}
	w.insertAndPublish(ctx, rec)
	w.flushPendingRequestData(ctx, traceID, "fail")
}

// WriteInterrupted records the terminal entry for a request whose parent context
// was canceled before any candidate could fault: the caller (or a proxy carrying
// the connection) went away, or the process is shutting down. It is written as
// its own phase so the trace is not mistaken for "every candidate failed".
func (w *LogWriter) WriteInterrupted(ctx context.Context, traceID, modelName string, gwKeyID int64,
	msg string, responseTimeMs int64, retryIndex int) {

	var gwID *int64
	if gwKeyID > 0 {
		gwID = &gwKeyID
	}

	rt := int(responseTimeMs)
	rec := &models.RequestLog{
		TraceID:         traceID,
		ModelName:       models.Str(modelName),
		GatewayAPIKeyID: gwID,
		Phase:           "interrupted",
		Status:          models.Str("interrupted"),
		Message:         models.Str(msg),
		RetryIndex:      models.Int(retryIndex),
		ResponseTimeMs:  models.Int(rt),
		CreatedAt:       nowAPITime(),
	}
	w.insertAndPublish(ctx, rec)
	w.flushPendingRequestData(ctx, traceID, "interrupted")
}

// ---------------------------------------------------------------------------
// internal helpers
// ---------------------------------------------------------------------------

// insertAndPublish writes a log row to the DB and broadcasts via SSE.
func (w *LogWriter) insertAndPublish(ctx context.Context, log *models.RequestLog) {
	// Detach from the request context: a client disconnect cancels it, and the
	// terminal log row must still be written rather than silently dropped.
	ctx = context.WithoutCancel(ctx)

	// v2：created_at 统一为 UTC epoch 毫秒整数（与迁移后的历史数据口径一致）。
	now := time.Now().UTC()
	var nowMs int64
	if log.CreatedAt.T != nil {
		nowMs = log.CreatedAt.T.UTC().UnixMilli()
	} else {
		nowMs = now.UnixMilli()
	}
	var gwID any
	if log.GatewayAPIKeyID != nil {
		gwID = *log.GatewayAPIKeyID
	}
	var rt any
	if log.ResponseTimeMs != nil {
		rt = *log.ResponseTimeMs
	}
	var fb any
	if log.FirstByteMs != nil {
		fb = *log.FirstByteMs
	}
	// api_key_name 在 v2 表里是 NOT NULL DEFAULT ''：nil 统一落空串。
	apiKeyName := models.DerefStr(log.APIKeyName, "")
	// route_source 可空：非粘性路由留 NULL，前端据此不显示徽章。
	var routeSource any
	if log.RouteSource != nil && *log.RouteSource != "" {
		routeSource = *log.RouteSource
	}
	// protocol 可空：只写在 trace 起始行，其余行为 NULL。
	var protocol any
	if log.Protocol != nil && *log.Protocol != "" {
		protocol = *log.Protocol
	}
	id, err := w.store.Insert(ctx,
		`INSERT INTO request_logs
		(trace_id, api_key_name, gateway_api_key_id, model_name, channel_model_name, channel_name,
		 phase, status, message, retry_index,
		 response_time_ms, first_byte_ms,
		 prompt_tokens, completion_tokens, total_tokens,
		 reasoning_effort, route_source, protocol, created_at)
		VALUES (?, ?, ?, ?, ?, ?,
		        ?, ?, ?, ?,
		        ?, ?,
		        ?, ?, ?,
		        ?, ?, ?, ?)`,
		log.TraceID,
		apiKeyName, gwID,
		models.DerefStr(log.ModelName, ""),
		models.DerefStr(log.ChannelModelName, ""), models.DerefStr(log.ChannelName, ""),
		log.Phase, models.DerefStr(log.Status, ""), models.DerefStr(log.Message, ""),
		models.DerefInt(log.RetryIndex, 0),
		rt, fb,
		models.DerefInt(log.PromptTokens, 0), models.DerefInt(log.CompletionTokens, 0),
		models.DerefInt(log.TotalTokens, 0),
		models.DerefStr(log.ReasoningEffort, ""), routeSource, protocol, nowMs)

	if err != nil {
		slog.Warn("写入请求日志失败", "traceId", log.TraceID, "phase", log.Phase, "error", err)
		return
	}

	// Fill in the auto-generated ID so the frontend can deduplicate properly.
	log.ID = id

	// 增量维护 request_traces 与统计立方体（失败只记警告，不影响主写入）。
	w.applyLogToAggregates(ctx, log, nowMs)

	// Broadcast to SSE subscribers (non-blocking).
	if w.sseService != nil {
		w.sseService.Publish(log)
	}
}

// markRetryIfNeeded flags the trace as having seen a real retry (phase="retry"),
// mirroring Java markRetryIfNeeded so the "warn" save level keeps request data.
func (w *LogWriter) markRetryIfNeeded(traceID, phase string) {
	if phase != "retry" {
		return
	}
	w.mu.Lock()
	if data, ok := w.pending[traceID]; ok {
		data.HasRetry = true
	}
	w.mu.Unlock()
}

// saveLevel reads the configured request_data_save_level, defaulting to "info"
// when no config reader is wired (tests) or the key is absent.
func (w *LogWriter) saveLevel(ctx context.Context) requestDataSaveLevel {
	if w.configSvc == nil {
		return saveLevelInfo
	}
	return parseSaveLevel(w.configSvc.GetValue(ctx, "request_data_save_level", "info"))
}

// stashPending stores raw request data for later persistence, sweeping entries
// whose terminal write never arrived (see pendingTTL) and evicting the oldest
// entry when the map is at pendingMaxEntries.
func (w *LogWriter) stashPending(traceID, headers, body string) {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()

	for id, d := range w.pending {
		if now.Sub(d.createdAt) > pendingTTL {
			delete(w.pending, id)
		}
	}
	if len(w.pending) >= pendingMaxEntries {
		var oldestID string
		var oldest time.Time
		for id, d := range w.pending {
			if oldestID == "" || d.createdAt.Before(oldest) {
				oldestID, oldest = id, d.createdAt
			}
		}
		if oldestID != "" {
			delete(w.pending, oldestID)
		}
	}
	w.pending[traceID] = &PendingRequestData{Headers: headers, Body: body, createdAt: now}
}

// flushPendingRequestData persists raw request headers/body to the start record
// based on the configured save level, mirroring Java's saveRequestDataIfNeeded.
func (w *LogWriter) flushPendingRequestData(ctx context.Context, traceID, finalPhase string) {
	// Detach from the request context so a client disconnect (which cancels ctx
	// and is common for streams) cannot make the persist silently vanish.
	ctx = context.WithoutCancel(ctx)

	w.mu.Lock()
	pending, ok := w.pending[traceID]
	if !ok {
		w.mu.Unlock()
		return
	}
	delete(w.pending, traceID)
	w.mu.Unlock()

	level := w.saveLevel(ctx)

	// An interrupted request never succeeded either, so the "warn" save level
	// keeps its raw data for diagnosis just like a final failure.
	failed := finalPhase == "fail" || finalPhase == "interrupted"
	shouldKeep := false
	switch level {
	case saveLevelNone:
		shouldKeep = false
	case saveLevelError:
		shouldKeep = failed
	case saveLevelWarn:
		shouldKeep = failed || pending.HasRetry
	default: // info
		shouldKeep = true
	}

	if !shouldKeep {
		return
	}

	// Build a dynamic UPDATE for whichever fields are set.
	var sets []string
	var args []any
	if pending.Headers != "" {
		sets = append(sets, "request_headers = ?")
		args = append(args, pending.Headers)
	}
	if pending.Body != "" {
		sets = append(sets, "request_body = ?")
		args = append(args, pending.Body)
	}
	if len(sets) == 0 {
		return
	}
	_ = args

	// v2：原始请求头/体单独存 request_log_payloads（按 trace 1:1），
	// 并把 request_traces.has_payload 置 1 供列表直接判断「是否可查看原始请求」。
	nowMs := time.Now().UTC().UnixMilli()
	_, err := w.store.Exec(ctx,
		`INSERT INTO request_log_payloads (trace_id, log_id, created_at, request_headers, request_body)
		 SELECT ?, COALESCE((SELECT id FROM request_logs
		                      WHERE trace_id = ? AND phase = 'start' AND channel_name = ''
		                      ORDER BY id LIMIT 1), 0), ?, ?, ?
		 ON CONFLICT(trace_id) DO UPDATE SET
		   request_headers = COALESCE(excluded.request_headers, request_headers),
		   request_body = COALESCE(excluded.request_body, request_body)`,
		traceID, traceID, nowMs,
		nullIfEmpty(pending.Headers), nullIfEmpty(pending.Body))
	if err == nil {
		_, err = w.store.Exec(ctx, `UPDATE request_traces SET has_payload = 1 WHERE trace_id = ?`, traceID)
	}
	if err != nil {
		slog.Warn("保存原始请求数据失败", "traceId", traceID, "saveLevel", level, "error", err)
	}
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func parseSaveLevel(v string) requestDataSaveLevel {
	switch v {
	case "none":
		return saveLevelNone
	case "error":
		return saveLevelError
	case "warn":
		return saveLevelWarn
	default:
		return saveLevelInfo
	}
}

func nowAPITime() jtime.APITime { return jtime.NewAPITime(time.Now().UTC()) }
