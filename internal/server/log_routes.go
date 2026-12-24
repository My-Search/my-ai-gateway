package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/my-search/my-ai-gateway/internal/db"
	"github.com/my-search/my-ai-gateway/internal/httpx"
	"github.com/my-search/my-ai-gateway/internal/jtime"
	"github.com/my-search/my-ai-gateway/internal/models"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// usageChartQueryTimeout bounds the detached aggregation. Even though the
// usage chart now reads the pre-aggregated cube (milliseconds), the stale-
// while-revalidate refresh runs off the request path and keeps its own budget.
const usageChartQueryTimeout = 2 * time.Minute

// logListQueryTimeout bounds one list request end to end.
const logListQueryTimeout = 90 * time.Second

// logListMaxLimit caps the requested page size (detail query embeds one bind
// placeholder per trace).
const logListMaxLimit = 200

// traceCountTTL is how long the "loaded N of M" total stays fresh. Cheap to
// recompute now (single COUNT(*) on request_traces), but still memoised so
// infinite-scroll pages don't recount on every request.
const traceCountTTL = 30 * time.Second

// requestLogListColumns excludes request_headers / request_body: those live in
// request_log_payloads now and the list API never returns them.
const requestLogListColumns = `id, trace_id, api_key_name, gateway_api_key_id,
	model_name, channel_model_name, channel_name, phase, status, message,
	reasoning_effort, retry_index, response_time_ms, first_byte_ms,
	prompt_tokens, completion_tokens, total_tokens, route_source, protocol,
	created_at`

