package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/my-search/my-ai-gateway/internal/service"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// routeProcessTraceEvents builds a trace with both route-process rows
// (candidate start / retry / skip / candidate start) and its terminal success.
func routeProcessTraceEvents(traceID string, at time.Time) []logEvent {
	return []logEvent{
		{TraceID: traceID, Phase: "start", At: at, ModelName: "m1"},
		{TraceID: traceID, Phase: "start", At: at.Add(time.Millisecond), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
		{TraceID: traceID, Phase: "retry", At: at.Add(5 * time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1", ResponseTimeMs: 100},
		{TraceID: traceID, Phase: "skip", At: at.Add(6 * time.Second), ModelName: "m1",
			ChannelName: "c2", ChannelModelName: "cm2"},
		{TraceID: traceID, Phase: "start", At: at.Add(7 * time.Second), ModelName: "m1",
			ChannelName: "c2", ChannelModelName: "cm2"},
		{TraceID: traceID, Phase: "success", At: at.Add(10 * time.Second), ModelName: "m1",
			ChannelName: "c2", ChannelModelName: "cm2",
			ResponseTimeMs: 500, FirstByteMs: 100, PromptTokens: 3, CompletionTokens: 7, TotalTokens: 10},
	}
}

func countRows(t *testing.T, st *store.Store, query string, args ...any) int64 {
	t.Helper()
	row, err := st.QueryOne(context.Background(), query, args...)
	if err != nil || row == nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return row.I64("n", 0)
}

func snapshotChannelCube(t *testing.T, st *store.Store) string {
	t.Helper()
	rows, err := st.QueryReadOnly(context.Background(),
		`SELECT hour_bucket, channel_name, channel_model_name, attempts, success,
		        prompt_tokens, completion_tokens, total_tokens
		   FROM channel_stats_hourly
		  ORDER BY hour_bucket, channel_name, channel_model_name`)
	if err != nil {
		t.Fatalf("snapshot channel cube: %v", err)
	}
	return fmt.Sprint(rows)
}

// TestCleanExpiredRouteProcessKeepsStats verifies that expiring route-process
// rows only removes the display rows while every channel-attempt statistic keeps
// the exact same value (cube, partial-hour edge correction, trend chart and cube
// rebuild all continue to see the migrated attempts).
func TestCleanExpiredRouteProcessKeepsStats(t *testing.T) {
	st := newV2TestStore(t)
	ctx := context.Background()
	hour := time.Date(2026, 9, 10, 2, 0, 0, 0, time.UTC)
	oldAt := hour.Add(20 * time.Minute)
	newAt := hour.Add(55 * time.Minute)

	events := append(routeProcessTraceEvents("t-old", oldAt),
		logEvent{TraceID: "t-new", Phase: "start", At: newAt, ModelName: "m1"},
		logEvent{TraceID: "t-new", Phase: "start", At: newAt.Add(time.Millisecond), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "t-new", Phase: "success", At: newAt.Add(time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
	)
	insertLogEvents(t, st, events...)

	deps := Deps{Store: st}
	groupBy := []string{"channel_name", "channel_model_name"}
	beforeFull, err := channelStatsRange(ctx, deps, hour, hour.Add(time.Hour), statsFilter{}, groupBy)
	if err != nil {
		t.Fatalf("channelStatsRange full before: %v", err)
	}
	beforeEdge, err := channelStatsRange(ctx, deps, hour.Add(30*time.Minute), hour.Add(50*time.Minute), statsFilter{}, groupBy)
	if err != nil {
		t.Fatalf("channelStatsRange edge before: %v", err)
	}
	beforeCube := snapshotChannelCube(t, st)
	beforeTrend := fetchTrend(t, st, "channel", hour, hour.Add(time.Hour))

	if got := beforeFull["c1\x1fcm1\x1f"]; got[mRequests] != 2 || got[mSuccess] != 1 {
		t.Fatalf("before full c1/cm1 attempts/success = %v/%v, want 2/1", got[mRequests], got[mSuccess])
	}
	if got := beforeFull["c2\x1fcm2\x1f"]; got[mRequests] != 1 || got[mSuccess] != 1 || got[mTotalTokens] != 10 {
		t.Fatalf("before full c2/cm2 = %+v, want attempts 1 / success 1 / tokens 10", got)
	}

	deleted, err := cleanExpiredRouteProcess(ctx, st, hour.Add(30*time.Minute).UnixMilli())
	if err != nil {
		t.Fatalf("cleanExpiredRouteProcess: %v", err)
	}
	if deleted != 4 {
		t.Errorf("deleted route rows = %d, want 4 (2 candidate starts + retry + skip)", deleted)
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = 't-old'`); n != 2 {
		t.Errorf("t-old remaining request_logs = %d, want 2 (trace start + success)", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = 't-new'`); n != 3 {
		t.Errorf("t-new request_logs = %d, want 3 (recent rows untouched)", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM channel_attempts WHERE trace_id = 't-old'`); n != 2 {
		t.Errorf("t-old channel_attempts = %d, want 2 candidate attempts", n)
	}

	afterFull, err := channelStatsRange(ctx, deps, hour, hour.Add(time.Hour), statsFilter{}, groupBy)
	if err != nil {
		t.Fatalf("channelStatsRange full after: %v", err)
	}
	afterEdge, err := channelStatsRange(ctx, deps, hour.Add(30*time.Minute), hour.Add(50*time.Minute), statsFilter{}, groupBy)
	if err != nil {
		t.Fatalf("channelStatsRange edge after: %v", err)
	}
	if !reflect.DeepEqual(beforeFull, afterFull) {
		t.Errorf("full-hour channel stats changed:\nbefore=%v\nafter=%v", beforeFull, afterFull)
	}
	if !reflect.DeepEqual(beforeEdge, afterEdge) {
		t.Errorf("edge channel stats changed:\nbefore=%v\nafter=%v", beforeEdge, afterEdge)
	}
	afterTrend := fetchTrend(t, st, "channel", hour, hour.Add(time.Hour))
	if !reflect.DeepEqual(beforeTrend["series"], afterTrend["series"]) {
		t.Errorf("today-trend channel series changed:\nbefore=%v\nafter=%v", beforeTrend["series"], afterTrend["series"])
	}

	// A full cube rebuild after cleanup must reproduce the same channel cube.
	rebuildAggregates(t, st)
	if afterCube := snapshotChannelCube(t, st); afterCube != beforeCube {
		t.Errorf("channel cube changed after rebuild:\nbefore=%s\nafter=%s", beforeCube, afterCube)
	}
}

// TestCleanExpiredRouteProcessPreservesPayloadRetryClassification guards the
// payload TTL classification: retry rows may be gone after route-process
// cleanup, yet a retried trace's raw request data must still follow the
// retry/fail TTL rather than being deleted as a normal record.
func TestCleanExpiredRouteProcessPreservesPayloadRetryClassification(t *testing.T) {
	st := newV2TestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	oldAt := now.Add(-12 * time.Hour)

	insertLogEvents(t, st,
		logEvent{TraceID: "retry-trace", Phase: "start", At: oldAt, ModelName: "m1", HasPayload: true},
		logEvent{TraceID: "retry-trace", Phase: "start", At: oldAt.Add(time.Millisecond), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "retry-trace", Phase: "retry", At: oldAt.Add(time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "retry-trace", Phase: "success", At: oldAt.Add(2 * time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "normal-trace", Phase: "start", At: oldAt, ModelName: "m1", HasPayload: true},
		logEvent{TraceID: "normal-trace", Phase: "start", At: oldAt.Add(time.Millisecond), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "normal-trace", Phase: "success", At: oldAt.Add(time.Second), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
	)

	if _, err := cleanExpiredRouteProcess(ctx, st, now.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatalf("cleanExpiredRouteProcess: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_logs WHERE phase = 'retry'`); n != 0 {
		t.Fatalf("retry rows after route cleanup = %d, want 0", n)
	}

	// normal TTL = 1h, retry/fail TTL = 24h; payloads are 12h old.
	cleanExpiredRequestData(ctx, st, 1, 24)
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_log_payloads WHERE trace_id = 'retry-trace'`); n != 1 {
		t.Errorf("retry-trace payload = %d, want 1 (must follow retry/fail TTL)", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_log_payloads WHERE trace_id = 'normal-trace'`); n != 0 {
		t.Errorf("normal-trace payload = %d, want 0 (normal TTL expired)", n)
	}
	if n := countRows(t, st, `SELECT has_payload AS n FROM request_traces WHERE trace_id = 'retry-trace'`); n != 1 {
		t.Errorf("retry-trace has_payload = %d, want 1", n)
	}
	if n := countRows(t, st, `SELECT has_payload AS n FROM request_traces WHERE trace_id = 'normal-trace'`); n != 0 {
		t.Errorf("normal-trace has_payload = %d, want 0", n)
	}
}

// TestRunLogCleanupRouteProcessTTL drives the real cleanup entry point with the
// system-config value: empty (default) and 0 follow log retention, while a
// positive value expires only route-process rows older than the TTL.
func TestRunLogCleanupRouteProcessTTL(t *testing.T) {
	st := newV2TestStore(t)
	ctx := context.Background()
	cfgSvc := service.NewConfigService(st)
	if err := cfgSvc.UpdateSystemConfig(ctx, map[string]string{
		"log_cleanup_enabled":     "1",
		"log_retention_days":      "7",
		"request_body_ttl_hours":  "4",
		"retry_fail_ttl_hours":    "",
		"route_process_ttl_hours": "",
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	now := time.Now().UTC()
	configuredAt := now.Add(-10 * time.Hour)
	recentAt := now.Add(-2 * time.Hour)
	expiredAt := now.AddDate(0, 0, -8)

	events := append(routeProcessTraceEvents("t-ttl", configuredAt), routeProcessTraceEvents("t-keep", recentAt)...)
	events = append(events,
		logEvent{TraceID: "t-exp", Phase: "start", At: expiredAt, ModelName: "m1"},
		logEvent{TraceID: "t-exp", Phase: "start", At: expiredAt.Add(time.Millisecond), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "t-exp", Phase: "retry", At: expiredAt.Add(2 * time.Millisecond), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
		logEvent{TraceID: "t-exp", Phase: "success", At: expiredAt.Add(3 * time.Millisecond), ModelName: "m1",
			ChannelName: "c1", ChannelModelName: "cm1"},
	)
	insertLogEvents(t, st, events...)

	// Default (empty) = follow log retention: t-ttl is only 10h old (retention
	// 7d), so its route rows must stay; t-exp is past retention and is removed.
	runLogCleanup(ctx, st, cfgSvc)
	for _, tid := range []string{"t-ttl", "t-keep"} {
		if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = ?`, tid); n != 6 {
			t.Errorf("%s logs after default cleanup = %d, want 6 (route rows kept until log retention)", tid, n)
		}
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = 't-exp'`); n != 0 {
		t.Errorf("t-exp logs after retention cleanup = %d, want 0", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM channel_attempts`); n != 0 {
		t.Errorf("channel_attempts after retention cleanup = %d, want 0", n)
	}

	beforeCube := snapshotChannelCube(t, st)

	// Positive TTL: only t-ttl's route rows expire; attempts are migrated and
	// the channel stats cube stays identical.
	if err := cfgSvc.UpdateSystemConfig(ctx, map[string]string{"route_process_ttl_hours": "5"}); err != nil {
		t.Fatalf("update ttl: %v", err)
	}
	runLogCleanup(ctx, st, cfgSvc)
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = 't-ttl'`); n != 2 {
		t.Errorf("t-ttl logs after route TTL cleanup = %d, want 2", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = 't-keep'`); n != 6 {
		t.Errorf("t-keep logs after route TTL cleanup = %d, want 6 (within TTL)", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM channel_attempts WHERE trace_id = 't-ttl'`); n != 2 {
		t.Errorf("t-ttl channel_attempts = %d, want 2", n)
	}
	if afterCube := snapshotChannelCube(t, st); afterCube != beforeCube {
		t.Errorf("channel cube changed after route TTL cleanup:\nbefore=%s\nafter=%s", beforeCube, afterCube)
	}

	// 0 also means follow log retention: a similarly aged trace keeps its route
	// rows when the next cleanup runs.
	zeroAt := now.Add(-9 * time.Hour)
	insertLogEvents(t, st, routeProcessTraceEvents("t-zero", zeroAt)...)
	if err := cfgSvc.UpdateSystemConfig(ctx, map[string]string{"route_process_ttl_hours": "0"}); err != nil {
		t.Fatalf("update ttl 0: %v", err)
	}
	runLogCleanup(ctx, st, cfgSvc)
	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM request_logs WHERE trace_id = 't-zero'`); n != 6 {
		t.Errorf("t-zero logs with TTL 0 = %d, want 6 (follows log retention)", n)
	}
}

// TestRouteProcessTTLConfigAPI covers system-config acceptance/validation of
// route_process_ttl_hours and its default row in admin_config.
func TestRouteProcessTTLConfigAPI(t *testing.T) {
	st := newV2TestStore(t)
	ctx := context.Background()
	cfgSvc := service.NewConfigService(st)

	if n := countRows(t, st, `SELECT COUNT(*) AS n FROM admin_config WHERE config_key = 'route_process_ttl_hours'`); n != 1 {
		t.Fatalf("admin_config route_process_ttl_hours rows = %d, want 1", n)
	}
	if _, ok := cfgSvc.GetSystemConfig(ctx)["route_process_ttl_hours"]; !ok {
		t.Fatal("GetSystemConfig missing route_process_ttl_hours")
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerConfigRoutes(r.Group("/admin/api"), Deps{Store: st, Config: cfgSvc})

	put := func(value string) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"route_process_ttl_hours": value})
		req := httptest.NewRequest("PUT", "/admin/api/config/system", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("PUT %q status = %d body = %s", value, w.Code, w.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode PUT response: %v", err)
		}
		return resp
	}
	stored := func() string {
		t.Helper()
		row, err := st.QueryOne(ctx, `SELECT config_value FROM admin_config WHERE config_key = 'route_process_ttl_hours'`)
		if err != nil || row == nil {
			t.Fatalf("read stored config: %v", err)
		}
		return row.Str("config_value")
	}

	for _, okValue := range []string{"", "0", "6", "8760"} {
		resp := put(okValue)
		if resp["success"] != true {
			t.Fatalf("PUT %q rejected: %v", okValue, resp)
		}
		if got := stored(); got != okValue {
			t.Errorf("stored value after PUT %q = %q", okValue, got)
		}
	}
	for _, badValue := range []string{"abc", "-1", "8761", "1.5"} {
		resp := put(badValue)
		if resp["success"] == true {
			t.Fatalf("PUT %q accepted, want validation error", badValue)
		}
		if got := stored(); got != "8760" {
			t.Errorf("stored value changed by rejected PUT %q: %q", badValue, got)
		}
	}

	// Empty submission must persist as empty (follow log retention), not fall
	// back to a non-empty default.
	if resp := put(""); resp["success"] != true {
		t.Fatalf("PUT empty rejected: %v", resp)
	}
	if got := stored(); got != "" {
		t.Errorf("stored value after empty PUT = %q, want empty", got)
	}
}
