package server

// log_stats.go — 基于统计立方体的查询助手。
//
// 核心思路（详见 docs/architecture/data-model-redesign.md）：
//   - log_stats_hourly / channel_stats_hourly 是按 UTC 整点分桶的预聚合小表；
//   - 任意 [since, until) 窗口：先对整点覆盖区间查立方体，再把首尾不足整点
//     的两段用 request_traces / request_logs 与 channel_attempts 明细做减法修正
//     （指标全是可加量）。
// 这样所有统计查询都不再扫描明细大表，同时保持任意秒级窗口精确。

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/my-search/my-ai-gateway/internal/store"
)

// statsFilter 是立方体查询支持的维度等值过滤。
type statsFilter struct {
	ModelName         string
	ChannelName       string
	ChannelModelName  string
	APIKeyName        string
	GatewayAPIKeyID   int64 // >0 时生效
	GatewayKeyNotNull bool  // 只保留非空网关 Key（密钥排行）
}

func floorHour(unix int64) int64 {
	if unix < 0 {
		return unix - (3600 + unix%3600)
	}
	return unix - unix%3600
}

func ceilHour(unix int64) int64 {
	if unix%3600 == 0 {
		return unix
	}
	return floorHour(unix) + 3600
}

// metricIndex 对应 15 个可加指标列的下标。
const (
	mRequests = iota
	mSuccess
	mFail
	mInterrupted
	mRetryTraces
	mAttempted
	mPromptTokens
	mCompletionTokens
	mTotalTokens
	mTTFbSum
	mTTFbCount
	mRespMsSum
	mRespMsCount
	mSpeedSum
	mSpeedCount
	metricCount
)

var metricNames = [metricCount]string{
	"requests", "success", "fail", "interrupted", "retry_traces", "attempted",
	"prompt_tokens", "completion_tokens", "total_tokens",
	"ttfb_sum", "ttfb_count", "response_ms_sum", "response_ms_count", "speed_sum", "speed_count",
}

var traceCubeMetricExprs = [metricCount]string{
	"COALESCE(SUM(requests),0)", "COALESCE(SUM(success),0)", "COALESCE(SUM(fail),0)",
	"COALESCE(SUM(interrupted),0)", "COALESCE(SUM(retry_traces),0)", "COALESCE(SUM(attempted),0)",
	"COALESCE(SUM(prompt_tokens),0)", "COALESCE(SUM(completion_tokens),0)", "COALESCE(SUM(total_tokens),0)",
	"COALESCE(SUM(ttfb_sum),0)", "COALESCE(SUM(ttfb_count),0)",
	"COALESCE(SUM(response_ms_sum),0)", "COALESCE(SUM(response_ms_count),0)",
	"COALESCE(SUM(speed_sum),0)", "COALESCE(SUM(speed_count),0)",
}

// 明细表（request_traces）的等价指标表达式，用于首尾不足整点时的修正。
var traceRawMetricExprs = [metricCount]string{
	"COUNT(*)",
	"COALESCE(SUM(CASE WHEN phase='success' THEN 1 ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' THEN 0 ELSE 1 END),0)",
	"COALESCE(SUM(CASE WHEN phase='interrupted' THEN 1 ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN retry_count>0 THEN 1 ELSE 0 END),0)",
	"COALESCE(SUM(attempted),0)",
	"COALESCE(SUM(prompt_tokens),0)", "COALESCE(SUM(completion_tokens),0)", "COALESCE(SUM(total_tokens),0)",
	"COALESCE(SUM(CASE WHEN phase='success' AND first_byte_ms>0 THEN first_byte_ms ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' AND first_byte_ms>0 THEN 1 ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' THEN response_time_ms ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' THEN 1 ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' AND completion_tokens>0 AND response_time_ms>0 THEN completion_tokens*1000.0/response_time_ms ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' AND completion_tokens>0 AND response_time_ms>0 THEN 1 ELSE 0 END),0)",
}

var channelCubeMetricExprs = [metricCount]string{
	"COALESCE(SUM(attempts),0)", "COALESCE(SUM(success),0)",
	"", "",
	"", "",
	"COALESCE(SUM(prompt_tokens),0)", "COALESCE(SUM(completion_tokens),0)", "COALESCE(SUM(total_tokens),0)",
	"COALESCE(SUM(ttfb_sum),0)", "COALESCE(SUM(ttfb_count),0)",
	"COALESCE(SUM(response_ms_sum),0)", "COALESCE(SUM(response_ms_count),0)",
	"COALESCE(SUM(speed_sum),0)", "COALESCE(SUM(speed_count),0)",
}

