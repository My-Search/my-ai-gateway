package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/my-search/my-ai-gateway/internal/jtime"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// --- helpers ---------------------------------------------------------------

// dashTestCtx builds a gin context carrying the given query string so
// parseDashRange can be exercised without a full router.
func dashTestCtx(rawQuery string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/admin/api/dashboard/stats?"+rawQuery, nil)
	return c
}

// shanghai builds a UTC instant from a Shanghai wall-clock description, so test
// expectations read in the same timezone the feature is defined in.
func shanghai(y int, mo time.Month, d, h, mi, s int) time.Time {
	return time.Date(y, mo, d, h, mi, s, 0, jtime.Shanghai).UTC()
}
// --- parseDashRange --------------------------------------------------------

func TestParseDashRangeDateOnlyKeepsWholeDaySemantics(t *testing.T) {
	dr := parseDashRange(dashTestCtx("range=custom&from=2026-09-01&to=2026-09-17"))

	if got, want := dr.key, "custom"; got != want {
		t.Errorf("key = %q, want %q", got, want)
	}
	if want := shanghai(2026, 9, 1, 0, 0, 0); !dr.since.Equal(want) {
		t.Errorf("since = %v, want %v", dr.since.In(jtime.Shanghai), want.In(jtime.Shanghai))
	}
	// The end date means the whole day: until = 2026-09-18 00:00 (exclusive).
	if want := shanghai(2026, 9, 18, 0, 0, 0); !dr.until.Equal(want) {
		t.Errorf("until = %v, want %v (to + 1 day)", dr.until.In(jtime.Shanghai), want.In(jtime.Shanghai))
	}
	// Previous window is the immediately preceding equal-length span.
	if !dr.prevUntil.Equal(dr.since) {
		t.Errorf("prevUntil = %v, want %v", dr.prevUntil, dr.since)
	}
	if got, want := dr.prevUntil.Sub(dr.prevSince), dr.until.Sub(dr.since); got != want {
		t.Errorf("prev span = %v, want %v", got, want)
	}
}

func TestParseDashRangeCustomWithTime(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		wantSince time.Time
		wantUntil time.Time
	}{
		{
			name:      "seconds precision",
			query:     "range=custom&from=2026-09-01T09:30:00&to=2026-09-01T12:00:00",
			wantSince: shanghai(2026, 9, 1, 9, 30, 0),
			// The end second itself is included, so until = to + 1s.
			wantUntil: shanghai(2026, 9, 1, 12, 0, 1),
		},
		{
			name:      "minutes precision",
			query:     "range=custom&from=2026-09-01T09:30&to=2026-09-01T12:00",
			wantSince: shanghai(2026, 9, 1, 9, 30, 0),
			wantUntil: shanghai(2026, 9, 1, 12, 0, 1),
		},
		{
			name:      "space separator",
			query:     "range=custom&from=2026-09-01%2009:30:00&to=2026-09-01%2012:00:00",
			wantSince: shanghai(2026, 9, 1, 9, 30, 0),
			wantUntil: shanghai(2026, 9, 1, 12, 0, 1),
		},
		{
			name:      "explicit offset honoured",
			query:     "range=custom&from=2026-09-01T01:30:00Z&to=2026-09-01T04:00:00Z",
			wantSince: shanghai(2026, 9, 1, 9, 30, 0),
			wantUntil: shanghai(2026, 9, 1, 12, 0, 1),
		},
		{
			name:      "end at 23:59:59 covers the whole day",
			query:     "range=custom&from=2026-09-01T00:00:00&to=2026-09-01T23:59:59",
			wantSince: shanghai(2026, 9, 1, 0, 0, 0),
			wantUntil: shanghai(2026, 9, 2, 0, 0, 0),
		},
		{
			name:      "date-only start with 23:59:59 end",
			query:     "range=custom&from=2026-09-01&to=2026-09-01T23:59:59",
			wantSince: shanghai(2026, 9, 1, 0, 0, 0),
			wantUntil: shanghai(2026, 9, 2, 0, 0, 0),
		},
		{
			name:      "missing to means a single instant",
			query:     "range=custom&from=2026-09-01T09:30:00",
			wantSince: shanghai(2026, 9, 1, 9, 30, 0),
			wantUntil: shanghai(2026, 9, 1, 9, 30, 1),
		},
		{
			name:      "invalid to falls back to from",
			query:     "range=custom&from=2026-09-01&to=garbage",
			wantSince: shanghai(2026, 9, 1, 0, 0, 0),
			wantUntil: shanghai(2026, 9, 2, 0, 0, 0),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dr := parseDashRange(dashTestCtx(tc.query))
			if !dr.since.Equal(tc.wantSince) {
				t.Errorf("since = %v, want %v", dr.since.In(jtime.Shanghai), tc.wantSince.In(jtime.Shanghai))
			}
			if !dr.until.Equal(tc.wantUntil) {
				t.Errorf("until = %v, want %v", dr.until.In(jtime.Shanghai), tc.wantUntil.In(jtime.Shanghai))
			}
			// Custom windows compare against the immediately preceding equal span.
			if got, want := dr.prevUntil.Sub(dr.prevSince), dr.until.Sub(dr.since); got != want {
				t.Errorf("prev span = %v, want %v", got, want)
			}
			if !dr.prevUntil.Equal(dr.since) {
				t.Errorf("prevUntil = %v, want %v", dr.prevUntil, dr.since)
			}
		})
	}
}

