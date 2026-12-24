package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/my-search/my-ai-gateway/internal/httpx"
	"github.com/my-search/my-ai-gateway/internal/jtime"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// systemConfigKeys is the set of keys PUT /admin/api/config/system may store.
// Anything else is rejected instead of being written into admin_config, so the
// endpoint cannot be used to persist arbitrary rows.
var systemConfigKeys = map[string]bool{
	"log_retention_days":                     true,
	"log_cleanup_enabled":                    true,
	"request_body_ttl_hours":                 true,
	"retry_fail_ttl_hours":                   true,
	"route_process_ttl_hours":                true,
	"request_data_save_level":                true,
	"timeout_min_seconds":                    true,
	"timeout_max_seconds":                    true,
	"circuit_breaker_probe_interval_minutes": true,
	"circuit_breaker_probe_throttle_seconds": true,
	"channel_model_refresh_interval_minutes": true,
	"models_dev_enabled":                     true,
	"models_dev_file":                        true,
	"models_dev_source_url":                  true,
	"models_dev_refresh_interval_minutes":    true,
	"masking_enabled":                        true,
}

var allowedImageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true,
	".gif": true, ".webp": true, ".bmp": true, ".svg": true,
}

func registerConfigRoutes(g *gin.RouterGroup, d Deps) {
	// GET /admin/api/config/system
	g.GET("/config/system", func(c *gin.Context) {
		ctx := c.Request.Context()
		cfg := d.Config.GetSystemConfig(ctx)
		httpx.OK(c, httpx.NewOrderedMap().Set("success", true).Set("data", cfg))
	})

	// PUT /admin/api/config/system
	g.PUT("/config/system", func(c *gin.Context) {
		ctx := c.Request.Context()
		var body map[string]string
		if err := c.ShouldBindJSON(&body); err != nil {
			httpx.OK(c, failureEnvelope("请求参数错误"))
			return
		}

		// Only the system-config keys may be written through this endpoint.
		for k := range body {
			if !systemConfigKeys[k] {
				httpx.OK(c, failureEnvelope("未知的配置项："+k))
				return
			}
		}

		// Validate keys
		for k, v := range body {
			switch k {
			case "log_retention_days":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 || n > 365 {
					httpx.OK(c, failureEnvelope("日志保留天数必须在 1-365 之间"))
					return
				}
			case "log_cleanup_enabled":
				if v != "0" && v != "1" {
					httpx.OK(c, failureEnvelope("清理开关值无效，必须为 0 或 1"))
					return
				}
			case "request_body_ttl_hours":
				n, err := strconv.Atoi(v)
				if err != nil || n < 0 || n > 8760 {
					httpx.OK(c, failureEnvelope("请求数据保留时长必须在 0-8760 小时之间"))
					return
				}
			case "retry_fail_ttl_hours":
				if v != "" {
					n, err := strconv.Atoi(v)
					if err != nil || n < 0 || n > 8760 {
						httpx.OK(c, failureEnvelope("重试/失败数据保留时长必须在 0-8760 小时之间（或留空）"))
						return
					}
				}
			case "route_process_ttl_hours":
				if v != "" {
					n, err := strconv.Atoi(v)
					if err != nil || n < 0 || n > 8760 {
						httpx.OK(c, failureEnvelope("路由过程保留时长必须在 0-8760 小时之间（或留空）"))
						return
					}
				}
			case "request_data_save_level":
				if v != "info" && v != "warn" && v != "error" && v != "none" {
					httpx.OK(c, failureEnvelope("原始请求数据保存级别无效，必须为 info / warn / error / none"))
					return
				}
			case "timeout_min_seconds":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 || n > 600 {
					httpx.OK(c, failureEnvelope("最小超时时间必须在 1-600 秒之间"))
					return
				}
				if maxStr, hasMax := body["timeout_max_seconds"]; hasMax {
					max, err := strconv.Atoi(maxStr)
					if err == nil && n > max {
						httpx.OK(c, failureEnvelope("最小超时时间不能大于最大超时时间"))
						return
					}
				}
			case "timeout_max_seconds":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 || n > 600 {
					httpx.OK(c, failureEnvelope("最大超时时间必须在 1-600 秒之间"))
					return
				}
				if minStr, hasMin := body["timeout_min_seconds"]; hasMin {
					min, err := strconv.Atoi(minStr)
					if err == nil && min > n {
						httpx.OK(c, failureEnvelope("最小超时时间不能大于最大超时时间"))
						return
					}
				}
			case "circuit_breaker_probe_interval_minutes":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 || n > 1440 {
					httpx.OK(c, failureEnvelope("熔断探测间隔必须在 1-1440 分钟之间"))
					return
				}
				body[k] = strconv.Itoa(n)
			case "circuit_breaker_probe_throttle_seconds":
				f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil || f < 0 || f > 30 {
					httpx.OK(c, failureEnvelope("触发探测节流必须在 0-30 秒之间"))
					return
				}
			case "channel_model_refresh_interval_minutes":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 || n > 1440 {
					httpx.OK(c, failureEnvelope("渠道模型刷新间隔必须在 1-1440 分钟之间"))
					return
				}
				body["channel_model_refresh_interval_minutes"] = strconv.Itoa(n)
			case "models_dev_enabled":
				if v != "0" && v != "1" {
					httpx.OK(c, failureEnvelope("models.dev 缓存开关值无效，必须为 0 或 1"))
					return
				}
			case "masking_enabled":
				if v != "0" && v != "1" {
					httpx.OK(c, failureEnvelope("数据脱敏开关值无效，必须为 0 或 1"))
					return
				}
			case "models_dev_file":
				p := strings.TrimSpace(v)
				if p == "" {
					httpx.OK(c, failureEnvelope("models.dev 数据文件路径不能为空"))
					return
				}
				if _, err := ResolveCatalogPath(p); err != nil {
					httpx.OK(c, failureEnvelope(err.Error()))
					return
				}
				body[k] = p
			case "models_dev_source_url":
				u := strings.TrimSpace(v)
				if u == "" {
					httpx.OK(c, failureEnvelope("models.dev 下载地址不能为空"))
					return
				}
				parsed, err := url.Parse(u)
				if err != nil || parsed.Host == "" ||
					(parsed.Scheme != "http" && parsed.Scheme != "https") {
					httpx.OK(c, failureEnvelope("models.dev 下载地址必须是 http/https 绝对地址"))
					return
				}
				body[k] = u
			case "models_dev_refresh_interval_minutes":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 || n > 1440 {
					httpx.OK(c, failureEnvelope("models.dev 刷新间隔必须在 1-1440 分钟之间"))
					return
				}
				body["models_dev_refresh_interval_minutes"] = strconv.Itoa(n)
			}
		}

		if err := d.Config.UpdateSystemConfig(ctx, body); err != nil {
			httpx.OK(c, failureEnvelope("更新失败："+err.Error()))
			return
		}
		httpx.OK(c, httpx.NewOrderedMap().Set("success", true).Set("data", d.Config.GetSystemConfig(ctx)))
	})

	// POST /admin/api/upload
	g.POST("/upload", func(c *gin.Context) {
		file, header, err := c.Request.FormFile("file")
		if err != nil {
			httpx.OK(c, failureEnvelope("文件为空"))
			return
		}
		defer file.Close()

		contentType := header.Header.Get("Content-Type")
		if !strings.HasPrefix(contentType, "image/") {
			httpx.OK(c, failureEnvelope("只允许上传图片文件"))
			return
		}

		ext := strings.ToLower(filepath.Ext(header.Filename))
		if !allowedImageExts[ext] {
			httpx.OK(c, failureEnvelope("不允许上传该文件类型（仅支持: jpg/png/gif/webp/bmp/svg）"))
			return
		}

		uploadDir := d.Cfg.UploadDir
		if uploadDir == "" {
			uploadDir = "data/uploads"
		}
		dateDir := time.Now().UTC().In(jtime.Shanghai).Format("2006/01/02")
		dir := filepath.Join(uploadDir, dateDir)
		if err := os.MkdirAll(dir, 0755); err != nil {
			httpx.OK(c, failureEnvelope("上传失败："+err.Error()))
			return
		}

		uuid16 := make([]byte, 8)
		rand.Read(uuid16)
		fileName := hex.EncodeToString(uuid16) + ext
		dst := filepath.Join(dir, fileName)

		out, err := os.Create(dst)
		if err != nil {
			httpx.OK(c, failureEnvelope("上传失败："+err.Error()))
			return
		}
		defer out.Close()
		if _, err := io.Copy(out, file); err != nil {
			httpx.OK(c, failureEnvelope("上传失败："+err.Error()))
			return
		}

		url := "/uploads/" + dateDir + "/" + fileName
		httpx.OK(c, httpx.NewOrderedMap().Set("success", true).
			Set("url", url).
			Set("originalName", header.Filename))
	})
}