var channelRawMetricExprs = [metricCount]string{
	// 尝试次数由 channelAttemptMetricExprs 单独统计（request_logs 候选行 +
	// channel_attempts），这里只统计 success 终态行上的指标。
	"",
	"COALESCE(SUM(CASE WHEN phase='success' THEN 1 ELSE 0 END),0)",
	"", "",
	"", "",
	"COALESCE(SUM(CASE WHEN phase='success' THEN prompt_tokens ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' THEN completion_tokens ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' THEN total_tokens ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' AND first_byte_ms>0 THEN first_byte_ms ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' AND first_byte_ms>0 THEN 1 ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' THEN response_time_ms ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' THEN 1 ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' AND completion_tokens>0 AND response_time_ms>0 THEN completion_tokens*1000.0/response_time_ms ELSE 0 END),0)",
	"COALESCE(SUM(CASE WHEN phase='success' AND completion_tokens>0 AND response_time_ms>0 THEN 1 ELSE 0 END),0)",
}

// channelAttemptMetricExprs 统计候选尝试次数（渠道 attempts）：数据来自
// channel_attempts（路由过程清理迁移出的候选尝试）与 request_logs 中尚未清理的
// 候选 start 行（phase='start' AND channel_name != ”）的并集。
var channelAttemptMetricExprs = [metricCount]string{
	"COUNT(*)",
	"", "", "", "", "", "", "", "", "", "", "", "", "", "",
}

