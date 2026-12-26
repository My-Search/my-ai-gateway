// Background wiring: circuit breaker hooks, the three Java @Scheduled tasks and
// the relay engine's optional callbacks.
//
// Java counterparts: CircuitBreakerService/CircuitTrigger/CircuitGate wiring in
// CandidateRouter, ChannelModelRefreshTask, CircuitBreakerRecoveryTask and
// LogCleanupTask.
package server

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/my-search/my-ai-gateway/internal/channelload"
	"github.com/my-search/my-ai-gateway/internal/db"
	"github.com/my-search/my-ai-gateway/internal/jtime"
	"github.com/my-search/my-ai-gateway/internal/metrics"
	"github.com/my-search/my-ai-gateway/internal/relay"
	"github.com/my-search/my-ai-gateway/internal/relay/circuit"
	"github.com/my-search/my-ai-gateway/internal/service"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// WireRelayRuntime connects the circuit breaker, latency config, request
// preprocessing, metrics and last-used bookkeeping to the relay engine.
func WireRelayRuntime(core *relay.RelayCore, st *store.Store, cfgSvc *service.ConfigService, m *metrics.Registry) *CircuitBundle {
	// 创建熔断状态本地缓存（Java LocalCacheService + NS_CIRCUIT_STATE_BY_SCOPE, 1s TTL）
	stateCache := circuit.NewStateCache()

	configMgr := &circuit.ConfigManager{Store: st}
	check := &circuit.Check{Store: st}
	gate := &circuit.Gate{Store: st, StateCache: stateCache}

	trigger := &circuit.Trigger{
		Store:      st,
		ConfigMgr:  configMgr,
		StateCache: stateCache,
		APIKeyMoveFn: func(ctx context.Context, channelID, apiKeyID int64) {
			moveAPIKeyToEnd(ctx, st, channelID, apiKeyID)
		},
		WriteErrorFn: func(reason string) {
			if m != nil {
				m.RecordCircuitBreakWriteError(reason)
			}
		},
	}

	probe := &circuit.ProbeService{
		Store: st,
		HTTPDo: func(ctx context.Context, target circuit.ProbeTarget, endpoint string, headers map[string]string, body string) circuit.ProbeResult {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
			if err != nil {
				return circuit.ProbeResult{Detail: err.Error()}
			}
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			resp, err := probeHTTPClient.Do(req)
			if err != nil {
				slog.Warn("熔断探测失败", "channel", target.ChannelName, "model", target.ModelName, "error", err)
				return circuit.ProbeResult{Detail: err.Error()}
			}
			defer resp.Body.Close()
			// 读取响应体作为失败详情（成功时不会展示）；连接异常时上面已返回错误详情。
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, probeDetailReadLimit))
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if strings.TrimSpace(string(raw)) == "" {
					return circuit.ProbeResult{StatusCode: resp.StatusCode, Detail: relay.EmptyUpstreamContentMessage}
				}
				return circuit.ProbeResult{Alive: true, StatusCode: resp.StatusCode}
			}
			return circuit.ProbeResult{StatusCode: resp.StatusCode, Detail: string(raw)}
		},
	}

	recovery := circuit.NewRecoveryService()
	recovery.Probe = probe
	recovery.Check = check
	recovery.Gate = gate
	recovery.ConfigMgr = configMgr
	recovery.Resolver = &resolution{st: st}
	recovery.ThrottleFn = func(ctx context.Context) float64 {
		// FloatValue (not IntValue) because the config carries fractions
		// (step 0.1); the circuit layer additionally clamps to [0, 30]s.
		return cfgSvc.FloatValue(ctx, service.KeyCircuitProbeThrottleSeconds, 30)
	}

	// 探测成功/失败后也失效缓存，使下一请求立即感知状态变化
	oldHTTPDo := probe.HTTPDo
	probe.HTTPDo = func(ctx context.Context, target circuit.ProbeTarget, endpoint string, headers map[string]string, body string) circuit.ProbeResult {
		result := oldHTTPDo(ctx, target, endpoint, headers, body)
		// 探测操作后失效一次整个缓存（Java CircuitBreakerRecoveryService 成功后
		// 删除/续期状态记录，CandidateRouter 事件监听器失效整缓存）
		stateCache.InvalidateAll()
		return result
	}

	// --- CandidateRouter hooks (with state cache) --------------------------------
	// Java 行为：circuitBreakScope 先查本地缓存（1s TTL），命中则直接返回；
	// 未命中则查 DB 写入缓存（含 __healthy__ 哨兵），等下一次路由该候选时命中。
	core.CircuitCheckFn = func(ctx context.Context, candidate relay.RoutingCandidate) (bool, string) {
		apiKeyID := candidate.APIKeyID

		// 1. 尝试本地缓存
		if broken, scope, ok := stateCache.Get(candidate.ChannelID, candidate.ChannelModelID, apiKeyID); ok {
			return broken, scope
		}

		// 2. 缓存未命中，查 DB
		if check.IsChannelBroken(ctx, candidate.ChannelID) ||
			check.IsChannelBrokenByKey(ctx, candidate.ChannelID, &apiKeyID) {
			stateCache.Set(candidate.ChannelID, candidate.ChannelModelID, apiKeyID, true, "渠道级熔断")
			return true, "渠道级熔断"
		}
		if check.IsModelBroken(ctx, candidate.ChannelModelID, &apiKeyID) {
			stateCache.Set(candidate.ChannelID, candidate.ChannelModelID, apiKeyID, true, "模型级熔断")
			return true, "模型级熔断"
		}

		// 3. 未熔断：写入 __healthy__ 哨兵（Java CIRCUIT_HEALTHY_SENTINEL），
		//    使最常见路径下次也命中缓存，避免反复查询 DB
		stateCache.Set(candidate.ChannelID, candidate.ChannelModelID, apiKeyID, false, "")
		return false, ""
	}

	core.CircuitTripFn = func(ctx context.Context, modelID, channelID, channelModelID int64, apiKeyID *int64, protocol string) {
		defer func() {
			if rec := recover(); rec != nil {
				// 熔断写入失败不阻断主流程（Java CandidateRouter.handleFailure）
				slog.Error("触发熔断写入失败", "error", rec)
				if m != nil {
					m.RecordCircuitBreakWriteError("panic")
				}
			}
		}()
		trigger.TriggerBreak(ctx, modelID, channelID, apiKeyID, channelModelID, protocol)
		// TriggerBreak 已通过 StateCache.Invalidate 失效缓存，
		// 此处无需重复失效
	}
	core.TriggerProbeFn = func(channelID int64) { recovery.TriggerProbeByChannel(channelID) }

	// RelayMetrics (Java CandidateRouter.recordRouteMetric / recordCircuitBreakSkip).
	if m != nil {
		core.MetricsFn = func(model, channel, result string, latencyMs int64) {
			m.RecordRoute(model, channel, result, latencyMs)
		}
		core.CircuitSkipFn = func(scope string) {
			m.RecordCircuitBreakSkip(scope)
		}
	}

	core.ChannelModelLastUsedFn = func(ctx context.Context, channelModelID int64) {
		_, _ = st.Exec(ctx, "UPDATE channel_models SET last_used_at = ? WHERE id = ?",
			jtime.FormatApp(time.Now().UTC()), channelModelID)
	}
	core.GatewayKeyLastUsedFn = func(ctx context.Context, authHeader string) {
		key := strings.TrimSpace(authHeader)
		key = strings.TrimPrefix(key, "Bearer ")
		key = strings.TrimSpace(key)
		if key == "" {
			return
		}
		_, _ = st.Exec(ctx, "UPDATE api_keys SET last_used_at = ? WHERE key_value = ?",
			jtime.FormatApp(time.Now().UTC()), key)
	}

	// LatencyTracker reads timeout_min_seconds / timeout_max_seconds live
	// (Java LatencyTracker reads AdminConfigService on every call).
	core.LatencyTracker = relay.NewLatencyTracker(
		func() int64 {
			return int64(cfgSvc.IntValue(context.Background(), service.KeyTimeoutMinSeconds, 20)) * 1000
		},
		func() int64 {
			return int64(cfgSvc.IntValue(context.Background(), service.KeyTimeoutMaxSeconds, 60)) * 1000
		},
	)

	// Probe timeout mirrors the real request's dynamic timeout (LatencyTracker.GetTimeout)
	// so that slow upstreams are probed with the same patience as actual requests.
	probe.TimeoutFn = func(channelID, channelModelID int64) int64 {
		return core.LatencyTracker.GetTimeout(channelID, channelModelID)
	}

	// Request preprocessing (RequestPreprocessor dependencies).
	core.PreprocessDeps = relay.PreprocessDeps{
		ModelID: func(ctx context.Context, modelName string) int64 {
			return core.RouteResolver.ResolveModelID(ctx, modelName)
		},
		PromptInjections: func(ctx context.Context, modelID int64) []relay.PromptInjectionRule {
			rows, _ := st.Query(ctx,
				"SELECT name, inject_role, inject_position, content FROM prompt_injections WHERE model_id = ? AND enabled = 1 ORDER BY priority ASC, id ASC",
				modelID)
			out := make([]relay.PromptInjectionRule, 0, len(rows))
			for _, row := range rows {
				out = append(out, relay.PromptInjectionRule{
					Name:           row.Str("name"),
					InjectRole:     row.Str("inject_role"),
					InjectPosition: row.Str("inject_position"),
					Content:        row.Str("content"),
				})
			}
			return out
		},
		ModelFlags: func(ctx context.Context, modelID int64) (int, int, int, bool) {
			row, err := st.QueryOne(ctx,
				"SELECT image_invalidate_count, video_invalidate_count, audio_invalidate_count, force_override_reasoning_effort FROM models WHERE id = ?",
				modelID)
			if err != nil {
				return 0, 0, 0, false
			}
			return row.Int("image_invalidate_count", 0), row.Int("video_invalidate_count", 0),
				row.Int("audio_invalidate_count", 0), row.Int("force_override_reasoning_effort", 0) == 1
		},
	}

	return &CircuitBundle{
		ConfigMgr: configMgr, Trigger: trigger, Check: check, Gate: gate,
		Probe: probe, Recovery: recovery, StateCache: stateCache,
	}
}

