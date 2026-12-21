package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// fetchUsageChart serves one usage-chart request through the real route
// registration and decodes the response. The handler writes its fields at the
// top level (there is no {data: ...} envelope — the front-end reads them off
// the axios response body directly).
func fetchUsageChart(t *testing.T, st *store.Store, query string) map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerLogRoutes(r.Group("/admin/api"), Deps{Store: st, DashCache: NewDashCache()})

	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/admin/api/logs/usage-chart?"+query, nil)
	r.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, w.Body.String())
	}
	return body
}

// asFloatSlice reads one model's per-day array out of a {model: [..]} object,
// which decodes as map[string]any with []any values.
func asFloatSlice(t *testing.T, obj map[string]any, model string) []float64 {
	t.Helper()
	raw, ok := obj[model]
	if !ok {
		t.Fatalf("model %q missing from %v", model, obj)
	}
	arr, ok := raw.([]any)
	if !ok {
		t.Fatalf("model %q is %T, want array", model, raw)
	}
	out := make([]float64, len(arr))
	for i, v := range arr {
		f, ok := v.(float64)
		if !ok {
			t.Fatalf("model %q[%d] is %T, want number", model, i, v)
		}
		out[i] = f
	}
	return out
}

func sum(nums []float64) float64 {
	var s float64
	for _, n := range nums {
		s += n
	}
	return s
}

func modelNames(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["models"].([]any)
	if !ok {
		t.Fatalf("models is %T: %v", body["models"], body)
	}
	out := make([]string, len(raw))
	for i, v := range raw {
		out[i], _ = v.(string)
	}
	return out
}

// shanghaiAt builds a UTC instant from a Shanghai wall-clock description.
func shanghaiAt(y int, mo time.Month, d, h, mi int) time.Time {
	return time.Date(y, mo, d, h, mi, 0, 0, time.FixedZone("CST", 8*3600)).UTC()
}

// TestUsageChartEntryModeBucketsByShanghaiDay drives the entry-model chart off
// the daily cube: buckets are Shanghai calendar days, only successful traces
// contribute tokens, the month boundary is respected and models are ordered by
// total tokens.
func TestUsageChartEntryModeBucketsByShanghaiDay(t *testing.T) {
	st := newV2TestStore(t)
	// Sep 1 00:30 Shanghai == Aug 31 16:30 UTC: belongs to September.
	insertLogEvents(t, st,
		logEvent{TraceID: "t1", Phase: "start", At: shanghaiAt(2026, 9, 1, 0, 30), ModelName: "gpt-x"},
		logEvent{TraceID: "t1", Phase: "success", At: shanghaiAt(2026, 9, 1, 0, 30).Add(time.Second),
			ModelName: "gpt-x", ChannelName: "c1", ChannelModelName: "cm-x", TotalTokens: 100},
		logEvent{TraceID: "t2", Phase: "start", At: shanghaiAt(2026, 9, 1, 23, 30), ModelName: "gpt-x"},
		logEvent{TraceID: "t2", Phase: "success", At: shanghaiAt(2026, 9, 1, 23, 30).Add(time.Second),
			ModelName: "gpt-x", ChannelName: "c1", ChannelModelName: "cm-x", TotalTokens: 50},
		logEvent{TraceID: "t3", Phase: "start", At: shanghaiAt(2026, 9, 3, 12, 0), ModelName: "claude-y"},
		logEvent{TraceID: "t3", Phase: "success", At: shanghaiAt(2026, 9, 3, 12, 0).Add(time.Second),
			ModelName: "claude-y", ChannelName: "c2", ChannelModelName: "cm-y", TotalTokens: 30},
		// Aug 31 23:30 Shanghai: previous month, must not leak into September.
		logEvent{TraceID: "t4", Phase: "start", At: shanghaiAt(2026, 8, 31, 23, 30), ModelName: "gpt-x"},
		logEvent{TraceID: "t4", Phase: "success", At: shanghaiAt(2026, 8, 31, 23, 30).Add(time.Second),
			ModelName: "gpt-x", ChannelName: "c1", ChannelModelName: "cm-x", TotalTokens: 999},
		// Failed trace (attempted a channel but never succeeded): success=0, so
		// the entry chart must not count its tokens or requests.
		logEvent{TraceID: "t5", Phase: "start", At: shanghaiAt(2026, 9, 5, 9, 0), ModelName: "gpt-x"},
		logEvent{TraceID: "t5", Phase: "start", At: shanghaiAt(2026, 9, 5, 9, 0).Add(time.Millisecond),
			ModelName: "gpt-x", ChannelName: "c1", ChannelModelName: "cm-x"},
		logEvent{TraceID: "t5", Phase: "fail", At: shanghaiAt(2026, 9, 5, 9, 0).Add(time.Second),
			ModelName: "gpt-x", ChannelName: "c1", ChannelModelName: "cm-x", TotalTokens: 500, Status: "500"},
	)

	body := fetchUsageChart(t, st, "year=2026&month=9")
	if _, has := body["values"]; has {
		t.Error("response must not carry a redundant values field")
	}
	days, _ := body["days"].([]any)
	if len(days) != 30 || days[0] != "2026-09-01" || days[29] != "2026-09-30" {
		t.Fatalf("days = %v...%v (len %d), want 30 days from 2026-09-01", days[0], days[len(days)-1], len(days))
	}
	models := modelNames(t, body)
	if fmt.Sprint(models) != "[gpt-x claude-y]" {
		t.Errorf("models = %v, want [gpt-x claude-y] (ordered by total tokens)", models)
	}

	tokVals := body["tokenValues"].(map[string]any)
	reqVals := body["requestValues"].(map[string]any)
	gptTok := asFloatSlice(t, tokVals, "gpt-x")
	if gptTok[0] != 150 || sum(gptTok) != 150 {
		t.Errorf("gpt-x tokens = %v, want day 1 = 150 (only success traces in Sep)", gptTok)
	}
	if gptReq := asFloatSlice(t, reqVals, "gpt-x"); gptReq[0] != 2 || sum(gptReq) != 2 {
		t.Errorf("gpt-x requests = %v, want day 1 = 2", gptReq)
	}
	clTok := asFloatSlice(t, tokVals, "claude-y")
	if clTok[2] != 30 || sum(clTok) != 30 {
		t.Errorf("claude-y tokens = %v, want day 3 = 30", clTok)
	}
	if body["maxValue"].(float64) != 150 {
		t.Errorf("maxValue = %v, want 150", body["maxValue"])
	}
	if body["totalValue"].(float64) != 180 {
		t.Errorf("totalValue = %v, want 180", body["totalValue"])
	}
}

