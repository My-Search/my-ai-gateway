package relay_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/my-search/my-ai-gateway/internal/masking"
	"github.com/my-search/my-ai-gateway/internal/relay"
	"github.com/my-search/my-ai-gateway/internal/relay/logsvc"
)

// maskingSetup wires a core pointed at the given upstream; the schema in
// timeoutStore already carries the routing tables masking needs.
func maskingSetup(t *testing.T, upstreamURL string) *relay.RelayCore {
	t.Helper()
	st := timeoutStore(t)
	core := relay.NewRelayCore(st)
	core.RouteResolver = relay.NewRouteResolver(st)
	core.LogWriter = logsvc.NewLogWriter(st, nil, nil)
	core.LatencyTracker = relay.NewLatencyTrackerFixed(20000, 60000)

	ctx := context.Background()
	entryID, _ := st.Insert(ctx, "INSERT INTO models (model_name, strategy, enabled) VALUES ('entry','failover',1)")
	chID, _ := st.Insert(ctx, "INSERT INTO channels (name, channel_type, base_url, enabled) VALUES ('ch','openai',?,1)", upstreamURL)
	keyID, _ := st.Insert(ctx, "INSERT INTO channel_api_keys (channel_id, key_name, api_key, enabled, sort_order) VALUES (?, 'k','sk',1,0)", chID)
	cmID, _ := st.Insert(ctx, "INSERT INTO channel_models (channel_id, model_name, enabled, input, context_length, channel_api_key_id) VALUES (?, 'm',1,'text',200000,?)", chID, keyID)
	_, _ = st.Exec(ctx, "INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, enabled) VALUES (?,?,0,1)", entryID, cmID)
	return core
}

// TestMaskingMasksUpstreamAndRestoresClient runs the non-stream relay against
// an upstream that echoes the request content back as the assistant's answer:
// what the upstream receives must carry a placeholder where the secret was,
// and what the client receives must carry the secret again.
func TestMaskingMasksUpstreamAndRestoresClient(t *testing.T) {
	masking.Reset()
	t.Cleanup(masking.Reset)

	secret := "sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345"
	var upstreamSaw string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamSaw = string(b)
		// Echo whatever content the gateway sent as the model's answer.
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(b, &body)
		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": body.Messages[len(body.Messages)-1].Content}},
			},
		}
		out, _ := json.Marshal(resp)
		_, _ = w.Write(out)
	}))
	t.Cleanup(upstream.Close)

	core := maskingSetup(t, upstream.URL)
	core.MaskingEnabledFn = func() bool { return true }

	ctx := context.Background()
	raw := `{"model":"entry","messages":[{"role":"user","content":"我的密钥是 ` + secret + `"}]}`
	req, err := relay.ParseRequest(raw, relay.ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	res := core.RelayNonStream(ctx, req, "Bearer gw-key", "", raw)
	if res.StatusCode != 200 {
		t.Fatalf("status = %d body: %s", res.StatusCode, res.Body)
	}

	// The upstream never saw the secret: it went as a placeholder.
	if strings.Contains(upstreamSaw, secret) {
		t.Fatalf("upstream received the secret unmasked:\n%s", upstreamSaw)
	}
	if !strings.Contains(upstreamSaw, "{{API_KEY_") {
		t.Fatalf("upstream body has no masking placeholder:\n%s", upstreamSaw)
	}
	// The client saw the real thing again.
	if !strings.Contains(res.Body, secret) {
		t.Fatalf("client response lost the secret on restore:\n%s", res.Body)
	}
}