// dtFmt renders a stored timestamp with the exact pattern of the Java
// controller's DT_FMT ("yyyy-MM-dd HH:mm:ss"). The value in created_at is UTC,
// so no zone conversion is applied — only the rendering pattern differs.
func dtFmt(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

func parseTimeMs(s string) (int64, bool) {
	t, ok := jtime.Parse(strings.TrimSpace(s))
	if !ok {
		return 0, false
	}
	return t.UTC().UnixMilli(), true
}

// cachedTraceTotal returns COUNT(*) over request_traces for the filter,
// memoised in DashCache. Cold misses compute synchronously (a COUNT on the
// narrow trace table is milliseconds even at millions of rows); stale hits
// answer from the snapshot and refresh in the background.
func (d Deps) cachedTraceTotal(ctx context.Context, w string, args []any) (int64, bool, error) {
	var sig strings.Builder
	sig.WriteString(w)
	for _, a := range args {
		sig.WriteByte('\x00')
		fmt.Fprintf(&sig, "%v", a)
	}
	to := sig.String()
	const cacheKey = "log-list-total"

	if d.DashCache != nil {
		if cached, fresh, ok := d.DashCache.GetStale(cacheKey, "", to); ok {
			if n, isInt := cached.(int64); isInt {
				if !fresh {
					d.DashCache.RefreshAsync(d.DashCache.Key(cacheKey, "", to), cacheKey, "", to,
						traceCountTTL, func() (any, error) {
							rctx, cancel := context.WithTimeout(context.Background(), usageChartQueryTimeout)
							defer cancel()
							return d.computeTraceTotal(rctx, w, args)
						})
				}
				return n, true, nil
			}
		}
	}

	total, err := d.computeTraceTotal(ctx, w, args)
	if err != nil {
		return 0, false, err
	}
	if d.DashCache != nil {
		d.DashCache.SetWithTTL(cacheKey, "", to, total, traceCountTTL)
	}
	return total, true, nil
}

func (d Deps) computeTraceTotal(ctx context.Context, w string, args []any) (int64, error) {
	row, err := d.Store.QueryOneReadOnlyHeavy(ctx,
		`SELECT COUNT(*) AS total FROM request_traces t WHERE 1=1`+w, args...)
	if err != nil {
		return 0, err
	}
	if row == nil {
		return 0, nil
	}
	return row.I64("total", 0), nil
}

func registerLogRoutes(g *gin.RouterGroup, d Deps) {
	// GET /admin/api/logs
	g.GET("/logs", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), logListQueryTimeout)
		defer cancel()

		offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
		limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
		if offset < 0 {
			offset = 0
		}
		if limit <= 0 {
			limit = 50
		}
		if limit > logListMaxLimit {
			limit = logListMaxLimit
		}
		modelName := c.Query("modelName")
		gwKeyIDStr := c.Query("gatewayApiKeyId")
		apiKeyName := c.Query("apiKeyName")
		startTime := c.Query("startTime")
		endTime := c.Query("endTime")

		// v2：列表/筛选/计数只读 request_traces（一次请求一行），不再对多行
		// 事件表做 GROUP BY trace_id / COUNT(DISTINCT)。时间条件落在 trace 的
		// started_at（UTC epoch ms）上，天然走索引。
		var where []string
		var args []any
		if modelName != "" {
			where = append(where, "t.model_name = ?")
			args = append(args, modelName)
		}
		if gwKeyIDStr != "" {
			if id, err := strconv.ParseInt(strings.TrimSpace(gwKeyIDStr), 10, 64); err == nil {
				where = append(where, "t.gateway_api_key_id = ?")
				args = append(args, id)
			}
		}
		if apiKeyName != "" {
			where = append(where, "t.api_key_name = ?")
			args = append(args, apiKeyName)
		}
		if startTime != "" {
			if ms, ok := parseTimeMs(startTime); ok {
				where = append(where, "t.started_at >= ?")
				args = append(args, ms)
			}
		}
		if endTime != "" {
			if ms, ok := parseTimeMs(endTime); ok {
				where = append(where, "t.started_at <= ?")
				args = append(args, ms)
			}
		}
		w := ""
		if len(where) > 0 {
			w = " AND " + strings.Join(where, " AND ")
		}

		started := time.Now()
		total, totalKnown, countErr := d.cachedTraceTotal(ctx, w, args)
		if countErr != nil {
			slog.Warn("统计请求日志失败", "error", countErr)
		}

		// 单表单索引分页：ORDER BY ended_at DESC, trace_id DESC 走 idx_traces_ended
		// （带模型/密钥筛选时走对应的 (维度, ended_at, trace_id) 组合索引）。
		// 多取一条用于判断 hasMore，不依赖 total 缓存的时效。
		pageRows, err := d.Store.QueryReadOnly(ctx,
			`SELECT t.trace_id, t.has_payload, t.retry_count FROM request_traces t WHERE 1=1`+w+
				` ORDER BY t.ended_at DESC, t.trace_id DESC LIMIT ? OFFSET ?`,
			append(append([]any{}, args...), limit+1, offset)...)
		if err != nil {
			slog.Error("分页查询请求日志失败", "offset", offset, "limit", limit, "error", err)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				httpx.JSON(c, http.StatusGatewayTimeout, httpx.NewOrderedMap().
					Set("error", "查询请求日志超时，请缩小时间范围或筛选条件后重试"))
				return
			}
			httpx.JSON(c, http.StatusInternalServerError,
				httpx.NewOrderedMap().Set("error", "查询请求日志失败"))
			return
		}
		hasMore := len(pageRows) > limit
		if hasMore {
			pageRows = pageRows[:limit]
		}
		traceIDs := make([]string, 0, len(pageRows))
		hasData := make(map[string]bool, len(pageRows))
		// 路由过程明细（retry 行）按 TTL 清理后，重试次数仍可从 request_traces
		// 汇总字段保留，列表摘要不会因清理而丢掉重试标记。
		storedRetries := make(map[string]int, len(pageRows))
		for _, r := range pageRows {
			tid := r.Str("trace_id")
			traceIDs = append(traceIDs, tid)
			if r.I64("has_payload", 0) != 0 {
				hasData[tid] = true
			}
			storedRetries[tid] = int(r.I64("retry_count", 0))
		}

		trees := make([]logTree, 0, len(traceIDs))
		if len(traceIDs) > 0 {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(traceIDs)), ",")
			traceArgs := make([]any, len(traceIDs))
			for i, id := range traceIDs {
				traceArgs[i] = id
			}
			// 明细走 idx_request_logs_trace(trace_id, created_at, id)，结果已按
			// (created_at, id) 有序，无需在 Go 侧重排。
			logRows, err := d.Store.QueryReadOnly(ctx,
				"SELECT "+requestLogListColumns+
					" FROM request_logs WHERE trace_id IN ("+placeholders+") ORDER BY created_at, id",
				traceArgs...)
			if err != nil {
				slog.Error("查询请求日志明细失败", "traceCount", len(traceIDs), "error", err)
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					httpx.JSON(c, http.StatusGatewayTimeout, httpx.NewOrderedMap().
						Set("error", "查询请求日志超时，请缩小时间范围或筛选条件后重试"))
					return
				}
				httpx.JSON(c, http.StatusInternalServerError,
					httpx.NewOrderedMap().Set("error", "查询请求日志失败"))
				return
			}

			traceMap := make(map[string][]store.Row, len(traceIDs))
			for _, r := range logRows {
				tid := r.Str("trace_id")
				traceMap[tid] = append(traceMap[tid], r)
			}

			for _, tid := range traceIDs {
				rows := traceMap[tid]
				if len(rows) == 0 {
					continue
				}
				parsed := make([]models.RequestLog, 0, len(rows))
				for _, r := range rows {
					parsed = append(parsed, store.RowToRequestLog(r))
				}

				logItems := make([]any, 0, len(parsed))
				var modelName string
				haveModel := false
				var retryCount, successCount, failCount, interruptedCount int
				var totalTimeMs int64
				for _, lr := range parsed {
					logItems = append(logItems, lr)
					switch lr.Phase {
					case "retry":
						retryCount++
					case "success":
						successCount++
					case "fail":
						failCount++
					case "interrupted":
						interruptedCount++
					}
					if !haveModel && lr.ModelName != nil {
						modelName = *lr.ModelName
						haveModel = true
					}
					if (lr.Phase == "success" || lr.Phase == "fail" || lr.Phase == "interrupted") && lr.ResponseTimeMs != nil {
						totalTimeMs += int64(*lr.ResponseTimeMs)
					}
				}
				if retryCount == 0 {
					retryCount = storedRetries[tid]
				}
				trees = append(trees, logTree{
					TraceID:          tid,
					Logs:             logItems,
					RetryCount:       retryCount,
					SuccessCount:     successCount,
					FailCount:        failCount,
					InterruptedCount: interruptedCount,
					ModelName:        modelName,
					TotalTimeMs:      totalTimeMs,
					StartTime:        dtFmt(parsed[0].CreatedAt.T),
					EndTime:          dtFmt(parsed[len(parsed)-1].CreatedAt.T),
					HasRequestData:   hasData[tid],
				})
			}

			// Keep the Java ordering explicitly: endTime descending, nulls last.
			sort.SliceStable(trees, func(i, j int) bool {
				if trees[i].EndTime == "" {
					return false
				}
				if trees[j].EndTime == "" {
					return true
				}
				return trees[i].EndTime > trees[j].EndTime
			})
		}

		slog.Debug("请求日志列表查询完成",
			"offset", offset, "limit", limit, "total", total,
			"returned", len(trees), "elapsedMs", time.Since(started).Milliseconds())
		httpx.OK(c, httpx.NewOrderedMap().
			Set("data", trees).
			Set("total", total).
			Set("totalKnown", totalKnown).
			Set("offset", offset).
			Set("limit", limit).
			Set("hasMore", hasMore))
	})

	// POST /admin/api/logs/clean — 删除 30 天前的原始日志（trace 明细 / 汇总 /
	// payload）。统计立方体保留：历史用量图表不因原始日志清理而缺数据。
	g.POST("/logs/clean", func(c *gin.Context) {
		ctx := c.Request.Context()
		cutoffMs := time.Now().UTC().AddDate(0, 0, -30).UnixMilli()
		for _, stmt := range []string{
			"DELETE FROM request_log_payloads WHERE created_at < ?",
			"DELETE FROM request_logs WHERE created_at < ?",
			"DELETE FROM request_traces WHERE started_at < ?",
			"DELETE FROM channel_attempts WHERE created_at < ?",
		} {
			if _, err := d.Store.Exec(ctx, stmt, cutoffMs); err != nil {
				httpx.OK(c, httpx.NewOrderedMap().Set("success", false).Set("error", err.Error()))
				return
			}
		}
		d.DashCache.Invalidate()
		if d.Store.IsSQLite() {
			if err := db.IncrementalVacuum(d.Store.DB); err != nil {
				slog.Warn("增量回收空闲页失败", "error", err)
			}
		}
		httpx.OK(c, httpx.NewOrderedMap().Set("success", true).Set("message", "已清理 30 天前的日志"))
	})

	// GET /admin/api/logs/usage-chart — 直接读统计立方体 log_stats_daily
	// （天 × 维度 的小表），耗时与明细数据量无关。
	g.GET("/logs/usage-chart", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(
			context.WithoutCancel(c.Request.Context()), usageChartQueryTimeout)
		defer cancel()

		nowLocal := time.Now().In(jtime.Shanghai)
		yearStr := c.DefaultQuery("year", strconv.Itoa(nowLocal.Year()))
		monthStr := c.DefaultQuery("month", strconv.Itoa(int(nowLocal.Month())))
		modelType := c.DefaultQuery("modelType", "entry")
		modelName := strings.TrimSpace(c.Query("modelName"))
		gwKeyIDStr := strings.TrimSpace(c.Query("gatewayApiKeyId"))
		apiKeyName := strings.TrimSpace(c.Query("apiKeyName"))

		year, errY := strconv.Atoi(strings.TrimSpace(yearStr))
		if errY != nil {
			year = nowLocal.Year()
		}
		month, errM := strconv.Atoi(strings.TrimSpace(monthStr))
		if errM != nil {
			month = int(nowLocal.Month())
		}
		if month < 1 || month > 12 {
			httpx.JSON(c, 200, map[string]any{"error": "month 必须在 1-12 之间"})
			return
		}

		cacheKey := "usage-chart"
		cacheFrom := fmt.Sprintf("%04d-%02d", year, month)
		cacheTo := strings.Join([]string{modelType, modelName, gwKeyIDStr, apiKeyName}, "\x00")

		compute := func(qctx context.Context) (any, error) {
			since := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, jtime.Shanghai)
			until := since.AddDate(0, 1, 0)
			daysInMonth := until.AddDate(0, 0, -1).Day()
			dayFrom := since.Format("2006-01-02")
			dayTo := until.Format("2006-01-02")

			days := make([]string, daysInMonth)
			dateIndex := make(map[string]int, daysInMonth)
			for i := range days {
				days[i] = since.AddDate(0, 0, i).In(jtime.Shanghai).Format("2006-01-02")
				dateIndex[days[i]] = i
			}

			var filters []string
			var filterArgs []any
			if modelName != "" {
				filters = append(filters, "model_name = ?")
				filterArgs = append(filterArgs, modelName)
			}
			if gwKeyIDStr != "" {
				if id, err := strconv.ParseInt(gwKeyIDStr, 10, 64); err == nil {
					filters = append(filters, "gateway_api_key_id = ?")
					filterArgs = append(filterArgs, id)
				}
			}
			if apiKeyName != "" {
				filters = append(filters, "api_key_name = ?")
				filterArgs = append(filterArgs, apiKeyName)
			}
			w := ""
			if len(filters) > 0 {
				w = " AND " + strings.Join(filters, " AND ")
			}

			var rows []store.Row
			var err error
			queryStarted := time.Now()
			if modelType == "channel" {
				// 渠道模型维度：成功 trace 归到其成功渠道模型名（有 token）；
				// 有候选尝试但未成功的 trace 归并为「请求失败」（0 token）。
				args := append([]any{dayFrom, dayTo}, filterArgs...)
				rows, err = d.Store.QueryReadOnlyHeavy(qctx,
					`SELECT day,
					        CASE WHEN channel_model_name != '' THEN channel_model_name ELSE '请求失败' END AS model_name,
					        SUM(CASE WHEN channel_model_name != '' THEN success ELSE attempted END) AS request_count,
					        SUM(CASE WHEN channel_model_name != '' THEN total_tokens ELSE 0 END) AS total_tokens
					   FROM log_stats_daily
					  WHERE day >= ? AND day < ?
					    AND (channel_model_name != '' OR attempted > 0)`+w+`
					  GROUP BY day, model_name
					  ORDER BY day ASC, request_count DESC`, args...)
			} else {
				args := append([]any{dayFrom, dayTo}, filterArgs...)
				rows, err = d.Store.QueryReadOnlyHeavy(qctx,
					`SELECT day, model_name,
					        SUM(success) AS request_count,
					        SUM(total_tokens) AS total_tokens
					   FROM log_stats_daily
					  WHERE day >= ? AND day < ?
					    AND model_name != ''`+w+`
					  GROUP BY day, model_name
					  ORDER BY day ASC, total_tokens DESC`, args...)
			}
			if err != nil {
				slog.Warn("查询使用历史图表失败",
					"year", year, "month", month, "modelType", modelType,
					"elapsedMs", time.Since(queryStarted).Milliseconds(), "error", err)
				return nil, err
			}

			order := make([]string, 0, 8)
			tokenValues := make(map[string][]int64)
			requestValues := make(map[string][]int64)
			modelTotals := make(map[string]int64)
			for _, r := range rows {
				date := r.Str("day")
				model := r.Str("model_name")
				idx, ok := dateIndex[date]
				if !ok || model == "" {
					continue
				}
				tokens := r.I64("total_tokens", 0)
				requests := r.I64("request_count", 0)
				if _, seen := tokenValues[model]; !seen {
					order = append(order, model)
					tokenValues[model] = make([]int64, daysInMonth)
					requestValues[model] = make([]int64, daysInMonth)
				}
				tokenValues[model][idx] += tokens
				requestValues[model][idx] += requests
				modelTotals[model] += tokens
			}

			sort.SliceStable(order, func(i, j int) bool {
				return modelTotals[order[i]] > modelTotals[order[j]]
			})

			tokenValuesOM := httpx.NewOrderedMap()
			requestValuesOM := httpx.NewOrderedMap()
			dailyTotals := make([]int64, daysInMonth)
			var totalValue int64
			for _, model := range order {
				tokenValuesOM.Set(model, tokenValues[model])
				requestValuesOM.Set(model, requestValues[model])
				for i, v := range tokenValues[model] {
					dailyTotals[i] += v
					totalValue += v
				}
			}
			var maxValue int64
			for _, dt := range dailyTotals {
				if dt > maxValue {
					maxValue = dt
				}
			}

			return httpx.NewOrderedMap().
				Set("year", year).
				Set("month", month).
				Set("days", days).
				Set("models", order).
				Set("tokenValues", tokenValuesOM).
				Set("requestValues", requestValuesOM).
				Set("maxValue", maxValue).
				Set("totalValue", totalValue), nil
		}

		d.serveCached(c, ctx, cacheKey, cacheFrom, cacheTo, dashCacheTTL,
			"查询使用历史数据失败", compute)
	})

	// GET /admin/api/logs/stream (SSE)
	g.GET("/logs/stream", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream;charset=UTF-8")
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		c.Header("Pragma", "no-cache")
		c.Header("X-Accel-Buffering", "no")

		ch, cancel := d.LogSSE.Subscribe()
		defer cancel()

		_, _ = c.Writer.Write([]byte("retry: 2000\n\n"))
		c.Writer.Flush()

		ctxDone := c.Request.Context().Done()
		for {
			select {
			case <-ctxDone:
				return
			case log, ok := <-ch:
				if !ok {
					return
				}
				data, err := json.Marshal(log)
				if err != nil {
					continue
				}
				_, _ = c.Writer.Write([]byte("event: log\ndata: "))
				_, _ = c.Writer.Write(data)
				_, _ = c.Writer.Write([]byte("\n\n"))
				c.Writer.Flush()
			}
		}
	})

	// GET /admin/api/sse-test — SSE connectivity test endpoint
	g.GET("/sse-test", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream;charset=UTF-8")
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		c.Header("Pragma", "no-cache")
		c.Header("X-Accel-Buffering", "no")

		_, _ = c.Writer.Write([]byte("retry: 2000\n\n"))
		_, _ = c.Writer.Write([]byte("event: test\ndata: {\"message\":\"SSE connection works\"}\n\n"))
		c.Writer.Flush()

		time.Sleep(200 * time.Millisecond)

		_, _ = c.Writer.Write([]byte("event: complete\ndata: {\"status\":\"done\"}\n\n"))
		c.Writer.Flush()
	})

	// GET /admin/api/logs/{logId}/request-data — 从 request_log_payloads 按 trace
	// 取原始请求头/体（迁移前存在事件表的旧数据也已搬到该表）。
	g.GET("/logs/:logId/request-data", func(c *gin.Context) {
		ctx := c.Request.Context()
		id, ok := pathID(c, "logId")
		if !ok {
			httpx.OK(c, httpx.NewOrderedMap().
				Set("requestHeaders", nil).
				Set("requestBody", nil))
			return
		}
		row, _ := d.Store.QueryOne(ctx,
			`SELECT p.request_headers, p.request_body
			   FROM request_logs l JOIN request_log_payloads p ON p.trace_id = l.trace_id
			  WHERE l.id = ?`, id)
		if row == nil {
			httpx.OK(c, httpx.NewOrderedMap().
				Set("requestHeaders", nil).
				Set("requestBody", nil))
			return
		}
		httpx.OK(c, httpx.NewOrderedMap().
			Set("requestHeaders", row.StrPtr("request_headers")).
			Set("requestBody", row.StrPtr("request_body")))
	})
}

// logTree mirrors the LinkedHashMap the Java controller builds per trace.
type logTree struct {
	TraceID          string `json:"traceId"`
	Logs             []any  `json:"logs"`
	RetryCount       int    `json:"retryCount"`
	SuccessCount     int    `json:"successCount"`
	FailCount        int    `json:"failCount"`
	InterruptedCount int    `json:"interruptedCount"`
	ModelName        string `json:"modelName"`
	TotalTimeMs      int64  `json:"totalTimeMs"`
	StartTime        string `json:"startTime"`
	EndTime          string `json:"endTime"`
	HasRequestData   bool   `json:"hasRequestData"`
}
