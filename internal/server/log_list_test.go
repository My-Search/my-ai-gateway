package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/my-search/my-ai-gateway/internal/httpx"
	"github.com/my-search/my-ai-gateway/internal/store"
)

type logListResp struct {
	Data    []logTree `json:"data"`
	Total   int64     `json:"total"`
	HasMore bool      `json:"hasMore"`
	Offset  int       `json:"offset"`
	Limit   int       `json:"limit"`
	Error   string    `json:"error"`
}

func logListRouter(st *store.Store) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerLogRoutes(r.Group("/admin/api"), Deps{Store: st, DashCache: NewDashCache()})
	return r
}

func fetchLogList(t *testing.T, r *gin.Engine, query string) logListResp {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/admin/api/logs?"+query, nil))
	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var out logListResp
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, w.Body.String())
	}
	return out
}

// TestLogListPaginationOrderAndHasMore drives GET /logs against the real v2
// schema: page ordering is newest-ended first, hasMore is derived from the
// limit+1 probe, and detail rows are grouped under their trace.
func TestLogListPaginationOrderAndHasMore(t *testing.T) {
	st := newV2TestStore(t)
	base := time.Date(2026, 9, 10, 2, 0, 0, 0, time.UTC)
	var events []logEvent
	for i := 0; i < 25; i++ {
		id := fmt.Sprintf("trace-%02d", i)
		at := base.Add(time.Duration(i) * time.Minute)
		events = append(events, logEvent{TraceID: id, Phase: "start", At: at, ModelName: "m1"})
		events = append(events, logEvent{TraceID: id, Phase: "success", At: at.Add(2 * time.Second),
			ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 5,
			ResponseTimeMs: 2000, FirstByteMs: 300, CompletionTokens: 5})
	}
	insertLogEvents(t, st, events...)

	r := logListRouter(st)

	page1 := fetchLogList(t, r, "offset=0&limit=10")
	if len(page1.Data) != 10 {
		t.Fatalf("page1 len = %d, want 10", len(page1.Data))
	}
	if page1.Total != 25 {
		t.Errorf("total = %d, want 25", page1.Total)
	}
	if !page1.HasMore {
		t.Error("hasMore = false for page 1, want true")
	}
	if got, want := page1.Data[0].TraceID, "trace-24"; got != want {
		t.Errorf("first trace = %q, want %q (newest end first)", got, want)
	}
	if got, want := page1.Data[9].TraceID, "trace-15"; got != want {
		t.Errorf("tenth trace = %q, want %q", got, want)
	}
	first := page1.Data[0]
	if len(first.Logs) != 2 {
		t.Errorf("trace detail rows = %d, want 2 (start + success)", len(first.Logs))
	}
	if first.StartTime != "2026-09-10 02:24:00" || first.EndTime != "2026-09-10 02:24:02" {
		t.Errorf("start/end = %q/%q, want 02:24:00 / 02:24:02", first.StartTime, first.EndTime)
	}
	if first.SuccessCount != 1 || first.ModelName != "m1" || first.TotalTimeMs != 2000 {
		t.Errorf("tree summary = %+v", first)
	}

	last := fetchLogList(t, r, "offset=20&limit=10")
	if len(last.Data) != 5 {
		t.Errorf("last page len = %d, want 5", len(last.Data))
	}
	if last.HasMore {
		t.Error("hasMore = true on the final page")
	}
	if got, want := last.Data[4].TraceID, "trace-00"; got != want {
		t.Errorf("oldest trace = %q, want %q", got, want)
	}
}