func TestParseDashRangeRejectsBadCustomInput(t *testing.T) {
	// These must fall back to today rather than querying a bogus window.
	for _, q := range []string{
		"range=custom",
		"range=custom&from=garbage",
		"range=custom&from=2026-09-17T10:00:00&to=2026-09-01T10:00:00", // inverted
	} {
		t.Run(q, func(t *testing.T) {
			dr := parseDashRange(dashTestCtx(q))
			if dr.key != "today" {
				t.Errorf("key = %q, want today", dr.key)
			}
			// "today" is a whole Shanghai day.
			if got := dr.until.Sub(dr.since); got != 24*time.Hour {
				t.Errorf("span = %v, want 24h", got)
			}
			sh := dr.since.In(jtime.Shanghai)
			if sh.Hour() != 0 || sh.Minute() != 0 || sh.Second() != 0 {
				t.Errorf("since = %v, want Shanghai midnight", sh)
			}
		})
	}
}

func TestParseDashRangeClampsToMaxSpan(t *testing.T) {
	dr := parseDashRange(dashTestCtx("range=custom&from=2020-01-01T00:00:00&to=2026-09-17T12:00:00"))
	maxSpan := time.Duration(dashMaxRangeDays) * 24 * time.Hour
	if got := dr.until.Sub(dr.since); got != maxSpan {
		t.Errorf("span = %v, want clamped to %v", got, maxSpan)
	}
	// The clamp keeps the end fixed and moves the start forward.
	if want := shanghai(2026, 9, 17, 12, 0, 1); !dr.until.Equal(want) {
		t.Errorf("until = %v, want %v", dr.until.In(jtime.Shanghai), want.In(jtime.Shanghai))
	}
}

func TestDashboardRangeMetaReportsSubDayBounds(t *testing.T) {
	dr := parseDashRange(dashTestCtx("range=custom&from=2026-09-01T09:30:00&to=2026-09-01T12:00:00"))
	meta := dr.meta()

	if got, want := meta["start"], "2026-09-01"; got != want {
		t.Errorf("start = %v, want %v", got, want)
	}
	if got, want := meta["end"], "2026-09-01"; got != want {
		t.Errorf("end = %v, want %v", got, want)
	}
	// startAt/endAt keep time-of-day precision (end is inclusive).
	if got, want := meta["startAt"], "2026-09-01T09:30:00"; got != want {
		t.Errorf("startAt = %v, want %v", got, want)
	}
	if got, want := meta["endAt"], "2026-09-01T12:00:00"; got != want {
		t.Errorf("endAt = %v, want %v", got, want)
	}

	// Date-only windows report whole-day bounds.
	day := parseDashRange(dashTestCtx("range=custom&from=2026-09-01&to=2026-09-17")).meta()
	if got, want := day["startAt"], "2026-09-01T00:00:00"; got != want {
		t.Errorf("startAt = %v, want %v", got, want)
	}
	if got, want := day["endAt"], "2026-09-17T23:59:59"; got != want {
		t.Errorf("endAt = %v, want %v", got, want)
	}

	// Shortcut ranges keep whole-day metadata as well.
	today := parseDashRange(dashTestCtx("range=today")).meta()
	if got, want := today["endAt"], dashDate(time.Now().UTC())+"T23:59:59"; got != want {
		t.Errorf("today endAt = %v, want %v", got, want)
	}
}

