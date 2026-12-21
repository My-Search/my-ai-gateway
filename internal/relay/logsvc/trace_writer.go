package logsvc

// trace_writer.go 负责把写入的日志事件增量同步到 request_traces（trace 汇总表）
// 与四张统计立方体（log_stats_* / channel_stats_*）。
//
// 这几个写入都是幂等增量：终态行落库时以「此前 trace 是否已终态」判定是否计入
// 立方体，避免重复调用导致统计翻倍。立方体的列语义见
// docs/architecture/data-model-redesign.md 第 3.4 节。

import (
	"context"
	"log/slog"
	"time"

	"github.com/my-search/my-ai-gateway/internal/jtime"
	"github.com/my-search/my-ai-gateway/internal/models"
	"github.com/my-search/my-ai-gateway/internal/store"
)

func hourBucketOf(ms int64) int64 { return (ms / 3_600_000) * 3600 }

func shanghaiDayOf(ms int64) string {
	return time.UnixMilli(ms).In(jtime.Shanghai).Format("2006-01-02")
}

func isTerminalPhase(phase string) bool {
	return phase == "success" || phase == "fail" || phase == "interrupted"
}

// applyLogToAggregates 在一条事件行写入 request_logs 之后调用。
// log.ID 已由调用方回填。
func (w *LogWriter) applyLogToAggregates(ctx context.Context, log *models.RequestLog, ms int64) {
	var err error
	switch log.Phase {
	case "start":
		if models.DerefStr(log.ChannelName, "") == "" {
			err = w.upsertTraceStart(ctx, log, ms)
		} else {
			err = w.applyCandidateStart(ctx, log, ms)
		}
	case "skip":
		_, err = w.store.Exec(ctx,
			`INSERT INTO request_traces (trace_id, started_at, ended_at, model_name, gateway_api_key_id, skip_count)
			 VALUES (?, ?, ?, ?, ?, 1)
			 ON CONFLICT(trace_id) DO UPDATE SET
			   ended_at = MAX(ended_at, excluded.ended_at),
			   skip_count = skip_count + 1,
			   model_name = CASE WHEN model_name = '' THEN excluded.model_name ELSE model_name END`,
			log.TraceID, ms, ms, models.DerefStr(log.ModelName, ""), sqlNullInt64(log.GatewayAPIKeyID))
	case "retry":
		_, err = w.store.Exec(ctx,
			`INSERT INTO request_traces (trace_id, started_at, ended_at, model_name, gateway_api_key_id, retry_count)
			 VALUES (?, ?, ?, ?, ?, 1)
			 ON CONFLICT(trace_id) DO UPDATE SET
			   ended_at = MAX(ended_at, excluded.ended_at),
			   retry_count = retry_count + 1,
			   model_name = CASE WHEN model_name = '' THEN excluded.model_name ELSE model_name END`,
			log.TraceID, ms, ms, models.DerefStr(log.ModelName, ""), sqlNullInt64(log.GatewayAPIKeyID))
	case "success", "fail", "interrupted":
		err = w.applyTerminal(ctx, log, ms)
	}
	if err != nil {
		slog.Warn("维护请求汇总/统计失败", "traceId", log.TraceID, "phase", log.Phase, "error", err)
	}
}

func sqlNullInt64(p *int64) any {
	if p == nil || *p <= 0 {
		return nil
	}
	return *p
}

func (w *LogWriter) upsertTraceStart(ctx context.Context, log *models.RequestLog, ms int64) error {
	_, err := w.store.Exec(ctx,
		`INSERT INTO request_traces
		 (trace_id, started_at, ended_at, model_name, gateway_api_key_id, protocol, reasoning_effort, phase, status)
		 VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), 'pending', 'pending')
		 ON CONFLICT(trace_id) DO UPDATE SET
		   started_at = MIN(started_at, excluded.started_at),
		   ended_at = MAX(ended_at, excluded.ended_at),
		   model_name = CASE WHEN model_name = '' THEN excluded.model_name ELSE model_name END,
		   gateway_api_key_id = COALESCE(gateway_api_key_id, excluded.gateway_api_key_id),
		   protocol = COALESCE(excluded.protocol, protocol),
		   reasoning_effort = COALESCE(reasoning_effort, excluded.reasoning_effort)`,
		log.TraceID, ms, ms, models.DerefStr(log.ModelName, ""), sqlNullInt64(log.GatewayAPIKeyID),
		models.DerefStr(log.Protocol, ""), models.DerefStr(log.ReasoningEffort, ""))
	return err
}

