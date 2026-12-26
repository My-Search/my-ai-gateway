package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/my-search/my-ai-gateway/internal/metrics"
	"github.com/my-search/my-ai-gateway/internal/relay"
	"github.com/my-search/my-ai-gateway/internal/relay/circuit"
	"github.com/my-search/my-ai-gateway/internal/service"
)

// TestProbeTreatsEmpty2xxAsDead pins the probe half of the "upstream 200 with
// no body" contract: a channel that answers the probe with a 2xx but an empty
// body must be reported dead (with the dedicated reason), so recovery does not
// close a breaker for a channel that still cannot serve content. A non-empty
// 2xx must stay alive.
func TestProbeTreatsEmpty2xxAsDead(t *testing.T) {
	st := newV2TestStore(t)

	cases := []struct {
		name       string
		body       string
		wantAlive  bool
		wantDetail string
	}{
		{"empty body", "", false, relay.EmptyUpstreamContentMessage},
		{"whitespace body", "  \n\t ", false, relay.EmptyUpstreamContentMessage},
		{"real body", `{"choices":[{"message":{"content":"pong"}}]}`, true, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(upstream.Close)

			core := relay.NewRelayCore(st)
			bundle := WireRelayRuntime(core, st, service.NewConfigService(st), metrics.NewRegistry())

			target := circuit.ProbeTarget{
				ChannelID:      1,
				ChannelName:    "ch",
				ChannelType:    "openai",
				BaseURL:        upstream.URL,
				ModelName:      "m",
				APIKey:         "sk",
				APIKeyName:     "k",
				ChannelModelID: 1,
			}
			got := bundle.Probe.Probe(context.Background(), target)

			if got.Alive != tc.wantAlive {
				t.Errorf("Alive = %v, want %v (status %d, detail %q)", got.Alive, tc.wantAlive, got.StatusCode, got.Detail)
			}
			if tc.wantDetail != "" && got.Detail != tc.wantDetail {
				t.Errorf("Detail = %q, want %q", got.Detail, tc.wantDetail)
			}
			if got.StatusCode != http.StatusOK {
				t.Errorf("StatusCode = %d, want 200 (the HTTP exchange itself succeeded)", got.StatusCode)
			}
		})
	}
}