func TestDashParseInstant(t *testing.T) {
	cases := []struct {
		in       string
		wantTime time.Time
		wantHas  bool
		wantOK   bool
	}{
		{"2026-09-01", shanghai(2026, 9, 1, 0, 0, 0), false, true},
		{"  2026-09-01  ", shanghai(2026, 9, 1, 0, 0, 0), false, true},
		{"2026-09-01T09:30", shanghai(2026, 9, 1, 9, 30, 0), true, true},
		{"2026-09-01T09:30:15", shanghai(2026, 9, 1, 9, 30, 15), true, true},
		{"2026-09-01 09:30:15", shanghai(2026, 9, 1, 9, 30, 15), true, true},
		{"2026-09-01T01:30:15Z", shanghai(2026, 9, 1, 9, 30, 15), true, true},
		{"2026-09-01T09:30:15+08:00", shanghai(2026, 9, 1, 9, 30, 15), true, true},
		{"", time.Time{}, false, false},
		{"nonsense", time.Time{}, false, false},
		{"2026-13-45", time.Time{}, false, false},
	}
	for _, tc := range cases {
		got, hasTime, ok := dashParseInstant(tc.in)
		if ok != tc.wantOK {
			t.Errorf("dashParseInstant(%q) ok = %v, want %v", tc.in, ok, tc.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if hasTime != tc.wantHas {
			t.Errorf("dashParseInstant(%q) hasTime = %v, want %v", tc.in, hasTime, tc.wantHas)
		}
		if !got.Equal(tc.wantTime) {
			t.Errorf("dashParseInstant(%q) = %v, want %v", tc.in, got, tc.wantTime)
		}
	}
}


// --- 以下为 v2（request_traces + 统计立方体）行为测试 ----------------------

func fetchDashStats(t *testing.T, st *store.Store, query string) map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboardRoutes(r.Group("/admin/api"), Deps{Store: st, DashCache: NewDashCache()})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/admin/api/dashboard/stats?"+query, nil))
	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, w.Body.String())
	}
	return body
}

func totalsMap(t *testing.T, body map[string]any, field string) map[string]any {
	t.Helper()
	m, ok := body[field].(map[string]any)
	if !ok {
		t.Fatalf("%s is %T: %v", field, body[field], body)
	}
	return m
}

func rankNames(t *testing.T, body map[string]any, field string) []string {
	t.Helper()
	arr, ok := body[field].([]any)
	if !ok {
		t.Fatalf("%s is %T: %v", field, body[field], body)
	}
	out := make([]string, 0, len(arr))
	for _, it := range arr {
		m, _ := it.(map[string]any)
		name, _ := m["name"].(string)
		out = append(out, name)
	}
	return out
}

func insertAPIKey(t *testing.T, st *store.Store, id int64, name string) {
	t.Helper()
	if _, err := st.Exec(context.Background(),
		"INSERT INTO api_keys (id, key_name, key_value) VALUES (?, ?, ?)",
		id, name, fmt.Sprintf("sk-%d", id)); err != nil {
		t.Fatal(err)
	}
}