// applyCandidateStart 处理候选路由开始行（phase='start' 且带渠道信息）。
func (w *LogWriter) applyCandidateStart(ctx context.Context, log *models.RequestLog, ms int64) error {
	modelName := models.DerefStr(log.ModelName, "")
	channelName := models.DerefStr(log.ChannelName, "")
	channelModel := models.DerefStr(log.ChannelModelName, "")
	attemptedFlag := 0
	if channelModel != "" {
		attemptedFlag = 1
	}
	if _, err := w.store.Exec(ctx,
		`INSERT INTO request_traces
		 (trace_id, started_at, ended_at, model_name, gateway_api_key_id, attempted, api_key_name, reasoning_effort, route_source)
		 VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''))
		 ON CONFLICT(trace_id) DO UPDATE SET
		   ended_at = MAX(ended_at, excluded.ended_at),
		   attempted = MAX(attempted, excluded.attempted),
		   model_name = CASE WHEN model_name = '' THEN excluded.model_name ELSE model_name END,
		   gateway_api_key_id = COALESCE(gateway_api_key_id, excluded.gateway_api_key_id),
		   api_key_name = CASE WHEN api_key_name = '' THEN excluded.api_key_name ELSE api_key_name END,
		   reasoning_effort = COALESCE(reasoning_effort, excluded.reasoning_effort),
		   route_source = COALESCE(route_source, excluded.route_source)`,
		log.TraceID, ms, ms, modelName, sqlNullInt64(log.GatewayAPIKeyID), attemptedFlag,
		models.DerefStr(log.APIKeyName, ""), models.DerefStr(log.ReasoningEffort, ""), models.DerefStr(log.RouteSource, "")); err != nil {
		return err
	}
	// 渠道尝试级立方体：attempts += 1（仅带渠道模型名的候选计入渠道维度）。
	if channelModel == "" || channelName == "" {
		return nil
	}
	return w.upsertChannelCube(ctx, ms, channelName, channelModel, channelDelta{attempts: 1})
}

// applyTerminal 处理终态行：更新 trace 终态，并且仅当此前不是终态时把整条 trace
// 计入请求级 / 渠道级统计立方体一次。
func (w *LogWriter) applyTerminal(ctx context.Context, log *models.RequestLog, ms int64) error {
	// 若 trace 行不存在（如未经过 WriteStart 的鉴权失败），先补一条。
	if _, err := w.store.Exec(ctx,
		`INSERT OR IGNORE INTO request_traces
		 (trace_id, started_at, ended_at, model_name, gateway_api_key_id, phase, status)
		 VALUES (?, ?, ?, ?, ?, 'pending', 'pending')`,
		log.TraceID, ms, ms, models.DerefStr(log.ModelName, ""), sqlNullInt64(log.GatewayAPIKeyID)); err != nil {
		return err
	}
	row, err := w.store.QueryOne(ctx,
		`SELECT phase, retry_count, attempted FROM request_traces WHERE trace_id = ?`, log.TraceID)
	if err != nil {
		return err
	}
	wasTerminal := isTerminalPhase(row.Str("phase"))

	switch log.Phase {
	case "success":
		_, err = w.store.Exec(ctx,
			`UPDATE request_traces SET
			   ended_at = MAX(ended_at, ?),
			   phase = 'success', status = 'success',
			   channel_name = ?, channel_model_name = ?,
			   api_key_name = CASE WHEN ? != '' THEN ? ELSE api_key_name END,
			   attempted = 1,
			   reasoning_effort = COALESCE(NULLIF(?, ''), reasoning_effort),
			   route_source = COALESCE(NULLIF(?, ''), route_source),
			   response_time_ms = ?, first_byte_ms = ?,
			   prompt_tokens = ?, completion_tokens = ?, total_tokens = ?
			 WHERE trace_id = ?`,
			ms,
			models.DerefStr(log.ChannelName, ""), models.DerefStr(log.ChannelModelName, ""),
			models.DerefStr(log.APIKeyName, ""), models.DerefStr(log.APIKeyName, ""),
			models.DerefStr(log.ReasoningEffort, ""), models.DerefStr(log.RouteSource, ""),
			models.DerefInt(log.ResponseTimeMs, 0), sqlNullInt32(log.FirstByteMs),
			models.DerefInt(log.PromptTokens, 0), models.DerefInt(log.CompletionTokens, 0), models.DerefInt(log.TotalTokens, 0),
			log.TraceID)
	case "fail", "interrupted":
		status := models.DerefStr(log.Status, "")
		if log.Phase == "interrupted" {
			status = "interrupted"
		}
		_, err = w.store.Exec(ctx,
			`UPDATE request_traces SET
			   ended_at = MAX(ended_at, ?),
			   phase = ?, status = ?,
			   response_time_ms = ?, first_byte_ms = COALESCE(?, first_byte_ms),
			   fail_count = fail_count + 1
			 WHERE trace_id = ?`,
			ms, log.Phase, status, models.DerefInt(log.ResponseTimeMs, 0), sqlNullInt32(log.FirstByteMs), log.TraceID)
	}
	if err != nil {
		return err
	}
	if wasTerminal {
		return nil
	}

	full, err := w.store.QueryOne(ctx,
		`SELECT trace_id, started_at, model_name, gateway_api_key_id, api_key_name,
		        channel_name, channel_model_name, attempted, phase, retry_count,
		        response_time_ms, first_byte_ms, prompt_tokens, completion_tokens, total_tokens
		   FROM request_traces WHERE trace_id = ?`, log.TraceID)
	if err != nil {
		return err
	}
	return w.upsertTraceCube(ctx, full)
}