// probeDetailReadLimit bounds how much of a probe response body is captured
// as the failure detail (the circuit package clamps it further before storage).
const probeDetailReadLimit = 16 * 1024

var probeHTTPClient = &http.Client{
	// No client-level timeout—the request context carries the dynamic timeout
	// (LatencyTracker.GetTimeout, clamped 20-60s) via context.WithTimeout,
	// set inside ProbeService.Probe. The transport stays alive for the context
	// deadline, and too-long connections are released by the transport's own
	// ResponseHeaderTimeout (inherited from baseTransport defaults).
}

// CircuitBundle groups the breaker components shared with the recovery task.
type CircuitBundle struct {
	ConfigMgr  *circuit.ConfigManager
	Trigger    *circuit.Trigger
	Check      *circuit.Check
	Gate       *circuit.Gate
	Probe      *circuit.ProbeService
	Recovery   *circuit.RecoveryService
	StateCache *circuit.StateCache
}

// resolution adapts store lookups to circuit.Resolution.
type resolution struct {
	st *store.Store
}

func (r *resolution) ChannelEnabled(ctx context.Context, channelID int64) (bool, string, string, string, string, string, bool) {
	row, err := r.st.QueryOne(ctx, "SELECT name, channel_type, base_url, custom_headers, enabled FROM channels WHERE id = ?", channelID)
	if err != nil {
		return false, "", "", "", "", "", false
	}
	return row.Int("enabled", 0) == 1, row.Str("channel_type"), row.Str("base_url"),
		row.Str("custom_headers"), row.Str("name"), "", true
}