// TestDashboardStatsTotalsRanksAndPrevTotals exercises GET /dashboard/stats over
// a fixed two-day window (2026-09-01..2026-09-02, Shanghai) whose comparison
// window is the preceding two days (Aug 30..31): totals, prevTotals, success
// rate, avg TTFB / speed, and all four rankings come from the stats cubes.
func TestDashboardStatsTotalsRanksAndPrevTotals(t *testing.T) {
	st := newV2TestStore(t)
	insertAPIKey(t, st, 1, "alpha")
	insertAPIKey(t, st, 2, "beta")
	// A deleted key: logs point at id 9 which has no api_keys row.
	insertLogEvents(t, st,
		// --- previous window: Aug 30 12:00 SH ---
		logEvent{TraceID: "p1", Phase: "start", At: shanghai(2026, 8, 30, 12, 0, 0), ModelName: "m-prev", GatewayAPIKeyID: 1},
		logEvent{TraceID: "p1", Phase: "start", At: shanghai(2026, 8, 30, 12, 0, 0).Add(time.Millisecond), ModelName: "m-prev",
			ChannelName: "c-prev", ChannelModelName: "cm-prev", GatewayAPIKeyID: 1},
		logEvent{TraceID: "p1", Phase: "success", At: shanghai(2026, 8, 30, 12, 0, 1), ModelName: "m-prev",
			ChannelName: "c-prev", ChannelModelName: "cm-prev", GatewayAPIKeyID: 1, APIKeyName: "alpha",
			FirstByteMs: 100, ResponseTimeMs: 1000, PromptTokens: 10, CompletionTokens: 100, TotalTokens: 110},

		// --- current window ---
		// w1: success on m1 / c1 / cm1 / key 1 (alpha)
		logEvent{TraceID: "w1", Phase: "start", At: shanghai(2026, 9, 1, 10, 0, 0), ModelName: "m1", GatewayAPIKeyID: 1},
		logEvent{TraceID: "w1", Phase: "start", At: shanghai(2026, 9, 1, 10, 0, 0).Add(time.Millisecond),
			ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1", GatewayAPIKeyID: 1},
		logEvent{TraceID: "w1", Phase: "success", At: shanghai(2026, 9, 1, 10, 0, 1), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1", GatewayAPIKeyID: 1, APIKeyName: "alpha",
			FirstByteMs: 200, ResponseTimeMs: 2000, PromptTokens: 20, CompletionTokens: 200, TotalTokens: 220},
		// w2: fail on m1 after attempting c2/cm2 (model attempted, no success)
		logEvent{TraceID: "w2", Phase: "start", At: shanghai(2026, 9, 1, 11, 0, 0), ModelName: "m1", GatewayAPIKeyID: 1},
		logEvent{TraceID: "w2", Phase: "start", At: shanghai(2026, 9, 1, 11, 0, 0).Add(time.Millisecond),
			ModelName: "m1", ChannelName: "c2", ChannelModelName: "cm2", GatewayAPIKeyID: 1},
		logEvent{TraceID: "w2", Phase: "fail", At: shanghai(2026, 9, 1, 11, 0, 1),
			ModelName: "m1", ChannelName: "c2", ChannelModelName: "cm2", GatewayAPIKeyID: 1, Status: "500", ResponseTimeMs: 300},
		// w3: success on m2 / c1 / cm1 / key 2 (beta)
		logEvent{TraceID: "w3", Phase: "start", At: shanghai(2026, 9, 2, 10, 0, 0), ModelName: "m2", GatewayAPIKeyID: 2},
		logEvent{TraceID: "w3", Phase: "start", At: shanghai(2026, 9, 2, 10, 0, 0).Add(time.Millisecond),
			ModelName: "m2", ChannelName: "c1", ChannelModelName: "cm1", GatewayAPIKeyID: 2},
		logEvent{TraceID: "w3", Phase: "success", At: shanghai(2026, 9, 2, 10, 0, 1), ModelName: "m2",
			ChannelName: "c1", ChannelModelName: "cm1", GatewayAPIKeyID: 2, APIKeyName: "beta",
			FirstByteMs: 400, ResponseTimeMs: 4000, PromptTokens: 4, CompletionTokens: 40, TotalTokens: 44},
		// w4: success on m2 / c3 / cm3 / deleted key 9
		logEvent{TraceID: "w4", Phase: "start", At: shanghai(2026, 9, 2, 11, 0, 0), ModelName: "m2", GatewayAPIKeyID: 9},
		logEvent{TraceID: "w4", Phase: "start", At: shanghai(2026, 9, 2, 11, 0, 0).Add(time.Millisecond),
			ModelName: "m2", ChannelName: "c3", ChannelModelName: "cm3", GatewayAPIKeyID: 9},
		logEvent{TraceID: "w4", Phase: "success", At: shanghai(2026, 9, 2, 11, 0, 1), ModelName: "m2",
			ChannelName: "c3", ChannelModelName: "cm3", GatewayAPIKeyID: 9, APIKeyName: "gamma",
			FirstByteMs: 600, ResponseTimeMs: 6000, PromptTokens: 6, CompletionTokens: 60, TotalTokens: 66},
	)

	body := fetchDashStats(t, st, "range=custom&from=2026-09-01&to=2026-09-02")

	// Totals: 4 traces, 3 success, 1 fail; tokens 220+44+66 = 330;
	// avg TTFB = (200+400+600)/3 = 400; avg speed = ((200/2)+(40/4)+(60/6))/3 = (100+10+10)/3 = 40.
	totals := totalsMap(t, body, "totals")
	if totals["requests"].(float64) != 4 || totals["success"].(float64) != 3 || totals["fail"].(float64) != 1 {
		t.Errorf("totals requests/success/fail = %v/%v/%v, want 4/3/1", totals["requests"], totals["success"], totals["fail"])
	}
	if totals["successRate"].(float64) != 75 {
		t.Errorf("successRate = %v, want 75", totals["successRate"])
	}
	if totals["avgResponseTime"].(float64) != 400 {
		t.Errorf("avgResponseTime (TTFB) = %v, want 400", totals["avgResponseTime"])
	}
	if totals["avgOutputSpeed"].(float64) != 40 {
		t.Errorf("avgOutputSpeed = %v, want 40", totals["avgOutputSpeed"])
	}
	if totals["totalTokens"].(float64) != 330 {
		t.Errorf("totalTokens = %v, want 330", totals["totalTokens"])
	}

	// prevTotals come from the preceding equal-length window (Aug 30..31).
	prev := totalsMap(t, body, "prevTotals")
	if prev["requests"].(float64) != 1 || prev["success"].(float64) != 1 || prev["successRate"].(float64) != 100 {
		t.Errorf("prevTotals = %v, want 1 request / 100%% success", prev)
	}
	if prev["totalTokens"].(float64) != 110 || prev["avgResponseTime"].(float64) != 100 {
		t.Errorf("prevTotals tokens/avgRT = %v/%v, want 110/100", prev["totalTokens"], prev["avgResponseTime"])
	}

	// Model ranking: both have 2 requests; m1 wins on tokens (220 vs 110).
	if got := rankNames(t, body, "modelRank"); fmt.Sprint(got) != "[m1 m2]" {
		t.Errorf("modelRank = %v, want [m1 m2]", got)
	}
	// Channel ranking is attempt-level: c1 (2 attempts, 264 tokens), c3 (1, 66), c2 (1, 0).
	if got := rankNames(t, body, "channelRank"); fmt.Sprint(got) != "[c1 c3 c2]" {
		t.Errorf("channelRank = %v, want [c1 c3 c2]", got)
	}
	// Channel-model ranking mirrors the channel one.
	if got := rankNames(t, body, "channelModelRank"); fmt.Sprint(got) != "[cm1 cm3 cm2]" {
		t.Errorf("channelModelRank = %v, want [cm1 cm3 cm2]", got)
	}
	// Key ranking resolves api_keys names; deleted key id 9 falls back to a placeholder.
	keyNames := rankNames(t, body, "keyRank")
	if fmt.Sprint(keyNames) != "[alpha 已删除密钥 #9 beta]" {
		t.Errorf("keyRank = %v, want [alpha 已删除密钥 #9 beta]", keyNames)
	}

	// Sparklines carry 32 points per card and are zero-filled to the end.
	sp, ok := body["sparklines"].(map[string]any)
	if !ok {
		t.Fatalf("sparklines is %T", body["sparklines"])
	}
	for _, k := range []string{"requests", "successRate", "avgResponseTime", "avgOutputSpeed"} {
		arr, _ := sp[k].([]any)
		if len(arr) != dashSparklinePoints {
			t.Errorf("sparklines.%s has %d points, want %d", k, len(arr), dashSparklinePoints)
		}
	}
}

// TestDashboardStatsEmptyStoreReportsWindow keeps the empty-state contract:
// zero totals, zeroed ranks and a populated range meta block.
func TestDashboardStatsEmptyStoreReportsWindow(t *testing.T) {
	st := newV2TestStore(t)
	body := fetchDashStats(t, st, "range=custom&from=2026-09-01&to=2026-09-02")
	totals := totalsMap(t, body, "totals")
	for _, k := range []string{"requests", "success", "fail", "successRate", "avgResponseTime", "avgOutputSpeed", "totalTokens"} {
		if totals[k].(float64) != 0 {
			t.Errorf("empty totals[%s] = %v, want 0", k, totals[k])
		}
	}
	for _, f := range []string{"channelRank", "modelRank", "channelModelRank", "keyRank"} {
		if got := rankNames(t, body, f); got == nil || len(got) != 0 {
			t.Errorf("empty %s = %v, want []", f, got)
		}
	}
	rng := body["range"].(map[string]any)
	if rng["start"] != "2026-09-01" || rng["end"] != "2026-09-02" {
		t.Errorf("range meta = %v", rng)
	}
}

// TestDashboardTotalsExactOnSubHourWindow pins the edge correction: the hour
// cube covers the whole hours 10:00–12:00, and the out-of-window slices are
// subtracted using request_traces so second-precision windows stay exact.
func TestDashboardTotalsExactOnSubHourWindow(t *testing.T) {
	st := newV2TestStore(t)
	mk := func(id string, at time.Time, tokens int) []logEvent {
		return []logEvent{
			{TraceID: id, Phase: "start", At: at, ModelName: "m1"},
			{TraceID: id, Phase: "success", At: at.Add(time.Second), ModelName: "m1",
				ChannelName: "c1", ChannelModelName: "cm1", FirstByteMs: 100, ResponseTimeMs: 1000,
				CompletionTokens: 10, TotalTokens: tokens},
		}
	}
	var events []logEvent
	// before window (same hour as since): 10:10
	events = append(events, mk("before", shanghai(2026, 9, 1, 10, 10, 0), 1000)...)
	// inside: 10:40 and 11:20
	events = append(events, mk("in1", shanghai(2026, 9, 1, 10, 40, 0), 10)...)
	events = append(events, mk("in2", shanghai(2026, 9, 1, 11, 20, 0), 20)...)
	// after window (same hour as until): 11:50
	events = append(events, mk("after", shanghai(2026, 9, 1, 11, 50, 0), 2000)...)
	insertLogEvents(t, st, events...)

	// Window 10:30:00 .. 11:30:00 inclusive (until = 11:30:01).
	body := fetchDashStats(t, st, "range=custom&from=2026-09-01T10:30:00&to=2026-09-01T11:30:00")
	totals := totalsMap(t, body, "totals")
	if totals["requests"].(float64) != 2 || totals["success"].(float64) != 2 {
		t.Errorf("requests/success = %v/%v, want 2/2 (edges must be corrected)", totals["requests"], totals["success"])
	}
	if totals["totalTokens"].(float64) != 30 {
		t.Errorf("totalTokens = %v, want 30 (1000 before + 2000 after excluded)", totals["totalTokens"])
	}
}

// TestDashboardTotalsExactOnFullDayWindow checks the common day-aligned path
// (hour cube only, no edge correction) and Shanghai day boundaries: a trace at
// 00:30 Shanghai on Sep 1 counts as Sep 1 even though its UTC date is Aug 31.
func TestDashboardTotalsExactOnFullDayWindow(t *testing.T) {
	st := newV2TestStore(t)
	at := shanghai(2026, 9, 1, 0, 30, 0) // 2026-08-31 16:30 UTC
	insertLogEvents(t, st,
		logEvent{TraceID: "b1", Phase: "start", At: at, ModelName: "m1"},
		logEvent{TraceID: "b1", Phase: "success", At: at.Add(time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1", FirstByteMs: 50, ResponseTimeMs: 500, TotalTokens: 9},
		logEvent{TraceID: "late", Phase: "start", At: shanghai(2026, 9, 2, 0, 10, 0), ModelName: "m1"},
		logEvent{TraceID: "late", Phase: "success", At: shanghai(2026, 9, 2, 0, 10, 1), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 900},
	)
	body := fetchDashStats(t, st, "range=custom&from=2026-09-01&to=2026-09-01")
	totals := totalsMap(t, body, "totals")
	if totals["requests"].(float64) != 1 || totals["totalTokens"].(float64) != 9 {
		t.Errorf("Sep 1 totals = requests %v / tokens %v, want 1 / 9", totals["requests"], totals["totalTokens"])
	}
}

// fetchTrend runs GET /dashboard/today-trend for a custom window.
func fetchTrend(t *testing.T, st *store.Store, mode string, since, until time.Time) map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboardRoutes(r.Group("/admin/api"), Deps{Store: st, DashCache: NewDashCache()})
	q := "/admin/api/dashboard/today-trend?mode=" + mode +
		"&range=custom&from=" + dashDateTime(since) + "&to=" + dashDateTime(until.Add(-time.Second))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", q, nil))
	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, w.Body.String())
	}
	return body
}