// registerDashboardRoutes wires the dashboard endpoints from AdminAuthController.
func registerDashboardRoutes(g *gin.RouterGroup, d Deps) {
	// GET /admin/api/dashboard/stats
	//
	// Every query is bounded by the selected time window ([since, until)) and
	// forced through idx_request_logs_created_at_phase_trace, so the planner can
	// never fall back to a full scan of the trace_id / channel_name indexes as
	// the request_logs table grows.
	g.GET("/dashboard/stats", func(c *gin.Context) {
		// Detach from the request context: a background revalidation must not be
		// cancelled when the browser navigates away, and a slow first load must
		// still be able to populate the cache.
		ctx, cancel := context.WithTimeout(
			context.WithoutCancel(c.Request.Context()), dashStatsQueryTimeout)
		defer cancel()

		// 尝试命中缓存（含 stale-while-revalidate）
		cacheKey := c.Query("range")
		cacheFrom := c.Query("from")
		cacheTo := c.Query("to")

		d.serveCached(c, ctx, cacheKey, cacheFrom, cacheTo, dashCacheTTL,
			"查询仪表盘统计失败", func(qctx context.Context) (any, error) {
				dr := parseDashRange(c)

				// Totals for the window and for its comparison window (昨日 / 上周同期 /
				// 上月同期 / 上一个等长区间). Each call is a single range scan; success
				// is start-anchored so fail = requests - success and successRate ≤ 100%.
				totals := dashWindowTotals(qctx, d, dr.since, dr.until)
				prevTotals := dashWindowTotals(qctx, d, dr.prevSince, dr.prevUntil)

				// Top-10 rankings for the same window — 全部来自统计立方体
				// （渠道/渠道模型走尝试级立方体，入口模型/网关密钥走请求级立方体）。
				chRows := dashChannelRank(qctx, d, dr, false)
				mdlRows := dashModelRank(qctx, d, dr)
				cmRows := dashChannelRank(qctx, d, dr, true)
				keyRows := dashKeyRank(qctx, d, dr)

				// 渠道排行要带渠道 id，前端才能按 id 取站点 favicon（日志只存渠道名）。
				chIDRows, _ := d.Store.QueryReadOnly(qctx, `SELECT id, name FROM channels`)
				chIDByName := make(map[string]int64, len(chIDRows))
				for _, r := range chIDRows {
					chIDByName[r.Str("name")] = r.I64("id", 0)
				}

				return httpx.NewOrderedMap().
					Set("range", dr.meta()).
					Set("totals", totals).
					Set("prevTotals", prevTotals).
					Set("sparklines", dashSparklines(qctx, d, dr)).
					Set("channelRank", channelRankList(chRows, chIDByName)).
					Set("modelRank", modelRankList(mdlRows)).
					Set("channelModelRank", channelModelRankList(cmRows)).
					Set("keyRank", channelRankList(keyRows, nil)), nil
			})
	})

	// GET /admin/api/dashboard/today-trend
	//
	// Follows the selected window. Buckets sit on a grid anchored at the window
	// start: windows up to 24h are split every 10 minutes, longer windows by day.
	// ≤24h 直接扫 request_traces / request_logs（一天量级）；>24h 读整点立方体。
	g.GET("/dashboard/today-trend", func(c *gin.Context) {
		ctx := c.Request.Context()
		mode := strings.ToLower(strings.TrimSpace(c.DefaultQuery("mode", "all")))
		if mode != "entry" && mode != "channel" {
			mode = "all"
		}
		dr := parseDashRange(c)

		bucketUnit := "10m"
		bucketSecs := int64(600)
		if dr.until.Sub(dr.since) > 24*time.Hour {
			bucketUnit = "1d"
			bucketSecs = 24 * 60 * 60
		}

		// Pre-fill the bucket labels: HH:MM within the first 24h, calendar dates
		// beyond that (with the clock time appended when since is not midnight).
		var buckets []string
		for i := 0; ; i++ {
			start := dr.since.Add(time.Duration(int64(i)*bucketSecs) * time.Second)
			if !start.Before(dr.until) {
				break
			}
			if bucketUnit == "10m" {
				buckets = append(buckets, start.In(jtime.Shanghai).Format("15:04"))
			} else {
				buckets = append(buckets, dashBucketLabel(start))
			}
		}
		if len(buckets) == 0 {
			buckets = []string{dashBucketLabel(dr.since)}
		}
		clampBucket := func(i int) (int, bool) {
			if i < 0 {
				i = 0
			}
			if i >= len(buckets) {
				return 0, false
			}
			return i, true
		}

		sinceMs := dr.since.UnixMilli()
		untilMs := dr.until.UnixMilli()
		bucketMs := bucketSecs * 1000
		useHourly := bucketUnit == "1d"

		if mode == "channel" {
			series := make(map[string][]int64)
			addSeries := func(idx int, key string, cnt int64) {
				if key == "" || cnt == 0 {
					return
				}
				if series[key] == nil {
					series[key] = make([]int64, len(buckets))
				}
				series[key][idx] += cnt
			}
			if !useHourly {
				bucketExpr := dashBucketSelect(d.Store, "created_at")
				fromLogs := "request_logs INDEXED BY idx_logs_perf"
				if d.Store.IsMySQL() {
					fromLogs = "request_logs"
				}
				// 候选尝试有两个互斥来源：未清理的 request_logs 候选行，以及被
				// 路由过程 TTL 清理时迁移出来的 channel_attempts。UNION ALL 后
				// 再按 trace 去重，口径与清理前一致。
				rows, _ := d.Store.QueryReadOnlyHeavy(ctx,
					`SELECT bucket, channel_name, channel_model_name, COUNT(DISTINCT trace_id) AS cnt
					   FROM (
					     SELECT `+bucketExpr+` AS bucket, channel_name, channel_model_name, trace_id
					       FROM `+fromLogs+`
					      WHERE phase = 'start' AND created_at >= ? AND created_at < ?
					        AND channel_model_name != ''
					     UNION ALL
					     SELECT `+bucketExpr+` AS bucket, channel_name, channel_model_name, trace_id
					       FROM channel_attempts
					      WHERE created_at >= ? AND created_at < ?
					        AND channel_model_name != ''
					   ) t
					  GROUP BY bucket, channel_name, channel_model_name`,
					sinceMs, bucketMs, sinceMs, untilMs,
					sinceMs, bucketMs, sinceMs, untilMs)
				for _, r := range rows {
					idx, ok := clampBucket(int(r.I64("bucket", -1)))
					if !ok {
						continue
					}
					cn := r.Str("channel_name")
					mn := r.Str("channel_model_name")
					key := mn
					if cn != "" {
						key = cn + "/" + mn
					}
					addSeries(idx, key, r.I64("cnt", 0))
				}
			} else {
				h0 := floorHour(dr.since.Unix())
				h1 := ceilHour(dr.until.Unix())
				rows, _ := d.Store.QueryReadOnlyHeavy(ctx,
					`SELECT `+dashBucketSelect(d.Store, "hour_bucket * 1000")+` AS bucket,
					        channel_name, channel_model_name, COALESCE(SUM(attempts), 0) AS cnt
					   FROM channel_stats_hourly
					  WHERE hour_bucket >= ? AND hour_bucket < ?
					  GROUP BY bucket, channel_name, channel_model_name`,
					sinceMs, bucketMs, h0, h1)
				for _, r := range rows {
					idx, ok := clampBucket(int(r.I64("bucket", -1)))
					if !ok {
						continue
					}
					cn := r.Str("channel_name")
					mn := r.Str("channel_model_name")
					key := mn
					if cn != "" {
						key = cn + "/" + mn
					}
					addSeries(idx, key, r.I64("cnt", 0))
				}
			}
			httpx.OK(c, httpx.NewOrderedMap().
				Set("range", dr.meta()).
				Set("buckets", buckets).
				Set("bucketUnit", bucketUnit).
				Set("mode", mode).
				Set("series", series))
			return
		}

		starts := make([]int64, len(buckets))
		success := make([]int64, len(buckets))
		series := make(map[string][]int64)
		if !useHourly {
			rows, _ := d.Store.QueryReadOnlyHeavy(ctx,
				`SELECT `+dashBucketSelect(d.Store, "started_at")+` AS bucket, model_name,
				        COUNT(*) AS cnt,
				        COALESCE(SUM(CASE WHEN phase = 'success' THEN 1 ELSE 0 END), 0) AS succ
				   FROM request_traces
				  WHERE started_at >= ? AND started_at < ?
				  GROUP BY bucket, model_name`,
				sinceMs, bucketMs, sinceMs, untilMs)
			for _, r := range rows {
				idx, ok := clampBucket(int(r.I64("bucket", -1)))
				if !ok {
					continue
				}
				cnt := r.I64("cnt", 0)
				succ := r.I64("succ", 0)
				starts[idx] += cnt
				success[idx] += succ
				if mode == "entry" {
					key := r.Str("model_name")
					if key != "" {
						if series[key] == nil {
							series[key] = make([]int64, len(buckets))
						}
						series[key][idx] += cnt
					}
				}
			}
		} else {
			h0 := floorHour(dr.since.Unix())
			h1 := ceilHour(dr.until.Unix())
			rows, _ := d.Store.QueryReadOnlyHeavy(ctx,
				`SELECT `+dashBucketSelect(d.Store, "hour_bucket * 1000")+` AS bucket, model_name,
				        COALESCE(SUM(requests), 0) AS cnt, COALESCE(SUM(success), 0) AS succ
				   FROM log_stats_hourly
				  WHERE hour_bucket >= ? AND hour_bucket < ?
				  GROUP BY bucket, model_name`,
				sinceMs, bucketMs, h0, h1)
			for _, r := range rows {
				idx, ok := clampBucket(int(r.I64("bucket", -1)))
				if !ok {
					continue
				}
				cnt := r.I64("cnt", 0)
				succ := r.I64("succ", 0)
				starts[idx] += cnt
				success[idx] += succ
				if mode == "entry" {
					key := r.Str("model_name")
					if key != "" {
						if series[key] == nil {
							series[key] = make([]int64, len(buckets))
						}
						series[key][idx] += cnt
					}
				}
			}
		}

		if mode == "entry" {
			httpx.OK(c, httpx.NewOrderedMap().
				Set("range", dr.meta()).
				Set("buckets", buckets).
				Set("bucketUnit", bucketUnit).
				Set("mode", mode).
				Set("series", series))
			return
		}

		fail := make([]int64, len(buckets))
		for i := range fail {
			f := starts[i] - success[i]
			if f < 0 {
				f = 0
			}
			fail[i] = f
		}
		httpx.OK(c, httpx.NewOrderedMap().
			Set("range", dr.meta()).
			Set("buckets", buckets).
			Set("bucketUnit", bucketUnit).
			Set("mode", "all").
			Set("series", map[string]any{"success": success, "fail": fail}))
	})
}