// TestLogListFilters covers every filter supported by GET /logs. All of them
// are equality/range predicates over the request_traces row set.
func TestLogListFilters(t *testing.T) {
	st := newV2TestStore(t)
	t1 := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	insertLogEvents(t, st, logEvent{
		TraceID: "a", Phase: "start", At: t1, ModelName: "gpt-a", GatewayAPIKeyID: 7,
	}, logEvent{
		TraceID: "a", Phase: "success", At: t1.Add(time.Second), ModelName: "gpt-a",
		GatewayAPIKeyID: 7, APIKeyName: "key-one", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 10,
	}, logEvent{
		TraceID: "b", Phase: "start", At: t2, ModelName: "gpt-b", GatewayAPIKeyID: 8,
	}, logEvent{
		TraceID: "b", Phase: "success", At: t2.Add(time.Second), ModelName: "gpt-b",
		GatewayAPIKeyID: 8, APIKeyName: "key-two", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 10,
	}, logEvent{
		TraceID: "c", Phase: "start", At: t3, ModelName: "gpt-a", GatewayAPIKeyID: 7,
	}, logEvent{
		TraceID: "c", Phase: "success", At: t3.Add(time.Second), ModelName: "gpt-a",
		GatewayAPIKeyID: 7, APIKeyName: "key-one", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 10,
	})

	r := logListRouter(st)
	ids := func(query string) []string {
		t.Helper()
		resp := fetchLogList(t, r, query)
		out := make([]string, 0, len(resp.Data))
		for _, tr := range resp.Data {
			out = append(out, tr.TraceID)
		}
		return out
	}

	if got := ids("modelName=gpt-a"); strings.Join(got, ",") != "c,a" {
		t.Errorf("modelName=gpt-a -> %v, want [c a]", got)
	}
	if got := ids("gatewayApiKeyId=8"); strings.Join(got, ",") != "b" {
		t.Errorf("gatewayApiKeyId=8 -> %v, want [b]", got)
	}
	if got := ids("apiKeyName=key-two"); strings.Join(got, ",") != "b" {
		t.Errorf("apiKeyName=key-two -> %v, want [b]", got)
	}
	if got := ids("startTime=2026-09-01T11:00:00Z&endTime=2026-09-01T13:00:00Z"); strings.Join(got, ",") != "b" {
		t.Errorf("time filter -> %v, want [b]", got)
	}
	if got := ids("startTime=2026-09-01T11:00:00Z"); strings.Join(got, ",") != "c,b" {
		t.Errorf("startTime only -> %v, want [c b]", got)
	}
	if got := ids("modelName=gpt-a&gatewayApiKeyId=8"); len(got) != 0 {
		t.Errorf("combined contradictory filters -> %v, want empty", got)
	}

	empty := fetchLogList(t, r, "modelName=does-not-exist")
	if empty.Data == nil {
		t.Error("data is null on empty result, want []")
	}
	if empty.Total != 0 {
		t.Errorf("empty total = %d, want 0", empty.Total)
	}
}

// TestLogListCountsRetriesAndPhases makes sure the per-trace summary counts
// come from the detail rows (retry/fail/success) of the new narrow table.
func TestLogListCountsRetriesAndPhases(t *testing.T) {
	st := newV2TestStore(t)
	at := time.Date(2026, 9, 2, 8, 0, 0, 0, time.UTC)
	insertLogEvents(t, st,
		logEvent{TraceID: "tr-1", Phase: "start", At: at, ModelName: "m1"},
		logEvent{TraceID: "tr-1", Phase: "start", At: at.Add(time.Millisecond), ModelName: "m1", ChannelName: "c-bad", ChannelModelName: "cm-bad"},
		logEvent{TraceID: "tr-1", Phase: "fail", At: at.Add(100 * time.Millisecond), ModelName: "m1", ChannelName: "c-bad", ChannelModelName: "cm-bad", ResponseTimeMs: 100, Status: "500"},
		logEvent{TraceID: "tr-1", Phase: "retry", At: at.Add(110 * time.Millisecond), ModelName: "m1"},
		logEvent{TraceID: "tr-1", Phase: "start", At: at.Add(120 * time.Millisecond), ModelName: "m1", ChannelName: "c-good", ChannelModelName: "cm-good"},
		logEvent{TraceID: "tr-1", Phase: "success", At: at.Add(1120 * time.Millisecond), ModelName: "m1", ChannelName: "c-good", ChannelModelName: "cm-good", ResponseTimeMs: 1000, FirstByteMs: 300, CompletionTokens: 50, TotalTokens: 60},
	)
	r := logListRouter(st)
	resp := fetchLogList(t, r, "")
	if len(resp.Data) != 1 {
		t.Fatalf("traces = %d, want 1", len(resp.Data))
	}
	tr := resp.Data[0]
	if tr.RetryCount != 1 || tr.FailCount != 1 || tr.SuccessCount != 1 || tr.InterruptedCount != 0 {
		t.Errorf("counts = retry:%d fail:%d success:%d interrupted:%d, want 1/1/1/0",
			tr.RetryCount, tr.FailCount, tr.SuccessCount, tr.InterruptedCount)
	}
	if tr.TotalTimeMs != 1100 {
		t.Errorf("totalTimeMs = %d, want 1100 (fail 100 + success 1000)", tr.TotalTimeMs)
	}
	if len(tr.Logs) != 6 {
		t.Errorf("logs = %d, want 6 rows in created_at order", len(tr.Logs))
	}
}