func trendSeries(t *testing.T, body map[string]any, key string) []float64 {
	t.Helper()
	series := body["series"].(map[string]any)
	arr, ok := series[key].([]any)
	if !ok {
		t.Fatalf("series[%q] is %T (series=%v)", key, series[key], series)
	}
	out := make([]float64, len(arr))
	for i, v := range arr {
		out[i] = v.(float64)
	}
	return out
}

// TestTodayTrendSubDayBuckets covers the ≤24h path: 10-minute buckets laid on
// the window start, computed from request_traces (all/entry) and from the perf
// index on request_logs (channel).
func TestTodayTrendSubDayBuckets(t *testing.T) {
	st := newV2TestStore(t)
	since := shanghai(2026, 9, 1, 10, 0, 0)
	until := since.Add(30 * time.Minute) // 3 buckets: 10:00, 10:10, 10:20
	insertLogEvents(t, st,
		// bucket 0: success m1 on c1/cm1
		logEvent{TraceID: "a1", Phase: "start", At: since.Add(1 * time.Minute), ModelName: "m1"},
		logEvent{TraceID: "a1", Phase: "start", At: since.Add(1*time.Minute + time.Millisecond), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "a1", Phase: "success", At: since.Add(2 * time.Minute), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 5},
		// bucket 1: fail m2 (attempted c2/cm2), no success
		logEvent{TraceID: "b1", Phase: "start", At: since.Add(12 * time.Minute), ModelName: "m2"},
		logEvent{TraceID: "b1", Phase: "start", At: since.Add(12*time.Minute + time.Millisecond), ModelName: "m2", ChannelName: "c2", ChannelModelName: "cm2"},
		logEvent{TraceID: "b1", Phase: "fail", At: since.Add(13 * time.Minute), ModelName: "m2", ChannelName: "c2", ChannelModelName: "cm2", Status: "500"},
		// bucket 2: success m1 again
		logEvent{TraceID: "c1", Phase: "start", At: since.Add(25 * time.Minute), ModelName: "m1"},
		logEvent{TraceID: "c1", Phase: "start", At: since.Add(25*time.Minute + time.Millisecond), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "c1", Phase: "success", At: since.Add(26 * time.Minute), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 7},
	)

	all := fetchTrend(t, st, "all", since, until)
	if all["bucketUnit"] != "10m" {
		t.Fatalf("bucketUnit = %v, want 10m", all["bucketUnit"])
	}
	buckets := all["buckets"].([]any)
	if len(buckets) != 3 || buckets[0] != "10:00" || buckets[1] != "10:10" || buckets[2] != "10:20" {
		t.Fatalf("buckets = %v, want [10:00 10:10 10:20]", buckets)
	}
	if got := trendSeries(t, all, "success"); fmt.Sprint(got) != "[1 0 1]" {
		t.Errorf("all success = %v, want [1 0 1]", got)
	}
	if got := trendSeries(t, all, "fail"); fmt.Sprint(got) != "[0 1 0]" {
		t.Errorf("all fail = %v, want [0 1 0]", got)
	}

	entry := fetchTrend(t, st, "entry", since, until)
	if got := trendSeries(t, entry, "m1"); fmt.Sprint(got) != "[1 0 1]" {
		t.Errorf("entry m1 = %v, want [1 0 1]", got)
	}
	if got := trendSeries(t, entry, "m2"); fmt.Sprint(got) != "[0 1 0]" {
		t.Errorf("entry m2 = %v, want [0 1 0]", got)
	}

	channel := fetchTrend(t, st, "channel", since, until)
	if got := trendSeries(t, channel, "c1/cm1"); fmt.Sprint(got) != "[1 0 1]" {
		t.Errorf("channel c1/cm1 = %v, want [1 0 1]", got)
	}
	if got := trendSeries(t, channel, "c2/cm2"); fmt.Sprint(got) != "[0 1 0]" {
		t.Errorf("channel c2/cm2 = %v, want [0 1 0]", got)
	}
}

