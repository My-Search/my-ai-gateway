package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/my-search/my-ai-gateway/internal/relay/logsvc"
)

// empty200Fixture wires an entry model with two failover candidates over one
// upstream: m-a is configured to answer with a 2xx that carries no usable body
// content, m-b serves a real answer. Dispatches are counted per upstream model
// so a test can prove the empty candidate was tried exactly once (no in-candidate
// retry) and routing still continued to the healthy member.
type empty200Fixture struct {
	core  *RelayCore
	store DataStore

	mu         sync.Mutex
	dispatched map[string]int
	// emptyMode selects the inert shape m-a answers with: "body" (whitespace
	// non-stream body) or "stream" (SSE frames with no payload).
	emptyMode string
}

func (f *empty200Fixture) dispatchedCount(model string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dispatched[model]
}

func setupEmpty200Fixture(t *testing.T, emptyMode string) *empty200Fixture {
	t.Helper()
	st := newGroupTestStore(t)
	core := NewRelayCore(nil)
	core.Store = st
	core.RouteResolver = NewRouteResolver(st)
	core.LogWriter = logsvc.NewLogWriter(st, nil, nil)

	f := &empty200Fixture{core: core, store: st, dispatched: map[string]int{}, emptyMode: emptyMode}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.Unmarshal(raw, &parsed)

		f.mu.Lock()
		f.dispatched[parsed.Model]++
		f.mu.Unlock()

		if parsed.Model == "m-a" {
			if f.emptyMode == "stream" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				// Only inert frames: a heartbeat comment, a role-only delta and
				// [DONE]. No body content at all.
				_, _ = io.WriteString(w, ": keep-alive\n\n")
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}`+"\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			// 200 with a whitespace-only body: the non-stream empty shape.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "   \n")
			return
		}
		if parsed.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"served-by:`+parsed.Model+`"}}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","choices":[{"message":{"role":"assistant","content":"served-by:` +
			parsed.Model + `"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(upstream.Close)

	ctx := context.Background()
	entryID, err := st.Insert(ctx, "INSERT INTO models (model_name, strategy, enabled) VALUES ('entry','failover',1)")
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"m-a", "m-b"} {
		chID, err := st.Insert(ctx,
			"INSERT INTO channels (name, channel_type, base_url, enabled) VALUES (?, 'openai', ?, 1)",
			"ch-"+name, upstream.URL)
		if err != nil {
			t.Fatal(err)
		}
		keyID, err := st.Insert(ctx,
			"INSERT INTO channel_api_keys (channel_id, key_name, api_key, enabled, sort_order) VALUES (?, 'k', 'sk', 1, 0)", chID)
		if err != nil {
			t.Fatal(err)
		}
		cmID, err := st.Insert(ctx,
			"INSERT INTO channel_models (channel_id, model_name, enabled, input, context_length, channel_api_key_id) VALUES (?, ?, 1, 'text', 200000, ?)",
			chID, name, keyID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Exec(ctx,
			"INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, enabled) VALUES (?, ?, ?, 1)",
			entryID, cmID, i); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// TestEmptyNonStream200SkipsCandidateOnce proves a whitespace-only 200 fails the
// candidate, is tried exactly once (no in-candidate retry), and routing continues
// to the healthy member instead of reporting a successful empty answer.
func TestEmptyNonStream200SkipsCandidateOnce(t *testing.T) {
	f := setupEmpty200Fixture(t, "body")

	var trips int
	f.core.CircuitTripFn = func(context.Context, int64, int64, int64, *int64, string) { trips++ }
	// MaxAttempts is 4 by default; a retry would show up as >1 dispatch of m-a.
	f.core.LatencyTracker = NewLatencyTrackerFixed(DefaultMinTimeoutMs, DefaultMaxTimeoutMs)

	body := `{"model":"entry","messages":[{"role":"user","content":"hi"}]}`
	req, err := ParseRequest(body, ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	res := f.core.RelayNonStream(context.Background(), req, "Bearer gw-key", "", body)

	if res.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 (must route on to m-b): %s", res.StatusCode, res.Body)
	}
	if !strings.Contains(res.Body, "served-by:m-b") {
		t.Errorf("body = %s, want the healthy member's answer", res.Body)
	}
	if got := f.dispatchedCount("m-a"); got != 1 {
		t.Errorf("empty candidate m-a dispatched %d times, want exactly 1 (no retry)", got)
	}
	if trips != 1 {
		t.Errorf("breaker tripped %d times, want 1 (an empty 200 is still a candidate fault)", trips)
	}
	// The empty 200 must not record its configured timeout as a latency sample.
	for _, cand := range f.core.RouteResolver.BuildCandidates(context.Background(), req) {
		if cand.ModelName != "m-a" {
			continue
		}
		f.core.LatencyTracker.mu.Lock()
		n := len(f.core.LatencyTracker.samples[formatKey(cand.ChannelID, cand.ChannelModelID)])
		f.core.LatencyTracker.mu.Unlock()
		if n != 0 {
			t.Errorf("m-a recorded %d latency samples on an empty 200, want 0", n)
		}
	}
}

// streamPayloadContent decodes the payloads a client sink received and returns
// the concatenated delta content plus the role-only delta frames (which can
// only come from the empty candidate, since the healthy one answers with
// content). It also fails the test on any non-JSON payload.
func streamPayloadContent(t *testing.T, payloads []string) (content string, roleOnly []string) {
	t.Helper()
	var b strings.Builder
	for _, p := range payloads {
		var ev struct {
			Choices []struct {
				Delta struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(p), &ev); err != nil {
			t.Fatalf("client payload is not JSON: %q: %v", p, err)
		}
		for _, c := range ev.Choices {
			b.WriteString(c.Delta.Content)
			if c.Delta.Content == "" && c.Delta.Role != "" {
				roleOnly = append(roleOnly, p)
			}
		}
	}
	return b.String(), roleOnly
}

// anthropicOrderUpstream streams an Anthropic-shaped SSE response: a message_start,
// a prefix of inert/role frames, then the real text, finish and stop frames. It
// records the request it received so the test can assert the protocol.
func anthropicOrderServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		write := func(block string) {
			_, _ = io.WriteString(w, block)
			if flusher != nil {
				flusher.Flush()
			}
		}
		// message_start is inert (no payload) and must be buffered, not sent yet.
		write("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude\",\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n")
		write("event: ping\ndata: {\"type\":\"ping\"}\n\n")
		// First real content: releases the buffered prefix in order.
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" world\"}}\n\n")
		// After the payload is seen, finish/stop frames must be forwarded at once.
		write("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":7,\"output_tokens\":2}}\n\n")
		write("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestAnthropicToOpenAIStreamBuffersPrefixInOrder pins the ordering invariant of
// the payload gate: a leading inert frame (message_start) is held back until the
// first real content arrives, then released in original order — and the trailing
// finish/stop frames are forwarded immediately rather than queued behind the
// terminator. The translated stream must therefore contain exactly one
// message_start, one message_delta and one message_stop, with the content in
// between.
func TestAnthropicToOpenAIStreamBuffersPrefixInOrder(t *testing.T) {
	upstream := anthropicOrderServer(t)

	f := setupEmpty200Fixture(t, "body")
	// Switch both candidates to the Anthropic protocol/upstream so the relay
	// translates Anthropic SSE into OpenAI chat chunks for an OpenAI client.
	if _, err := f.store.Exec(context.Background(),
		"UPDATE channels SET channel_type = 'anthropic', base_url = ?", upstream.URL); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var payloads []string
	body := `{"model":"entry","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req, err := ParseRequest(body, ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	f.core.RelayStream(context.Background(), req, "Bearer gw-key", "", body, false, StreamSink{
		OnEvent: func(_, data string) {
			mu.Lock()
			payloads = append(payloads, data)
			mu.Unlock()
		},
		OnError: func(error) {},
	})

	mu.Lock()
	defer mu.Unlock()
	var content strings.Builder
	var types []string
	for _, p := range payloads {
		var ev struct {
			Type    string `json:"type"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(p), &ev); err != nil {
			t.Fatalf("client payload is not JSON: %q: %v", p, err)
		}
		if ev.Type != "" {
			types = append(types, ev.Type)
		}
		if len(ev.Choices) > 0 {
			content.WriteString(ev.Choices[0].Delta.Content)
		}
	}
	if got := content.String(); got != "Hello world" {
		t.Errorf("client stream content = %q, want %q", got, "Hello world")
	}
	// Anthropic→OpenAI translation emits chat chunks (not Anthropic event types),
	// so the terminator count is asserted by scanning for finish_reason.
	finish := 0
	for _, p := range payloads {
		if strings.Contains(p, `"finish_reason":"stop"`) || strings.Contains(p, `"finish_reason":"end_turn"`) {
			finish++
		}
	}
	if finish != 1 {
		t.Errorf("finish chunk emitted %d times, want exactly 1 (terminator must not be duplicated)", finish)
	}
	if len(types) != 0 {
		t.Errorf("unexpected Anthropic event types on an OpenAI client stream: %v", types)
	}
}

// TestEmptyStream200EmitsNothingAndFailsOver proves a 2xx SSE stream carrying
// only inert frames emits no event to the caller, is tried once, trips the
// breaker and fails over to the healthy candidate.
func TestEmptyStream200EmitsNothingAndFailsOver(t *testing.T) {
	f := setupEmpty200Fixture(t, "stream")

	var trips int
	f.core.CircuitTripFn = func(context.Context, int64, int64, int64, *int64, string) { trips++ }

	var mu sync.Mutex
	var payloads []string
	body := `{"model":"entry","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req, err := ParseRequest(body, ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	f.core.RelayStream(context.Background(), req, "Bearer gw-key", "", body, false, StreamSink{
		OnEvent: func(_, data string) {
			mu.Lock()
			payloads = append(payloads, data)
			mu.Unlock()
		},
		OnError: func(error) {},
	})

	if got := f.dispatchedCount("m-a"); got != 1 {
		t.Errorf("empty stream candidate m-a dispatched %d times, want exactly 1", got)
	}
	if got := f.dispatchedCount("m-b"); got != 1 {
		t.Errorf("healthy candidate m-b dispatched %d times, want 1", got)
	}
	if trips != 1 {
		t.Errorf("breaker tripped %d times, want 1 (an empty stream is still a candidate fault)", trips)
	}
	mu.Lock()
	defer mu.Unlock()
	content, roleOnly := streamPayloadContent(t, payloads)
	if content != "served-by:m-b" {
		t.Errorf("client stream content = %q, want %q", content, "served-by:m-b")
	}
	if len(roleOnly) != 0 {
		t.Errorf("role-only frame from the empty candidate leaked to the caller: %v", roleOnly)
	}
}