// dashMaxRangeDays caps custom windows (and therefore every dashboard scan) at
// roughly a year.
const dashMaxRangeDays = 366

// dashRange is a resolved dashboard window. since/until are UTC instants
// (until exclusive); prevSince/prevUntil describe the comparison window of the
// same shape one period earlier (yesterday / same point last week / same point
// last month / previous equal-length window).
//
// The window is not necessarily day-aligned: a custom range may start and end
// at any second (e.g. 09:30:00 → 12:00:00 of the same day).
type dashRange struct {
	key       string
	since     time.Time
	until     time.Time
	prevSince time.Time
	prevUntil time.Time
}

// meta describes the effective window to the client. start/end stay
// Shanghai calendar dates for backwards compatibility; startAt/endAt carry the
// full Shanghai wall-clock bounds so sub-day windows are not misreported as
// whole days. end/endAt are inclusive (the last second inside the window).
func (r dashRange) meta() map[string]any {
	end := r.until.Add(-time.Second)
	prevEnd := r.prevUntil.Add(-time.Second)
	return map[string]any{
		"key":     r.key,
		"start":   dashDate(r.since),
		"end":     dashDate(end),
		"startAt": dashDateTime(r.since),
		"endAt":   dashDateTime(end),
		"prev": map[string]any{
			"start":   dashDate(r.prevSince),
			"end":     dashDate(prevEnd),
			"startAt": dashDateTime(r.prevSince),
			"endAt":   dashDateTime(prevEnd),
		},
	}
}