// TestLogListOmitsRequestPayloadsAndServesRequestData verifies the payload split:
// the list response never embeds request headers/bodies (they live in
// request_log_payloads), only the hasRequestData flag; the dedicated endpoint
// resolves them from the start row's trace.
func TestLogListOmitsRequestPayloadsAndServesRequestData(t *testing.T) {
	st := newV2TestStore(t)
	at := time.Date(2026, 9, 3, 6, 0, 0, 0, time.UTC)
	insertLogEvents(t, st,
		logEvent{TraceID: "with-body", Phase: "start", At: at, ModelName: "m1", HasPayload: true},
		logEvent{TraceID: "with-body", Phase: "success", At: at.Add(time.Second), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 1},
		logEvent{TraceID: "no-body", Phase: "start", At: at.Add(time.Minute), ModelName: "m1"},
		logEvent{TraceID: "no-body", Phase: "success", At: at.Add(time.Minute + time.Second), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 1},
	)
	r := logListRouter(st)

	resp := fetchLogList(t, r, "")
	byID := map[string]logTree{}
	for _, tr := range resp.Data {
		byID[tr.TraceID] = tr
	}
	if !byID["with-body"].HasRequestData {
		t.Error("with-body hasRequestData = false, want true")
	}
	if byID["no-body"].HasRequestData {
		t.Error("no-body hasRequestData = true, want false")
	}
	// Raw logs must never carry actual payload data (the requestHeaders /
	// requestBody fields stay null on list rows; payloads live in
	// request_log_payloads and are only served by the request-data endpoint).
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/admin/api/logs", nil))
	var raw struct {
		Data []struct {
			Logs []struct {
				RequestHeaders *string `json:"requestHeaders"`
				RequestBody    *string `json:"requestBody"`
			} `json:"logs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(raw.Data) == 0 {
		t.Fatal("list returned no traces")
	}
	for _, tr := range raw.Data {
		for _, l := range tr.Logs {
			if l.RequestHeaders != nil || l.RequestBody != nil {
				t.Errorf("list row embeds request payload: headers=%v body=%v", l.RequestHeaders, l.RequestBody)
			}
		}
	}

	// Resolve the payload via any log row id of that trace.
	var logID int64
	row, err := st.QueryOne(context.Background(), `SELECT id FROM request_logs WHERE trace_id = 'with-body' AND phase = 'success'`)
	if err != nil || row == nil {
		t.Fatalf("lookup success row: %v", err)
	}
	logID = row.I64("id", 0)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("/admin/api/logs/%d/request-data", logID), nil))
	var data struct {
		RequestHeaders *string `json:"requestHeaders"`
		RequestBody    *string `json:"requestBody"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
		t.Fatalf("decode request-data: %v (%s)", err, w.Body.String())
	}
	if data.RequestHeaders == nil || *data.RequestHeaders != `{"h":"1"}` {
		t.Errorf("requestHeaders = %v", data.RequestHeaders)
	}
	if data.RequestBody == nil || *data.RequestBody != `{"b":"1"}` {
		t.Errorf("requestBody = %v", data.RequestBody)
	}

	// Unknown id => nulls, not an error.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/admin/api/logs/999999/request-data", nil))
	if !strings.Contains(w.Body.String(), `"requestHeaders":null`) {
		t.Errorf("unknown id body = %s", w.Body.String())
	}
}

// TestLogListCountIsCached guards the memoised trace total: the second page
// request with identical filters serves the cached number; a different filter
// computes its own.
func TestLogListCountIsCached(t *testing.T) {
	st := newV2TestStore(t)
	at := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
	insertLogEvents(t, st, defaultTraceEvents("t-1", at, "m1")...)

	r := logListRouter(st)
	first := fetchLogList(t, r, "offset=0&limit=10")
	if first.Total != 1 || len(first.Data) != 1 {
		t.Fatalf("first = total %d / %d rows, want 1/1", first.Total, len(first.Data))
	}

	// A row inserted after the first response must not change the cached total.
	insertLogEvents(t, st, defaultTraceEvents("t-2", at.Add(time.Hour), "m1")...)

	second := fetchLogList(t, r, "offset=0&limit=10")
	if second.Total != 1 {
		t.Errorf("total = %d, want the cached 1", second.Total)
	}
	if len(second.Data) != 2 {
		t.Errorf("rows = %d, want 2 (page query is not cached)", len(second.Data))
	}

	// A different filter signature has its own cache entry.
	filtered := fetchLogList(t, r, "offset=0&limit=10&modelName=m1")
	if filtered.Total != 2 {
		t.Errorf("filtered total = %d, want 2", filtered.Total)
	}
}

// TestLogListCleanDeletesRawDataButKeepsStatsCubes covers POST /logs/clean:
// raw events, payloads and trace rows older than 30 days are removed while the
// daily statistics cube is preserved so historical usage charts stay intact.
func TestLogListCleanDeletesRawDataButKeepsStatsCubes(t *testing.T) {
	st := newV2TestStore(t)
	oldAt := time.Now().UTC().AddDate(0, 0, -40)
	newAt := time.Now().UTC().Add(-time.Hour)

	insertLogEvents(t, st,
		logEvent{TraceID: "old", Phase: "start", At: oldAt, ModelName: "m-old", HasPayload: true, GatewayAPIKeyID: 1},
		logEvent{TraceID: "old", Phase: "success", At: oldAt.Add(time.Second), ModelName: "m-old", HasPayload: true,
			ChannelName: "c1", ChannelModelName: "cm-old", TotalTokens: 77, PromptTokens: 7, CompletionTokens: 70,
			ResponseTimeMs: 1000, FirstByteMs: 100, GatewayAPIKeyID: 1},
		logEvent{TraceID: "new", Phase: "start", At: newAt, ModelName: "m-new"},
		logEvent{TraceID: "new", Phase: "success", At: newAt.Add(time.Second), ModelName: "m-new",
			ChannelName: "c1", ChannelModelName: "cm-new", TotalTokens: 11},
	)

	r := logListRouter(st)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/admin/api/logs/clean", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("clean response = %d %s", w.Code, w.Body.String())
	}

	ctx := context.Background()
	count := func(q string, args ...any) int64 {
		t.Helper()
		row, err := st.QueryOne(ctx, q, args...)
		if err != nil || row == nil {
			t.Fatalf("count query %q: %v", q, err)
		}
		return row.I64("n", 0)
	}
	if n := count(`SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = 'old'`); n != 0 {
		t.Errorf("old request_logs rows = %d, want 0", n)
	}
	if n := count(`SELECT COUNT(*) AS n FROM request_log_payloads`); n != 0 {
		t.Errorf("payload rows after clean = %d, want 0", n)
	}
	if n := count(`SELECT COUNT(*) AS n FROM request_traces WHERE trace_id = 'old'`); n != 0 {
		t.Errorf("old trace rows = %d, want 0", n)
	}
	if n := count(`SELECT COUNT(*) AS n FROM request_traces WHERE trace_id = 'new'`); n != 1 {
		t.Errorf("new trace rows = %d, want 1", n)
	}
	if n := count(`SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = 'new'`); n != 2 {
		t.Errorf("new request_logs rows = %d, want 2", n)
	}
	// Stats cube survives: the old trace still contributes its 77 tokens.
	if n := count(`SELECT COALESCE(SUM(total_tokens), 0) AS n FROM log_stats_daily WHERE model_name = 'm-old'`); n != 77 {
		t.Errorf("log_stats_daily total_tokens for m-old = %d, want 77 (cube must survive cleanup)", n)
	}
	if n := count(`SELECT COALESCE(SUM(total_tokens), 0) AS n FROM channel_stats_daily WHERE channel_model_name = 'cm-old'`); n != 77 {
		t.Errorf("channel_stats_daily total_tokens for cm-old = %d, want 77", n)
	}
}