// With the switch off, nothing is masked and nothing is restored.
func TestMaskingOffLeavesUpstreamAsIs(t *testing.T) {
	masking.Reset()
	t.Cleanup(masking.Reset)

	secret := "sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345"
	var upstreamSaw string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamSaw = string(b)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(upstream.Close)

	core := maskingSetup(t, upstream.URL)
	core.MaskingEnabledFn = func() bool { return false }

	ctx := context.Background()
	raw := `{"model":"entry","messages":[{"role":"user","content":"我的密钥是 ` + secret + `"}]}`
	req, err := relay.ParseRequest(raw, relay.ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	res := core.RelayNonStream(ctx, req, "Bearer gw-key", "", raw)
	if res.StatusCode != 200 {
		t.Fatalf("status = %d body: %s", res.StatusCode, res.Body)
	}
	if !strings.Contains(upstreamSaw, secret) {
		t.Fatalf("masking off: the secret was masked anyway:\n%s", upstreamSaw)
	}
}

// The stream path masks the request and restores every SSE block, so the
// sink sees the secret even though the upstream echoed the placeholder back.
func TestMaskingStreamRestoresPlaceholders(t *testing.T) {
	masking.Reset()
	t.Cleanup(masking.Reset)

	secret := "sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345"
	var upstreamSaw string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamSaw = string(b)
		// Echo the masked content back inside an SSE delta: whatever the
		// upstream was given is what it answers with.
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(b, &body)
		delta, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": body.Messages[len(body.Messages)-1].Content}}},
		})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + string(delta) + "\n\n"))
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(upstream.Close)

	core := maskingSetup(t, upstream.URL)
	core.MaskingEnabledFn = func() bool { return true }

	ctx := context.Background()
	raw := `{"model":"entry","messages":[{"role":"user","content":"我的密钥是 ` + secret + `"}],"stream":true}`
	req, err := relay.ParseRequest(raw, relay.ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	done := make(chan struct{})
	go func() {
		core.RelayStream(ctx, req, "Bearer gw-key", "", raw, false, relay.StreamSink{
			OnEvent: func(_, data string) { got.WriteString(data) },
			OnError: func(error) {},
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RelayStream did not return")
	}

	if strings.Contains(upstreamSaw, secret) {
		t.Fatalf("upstream received the secret unmasked:\n%s", upstreamSaw)
	}
	if !strings.Contains(upstreamSaw, "{{API_KEY_") {
		t.Fatalf("upstream body has no masking placeholder:\n%s", upstreamSaw)
	}
	if !strings.Contains(got.String(), secret) {
		t.Fatalf("client stream lost the secret on restore:\n%s", got.String())
	}
}

// splitAtPlaceholder cuts an echoed (masked) content into SSE fragments that
// run through the placeholder itself, the way a model streams it token by
// token: a ~24-char placeholder never lands in one delta.
func splitAtPlaceholder(content string) []string {
	i := strings.Index(content, "{{")
	j := strings.Index(content, "}}")
	if i < 0 || j < 0 {
		return []string{content}
	}
	j += 2 // after }}
	mid := i + (j-i)/2
	return []string{content[:i+2], content[i+2 : mid], content[mid:j], content[j:]}
}

// collectStreamContent joins the delta text of the payloads the client sink
// received, so assertions run on the reconstructed message.
func collectStreamContent(t *testing.T, payloads []string) string {
	t.Helper()
	var b strings.Builder
	for _, p := range payloads {
		var ev struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(p), &ev); err != nil {
			t.Fatalf("client payload is not JSON: %q: %v", p, err)
		}
		if len(ev.Choices) > 0 {
			b.WriteString(ev.Choices[0].Delta.Content)
		}
	}
	return b.String()
}

// The stream path must also restore a placeholder the model split across
// several SSE events: the events come back with the text re-joined, the
// secret in place, and no placeholder fragment left anywhere.
func TestMaskingStreamRestoresSplitPlaceholder(t *testing.T) {
	masking.Reset()
	t.Cleanup(masking.Reset)

	secret := "sk-proj-aBcDeFgHiJkLmNoPqRsTuVwXyZ012345"
	var upstreamSaw string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamSaw = string(b)
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(b, &body)
		content := body.Messages[len(body.Messages)-1].Content
		w.Header().Set("Content-Type", "text/event-stream")
		for _, part := range splitAtPlaceholder(content) {
			if part == "" {
				continue
			}
			delta, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": part}}},
			})
			_, _ = w.Write([]byte("data: " + string(delta) + "\n\n"))
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(upstream.Close)

	core := maskingSetup(t, upstream.URL)
	core.MaskingEnabledFn = func() bool { return true }

	ctx := context.Background()
	raw := `{"model":"entry","messages":[{"role":"user","content":"我的密钥是 ` + secret + ` 完成"}],"stream":true}`
	req, err := relay.ParseRequest(raw, relay.ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	var payloads []string
	done := make(chan struct{})
	go func() {
		core.RelayStream(ctx, req, "Bearer gw-key", "", raw, false, relay.StreamSink{
			OnEvent: func(_, data string) { payloads = append(payloads, data) },
			OnError: func(error) {},
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RelayStream did not return")
	}

	if strings.Contains(upstreamSaw, secret) {
		t.Fatalf("upstream received the secret unmasked:\n%s", upstreamSaw)
	}
	if !strings.Contains(upstreamSaw, "{{API_KEY_") {
		t.Fatalf("upstream body has no masking placeholder:\n%s", upstreamSaw)
	}
	got := collectStreamContent(t, payloads)
	if want := "我的密钥是 " + secret + " 完成"; got != want {
		t.Fatalf("client stream content = %q, want %q", got, want)
	}
	for _, p := range payloads {
		if strings.Contains(p, "{{") {
			t.Fatalf("placeholder fragment survived in client payload:\n%s", p)
		}
	}
}

// Template text like {{name}} must not be held forever or mangled: it is
// delayed only while its shape could still be a placeholder, then goes
// through character for character.
func TestMaskingStreamTemplateBracesUnharmed(t *testing.T) {
	masking.Reset()
	t.Cleanup(masking.Reset)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, part := range []string{"{{", "name", "}} done"} {
			delta, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": part}}},
			})
			_, _ = w.Write([]byte("data: " + string(delta) + "\n\n"))
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(upstream.Close)

	core := maskingSetup(t, upstream.URL)
	core.MaskingEnabledFn = func() bool { return true }

	ctx := context.Background()
	raw := `{"model":"entry","messages":[{"role":"user","content":"写一个 {{name}} 模板"}],"stream":true}`
	req, err := relay.ParseRequest(raw, relay.ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	var payloads []string
	done := make(chan struct{})
	go func() {
		core.RelayStream(ctx, req, "Bearer gw-key", "", raw, false, relay.StreamSink{
			OnEvent: func(_, data string) { payloads = append(payloads, data) },
			OnError: func(error) {},
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RelayStream did not return")
	}

	if got := collectStreamContent(t, payloads); got != "{{name}} done" {
		t.Fatalf("template text mangled: %q", got)
	}
}