// parseDashRange resolves ?range=today|week|month|custom plus optional
// ?from=/?to=. Both bounds accept either a Shanghai date (yyyy-MM-dd, meaning
// 00:00:00 / the whole day) or a Shanghai wall-clock timestamp
// (yyyy-MM-ddTHH:mm[:ss], an offset-aware RFC3339 value, or the same two with a
// space separator). Invalid or inverted custom input falls back to today;
// over-long windows are clamped to dashMaxRangeDays.
func parseDashRange(c *gin.Context) dashRange {
	now := time.Now().UTC().In(jtime.Shanghai)
	todayStart := jtime.ShanghaiStart(now)
	tomorrow := todayStart.AddDate(0, 0, 1)

	todayRange := func() dashRange {
		return dashRange{
			key:       "today",
			since:     todayStart,
			until:     tomorrow,
			prevSince: todayStart.AddDate(0, 0, -1),
			prevUntil: todayStart,
		}
	}

	switch strings.ToLower(strings.TrimSpace(c.DefaultQuery("range", "today"))) {
	case "week":
		// 本周至今 vs 上周同期（上周一 00:00 起、同一跨度）
		since := jtime.ShanghaiWeekStart(now)
		prevSince := since.AddDate(0, 0, -7)
		return dashRange{key: "week", since: since, until: tomorrow,
			prevSince: prevSince, prevUntil: prevSince.Add(tomorrow.Sub(since))}
	case "month":
		// 本月至今 vs 上月同期（上月 1 日起、同一跨度，不越过本月起点）
		since := jtime.ShanghaiMonthStart(now)
		prevSince := since.AddDate(0, -1, 0)
		prevUntil := prevSince.Add(tomorrow.Sub(since))
		if prevUntil.After(since) {
			prevUntil = since
		}
		return dashRange{key: "month", since: since, until: tomorrow,
			prevSince: prevSince, prevUntil: prevUntil}
	case "custom":
		from, fromHasTime, okFrom := dashParseInstant(c.Query("from"))
		if !okFrom {
			return todayRange()
		}
		to, toHasTime, okTo := dashParseInstant(c.Query("to"))
		if !okTo {
			to, toHasTime = from, fromHasTime
		}
		if to.Before(from) {
			return todayRange()
		}
		since := from
		// until 始终为开区间上界：带时间时把结束秒本身含入（+1s），
		// 仅有日期时含入整天（次日 00:00 前），与旧版语义一致。
		until := to.Add(time.Second)
		if !toHasTime {
			until = to.AddDate(0, 0, 1)
		}
		if maxSpan := time.Duration(dashMaxRangeDays) * 24 * time.Hour; until.Sub(since) > maxSpan {
			since = until.Add(-maxSpan)
		}
		// 自定义区间：上一期 = 紧邻其前的等长区间
		prevSince := since.Add(-until.Sub(since))
		return dashRange{key: "custom", since: since, until: until,
			prevSince: prevSince, prevUntil: since}
	default:
		return todayRange()
	}
}