// TestTodayTrendLongWindowUsesHourlyCubes covers the >24h path: buckets are
// calendar days and counts come from the hourly cubes.
func TestTodayTrendLongWindowUsesHourlyCubes(t *testing.T) {
	st := newV2TestStore(t)
	since := shanghai(2026, 9, 1, 0, 0, 0)
	until := since.AddDate(0, 0, 3) // Sep 1, 2, 3
	var events []logEvent
	days := []time.Time{
		shanghai(2026, 9, 1, 10, 0, 0),
		shanghai(2026, 9, 1, 11, 0, 0),
		shanghai(2026, 9, 3, 9, 0, 0),
	}
	for i, at := range days {
		id := fmt.Sprintf("d%d", i)
		events = append(events,
			logEvent{TraceID: id, Phase: "start", At: at, ModelName: "m1"},
			logEvent{TraceID: id, Phase: "start", At: at.Add(time.Millisecond), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1"},
			logEvent{TraceID: id, Phase: "success", At: at.Add(time.Second), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 1},
		)
	}
	// One failed trace on Sep 2.
	failAt := shanghai(2026, 9, 2, 8, 0, 0)
	events = append(events,
		logEvent{TraceID: "f", Phase: "start", At: failAt, ModelName: "m1"},
		logEvent{TraceID: "f", Phase: "start", At: failAt.Add(time.Millisecond), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "f", Phase: "fail", At: failAt.Add(time.Second), ModelName: "m1", ChannelName: "c1", ChannelModelName: "cm1", Status: "500"},
	)
	insertLogEvents(t, st, events...)

	all := fetchTrend(t, st, "all", since, until)
	if all["bucketUnit"] != "1d" {
		t.Fatalf("bucketUnit = %v, want 1d", all["bucketUnit"])
	}
	buckets := all["buckets"].([]any)
	if len(buckets) != 3 || buckets[0] != "2026-09-01" || buckets[2] != "2026-09-03" {
		t.Fatalf("buckets = %v, want 2026-09-01..03", buckets)
	}
	if got := trendSeries(t, all, "success"); fmt.Sprint(got) != "[2 0 1]" {
		t.Errorf("all success = %v, want [2 0 1]", got)
	}
	if got := trendSeries(t, all, "fail"); fmt.Sprint(got) != "[0 1 0]" {
		t.Errorf("all fail = %v, want [0 1 0]", got)
	}
	channel := fetchTrend(t, st, "channel", since, until)
	if got := trendSeries(t, channel, "c1/cm1"); fmt.Sprint(got) != "[2 1 1]" {
		t.Errorf("channel c1/cm1 = %v, want [2 1 1]", got)
	}
}