func (r *resolution) ChannelModelEnabled(ctx context.Context, channelModelID int64) (bool, int64, string, string, bool) {
	row, err := r.st.QueryOne(ctx, "SELECT model_name, enabled, channel_id, channel_api_key_id FROM channel_models WHERE id = ?", channelModelID)
	if err != nil {
		return false, 0, "", "", false
	}
	return row.Int("enabled", 0) == 1, row.I64("channel_id", 0), row.Str("model_name"), row.Str("channel_api_key_id"), true
}

func (r *resolution) FirstEnabledChannelModel(ctx context.Context, channelID int64) (string, bool, int64, bool) {
	row, err := r.st.QueryOne(ctx, "SELECT id, model_name, enabled FROM channel_models WHERE channel_id = ? AND enabled = 1 ORDER BY id LIMIT 1", channelID)
	if err != nil {
		return "", false, 0, false
	}
	return row.Str("model_name"), row.Int("enabled", 0) == 1, row.I64("id", 0), true
}

func (r *resolution) APIKeyEnabled(ctx context.Context, apiKeyID int64) (string, string, bool, bool) {
	row, err := r.st.QueryOne(ctx, "SELECT api_key, key_name, enabled FROM channel_api_keys WHERE id = ?", apiKeyID)
	if err != nil {
		return "", "", false, false
	}
	return row.Str("api_key"), row.Str("key_name"), row.Int("enabled", 0) == 1, true
}