// dashDate renders an instant as its Shanghai calendar date (yyyy-MM-dd).
func dashDate(t time.Time) string { return t.In(jtime.Shanghai).Format("2006-01-02") }

// dashDateTime renders an instant as its Shanghai wall-clock timestamp
// (yyyy-MM-ddTHH:mm:ss) — the same shape ?from=/?to= accept.
func dashDateTime(t time.Time) string {
	return t.In(jtime.Shanghai).Format("2006-01-02T15:04:05")
}

// dashBucketLabel renders the label of a >24h trend bucket: its Shanghai
// calendar date, plus the clock time when the bucket does not start at
// midnight (which happens when a custom window starts mid-day).
func dashBucketLabel(start time.Time) string {
	sh := start.In(jtime.Shanghai)
	if sh.Hour() == 0 && sh.Minute() == 0 && sh.Second() == 0 {
		return sh.Format("2006-01-02")
	}
	return sh.Format("2006-01-02 15:04")
}

// dashWindowTotals aggregates the headline metrics for one [since, until)
// window from the request-level statistics cube (with partial-hour edge
// correction against request_traces). success is start-anchored, so
// fail = requests - success and successRate cannot exceed 100%.
func dashWindowTotals(ctx context.Context, d Deps, since, until time.Time) map[string]any {
	out := map[string]any{
		"requests":        int64(0),
		"success":         int64(0),
		"fail":            int64(0),
		"successRate":     0.0,
		"avgResponseTime": int64(0),
		"avgOutputSpeed":  0.0,
		"totalTokens":     int64(0),
	}
	m, err := traceStatsRange(ctx, d, since, until, statsFilter{}, nil)
	if err != nil {
		return out
	}
	t := totalsOf(sumTraceMetrics(m))
	out["requests"] = t.Requests
	out["success"] = t.Success
	out["fail"] = t.Fail
	if t.Requests > 0 {
		out["successRate"] = math.Round(float64(t.Success)/float64(t.Requests)*1000) / 10
	}
	if t.HasTTFB {
		out["avgResponseTime"] = int64(math.Round(t.AvgTTFB))
	}
	if t.HasSpeed {
		out["avgOutputSpeed"] = math.Round(t.AvgSpeed*10) / 10
	}
	out["totalTokens"] = t.TotalTokens
	return out
}