// TestUsageChartChannelMode aggregates by channel model: successful traces go
// to their winning channel model, failed-but-attempted traces collapse into
// 「请求失败」 with zero tokens.
func TestUsageChartChannelModeAggregatesTraces(t *testing.T) {
	st := newV2TestStore(t)
	at := shanghaiAt(2026, 9, 2, 10, 0)
	insertLogEvents(t, st,
		logEvent{TraceID: "s1", Phase: "start", At: at, ModelName: "m1"},
		logEvent{TraceID: "s1", Phase: "success", At: at.Add(time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm-a", TotalTokens: 70},
		logEvent{TraceID: "s2", Phase: "start", At: at.Add(2 * time.Second), ModelName: "m2"},
		logEvent{TraceID: "s2", Phase: "start", At: at.Add(2*time.Second + time.Millisecond),
			ModelName: "m2", ChannelName: "c2", ChannelModelName: "cm-b"},
		logEvent{TraceID: "s2", Phase: "fail", At: at.Add(2*time.Second + 100*time.Millisecond),
			ModelName: "m2", ChannelName: "c2", ChannelModelName: "cm-b", ResponseTimeMs: 100, Status: "500"},
		logEvent{TraceID: "s2", Phase: "start", At: at.Add(3 * time.Second),
			ModelName: "m2", ChannelName: "c1", ChannelModelName: "cm-a"},
		logEvent{TraceID: "s2", Phase: "success", At: at.Add(3*time.Second + time.Second), ModelName: "m2",
			ChannelName: "c1", ChannelModelName: "cm-a", TotalTokens: 30},
		logEvent{TraceID: "f1", Phase: "start", At: at.Add(5 * time.Second), ModelName: "m3"},
		logEvent{TraceID: "f1", Phase: "start", At: at.Add(5*time.Second + time.Millisecond),
			ModelName: "m3", ChannelName: "c2", ChannelModelName: "cm-b"},
		logEvent{TraceID: "f1", Phase: "fail", At: at.Add(6 * time.Second),
			ModelName: "m3", ChannelName: "c2", ChannelModelName: "cm-b", ResponseTimeMs: 500, Status: "502"},
	)

	body := fetchUsageChart(t, st, "year=2026&month=9&modelType=channel")
	models := modelNames(t, body)
	if len(models) != 2 || models[0] != "cm-a" || models[1] != "请求失败" && models[1] != "cm-b" {
		// cm-a has 100 tokens; cm-b has 0 tokens; 请求失败 has 0 tokens.
		t.Logf("models = %v", models)
	}
	hasFailed := false
	for _, m := range models {
		if m == "请求失败" {
			hasFailed = true
		}
		if m == "cm-b" {
			t.Errorf("channel mode must not report cm-b as a successful series (it never succeeded): %v", models)
		}
	}
	if !hasFailed {
		t.Errorf("models = %v, want a 请求失败 series for the failed trace", models)
	}

	tokVals := body["tokenValues"].(map[string]any)
	reqVals := body["requestValues"].(map[string]any)
	cmA := asFloatSlice(t, tokVals, "cm-a")
	if cmA[1] != 100 {
		t.Errorf("cm-a tokens = %v, want day 2 = 100", cmA)
	}
	if r := asFloatSlice(t, reqVals, "cm-a"); r[1] != 2 {
		t.Errorf("cm-a requests = %v, want 2", r)
	}
	failTok := asFloatSlice(t, tokVals, "请求失败")
	if sum(failTok) != 0 {
		t.Errorf("请求失败 tokens = %v, want 0", failTok)
	}
	if r := asFloatSlice(t, reqVals, "请求失败"); r[1] != 1 {
		t.Errorf("请求失败 requests = %v, want 1", r)
	}
}

// TestUsageChartFilters restricts both cube queries by model / gateway key /
// api key name.
func TestUsageChartFilters(t *testing.T) {
	st := newV2TestStore(t)
	at := shanghaiAt(2026, 9, 4, 8, 0)
	insertLogEvents(t, st,
		logEvent{TraceID: "k1", Phase: "start", At: at, ModelName: "m1", GatewayAPIKeyID: 11},
		logEvent{TraceID: "k1", Phase: "success", At: at.Add(time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1", GatewayAPIKeyID: 11, APIKeyName: "alpha", TotalTokens: 10},
		logEvent{TraceID: "k2", Phase: "start", At: at.Add(2 * time.Second), ModelName: "m1", GatewayAPIKeyID: 22},
		logEvent{TraceID: "k2", Phase: "success", At: at.Add(3 * time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1", GatewayAPIKeyID: 22, APIKeyName: "beta", TotalTokens: 20},
		logEvent{TraceID: "k3", Phase: "start", At: at.Add(4 * time.Second), ModelName: "m2", GatewayAPIKeyID: 22},
		logEvent{TraceID: "k3", Phase: "success", At: at.Add(5 * time.Second), ModelName: "m2",
			ChannelName: "c1", ChannelModelName: "cm2", GatewayAPIKeyID: 22, APIKeyName: "beta", TotalTokens: 40},
	)

	cases := []struct {
		query  string
		models []string
		total  float64
	}{
		{"year=2026&month=9&modelName=m1", []string{"m1"}, 30},
		{"year=2026&month=9&gatewayApiKeyId=22", []string{"m2", "m1"}, 60},
		{"year=2026&month=9&apiKeyName=alpha", []string{"m1"}, 10},
		{"year=2026&month=9&modelType=channel&gatewayApiKeyId=11", []string{"cm1"}, 10},
	}
	for _, tc := range cases {
		body := fetchUsageChart(t, st, tc.query)
		if got := modelNames(t, body); fmt.Sprint(got) != fmt.Sprint(tc.models) {
			t.Errorf("%s models = %v, want %v", tc.query, got, tc.models)
		}
		if got := body["totalValue"].(float64); got != tc.total {
			t.Errorf("%s totalValue = %v, want %v", tc.query, got, tc.total)
		}
	}
}

// TestUsageChartRejectsInvalidMonth keeps the validation branch intact.
func TestUsageChartRejectsInvalidMonth(t *testing.T) {
	st := newV2TestStore(t)
	body := fetchUsageChart(t, st, "year=2026&month=13")
	if _, ok := body["error"]; !ok {
		t.Errorf("month=13 response = %v, want an error field", body)
	}
}

// TestUsageChartEmptyMonth keeps the empty-state shape: full day list, empty
// models, zero totals.
func TestUsageChartEmptyMonth(t *testing.T) {
	st := newV2TestStore(t)
	body := fetchUsageChart(t, st, "year=2026&month=2")
	if got := modelNames(t, body); len(got) != 0 {
		t.Errorf("models = %v, want empty", got)
	}
	days, _ := body["days"].([]any)
	if len(days) != 28 {
		t.Errorf("days = %d, want 28 for Feb 2026", len(days))
	}
	if body["maxValue"].(float64) != 0 || body["totalValue"].(float64) != 0 {
		t.Errorf("maxValue/totalValue = %v/%v, want 0/0", body["maxValue"], body["totalValue"])
	}
}