func (r *resolution) FirstEnabledAPIKey(ctx context.Context, channelID int64) (string, string, int64, bool) {
	row, err := r.st.QueryOne(ctx, "SELECT id, api_key, key_name FROM channel_api_keys WHERE channel_id = ? AND enabled = 1 ORDER BY sort_order LIMIT 1", channelID)
	if err != nil {
		return "", "", 0, false
	}
	return row.Str("api_key"), row.Str("key_name"), row.I64("id", 0), true
}

// moveAPIKeyToEnd mirrors ChannelApiKeyService.moveToEnd.
func moveAPIKeyToEnd(ctx context.Context, st *store.Store, channelID, apiKeyID int64) {
	rows, _ := st.Query(ctx, "SELECT id, sort_order FROM channel_api_keys WHERE channel_id = ? AND enabled = 1", channelID)
	if len(rows) == 0 {
		return
	}
	maxOrder := 0
	for _, row := range rows {
		if o := row.Int("sort_order", 0); o > maxOrder {
			maxOrder = o
		}
	}
	for _, row := range rows {
		if row.I64("id", 0) == apiKeyID {
			if row.Int("sort_order", 0) < maxOrder {
				_, _ = st.Exec(ctx, "UPDATE channel_api_keys SET sort_order = ? WHERE id = ?", maxOrder+1, apiKeyID)
				slog.Info("API Key 已移至渠道最后", "channelId", channelID, "apiKeyId", apiKeyID)
			}
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Scheduled tasks (Java schedule package)
// ---------------------------------------------------------------------------

// StartBackgroundTasks launches the three Java @Scheduled equivalents and the
// circuit recovery worker. The returned stop function shuts them down.
func StartBackgroundTasks(core *relay.RelayCore, st *store.Store, cfgSvc *service.ConfigService, bundle *CircuitBundle) func() {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup

	// Load the models.dev baseline and apply the rules once, before any request
	// can be served: the relay reads channel_models.input/context_length, which
	// are derived from that data plus the model config rules.
	catalogPath, err := ResolveCatalogPath(cfgSvc.GetValue(ctx, service.KeyModelsDevFile, DefaultCatalogPath))
	if err != nil {
		slog.Warn("models.dev 数据文件路径非法，改用默认路径", "error", err)
		catalogPath = DefaultCatalogPath
		// Repair the stored value so scheduled refreshes and the settings page
		// stop carrying a path the process refuses to write.
		if uerr := cfgSvc.UpdateSystemConfig(ctx, map[string]string{service.KeyModelsDevFile: DefaultCatalogPath}); uerr != nil {
			slog.Warn("回写默认 models.dev 数据文件路径失败", "error", uerr)
		} else {
			slog.Info("已把 models.dev 数据文件路径重置为默认值", "path", DefaultCatalogPath)
		}
	}
	channelload.SetCatalogPath(catalogPath)
	channelload.ReloadCatalog()
	channelload.InvalidateRuleCache()
	channelload.ReapplyAllRules(ctx, st)

	// CircuitBreakerRecoveryTask worker: consumes probe signals.
	bundle.Recovery.Start()

	// ChannelModelRefreshTask: 60s tick, interval from system config, immediate
	// first run (Java lastFullRefreshAt starts null).
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lastFullRefresh time.Time
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			intervalMinutes := cfgSvc.IntValue(ctx, service.KeyChannelModelRefreshIntervalMins, 30)
			now := time.Now()
			if lastFullRefresh.IsZero() || now.Sub(lastFullRefresh).Minutes() >= float64(intervalMinutes) {
				lastFullRefresh = now
				refreshAutoChannels(ctx, st)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	// CircuitBreakerRecoveryTask: 60s tick, full-scan interval from system
	// config, immediate first scan.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lastFullScan time.Time
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			intervalMinutes := cfgSvc.IntValue(ctx, service.KeyCircuitProbeIntervalMinutes, 30)
			now := time.Now()
			if lastFullScan.IsZero() || now.Sub(lastFullScan).Minutes() >= float64(intervalMinutes) {
				lastFullScan = now
				slog.Info("熔断全量探测触发", "intervalMinutes", intervalMinutes)
				bundle.Recovery.ScanExpiredGates()
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	// LogCleanupTask: cron "0 0/30 * * * ?".
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			next := nextHalfHour(time.Now().UTC())
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Until(next)):
				runLogCleanup(ctx, st, cfgSvc)
			}
		}
	}()

	// ModelsDevRefreshTask: keep the local models.dev data file current by
	// downloading it on a configurable interval (default 30 minutes). A file that
	// changed triggers a full model-config reapply, so updated context windows
	// and modalities take effect immediately. Ticks every 60s and compares the
	// elapsed interval so a config change applies without a restart.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lastRefresh time.Time
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			if cfgSvc.GetValue(ctx, service.KeyModelsDevEnabled, "1") == "1" {
				intervalMinutes := cfgSvc.IntValue(ctx, service.KeyModelsDevRefreshIntervalMins, 30)
				now := time.Now()
				if lastRefresh.IsZero() || now.Sub(lastRefresh).Minutes() >= float64(intervalMinutes) {
					lastRefresh = now
					refreshModelsDevFile(ctx, st, cfgSvc)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	return func() {
		cancel()
		bundle.Recovery.Stop()
		wg.Wait()
	}
}

func nextHalfHour(now time.Time) time.Time {
	return now.Truncate(30 * time.Minute).Add(30 * time.Minute)
}

// refreshAutoChannels mirrors ChannelModelRefreshTask.refreshAll.
func refreshAutoChannels(ctx context.Context, st *store.Store) {
	rows, _ := st.Query(ctx,
		`SELECT id, name FROM channels WHERE enabled = 1 AND model_refresh_enabled = 1
		   AND EXISTS (SELECT 1 FROM channel_api_keys k WHERE k.channel_id = channels.id AND k.enabled = 1)`)
	if len(rows) == 0 {
		return
	}
	slog.Info("渠道模型自动刷新开始", "count", len(rows))
	success := 0
	for _, row := range rows {
		if err := channelload.LoadModelsByID(ctx, st, row.I64("id", 0)); err != nil {
			slog.Warn("渠道模型自动刷新失败", "channel", row.Str("name"), "error", err)
			continue
		}
		success++
	}
	slog.Info("渠道模型自动刷新完成", "success", success, "total", len(rows))
}

// refreshModelsDevFile downloads the upstream models.dev document into the local
// cache file and, when it changed, reloads it and reapplies the model config.
// A failed download keeps the existing file so routing never loses baseline data
// because of a transient network error.
func refreshModelsDevFile(ctx context.Context, st *store.Store, cfgSvc *service.ConfigService) {
	path, pathErr := ResolveCatalogPath(cfgSvc.GetValue(ctx, service.KeyModelsDevFile, DefaultCatalogPath))
	if pathErr != nil {
		// A path outside the data directory must never reach os.WriteFile, even
		// when it was stored before this validation existed.
		slog.Warn("models.dev 数据文件路径非法，跳过本次更新", "error", pathErr)
		channelload.SetCatalogError(pathErr.Error())
		return
	}
	url := strings.TrimSpace(cfgSvc.GetValue(ctx, service.KeyModelsDevSourceURL, "https://models.dev/models.json"))

	before := channelload.CatalogStatus()
	usedURL, n, err := channelload.DownloadCatalogWithFallback(url, path)
	if err != nil {
		slog.Warn("models.dev 数据文件更新失败，保留现有缓存", "url", url, "error", err)
		channelload.SetCatalogError(err.Error())
		return
	}
	if usedURL != url {
		slog.Info("models.dev 主地址不可达，已改用备用地址", "url", url, "fallback", usedURL)
	}
	channelload.SetCatalogError("")
	channelload.SetCatalogPath(path)
	channelload.ReloadCatalog()
	after := channelload.CatalogStatus()
	// Reapply whenever the file actually changed (or the previous state was
	// empty), so rule results always reflect the loaded baseline.
	if after.ModTime.After(before.ModTime) || before.Count != after.Count || before.Count == 0 {
		channelload.InvalidateRuleCache()
		channelload.ReapplyAllRules(ctx, st)
	}
	slog.Info("models.dev 数据文件更新完成", "models", n, "path", path, "url", usedURL)
}

// runLogCleanup mirrors LogCleanupTask.cleanExpiredData.
func runLogCleanup(ctx context.Context, st *store.Store, cfgSvc *service.ConfigService) {
	if cfgSvc.GetValue(ctx, service.KeyLogCleanupEnabled, "1") != "1" {
		return
	}
	retentionDays := cfgSvc.IntValue(ctx, service.KeyLogRetentionDays, 7)
	if retentionDays <= 0 {
		slog.Warn("日志保留天数配置无效，使用默认值 7 天", "value", retentionDays)
		retentionDays = 7
	}

	// v2：原始日志三张表的时间列都是 UTC epoch 毫秒整数，清理直接走范围索引；
	// 统计立方体（log_stats_* / channel_stats_*）不随原始日志删除，历史用量
	// 图表、仪表盘统计不受保留天数影响。
	cutoffMs := time.Now().UTC().AddDate(0, 0, -retentionDays).UnixMilli()
	var cleaned int64
	for _, stmt := range []string{
		"DELETE FROM request_log_payloads WHERE created_at < ?",
		"DELETE FROM request_logs WHERE created_at < ?",
		"DELETE FROM request_traces WHERE started_at < ?",
		"DELETE FROM channel_attempts WHERE created_at < ?",
	} {
		if n, err := st.Exec(ctx, stmt, cutoffMs); err == nil {
			cleaned += n
		}
	}
	if cleaned > 0 {
		slog.Info("清理过期日志", "days", retentionDays, "rows", cleaned)
	}

	// 2. Raw request data TTL (0 = follow log retention).
	ttlHours := cfgSvc.IntValue(ctx, service.KeyRequestBodyTTLHours, 4)
	if ttlHours < 0 {
		ttlHours = 0
	}
	if ttlHours == 0 {
		ttlHours = retentionDays * 24
	}
	retryFailTTL := ttlHours
	if raw := strings.TrimSpace(cfgSvc.GetValue(ctx, service.KeyRetryFailTTLHours, "")); raw != "" {
		if n := cfgSvc.IntValue(ctx, service.KeyRetryFailTTLHours, 0); n < 0 {
			retryFailTTL = 0
		} else {
			retryFailTTL = n
		}
		if retryFailTTL == 0 {
			retryFailTTL = retentionDays * 24
		}
	}
	if n1, n2 := cleanExpiredRequestData(ctx, st, ttlHours, retryFailTTL); n1+n2 > 0 {
		slog.Info("清理原始请求数据", "normalTtlHours", ttlHours, "retryFailTtlHours", retryFailTTL, "rows", n1+n2)
	}

	// 3. 路由过程明细 TTL：
	//   - 留空（默认）：跟随「原始请求数据」保留时长同步清理——普通记录按其 TTL、
	//     重试/失败记录按重试/失败 TTL，与原始请求数据清理口径完全一致；
	//   - 0：跟随日志保留天数，由步骤 1 随日志一并清理；
	//   - 正整数：按独立的小时数提前清理。
	// 清理的只是展示用中间事件行（候选「路由到渠道」/ skip / retry）；候选尝试
	// 事实会在同一事务里迁入 channel_attempts，统计口径保持不变。
	routeRaw := strings.TrimSpace(cfgSvc.GetValue(ctx, service.KeyRouteProcessTTLHours, ""))
	if routeRaw == "" {
		n, err := cleanExpiredRouteProcessWithRawData(ctx, st, ttlHours, retryFailTTL)
		if err != nil {
			slog.Warn("清理路由过程失败", "error", err)
		} else if n > 0 {
			slog.Info("清理过期路由过程", "mode", "follow_raw_request_data",
				"normalTtlHours", ttlHours, "retryFailTtlHours", retryFailTTL, "rows", n)
		}
	} else if routeTTL := cfgSvc.IntValue(ctx, service.KeyRouteProcessTTLHours, 0); routeTTL > 0 {
		routeCutoffMs := time.Now().UTC().Add(-time.Duration(routeTTL) * time.Hour).UnixMilli()
		n, err := cleanExpiredRouteProcess(ctx, st, routeCutoffMs)
		if err != nil {
			slog.Warn("清理路由过程失败", "error", err)
		} else if n > 0 {
			slog.Info("清理过期路由过程", "ttlHours", routeTTL, "rows", n)
		}
	}

	// The following maintenance steps are SQLite file-level housekeeping
	// (incremental auto-vacuum, WAL truncation, PRAGMA optimize); MySQL handles
	// space reclamation and planner statistics on its own.
	if st.IsSQLite() {
		// Return the pages the deletes just freed to the OS. On a database that has
		// not been switched to auto_vacuum=INCREMENTAL this is a harmless no-op; once
		// it has, it keeps the file from growing unbounded between restarts.
		if err := db.IncrementalVacuum(st.DB); err != nil {
			slog.Warn("增量回收空闲页失败", "error", err)
		}

		// Keep the WAL from growing without bound between checkpoints. The default
		// autocheckpoint (1000 pages) already bounds it, but a long-running writer
		// plus readers that never close their snapshot can still leave the WAL large
		// for a long time; a hard cap here means the file returns to a small size
		// after every cleanup cycle no matter what. Truncate is non-blocking for
		// readers, so it never turns a read into a wait.
		if _, err := st.Exec(ctx, "PRAGMA journal_size_limit = 16777216"); err != nil {
			slog.Debug("设置 WAL 大小上限失败", "error", err)
		}
		if _, err := st.Exec(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			slog.Debug("WAL checkpoint 失败", "error", err)
		}

		// Refresh the planner statistics the DML above just invalidated. Without this
		// the stats stay at whatever shape the data had when ANALYZE last ran (the
		// last migration block), so a table that shrank by a third still gets costed
		// at its old row count and the planner can pick a full scan where a range
		// scan is now right. PRAGMA optimize only re-runs the pieces SQLite considers
		// stale, so it is a few milliseconds when nothing changed.
		if _, err := st.Exec(ctx, "PRAGMA optimize"); err != nil {
			slog.Debug("刷新查询规划器统计失败", "error", err)
		}
	}
}

// 与原始请求数据清理一致的 trace 分类条件：重试过（retry_count > 0）或最终失败
// （phase = 'fail'）走重试/失败 TTL，其余走普通 TTL。
const (
	routeProcessRetryFailCond = `EXISTS (SELECT 1 FROM request_traces t
		WHERE t.trace_id = request_logs.trace_id
		  AND (t.retry_count > 0 OR t.phase = 'fail'))`
	routeProcessNormalCond = `NOT EXISTS (SELECT 1 FROM request_traces t
		WHERE t.trace_id = request_logs.trace_id
		  AND (t.retry_count > 0 OR t.phase = 'fail'))`
)

// migrateAndDeleteRouteProcess 在给定事务内迁移候选 start 尝试事实并删除超期的
// 路由过程明细行；traceCond 为空表示不按 trace 分类（显式配置单一 TTL 的场景）。
func migrateAndDeleteRouteProcess(ctx context.Context, tx *sql.Tx, st *store.Store, cutoffMs int64, traceCond string) (int64, error) {
	cond := ""
	if traceCond != "" {
		cond = " AND " + traceCond
	}
	if _, err := tx.ExecContext(ctx, st.Translate(
		`INSERT OR IGNORE INTO channel_attempts (log_id, trace_id, created_at, channel_name, channel_model_name)
		 SELECT id, trace_id, created_at, channel_name, channel_model_name
		   FROM request_logs
		  WHERE created_at < ? AND phase = 'start' AND channel_name != ''`+cond), cutoffMs); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, st.Translate(
		`DELETE FROM request_logs
		  WHERE created_at < ?
		    AND (phase IN ('skip', 'retry')
		         OR (phase = 'start' AND channel_name != ''))`+cond), cutoffMs)
	if err != nil {
		return 0, err
	}
	deleted, _ := res.RowsAffected()
	return deleted, nil
}

// cleanExpiredRouteProcess 按单一 cutoff 清理路由过程明细（显式配置了正整数
// route_process_ttl_hours 时使用）。
func cleanExpiredRouteProcess(ctx context.Context, st *store.Store, cutoffMs int64) (int64, error) {
	var deleted int64
	err := st.Tx(ctx, func(tx *sql.Tx) error {
		n, err := migrateAndDeleteRouteProcess(ctx, tx, st, cutoffMs, "")
		deleted = n
		return err
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// cleanExpiredRouteProcessWithRawData 在 route_process_ttl_hours 留空（默认）时
// 跟随「原始请求数据」保留时长同步清理路由过程明细：普通 trace 用普通 TTL、
// 重试/失败 trace 用重试/失败 TTL，与 cleanExpiredRequestData 的判定完全一致，
// 因此路由过程行与对应的原始请求数据在同一轮清理中到期。
func cleanExpiredRouteProcessWithRawData(ctx context.Context, st *store.Store, normalTTLHours, retryFailTTLHours int) (int64, error) {
	now := time.Now().UTC()
	normalCutoffMs := now.Add(-time.Duration(normalTTLHours) * time.Hour).UnixMilli()
	retryFailCutoffMs := now.Add(-time.Duration(retryFailTTLHours) * time.Hour).UnixMilli()
	var deleted int64
	err := st.Tx(ctx, func(tx *sql.Tx) error {
		n1, err := migrateAndDeleteRouteProcess(ctx, tx, st, retryFailCutoffMs, routeProcessRetryFailCond)
		if err != nil {
			return err
		}
		n2, err := migrateAndDeleteRouteProcess(ctx, tx, st, normalCutoffMs, routeProcessNormalCond)
		if err != nil {
			return err
		}
		deleted = n1 + n2
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// cleanExpiredRequestData mirrors RequestLogService.cleanExpiredRequestData.
//
// Both statements get a bare-date prefix on created_at for the same reason as the
// row delete above: wrapping the column in datetime() makes the range
// non-sargable, and at 4M rows that is the difference between ~330ms and ~5.5s
// per statement (measured with identical match counts). The EXISTS probe is left
// correlated on purpose — rewriting it as an IN list is slower, not faster,
// because SQLite then drives the scan from the trace index.
func cleanExpiredRequestData(ctx context.Context, st *store.Store, ttlHours, retryFailTTLHours int) (int64, int64) {
	retryFailCutoffMs := time.Now().UTC().Add(-time.Duration(retryFailTTLHours) * time.Hour).UnixMilli()
	normalCutoffMs := time.Now().UTC().Add(-time.Duration(ttlHours) * time.Hour).UnixMilli()

	// v2：payload 独立成表，直接按 created_at 索引删除；是否重试/失败从
	// request_traces 汇总判断（retry_count > 0 或最终 phase = 'fail'），不能再看
	// request_logs 的 retry/fail 行——路由过程清理会先删掉 retry 行，若仍按明细
	// 探测，重试成功请求的原始数据会被误当成普通记录而提前清理。
	n1, _ := st.Exec(ctx,
		`DELETE FROM request_log_payloads
		  WHERE created_at < ?
		    AND EXISTS (SELECT 1 FROM request_traces t
		                 WHERE t.trace_id = request_log_payloads.trace_id
		                   AND (t.retry_count > 0 OR t.phase = 'fail'))`,
		retryFailCutoffMs)
	n2, _ := st.Exec(ctx,
		`DELETE FROM request_log_payloads
		  WHERE created_at < ?
		    AND NOT EXISTS (SELECT 1 FROM request_traces t
		                     WHERE t.trace_id = request_log_payloads.trace_id
		                       AND (t.retry_count > 0 OR t.phase = 'fail'))`,
		normalCutoffMs)
	if n1+n2 > 0 {
		_, _ = st.Exec(ctx,
			`UPDATE request_traces SET has_payload = 0
			  WHERE has_payload = 1
			    AND NOT EXISTS (SELECT 1 FROM request_log_payloads p WHERE p.trace_id = request_traces.trace_id)`)
	}
	return n1, n2
}