// sortRankRows 按 requests 降序、token 降序、名称升序排序并截断到 limit。
func sortRankRows(rows []store.Row, limit int) []store.Row {
	sort.SliceStable(rows, func(i, j int) bool {
		ri, rj := rows[i].I64("requests", 0), rows[j].I64("requests", 0)
		if ri != rj {
			return ri > rj
		}
		ti, tj := rows[i].I64("total_tokens", 0), rows[j].I64("total_tokens", 0)
		if ti != tj {
			return ti > tj
		}
		return rows[i].Str("name") < rows[j].Str("name")
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

// dashChannelRank 渠道（或带渠道的渠道模型）Top-10 排行：尝试级立方体。
func dashChannelRank(ctx context.Context, d Deps, dr dashRange, withModel bool) []store.Row {
	groupBy := []string{"channel_name"}
	if withModel {
		groupBy = append(groupBy, "channel_model_name")
	}
	m, err := channelStatsRange(ctx, d, dr.since, dr.until, statsFilter{}, groupBy)
	if err != nil {
		return nil
	}
	rows := make([]store.Row, 0, len(m))
	for key, v := range m {
		ch := dimValue(key, 0)
		if ch == "" {
			continue
		}
		name := ch
		if withModel {
			name = dimValue(key, 1)
			if name == "" {
				continue
			}
		}
		r := metricRow(name, v, key, groupBy)
		r["channel_name"] = ch
		rows = append(rows, r)
	}
	return sortRankRows(rows, 10)
}

// dashModelRank 入口模型 Top-10 排行：请求级立方体（model_name 非空）。
func dashModelRank(ctx context.Context, d Deps, dr dashRange) []store.Row {
	m, err := traceStatsRange(ctx, d, dr.since, dr.until, statsFilter{}, []string{"model_name"})
	if err != nil {
		return nil
	}
	rows := make([]store.Row, 0, len(m))
	for key, v := range m {
		name := dimValue(key, 0)
		if name == "" {
			continue
		}
		rows = append(rows, metricRow(name, v, key, nil))
	}
	return sortRankRows(rows, 10)
}

// dashKeyRank 网关 API Key Top-10 排行：请求级立方体 + api_keys 名称回填；
// 已删除的 Key 仍以「已删除密钥 #id」占位展示。
func dashKeyRank(ctx context.Context, d Deps, dr dashRange) []store.Row {
	m, err := traceStatsRange(ctx, d, dr.since, dr.until, statsFilter{GatewayKeyNotNull: true}, []string{"gateway_api_key_id"})
	if err != nil {
		return nil
	}
	keyRows, _ := d.Store.QueryReadOnly(ctx, `SELECT id, key_name FROM api_keys`)
	names := make(map[string]string, len(keyRows))
	for _, r := range keyRows {
		n := r.Str("key_name")
		if n != "" {
			names[strconv.FormatInt(r.I64("id", 0), 10)] = n
		}
	}
	rows := make([]store.Row, 0, len(m))
	for key, v := range m {
		idStr := dimValue(key, 0)
		if idStr == "" || idStr == "0" {
			continue
		}
		name := names[idStr]
		if name == "" {
			name = "已删除密钥 #" + idStr
		}
		rows = append(rows, metricRow(name, v, "", nil))
	}
	return sortRankRows(rows, 10)
}

// dashSparklinePoints is how many samples each card sparkline carries.
const dashSparklinePoints = 32

// dashSparklines returns one downsampled series per stat card (requests /
// successRate / avgResponseTime / avgOutputSpeed).
//
// ≤48h 的窗口用窄表 request_traces 精确分桶（一天量级扫描足够小）；
// 更长窗口读 log_stats_hourly 立方体并把整点映射到锚定 since 的桶网格。
func dashSparklines(ctx context.Context, d Deps, dr dashRange) map[string][]float64 {
	zero := make([]float64, dashSparklinePoints)
	out := map[string][]float64{
		"requests":        append([]float64(nil), zero...),
		"successRate":     append([]float64(nil), zero...),
		"avgResponseTime": append([]float64(nil), zero...),
		"avgOutputSpeed":  append([]float64(nil), zero...),
	}

	span := dr.until.Sub(dr.since)
	if span <= 0 {
		return out
	}
	bucketSecs := int64(span.Seconds()) / int64(dashSparklinePoints)
	if bucketSecs < 1 {
		bucketSecs = 1
	}
	sinceMs := dr.since.UnixMilli()
	untilMs := dr.until.UnixMilli()
	bucketMs := bucketSecs * 1000

	var rows []store.Row
	if span <= 48*time.Hour {
		rows, _ = d.Store.QueryReadOnlyHeavy(ctx, `
				SELECT `+dashBucketSelect(d.Store, "started_at")+` AS bucket,
				        COUNT(*) AS requests,
				        COALESCE(SUM(CASE WHEN phase='success' THEN 1 ELSE 0 END),0) AS success,
				        COALESCE(SUM(CASE WHEN phase='success' AND first_byte_ms>0 THEN first_byte_ms ELSE 0 END),0) AS ttfb_sum,
				        COALESCE(SUM(CASE WHEN phase='success' AND first_byte_ms>0 THEN 1 ELSE 0 END),0) AS ttfb_count,
				        COALESCE(SUM(CASE WHEN phase='success' AND completion_tokens>0 AND response_time_ms>0
				                          THEN completion_tokens*1000.0/response_time_ms ELSE 0 END),0) AS speed_sum,
				        COALESCE(SUM(CASE WHEN phase='success' AND completion_tokens>0 AND response_time_ms>0 THEN 1 ELSE 0 END),0) AS speed_count
				   FROM request_traces
				  WHERE started_at >= ? AND started_at < ?
				  GROUP BY bucket ORDER BY bucket`,
			sinceMs, bucketMs, sinceMs, untilMs)
	} else {
		h0 := floorHour(dr.since.Unix())
		h1 := ceilHour(dr.until.Unix())
		rows, _ = d.Store.QueryReadOnlyHeavy(ctx, `
				SELECT `+dashBucketSelect(d.Store, "hour_bucket * 1000")+` AS bucket,
				        COALESCE(SUM(requests),0) AS requests,
				        COALESCE(SUM(success),0) AS success,
				        COALESCE(SUM(ttfb_sum),0) AS ttfb_sum,
				        COALESCE(SUM(ttfb_count),0) AS ttfb_count,
				        COALESCE(SUM(speed_sum),0) AS speed_sum,
				        COALESCE(SUM(speed_count),0) AS speed_count
				   FROM log_stats_hourly
				  WHERE hour_bucket >= ? AND hour_bucket < ?
				  GROUP BY bucket ORDER BY bucket`,
			sinceMs, bucketMs, h0, h1)
	}

	requests := make([]float64, dashSparklinePoints)
	successRate := make([]float64, dashSparklinePoints)
	avgResp := make([]float64, dashSparklinePoints)
	avgSpeed := make([]float64, dashSparklinePoints)

	lastRate, lastResp, lastSpeed := 0.0, 0.0, 0.0
	fillFrom := 0
	for _, r := range rows {
		b := int(r.I64("bucket", 0))
		if b < 0 {
			b = 0
		}
		if b >= dashSparklinePoints {
			b = dashSparklinePoints - 1
		}
		reqs := float64(r.I64("requests", 0))
		succ := float64(r.I64("success", 0))
		if succ > reqs {
			succ = reqs
		}
		rate := 0.0
		if reqs > 0 {
			rate = math.Round(succ/reqs*1000) / 10
		}
		resp := 0.0
		if cnt := r.I64("ttfb_count", 0); cnt > 0 {
			resp = math.Round(float64(r.I64("ttfb_sum", 0)) / float64(cnt))
		}
		speed := 0.0
		if cnt := r.I64("speed_count", 0); cnt > 0 {
			if v := r.F64Ptr("speed_sum"); v != nil {
				speed = math.Round(*v/float64(cnt)*10) / 10
			}
		}
		for i := fillFrom; i <= b; i++ {
			requests[i] = reqs
			successRate[i] = rate
			avgResp[i] = resp
			avgSpeed[i] = speed
		}
		lastRate, lastResp, lastSpeed = rate, resp, speed
		fillFrom = b + 1
	}
	for i := fillFrom; i < dashSparklinePoints; i++ {
		successRate[i] = lastRate
		avgResp[i] = lastResp
		avgSpeed[i] = lastSpeed
	}

	return map[string][]float64{
		"requests":        requests,
		"successRate":     successRate,
		"avgResponseTime": avgResp,
		"avgOutputSpeed":  avgSpeed,
	}
}

// dashParseInstant parses a dashboard range bound. Accepted shapes:
//
//	2006-01-02                  → Shanghai midnight, hasTime=false
//	2006-01-02T15:04            → Shanghai wall clock
//	2006-01-02T15:04:05         → Shanghai wall clock
//	2006-01-02 15:04[:05]       → space-separated variants of the above
//	RFC3339 (with Z or ±hh:mm)  → explicit instant, offset honoured
//
// Date-only input deliberately means *Shanghai* midnight (not UTC like
// jtime.Parse), because the dashboard window is defined in Shanghai time.
// hasTime reports whether an explicit time-of-day was supplied, which decides
// how the range end is interpreted (that second vs the whole day).
func dashParseInstant(s string) (t time.Time, hasTime, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false, false
	}
	if withOffset, err := time.Parse(time.RFC3339, s); err == nil {
		return withOffset.UTC(), true, true
	}
	if d, err := time.ParseInLocation("2006-01-02", s, jtime.Shanghai); err == nil {
		return d.UTC(), false, true
	}
	normalized := strings.Replace(s, " ", "T", 1)
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if d, err := time.ParseInLocation(layout, normalized, jtime.Shanghai); err == nil {
			return d.UTC(), true, true
		}
	}
	return time.Time{}, false, false
}

// channelRankList maps channel rank rows for the dashboard payload. When
// channelIDByName is non-nil each item carries the channel id so the frontend
// can render the channel's real favicon; key ranks pass nil (their "name" is a
// gateway key name, not a channel).
func channelRankList(rows []store.Row, channelIDByName map[string]int64) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		item := map[string]any{
			"name":        r.Str("name"),
			"requests":    r.I64("requests", 0),
			"success":     r.I64("success", 0),
			"totalTokens": r.I64("total_tokens", 0),
			"avgTime":     int64(0),
		}
		if id, ok := channelIDByName[r.Str("name")]; ok {
			item["id"] = id
		}
		if v := r.F64Ptr("avg_time"); v != nil {
			item["avgTime"] = int64(math.Round(*v))
		}
		out = append(out, item)
	}
	return out
}