func sqlNullInt32(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// traceDelta 是一条 trace 计入请求级立方体时的增量。
type traceDelta struct {
	requests, success, fail, interrupted, retryTraces, attempted int64
	promptTokens, completionTokens, totalTokens                 int64
	ttfbSum, ttfbCount, respMsSum, respMsCount                  int64
	speedSum                                                    float64
	speedCount                                                  int64
}

// traceDeltaOf 从 request_traces 行计算增量。
func traceDeltaOf(r store.Row) traceDelta {
	d := traceDelta{requests: 1}
	if r.Str("phase") == "success" {
		d.success = 1
		d.promptTokens = r.I64("prompt_tokens", 0)
		d.completionTokens = r.I64("completion_tokens", 0)
		d.totalTokens = r.I64("total_tokens", 0)
		if fb := r.I64Ptr("first_byte_ms"); fb != nil && *fb > 0 {
			d.ttfbSum = *fb
			d.ttfbCount = 1
		}
		rt := r.I64("response_time_ms", 0)
		d.respMsSum = rt
		d.respMsCount = 1
		if d.completionTokens > 0 && rt > 0 {
			d.speedSum = float64(d.completionTokens) * 1000.0 / float64(rt)
			d.speedCount = 1
		}
	} else {
		d.fail = 1
		if r.Str("phase") == "interrupted" {
			d.interrupted = 1
		}
	}
	if r.I64("retry_count", 0) > 0 {
		d.retryTraces = 1
	}
	if r.I64("attempted", 0) > 0 {
		d.attempted = 1
	}
	return d
}

func (w *LogWriter) upsertTraceCube(ctx context.Context, r store.Row) error {
	d := traceDeltaOf(r)
	startedAt := r.I64("started_at", 0)
	modelName := r.Str("model_name")
	channelName := r.Str("channel_name")
	channelModel := r.Str("channel_model_name")
	keyID := r.I64("gateway_api_key_id", 0)
	apiKeyName := r.Str("api_key_name")

	insertSQL := func(table, bucketCol string) string {
		return `INSERT INTO ` + table + ` (
			` + bucketCol + `, model_name, channel_name, channel_model_name, gateway_api_key_id, api_key_name,
			requests, success, fail, interrupted, retry_traces, attempted,
			prompt_tokens, completion_tokens, total_tokens,
			ttfb_sum, ttfb_count, response_ms_sum, response_ms_count, speed_sum, speed_count)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(` + bucketCol + `, model_name, channel_name, channel_model_name, gateway_api_key_id, api_key_name)
			DO UPDATE SET
			  requests = requests + excluded.requests,
			  success = success + excluded.success,
			  fail = fail + excluded.fail,
			  interrupted = interrupted + excluded.interrupted,
			  retry_traces = retry_traces + excluded.retry_traces,
			  attempted = attempted + excluded.attempted,
			  prompt_tokens = prompt_tokens + excluded.prompt_tokens,
			  completion_tokens = completion_tokens + excluded.completion_tokens,
			  total_tokens = total_tokens + excluded.total_tokens,
			  ttfb_sum = ttfb_sum + excluded.ttfb_sum,
			  ttfb_count = ttfb_count + excluded.ttfb_count,
			  response_ms_sum = response_ms_sum + excluded.response_ms_sum,
			  response_ms_count = response_ms_count + excluded.response_ms_count,
			  speed_sum = speed_sum + excluded.speed_sum,
			  speed_count = speed_count + excluded.speed_count`
	}
	args := []any{
		modelName, channelName, channelModel, keyID, apiKeyName,
		d.requests, d.success, d.fail, d.interrupted, d.retryTraces, d.attempted,
		d.promptTokens, d.completionTokens, d.totalTokens,
		d.ttfbSum, d.ttfbCount, d.respMsSum, d.respMsCount, d.speedSum, d.speedCount,
	}
	if _, err := w.store.Exec(ctx, insertSQL("log_stats_daily", "day"),
		append([]any{shanghaiDayOf(startedAt)}, args...)...); err != nil {
		return err
	}
	if _, err := w.store.Exec(ctx, insertSQL("log_stats_hourly", "hour_bucket"),
		append([]any{hourBucketOf(startedAt)}, args...)...); err != nil {
		return err
	}
	// 成功请求同时累加渠道尝试级立方体的成功侧指标。
	if d.success == 1 && channelName != "" {
		return w.upsertChannelCube(ctx, startedAt, channelName, channelModel, channelDelta{
			success:        1,
			promptTokens:   d.promptTokens,
			completionTok:  d.completionTokens,
			totalTokens:    d.totalTokens,
			ttfbSum:        d.ttfbSum,
			ttfbCount:      d.ttfbCount,
			responseMsSum:  d.respMsSum,
			responseMsCnt:  d.respMsCount,
			speedSum:       d.speedSum,
			speedCount:     d.speedCount,
		})
	}
	return nil
}

type channelDelta struct {
	attempts, success, promptTokens, completionTok, totalTokens int64
	ttfbSum, ttfbCount, responseMsSum, responseMsCnt            int64
	speedSum                                                    float64
	speedCount                                                  int64
}

func (w *LogWriter) upsertChannelCube(ctx context.Context, ms int64, channelName, channelModel string, d channelDelta) error {
	insertSQL := func(table, bucketCol string) string {
		return `INSERT INTO ` + table + ` (
			` + bucketCol + `, channel_name, channel_model_name,
			attempts, success, prompt_tokens, completion_tokens, total_tokens,
			ttfb_sum, ttfb_count, response_ms_sum, response_ms_count, speed_sum, speed_count)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(` + bucketCol + `, channel_name, channel_model_name) DO UPDATE SET
			  attempts = attempts + excluded.attempts,
			  success = success + excluded.success,
			  prompt_tokens = prompt_tokens + excluded.prompt_tokens,
			  completion_tokens = completion_tokens + excluded.completion_tokens,
			  total_tokens = total_tokens + excluded.total_tokens,
			  ttfb_sum = ttfb_sum + excluded.ttfb_sum,
			  ttfb_count = ttfb_count + excluded.ttfb_count,
			  response_ms_sum = response_ms_sum + excluded.response_ms_sum,
			  response_ms_count = response_ms_count + excluded.response_ms_count,
			  speed_sum = speed_sum + excluded.speed_sum,
			  speed_count = speed_count + excluded.speed_count`
	}
	args := []any{
		channelName, channelModel,
		d.attempts, d.success, d.promptTokens, d.completionTok, d.totalTokens,
		d.ttfbSum, d.ttfbCount, d.responseMsSum, d.responseMsCnt, d.speedSum, d.speedCount,
	}
	if _, err := w.store.Exec(ctx, insertSQL("channel_stats_daily", "day"),
		append([]any{shanghaiDayOf(ms)}, args...)...); err != nil {
		return err
	}
	_, err := w.store.Exec(ctx, insertSQL("channel_stats_hourly", "hour_bucket"),
		append([]any{hourBucketOf(ms)}, args...)...)
	return err
}