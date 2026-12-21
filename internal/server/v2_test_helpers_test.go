package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/my-search/my-ai-gateway/internal/db"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// newV2TestStore opens a real migrated database file (full v2 schema:
// request_logs / request_log_payloads / request_traces / stats cubes).
func newV2TestStore(t *testing.T) *store.Store {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "server-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := db.Migrate(conn); err != nil {
		t.Fatal(err)
	}
	return store.New(conn, nil)
}

// logEvent describes one request_logs row written by the test fixtures.
type logEvent struct {
	TraceID              string
	Phase                string
	At                   time.Time
	ModelName            string
	ChannelName          string
	ChannelModelName     string
	APIKeyName           string
	GatewayAPIKeyID      int64
	ResponseTimeMs       int
	FirstByteMs          int
	PromptTokens         int
	CompletionTokens     int
	TotalTokens          int
	RouteSource          string
	Protocol             string
	ReasoningEffort      string
	HasPayload           bool
	SkipTraceAggregation bool
	Status               string
	Message              string
}

func ih(v int) *int       { return &v }
func i64h(v int64) *int64 { return &v }

// defaultTraceEvents builds a minimal trace: start, candidate start (an actual
// channel attempt, which is what channel_stats_* counts as attempts) and a
// success on that candidate.
func defaultTraceEvents(traceID string, at time.Time, modelName string) []logEvent {
	return []logEvent{
		{TraceID: traceID, Phase: "start", At: at, ModelName: modelName},
		{TraceID: traceID, Phase: "start", At: at.Add(time.Millisecond), ModelName: modelName,
			ChannelName: "c1", ChannelModelName: "cm1"},
		{TraceID: traceID, Phase: "success", At: at.Add(time.Second), ModelName: modelName,
			ChannelName: "c1", ChannelModelName: "cm1", TotalTokens: 10},
	}
}

func insertLogEvents(t *testing.T, st *store.Store, events ...logEvent) {
	t.Helper()
	ctx := context.Background()
	for _, e := range events {
		if _, err := st.Exec(ctx,
			`INSERT INTO request_logs
			   (trace_id, phase, status, message, retry_index, model_name, channel_name, channel_model_name,
			    api_key_name, gateway_api_key_id, reasoning_effort, route_source, protocol,
			    response_time_ms, first_byte_ms, prompt_tokens, completion_tokens, total_tokens, created_at)
			 VALUES (?,?,?,?,0,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			e.TraceID, e.Phase, e.Status, e.Message, e.ModelName, e.ChannelName, e.ChannelModelName,
			e.APIKeyName, e.GatewayAPIKeyID, e.ReasoningEffort, e.RouteSource, e.Protocol,
			e.ResponseTimeMs, e.FirstByteMs, e.PromptTokens, e.CompletionTokens, e.TotalTokens,
			e.At.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if e.HasPayload && e.Phase != "skip" && e.Phase != "retry" {
			if _, err := st.Exec(ctx,
				`INSERT OR REPLACE INTO request_log_payloads (trace_id, log_id, created_at, request_headers, request_body)
				 VALUES (?, COALESCE((SELECT id FROM request_logs WHERE trace_id = ? AND created_at = ? ORDER BY id LIMIT 1), 0), ?, '{"h":"1"}', '{"b":"1"}')`,
				e.TraceID, e.TraceID, e.At.UnixMilli(), e.At.UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.RebuildLogAggregates(st.DB); err != nil {
		t.Fatalf("RebuildLogAggregates: %v", err)
	}
}

// rebuildAggregates re-derives traces + cubes after a test mutated raw tables
// directly (e.g. cleanup / cache tests).
func rebuildAggregates(t *testing.T, st *store.Store) {
	t.Helper()
	if err := db.RebuildLogAggregates(st.DB); err != nil {
		t.Fatalf("RebuildLogAggregates: %v", err)
	}
}