// modelRankList maps entry-model rank rows.
func modelRankList(rows []store.Row) []map[string]any {
	return rankRows(rows, false)
}

// channelModelRankList maps channel-model rank rows.
func channelModelRankList(rows []store.Row) []map[string]any {
	return rankRows(rows, true)
}

// rankRows shapes channel-model / entry-model rank rows. withChannel adds the
// channelName field used by the channel-model ranking table.
func rankRows(rows []store.Row, withChannel bool) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		item := map[string]any{
			"name":        r.Str("name"),
			"requests":    r.I64("requests", 0),
			"success":     r.I64("success", 0),
			"totalTokens": r.I64("total_tokens", 0),
			"avgTime":     int64(0),
		}
		if withChannel {
			item["channelName"] = r.Str("channel_name")
		}
		if v := r.F64Ptr("avg_time"); v != nil {
			item["avgTime"] = int64(math.Round(*v))
		}
		out = append(out, item)
	}
	return out
}

// dashBucketSelect renders the SELECT expression that maps a millisecond
// timestamp column to a zero-based dash bucket. SQLite's CAST(... AS INTEGER)
// truncates toward zero; MySQL's CAST rounds, so MySQL uses FLOOR for identical
// bucket boundaries. Placeholder order (? for the range start, ? for bucketMs)
// is the same in both variants.
func dashBucketSelect(st *store.Store, col string) string {
	if st.IsMySQL() {
		return "FLOOR((" + col + " - ?) / ?)"
	}
	return "CAST((" + col + " - ?) / ? AS INTEGER)"
}