func traceDimFilter(f statsFilter, cube bool) (string, []any) {
	var parts []string
	var args []any
	add := func(col string, v string) {
		if v != "" {
			parts = append(parts, col+" = ?")
			args = append(args, v)
		}
	}
	add("model_name", f.ModelName)
	add("channel_name", f.ChannelName)
	add("channel_model_name", f.ChannelModelName)
	add("api_key_name", f.APIKeyName)
	if f.GatewayAPIKeyID > 0 {
		parts = append(parts, "gateway_api_key_id = ?")
		args = append(args, f.GatewayAPIKeyID)
	}
	if f.GatewayKeyNotNull {
		if cube {
			parts = append(parts, "gateway_api_key_id != 0")
		} else {
			parts = append(parts, "gateway_api_key_id IS NOT NULL")
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(parts, " AND "), args
}

func channelDimFilter(f statsFilter) (string, []any) {
	var parts []string
	var args []any
	if f.ChannelName != "" {
		parts = append(parts, "channel_name = ?")
		args = append(args, f.ChannelName)
	}
	if f.ChannelModelName != "" {
		parts = append(parts, "channel_model_name = ?")
		args = append(args, f.ChannelModelName)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(parts, " AND "), args
}

func validGroupCols(groupBy []string, allowed ...string) []string {
	if len(groupBy) == 0 {
		return nil
	}
	ok := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		ok[a] = true
	}
	out := make([]string, 0, len(groupBy))
	for _, g := range groupBy {
		if ok[g] {
			out = append(out, g)
		}
	}
	return out
}

type metricVec [metricCount]float64

// rowDimString 读取分组维度列的字符串值；维度列可能是 TEXT 也可能是 INTEGER
// （如 gateway_api_key_id），Row.Str 只认字符串，这里统一转成字符串。
func rowDimString(r store.Row, col string) string {
	v, ok := r[col]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

func keyOfRow(r store.Row, groupBy []string) string {
	if len(groupBy) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, g := range groupBy {
		sb.WriteString(rowDimString(r, g))
		sb.WriteByte('\x1f')
	}
	return sb.String()
}

func accumulateRows(dst map[string]metricVec, rows []store.Row, groupBy []string, exprs []string, sign float64) {
	for _, r := range rows {
		k := keyOfRow(r, groupBy)
		v := dst[k]
		for i := 0; i < metricCount; i++ {
			if exprs[i] == "" {
				continue
			}
			col := metricNames[i]
			if i == mSpeedSum {
				if p := r.F64Ptr(col); p != nil {
					v[i] += sign * *p
				}
			} else {
				v[i] += sign * float64(r.I64(col, 0))
			}
		}
		dst[k] = v
	}
}

// traceStatsRange 聚合 [since, until) 内请求级指标（来自 log_stats_hourly，
// 首尾不足整点用 request_traces 修正）。
func traceStatsRange(ctx context.Context, d Deps, since, until time.Time, f statsFilter, groupBy []string) (map[string]metricVec, error) {
	groupBy = validGroupCols(groupBy, "model_name", "channel_name", "channel_model_name", "gateway_api_key_id", "api_key_name")
	out := make(map[string]metricVec)
	if !until.After(since) {
		return out, nil
	}
	h0 := floorHour(since.Unix())
	h1 := ceilHour(until.Unix())

	// 1) 整点覆盖区间：立方体
	filterCube, argsCube := traceDimFilter(f, true)
	sel := make([]string, 0, len(groupBy)+metricCount)
	for _, g := range groupBy {
		sel = append(sel, g)
	}
	for i := 0; i < metricCount; i++ {
		sel = append(sel, traceCubeMetricExprs[i]+" AS "+metricNames[i])
	}
	q := "SELECT " + strings.Join(sel, ", ") + " FROM log_stats_hourly WHERE hour_bucket >= ? AND hour_bucket < ?" + filterCube
	args := append([]any{h0, h1}, argsCube...)
	if len(groupBy) > 0 {
		q += " GROUP BY " + strings.Join(groupBy, ", ")
	}
	if rows, err := d.Store.QueryReadOnlyHeavy(ctx, q, args...); err != nil {
		return nil, err
	} else {
		accumulateRows(out, rows, groupBy, traceCubeMetricExprs[:], 1)
	}

	// 2) 首尾不足整点的部分：用明细做减法
	edge := func(fromMs, toMs int64) error {
		if toMs <= fromMs {
			return nil
		}
		filterRaw, argsRaw := traceDimFilter(f, false)
		rawSel := make([]string, 0, len(groupBy)+metricCount)
		for _, g := range groupBy {
			rawSel = append(rawSel, g)
		}
		for i := 0; i < metricCount; i++ {
			rawSel = append(rawSel, traceRawMetricExprs[i]+" AS "+metricNames[i])
		}
		rq := "SELECT " + strings.Join(rawSel, ", ") + " FROM request_traces WHERE started_at >= ? AND started_at < ?" + filterRaw
		rargs := append([]any{fromMs, toMs}, argsRaw...)
		if len(groupBy) > 0 {
			rq += " GROUP BY " + strings.Join(groupBy, ", ")
		}
		rows, err := d.Store.QueryReadOnly(ctx, rq, rargs...)
		if err != nil {
			return err
		}
		accumulateRows(out, rows, groupBy, traceRawMetricExprs[:], -1)
		return nil
	}
	if err := edge(h0*1000, since.UnixMilli()); err != nil {
		return nil, err
	}
	if err := edge(until.UnixMilli(), h1*1000); err != nil {
		return nil, err
	}
	return out, nil
}

// channelStatsRange 聚合 [since, until) 内渠道尝试级指标（来自
// channel_stats_hourly，首尾用 request_logs / channel_attempts 明细修正）。
func channelStatsRange(ctx context.Context, d Deps, since, until time.Time, f statsFilter, groupBy []string) (map[string]metricVec, error) {
	groupBy = validGroupCols(groupBy, "channel_name", "channel_model_name")
	out := make(map[string]metricVec)
	if !until.After(since) {
		return out, nil
	}
	h0 := floorHour(since.Unix())
	h1 := ceilHour(until.Unix())

	filterSQL, filterArgs := channelDimFilter(f)
	sel := make([]string, 0, len(groupBy)+metricCount)
	for _, g := range groupBy {
		sel = append(sel, g)
	}
	for i := 0; i < metricCount; i++ {
		if channelCubeMetricExprs[i] == "" {
			continue
		}
		sel = append(sel, channelCubeMetricExprs[i]+" AS "+metricNames[i])
	}
	q := "SELECT " + strings.Join(sel, ", ") + " FROM channel_stats_hourly WHERE hour_bucket >= ? AND hour_bucket < ?" + filterSQL
	args := append([]any{h0, h1}, filterArgs...)
	if len(groupBy) > 0 {
		q += " GROUP BY " + strings.Join(groupBy, ", ")
	}
	if rows, err := d.Store.QueryReadOnlyHeavy(ctx, q, args...); err != nil {
		return nil, err
	} else {
		accumulateRows(out, rows, groupBy, channelCubeMetricExprs[:], 1)
	}

	edge := func(fromMs, toMs int64) error {
		if toMs <= fromMs {
			return nil
		}
		groupSuffix := ""
		if len(groupBy) > 0 {
			groupSuffix = " GROUP BY " + strings.Join(groupBy, ", ")
		}
		dimCols := "1"
		if len(groupBy) > 0 {
			dimCols = strings.Join(groupBy, ", ")
		}

		// 1) 候选尝试次数：channel_attempts（路由过程清理迁移出的候选尝试）
		//    + request_logs（尚未清理的候选 start 行）。二者在同一事务里迁移
		//    并删除，按 log_id 互斥，不会重复计数。
		attemptSel := make([]string, 0, len(groupBy)+1)
		attemptSel = append(attemptSel, groupBy...)
		attemptSel = append(attemptSel, "COUNT(*) AS "+metricNames[mRequests])
		aq := "SELECT " + strings.Join(attemptSel, ", ") + " FROM (" +
			"SELECT " + dimCols + " FROM channel_attempts WHERE created_at >= ? AND created_at < ?" + filterSQL +
			" UNION ALL " +
			"SELECT " + dimCols + " FROM request_logs WHERE phase = 'start' AND channel_name != '' AND created_at >= ? AND created_at < ?" + filterSQL +
			") t" + groupSuffix
		aargs := make([]any, 0, 4+2*len(filterArgs))
		aargs = append(aargs, fromMs, toMs)
		aargs = append(aargs, filterArgs...)
		aargs = append(aargs, fromMs, toMs)
		aargs = append(aargs, filterArgs...)
		rows, err := d.Store.QueryReadOnly(ctx, aq, aargs...)
		if err != nil {
			return err
		}
		accumulateRows(out, rows, groupBy, channelAttemptMetricExprs[:], -1)

		// 2) 成功次数 / token / 耗时：只来自 request_logs 的 success 终态行，
		//    路由过程清理不会删除终态行。
		rawSel := make([]string, 0, len(groupBy)+metricCount)
		rawSel = append(rawSel, groupBy...)
		for i := 0; i < metricCount; i++ {
			if channelRawMetricExprs[i] == "" {
				continue
			}
			rawSel = append(rawSel, channelRawMetricExprs[i]+" AS "+metricNames[i])
		}
		rq := "SELECT " + strings.Join(rawSel, ", ") +
			" FROM request_logs WHERE phase = 'success' AND channel_name != '' AND created_at >= ? AND created_at < ?" + filterSQL + groupSuffix
		rargs := make([]any, 0, 2+len(filterArgs))
		rargs = append(rargs, fromMs, toMs)
		rargs = append(rargs, filterArgs...)
		rows, err = d.Store.QueryReadOnly(ctx, rq, rargs...)
		if err != nil {
			return err
		}
		accumulateRows(out, rows, groupBy, channelRawMetricExprs[:], -1)
		return nil
	}
	if err := edge(h0*1000, since.UnixMilli()); err != nil {
		return nil, err
	}
	if err := edge(until.UnixMilli(), h1*1000); err != nil {
		return nil, err
	}
	return out, nil
}

// dimValue 从 map key 中取出第 i 个分组值。
func dimValue(key string, i int) string {
	if key == "" {
		return ""
	}
	parts := strings.Split(key, "\x1f")
	if i < len(parts) {
		return parts[i]
	}
	return ""
}

// metricRow 把 metricVec 包装成 store.Row 形状，兼容既有 rank 列表映射函数。
func metricRow(name string, v metricVec, key string, groupBy []string) store.Row {
	r := store.Row{
		"name":         name,
		"requests":     int64(v[mRequests]),
		"success":      int64(v[mSuccess]),
		"total_tokens": int64(v[mTotalTokens]),
	}
	if v[mTTFbCount] > 0 {
		r["avg_time"] = v[mTTFbSum] / v[mTTFbCount]
	}
	for i, g := range groupBy {
		if g == "channel_name" {
			r["channel_name"] = dimValue(key, i)
		}
	}
	return r
}

// traceTotals 是 [since, until) 的请求级汇总。
type traceTotals struct {
	Requests    int64
	Success     int64
	Fail        int64
	TotalTokens int64
	AvgTTFB     float64
	AvgSpeed    float64
	HasTTFB     bool
	HasSpeed    bool
}

func sumTraceMetrics(m map[string]metricVec) metricVec {
	var total metricVec
	for _, v := range m {
		for i := 0; i < metricCount; i++ {
			total[i] += v[i]
		}
	}
	return total
}

func totalsOf(v metricVec) traceTotals {
	t := traceTotals{
		Requests:    int64(v[mRequests]),
		Success:     int64(v[mSuccess]),
		TotalTokens: int64(v[mTotalTokens]),
	}
	if t.Success > t.Requests {
		t.Success = t.Requests
	}
	t.Fail = t.Requests - t.Success
	if v[mTTFbCount] > 0 {
		t.AvgTTFB = v[mTTFbSum] / v[mTTFbCount]
		t.HasTTFB = true
	}
	if v[mSpeedCount] > 0 {
		t.AvgSpeed = v[mSpeedSum] / v[mSpeedCount]
		t.HasSpeed = true
	}
	return t
}