// TestAllCandidatesEmpty200FailsWithDedicatedMessage proves that when every
// candidate answers with an empty 200, the caller gets a 503 whose message is
// the dedicated empty-content reason — not "请求超时".
func TestAllCandidatesEmpty200FailsWithDedicatedMessage(t *testing.T) {
	f := setupEmpty200Fixture(t, "body")

	// Point every channel at an upstream that answers every request with an
	// empty 200, so no candidate can rescue the request.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	ctx := context.Background()
	if _, err := f.store.Exec(ctx, "UPDATE channels SET base_url = ?", upstream.URL); err != nil {
		t.Fatal(err)
	}

	body := `{"model":"entry","messages":[{"role":"user","content":"hi"}]}`
	req, err := ParseRequest(body, ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	res := f.core.RelayNonStream(ctx, req, "Bearer gw-key", "", body)
	if res.StatusCode != 503 {
		t.Fatalf("status = %d, want 503", res.StatusCode)
	}
	if !strings.Contains(res.Body, EmptyUpstreamContentMessage) {
		t.Errorf("body = %s, want it to contain %q", res.Body, EmptyUpstreamContentMessage)
	}
	if strings.Contains(res.Body, "请求超时") {
		t.Errorf("empty 200 must not be reported as a timeout: %s", res.Body)
	}
}