// --- cache / middleware regressions kept from the previous suite -----------

// TestDashCacheStaleWhileRevalidate covers the mechanism that keeps a slow
// aggregation off the request path: once an entry expires it is still served,
// and the refresh happens in the background.
func TestDashCacheStaleWhileRevalidate(t *testing.T) {
	dc := NewDashCache()
	dc.SetWithTTL("k", "from", "to", "old", 10*time.Millisecond)

	if v, ok := dc.Get("k", "from", "to"); !ok || v != "old" {
		t.Fatalf("fresh Get = %v, %v; want old, true", v, ok)
	}

	time.Sleep(25 * time.Millisecond)
	if _, ok := dc.Get("k", "from", "to"); ok {
		t.Error("Get returned an expired entry; it must only report fresh data")
	}
	v, fresh, ok := dc.GetStale("k", "from", "to")
	if !ok || fresh {
		t.Fatalf("GetStale = %v, %v, %v; want old, false, true", v, fresh, ok)
	}

	// A background refresh must replace the stale copy.
	done := make(chan struct{})
	dc.RefreshAsync(dc.Key("k", "from", "to"), "k", "from", "to", time.Minute,
		func() (any, error) { close(done); return "new", nil })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("background refresh never ran")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if v, ok := dc.Get("k", "from", "to"); ok && v == "new" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refreshed value never landed in the cache")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestGzipCompressesAdminJSON verifies the compression middleware end to end:
// the client gets a gzip body that decodes to the same JSON, and requests
// without Accept-Encoding get an identity body.
func TestGzipCompressesAdminJSON(t *testing.T) {
	st := newV2TestStore(t)
	base := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	var events []logEvent
	for i := 0; i < 20; i++ {
		events = append(events, defaultTraceEvents(fmt.Sprintf("trace-%02d", i), base.Add(time.Duration(i)*time.Second), "m1")...)
	}
	insertLogEvents(t, st, events...)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(httpx.Gzip())
	registerLogRoutes(r.Group("/admin/api"), Deps{Store: st, DashCache: NewDashCache()})

	req := httptest.NewRequest("GET", "/admin/api/logs?offset=0&limit=20", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if got := w.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := w.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Errorf("Vary = %q, want it to include Accept-Encoding", got)
	}
	plain := decodeGzipBody(t, w.Body.Bytes())
	var body struct {
		Data []struct {
			TraceID string `json:"traceId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(plain, &body); err != nil {
		t.Fatalf("decoded body is not JSON: %v (%s)", err, plain)
	}
	if len(body.Data) != 20 {
		t.Errorf("decoded %d traces, want 20", len(body.Data))
	}

	// No Accept-Encoding: identity response.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/admin/api/logs?offset=0&limit=20", nil))
	if got := w.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q without Accept-Encoding, want none", got)
	}
}

func decodeGzipBody(t *testing.T, raw []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}