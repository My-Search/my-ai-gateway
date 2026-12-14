package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/my-search/my-ai-gateway/internal/models"
	"github.com/my-search/my-ai-gateway/internal/relay/logsvc"
)

// newGroupTestStore builds the schema the group routing path touches, on top of
// the minimal relay schema. The group tables mirror the v1.43.0 migration, and
// request_logs mirrors the columns LogWriter writes (incl. route_source and
// protocol) so the end-to-end tests can assert on the rows the routing loop
// produces.
func newGroupTestStore(t *testing.T) DataStore {
	t.Helper()
	st := newRelayTestStore(t)
	for _, stmt := range []string{
		`CREATE TABLE request_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT, trace_id TEXT NOT NULL,
			api_key_name TEXT, gateway_api_key_id INTEGER, model_name TEXT DEFAULT '',
			channel_model_name TEXT DEFAULT '', channel_name TEXT DEFAULT '',
			phase TEXT NOT NULL, status TEXT DEFAULT 'pending', message TEXT DEFAULT '',
			retry_index INTEGER DEFAULT 0, response_time_ms INTEGER, first_byte_ms INTEGER,
			prompt_tokens INTEGER DEFAULT 0, completion_tokens INTEGER DEFAULT 0,
			total_tokens INTEGER DEFAULT 0, reasoning_effort TEXT DEFAULT '',
			request_headers TEXT, request_body TEXT,
			route_source TEXT, protocol TEXT, created_at TEXT)`,
		`CREATE TABLE model_groups (
			id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT UNIQUE NOT NULL,
			description TEXT DEFAULT '', strategy TEXT DEFAULT 'sticky',
			sticky INTEGER DEFAULT 0, enabled INTEGER DEFAULT 1,
			created_at TEXT, updated_at TEXT)`,
		`CREATE TABLE model_group_members (
			id INTEGER PRIMARY KEY AUTOINCREMENT, group_id INTEGER NOT NULL,
			channel_model_id INTEGER NOT NULL, weight INTEGER DEFAULT 1,
			reasoning_effort TEXT, sort_order INTEGER DEFAULT 0,
			enabled INTEGER DEFAULT 1, created_at TEXT)`,
		`CREATE TABLE model_group_rels (
			id INTEGER PRIMARY KEY AUTOINCREMENT, model_id INTEGER NOT NULL,
			group_id INTEGER NOT NULL, sort_order INTEGER DEFAULT 0,
			reasoning_effort TEXT, weight INTEGER DEFAULT 1,
			enabled INTEGER DEFAULT 1, created_at TEXT)`,
		`CREATE TABLE model_entry_rels (
			id INTEGER PRIMARY KEY AUTOINCREMENT, model_id INTEGER NOT NULL,
			source_model_id INTEGER NOT NULL, sort_order INTEGER DEFAULT 0,
			reasoning_effort TEXT, weight INTEGER DEFAULT 1,
			enabled INTEGER DEFAULT 1, created_at TEXT)`,
	} {
		if _, err := st.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("group schema: %v", err)
		}
	}
	return st
}

// groupFixture wires an entry model whose candidates all point at one upstream
// that echoes the upstream model name it received, so a test can prove which
// member served the request.
type groupFixture struct {
	core     *RelayCore
	store    DataStore
	upstream *httptest.Server
	modelIDs map[string]int64 // upstream model name -> channel_models.id
	groupID  int64
	entryID  int64
	// failing holds upstream model names the test wants rejected with 500, so a
	// failure inside a group can be exercised without touching circuit state.
	failing map[string]bool
	// lastEffort is the reasoning_effort the upstream most recently received,
	// so a test can assert which default (group rel vs member) took effect.
	lastEffort string
}

func setupGroupFixture(t *testing.T, strategy string, weights map[string]int) *groupFixture {
	t.Helper()
	st := newGroupTestStore(t)
	core := NewRelayCore(nil)
	core.Store = st
	core.RouteResolver = NewRouteResolver(st)
	// A real LogWriter on the fixture store: the routing loop's route_source
	// markings are only observable through the log rows it writes.
	core.LogWriter = logsvc.NewLogWriter(st, nil, nil)
	fixture := &groupFixture{failing: map[string]bool{}}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var parsed struct {
			Model           string `json:"model"`
			ReasoningEffort string `json:"reasoning_effort"`
		}
		_ = json.Unmarshal(raw, &parsed)
		fixture.lastEffort = parsed.ReasoningEffort
		if fixture.failing[parsed.Model] {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"upstream exploded"}`))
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
	groupID, err := st.Insert(ctx,
		"INSERT INTO model_groups (name, strategy, enabled) VALUES ('g1', ?, 1)",
		strategy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Exec(ctx,
		"INSERT INTO model_group_rels (model_id, group_id, sort_order, enabled) VALUES (?, ?, 0, 1)",
		entryID, groupID); err != nil {
		t.Fatal(err)
	}

	modelIDs := map[string]int64{}
	sort := 0
	// Deterministic insertion order for stable expectations.
	for _, name := range []string{"m-a", "m-b", "m-c"} {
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
		w := 1
		if weights != nil {
			if v, ok := weights[name]; ok {
				w = v
			}
		}
		if _, err := st.Exec(ctx,
			"INSERT INTO model_group_members (group_id, channel_model_id, weight, sort_order, enabled) VALUES (?, ?, ?, ?, 1)",
			groupID, cmID, w, sort); err != nil {
			t.Fatal(err)
		}
		modelIDs[name] = cmID
		sort++
	}
	fixture.core, fixture.store, fixture.upstream = core, st, upstream
	fixture.modelIDs, fixture.groupID, fixture.entryID = modelIDs, groupID, entryID
	return fixture
}

// serveOnce runs one non-stream request through the routing loop and returns the
// upstream model name that actually served it.
func (f *groupFixture) serveOnce(t *testing.T, content string) string {
	t.Helper()
	body := `{"model":"entry","messages":[{"role":"user","content":` + jsonString(content) + `}]}`
	req, err := ParseRequest(body, ProtoOpenAI)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	res := f.core.RelayNonStream(context.Background(), req, "Bearer gw-key", "", body)
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, res.Body)
	}
	const marker = "served-by:"
	i := strings.Index(res.Body, marker)
	if i < 0 {
		t.Fatalf("no marker in body: %s", res.Body)
	}
	rest := res.Body[i+len(marker):]
	if j := strings.IndexAny(rest, `"\`); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestGroupFailoverKeepsMemberOrder proves the group's failover strategy exposes
// its members in sort order and that the entry model's own strategy does not
// scramble them.
func TestGroupFailoverKeepsMemberOrder(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	if got := f.serveOnce(t, "hello"); got != "m-a" {
		t.Errorf("served by %q, want m-a (first member in sort order)", got)
	}
}

// TestGroupStickyPinsConversationToSameMember is the core cache-affinity promise:
// the same conversation prefix always lands on the same member, while different
// conversations spread across members.
func TestGroupStickyPinsConversationToSameMember(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategySticky, nil)

	first := f.serveOnce(t, "conversation-one")
	for i := 0; i < 8; i++ {
		if got := f.serveOnce(t, "conversation-one"); got != first {
			t.Fatalf("sticky group moved conversation from %s to %s on repeat %d", first, got, i)
		}
	}

	// Different conversations should not all collapse onto one member.
	spread := map[string]bool{}
	for _, prompt := range []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"} {
		spread[f.serveOnce(t, prompt)] = true
	}
	if len(spread) < 2 {
		t.Errorf("sticky hashing mapped 8 distinct conversations onto %d member(s); expected spread", len(spread))
	}
}

// TestStickyKeyIgnoresAppendedTurns pins the property the feature depends on: a
// growing conversation keeps the same key, because only the leading messages
// participate in the hash.
func TestStickyKeyIgnoresAppendedTurns(t *testing.T) {
	base := `{"model":"m","messages":[
		{"role":"system","content":"you are helpful"},
		{"role":"user","content":"first question"},
		{"role":"assistant","content":"first answer"}
	]}`
	grown := `{"model":"m","messages":[
		{"role":"system","content":"you are helpful"},
		{"role":"user","content":"first question"},
		{"role":"assistant","content":"first answer"},
		{"role":"user","content":"second question"},
		{"role":"assistant","content":"second answer"},
		{"role":"user","content":"third question"}
	]}`
	reqBase, err := ParseRequest(base, ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	reqGrown, err := ParseRequest(grown, ProtoOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := StickyKey(reqBase), StickyKey(reqGrown); a != b {
		t.Errorf("appending turns changed the sticky key (%s vs %s); cache affinity would break each turn", a, b)
	}

	other := `{"model":"m","messages":[{"role":"user","content":"a completely different question"}]}`
	reqOther, _ := ParseRequest(other, ProtoOpenAI)
	if StickyKey(reqBase) == StickyKey(reqOther) {
		t.Error("different conversations produced the same sticky key")
	}
}

// TestStickySurvivesMemberChange partially is the point of the consistent hash
// ring: adding a member must not re-map every conversation.
func TestStickySurvivesMemberChange(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategySticky, nil)

	prompts := make([]string, 30)
	before := make(map[string]string, len(prompts))
	for i := range prompts {
		prompts[i] = "conv-" + string(rune('A'+i%26)) + "-" + string(rune('0'+i/26))
		before[prompts[i]] = f.serveOnce(t, prompts[i])
	}

	// Add a fourth member to the group.
	ctx := context.Background()
	chID, err := f.store.Insert(ctx,
		"INSERT INTO channels (name, channel_type, base_url, enabled) VALUES ('ch-extra','openai',?,1)", f.upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	keyID, _ := f.store.Insert(ctx,
		"INSERT INTO channel_api_keys (channel_id, key_name, api_key, enabled, sort_order) VALUES (?, 'k', 'sk', 1, 0)", chID)
	cmID, err := f.store.Insert(ctx,
		"INSERT INTO channel_models (channel_id, model_name, enabled, input, context_length, channel_api_key_id) VALUES (?, 'm-extra', 1, 'text', 200000, ?)",
		chID, keyID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Exec(ctx,
		"INSERT INTO model_group_members (group_id, channel_model_id, weight, sort_order, enabled) VALUES (?, ?, 1, 99, 1)",
		f.groupID, cmID); err != nil {
		t.Fatal(err)
	}

	kept := 0
	for _, p := range prompts {
		if f.serveOnce(t, p) == before[p] {
			kept++
		}
	}
	// Consistent hashing re-maps roughly 1/N of the keys on an N->N+1 change.
	// Require the overwhelming majority to stay put; a modulo hash would lose ~75%.
	if kept*10 < len(prompts)*6 {
		t.Errorf("only %d/%d conversations kept their member after adding one member; consistent hashing should preserve most", kept, len(prompts))
	}
}

// TestGroupWeightBiasesStickyDistribution proves weights actually steer the
// sticky hash ring: a member with much higher weight must own most sessions.
func TestGroupWeightBiasesStickyDistribution(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategySticky, map[string]int{"m-a": 20, "m-b": 1, "m-c": 1})
	counts := map[string]int{}
	const n = 200
	for i := 0; i < n; i++ {
		counts[f.serveOnce(t, "prompt-"+string(rune('a'+i%26)))]++
	}
	if counts["m-a"] <= n/2 {
		t.Errorf("weight 20 member served only %d/%d requests; weights are not steering selection (got %v)", counts["m-a"], n, counts)
	}
}

// TestGroupMemberSkipOnCircuitBreak proves a broken group member is skipped inside
// the group and the next member serves — i.e. the group is a real sub-route, not
// just a label.
func TestGroupMemberSkipOnCircuitBreak(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	ctx := context.Background()

	// Trip the first member's model-level breaker.
	cmID := f.modelIDs["m-a"]
	cmRow, _ := f.store.QueryOne(ctx, "SELECT channel_id, channel_api_key_id FROM channel_models WHERE id = ?", cmID)
	// The minimal relay fixture keeps the legacy breaker columns
	// (api_key_id / broken_at / expires_at); the routing loop only reads
	// circuit state through CircuitCheckFn, which the stub below supplies.
	if _, err := f.store.Exec(ctx,
		`INSERT INTO circuit_breaker_states (channel_id, channel_model_id, api_key_id, broken_at, expires_at)
		 VALUES (?, ?, ?, datetime('now'), datetime('now','+1 hour'))`,
		cmRow.I64("channel_id", 0), cmID, cmRow.I64("channel_api_key_id", 0)); err != nil {
		t.Fatal(err)
	}
	// Wire the breaker check the way WireRelayRuntime does.
	f.core.CircuitCheckFn = func(ctx context.Context, c RoutingCandidate) (bool, string) {
		row := f.store.QueryOneOrZero(ctx,
			"SELECT id FROM circuit_breaker_states WHERE channel_model_id = ?", c.ChannelModelID)
		if row != nil {
			return true, "模型级熔断"
		}
		return false, ""
	}

	if got := f.serveOnce(t, "hello"); got != "m-b" {
		t.Errorf("served by %q, want m-b (m-a is circuit-broken and must be skipped inside the group)", got)
	}
}

// TestBuildCandidatesMergesGroupAndDirectRels proves both relation kinds land in
// one candidate queue ordered by their shared sort_order space.
func TestBuildCandidatesMergesGroupAndDirectRels(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	ctx := context.Background()

	// A direct relation placed before the group (sort_order -1).
	chID, _ := f.store.Insert(ctx,
		"INSERT INTO channels (name, channel_type, base_url, enabled) VALUES ('ch-direct','openai',?,1)", f.upstream.URL)
	keyID, _ := f.store.Insert(ctx,
		"INSERT INTO channel_api_keys (channel_id, key_name, api_key, enabled, sort_order) VALUES (?, 'k', 'sk', 1, 0)", chID)
	directCM, err := f.store.Insert(ctx,
		"INSERT INTO channel_models (channel_id, model_name, enabled, input, context_length, channel_api_key_id) VALUES (?, 'm-direct', 1, 'text', 200000, ?)",
		chID, keyID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Exec(ctx,
		"INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, enabled) VALUES (?, ?, -1, 1)",
		f.entryID, directCM); err != nil {
		t.Fatal(err)
	}

	req, _ := ParseRequest(`{"model":"entry","messages":[{"role":"user","content":"hi"}]}`, ProtoOpenAI)
	candidates := f.core.RouteResolver.BuildCandidates(ctx, req)
	if len(candidates) != 4 {
		t.Fatalf("got %d candidates, want 4 (1 direct + 3 group members)", len(candidates))
	}
	if candidates[0].ModelName != "m-direct" {
		t.Errorf("first candidate is %q, want m-direct (sort_order -1 precedes the group)", candidates[0].ModelName)
	}
	wantAfter := []string{"m-a", "m-b", "m-c"}
	for i, want := range wantAfter {
		if got := candidates[i+1].ModelName; got != want {
			t.Errorf("candidate %d is %q, want %q (group members follow in sort order)", i+1, got, want)
		}
	}
}

// TestGroupInheritModeMirrorsGroups proves a model inheriting from another picks
// up the source model's group relations too.
func TestGroupInheritModeMirrorsGroups(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	ctx := context.Background()

	childID, err := f.store.Insert(ctx,
		"INSERT INTO models (model_name, strategy, enabled, rel_mode, inherit_from_model_id) VALUES ('child','failover',1,'inherit',?)",
		f.entryID)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := ParseRequest(`{"model":"child","messages":[{"role":"user","content":"hi"}]}`, ProtoOpenAI)
	candidates := f.core.RouteResolver.BuildCandidates(ctx, req)
	if len(candidates) != 3 {
		t.Fatalf("inheriting model got %d candidates, want 3 (mirrored from the source model's group); childID=%d", len(candidates), childID)
	}
	if candidates[0].ModelName != "m-a" {
		t.Errorf("first inherited candidate is %q, want m-a", candidates[0].ModelName)
	}
}

// TestDisabledGroupContributesNoCandidates proves a disabled group drops out of
// routing instead of silently serving.
func TestDisabledGroupContributesNoCandidates(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	ctx := context.Background()
	if _, err := f.store.Exec(ctx, "UPDATE model_groups SET enabled = 0 WHERE id = ?", f.groupID); err != nil {
		t.Fatal(err)
	}
	req, _ := ParseRequest(`{"model":"entry","messages":[{"role":"user","content":"hi"}]}`, ProtoOpenAI)
	if got := f.core.RouteResolver.BuildCandidates(ctx, req); len(got) != 0 {
		t.Fatalf("disabled group still contributed %d candidates", len(got))
	}
}

// TestDisabledGroupMemberIsExcluded proves a disabled member is not routable.
func TestDisabledGroupMemberIsExcluded(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	ctx := context.Background()
	if _, err := f.store.Exec(ctx,
		"UPDATE model_group_members SET enabled = 0 WHERE group_id = ? AND channel_model_id = ?",
		f.groupID, f.modelIDs["m-a"]); err != nil {
		t.Fatal(err)
	}
	req, _ := ParseRequest(`{"model":"entry","messages":[{"role":"user","content":"hi"}]}`, ProtoOpenAI)
	candidates := f.core.RouteResolver.BuildCandidates(ctx, req)
	if len(candidates) != 2 {
		t.Fatalf("got %d candidates, want 2 (disabled member excluded)", len(candidates))
	}
	if candidates[0].ModelName != "m-b" {
		t.Errorf("first candidate is %q, want m-b", candidates[0].ModelName)
	}
}

// TestGroupWeightIsPerMemberWithMultipleAPIKeys proves a channel model with more
// API keys does not receive extra probability. Member selection is weighted once;
// all keys remain grouped behind that member for failover.
func TestGroupWeightIsPerMemberWithMultipleAPIKeys(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategySticky, nil)
	ctx := context.Background()
	row := f.store.QueryOneOrZero(ctx, "SELECT channel_id FROM channel_models WHERE id = ?", f.modelIDs["m-a"])
	channelID := row.I64("channel_id", 0)
	if _, err := f.store.Exec(ctx, "UPDATE channel_models SET channel_api_key_id = NULL WHERE id = ?", f.modelIDs["m-a"]); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := f.store.Insert(ctx,
			"INSERT INTO channel_api_keys (channel_id, key_name, api_key, enabled, sort_order) VALUES (?, ?, ?, 1, ?)",
			channelID, "extra-"+string(rune('1'+i)), "sk-extra-"+string(rune('1'+i)), i+1); err != nil {
			t.Fatal(err)
		}
	}

	counts := map[string]int{}
	for i := 0; i < 500; i++ {
		// 粘性策略下 leader 由会话指纹决定，逐次变化指纹才能观察份额分布。
		body := `{"model":"entry","messages":[{"role":"user","content":"weighted-` +
			string(rune('a'+i%26)) + string(rune('0'+i/26)) + `"}]}`
		req, _ := ParseRequest(body, ProtoOpenAI)
		candidates := f.core.RouteResolver.BuildCandidates(ctx, req)
		if len(candidates) != 6 { // member A has 4 keys, B and C have one each
			t.Fatalf("got %d candidates, want 6 after adding three keys to member A", len(candidates))
		}
		for _, c := range candidates {
			if c.GroupMemberID == 0 {
				t.Fatalf("group candidate %q has no group-member identity", c.ModelName)
			}
		}
		counts[candidates[0].ModelName]++
	}
	if counts["m-a"] < 140 || counts["m-a"] > 200 {
		t.Errorf("member with 4 keys led %d/500 sticky sessions; equal-weight members should each lead about 1/3: %v", counts["m-a"], counts)
	}
}

// TestStickyMemberIdentityIgnoresAPIKeyCount proves the consistent-hash ring is
// built from member identity and weight, not API-key identity/count.
func TestStickyMemberIdentityIgnoresAPIKeyCount(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategySticky, nil)
	ctx := context.Background()
	requestBody := `{"model":"entry","messages":[{"role":"system","content":"stable"},{"role":"user","content":"same conversation"}]}`
	buildOrder := func() string {
		req, err := ParseRequest(requestBody, ProtoOpenAI)
		if err != nil {
			t.Fatal(err)
		}
		candidates := f.core.RouteResolver.BuildCandidates(ctx, req)
		if len(candidates) == 0 {
			t.Fatal("no candidates")
		}
		return candidates[0].ModelName
	}
	before := buildOrder()
	row := f.store.QueryOneOrZero(ctx, "SELECT channel_id FROM channel_models WHERE id = ?", f.modelIDs["m-a"])
	if _, err := f.store.Exec(ctx, "UPDATE channel_models SET channel_api_key_id = NULL WHERE id = ?", f.modelIDs["m-a"]); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := f.store.Insert(ctx,
			"INSERT INTO channel_api_keys (channel_id, key_name, api_key, enabled, sort_order) VALUES (?, ?, ?, 1, ?)",
			row.I64("channel_id", 0), "sticky-extra-"+string(rune('1'+i)), "sk-sticky-extra-"+string(rune('1'+i)), i+1); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		if got := buildOrder(); got != before {
			t.Fatalf("API key count changed sticky member from %q to %q", before, got)
		}
	}
}

// ---------------------------------------------------------------------------
// 请求日志的粘性来源标记（route_source）
// ---------------------------------------------------------------------------

// serveWithResult runs one non-stream request and returns the raw result without
// asserting success, so failure-fallback paths can be observed.
func (f *groupFixture) serveWithResult(t *testing.T, content string) RelayResult {
	t.Helper()
	body := `{"model":"entry","messages":[{"role":"user","content":` + jsonString(content) + `}]}`
	req, err := ParseRequest(body, ProtoOpenAI)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return f.core.RelayNonStream(context.Background(), req, "Bearer gw-key", "", body)
}

// logRows returns the trace's log rows ordered by insertion, with route_source.
func (f *groupFixture) logRows(t *testing.T) []struct{ Phase, Channel, Model, RouteSource string } {
	t.Helper()
	rows, err := f.store.Query(context.Background(),
		`SELECT phase, channel_name, channel_model_name, route_source
		   FROM request_logs ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query request_logs: %v", err)
	}
	out := make([]struct{ Phase, Channel, Model, RouteSource string }, 0, len(rows))
	for _, r := range rows {
		out = append(out, struct{ Phase, Channel, Model, RouteSource string }{
			Phase:       r.Str("phase"),
			Channel:     r.Str("channel_name"),
			Model:       r.Str("channel_model_name"),
			RouteSource: r.Str("route_source"),
		})
	}
	return out
}

// routeSourceByPhase reports the route_source recorded for the first candidate
// row (one carrying a channel name — the trace-start row has none) with the given
// phase, plus whether such a row exists.
func (f *groupFixture) routeSourceByPhase(t *testing.T, phase string) (string, bool) {
	t.Helper()
	for _, r := range f.logRows(t) {
		if r.Phase == phase && r.Channel != "" {
			return r.RouteSource, true
		}
	}
	return "", false
}

// logRowsFull is logRows plus the protocol column, so tests can tell which row
// (if any) carries the inbound-protocol slug.
func (f *groupFixture) logRowsFull(t *testing.T) []struct{ Phase, Channel, RouteSource, Protocol string } {
	t.Helper()
	rows, err := f.store.Query(context.Background(),
		`SELECT phase, channel_name, route_source, protocol
		   FROM request_logs ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query request_logs: %v", err)
	}
	out := make([]struct{ Phase, Channel, RouteSource, Protocol string }, 0, len(rows))
	for _, r := range rows {
		out = append(out, struct{ Phase, Channel, RouteSource, Protocol string }{
			Phase:       r.Str("phase"),
			Channel:     r.Str("channel_name"),
			RouteSource: r.Str("route_source"),
			Protocol:    r.Str("protocol"),
		})
	}
	return out
}

// TestStickyHitMarksRequestLog 覆盖请求日志的粘性命中标记：开启粘性的小组里，
// 哈希命中的成员被路由到时，其日志行（start 与 success）带 route_source=sticky。
func TestStickyHitMarksRequestLog(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategySticky, nil)

	if got := f.serveOnce(t, "same-session-prefix"); got == "" {
		t.Fatal("no member served the request")
	}

	source, ok := f.routeSourceByPhase(t, PhaseSuccess)
	if !ok {
		t.Fatalf("no success row written; rows: %+v", f.logRows(t))
	}
	if source != models.RouteSourceSticky {
		t.Errorf("success row route_source = %q, want %q", source, models.RouteSourceSticky)
	}
	if startSource, ok := f.routeSourceByPhase(t, PhaseStart); !ok || startSource != models.RouteSourceSticky {
		t.Errorf("start row route_source = %q (present=%v), want %q", startSource, ok, models.RouteSourceSticky)
	}
}

// TestNonStickyGroupLeavesRouteSourceEmpty 覆盖未开启粘性时不误标：普通小组的日志行
// route_source 必须为空（落库为 NULL），否则前端会给所有请求都挂上「粘性」徽章。
func TestNonStickyGroupLeavesRouteSourceEmpty(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	f.serveOnce(t, "same-session-prefix")

	if source, ok := f.routeSourceByPhase(t, PhaseSuccess); !ok || source != "" {
		t.Errorf("success route_source = %q (present=%v), want empty for a non-sticky group", source, ok)
	}
}

// TestTraceStartRecordsClientProtocol 覆盖「请求开始」行的入站协议：真实路由循环
// 必须把 ClientProtocol(req) 写到 trace 起始行（无渠道的那行），供日志页展示协议徽章。
// 候选行不带 protocol，避免前端在非起始行重复显示。
func TestTraceStartRecordsClientProtocol(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	f.serveOnce(t, "protocol-session")

	var startProtocol, candidateProtocol string
	for _, r := range f.logRowsFull(t) {
		switch {
		case r.Phase == PhaseStart && r.Channel == "":
			startProtocol = r.Protocol
		case r.Channel != "":
			candidateProtocol = r.Protocol
		}
	}
	if startProtocol != ClientProtocolOpenAIChat {
		t.Errorf("start row protocol = %q, want %q", startProtocol, ClientProtocolOpenAIChat)
	}
	if candidateProtocol != "" {
		t.Errorf("candidate row protocol = %q, want empty (only the start row carries it)", candidateProtocol)
	}
}

// TestStickyPinnedFailureMarksFallback 覆盖粘性回退标记：粘性命中的成员失败后，
// 组内承接请求的成员在日志里标为 sticky_fallback，便于解释「为何没命中粘性成员」。
//
// 同时锁定小组的失败回退语义：命中成员失败不会让整个小组只路由一次，组内其他成员
// 仍会按策略顺序继续尝试。
func TestStickyPinnedFailureMarksFallback(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategySticky, nil)
	// 命中哪个成员由哈希决定，先把「最先尝试」的那个打挂，再取其组内后继验证回退。
	first := f.serveOnce(t, "sticky-fallback-session")
	f.resetLogs(t)

	f.failing[first] = true
	res := f.serveWithResult(t, "sticky-fallback-session")
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s: the group did not fall back to another member", res.StatusCode, res.Body)
	}
	served := servedBy(t, res.Body)
	if served == first {
		t.Fatalf("served by %q, which was configured to fail", served)
	}

	source, ok := f.routeSourceByPhase(t, PhaseSuccess)
	if !ok {
		t.Fatalf("no success row; rows: %+v", f.logRows(t))
	}
	if source != models.RouteSourceStickyFallback {
		t.Errorf("fallback success route_source = %q, want %q", source, models.RouteSourceStickyFallback)
	}

	// 失败的粘性命中成员自己仍标 sticky（它是哈希命中的那个）。
	var sawStickyHit bool
	for _, r := range f.logRows(t) {
		if r.Phase == PhaseStart && r.RouteSource == models.RouteSourceSticky {
			sawStickyHit = true
		}
	}
	if !sawStickyHit {
		t.Errorf("no sticky-marked start row for the pinned member; rows: %+v", f.logRows(t))
	}
}

// TestGroupFallsBackToNextMemberOnUpstreamError 锁定「小组不是只路由一次」：
// 组内第一个成员上游报错时，后续成员照样被尝试，最终由组内其他成员服务成功。
// 两种策略只影响顺序，不影响这条回退语义。
func TestGroupFallsBackToNextMemberOnUpstreamError(t *testing.T) {
	for _, strategy := range []string{GroupStrategyFailover, GroupStrategySticky} {
		f := setupGroupFixture(t, strategy, nil)
		// 逐个打挂成员，直到只剩一个能用；每次都要求成功，证明组内会被走穿。
		names := []string{"m-a", "m-b", "m-c"}
		for _, broken := range names[:len(names)-1] {
			f.failing[broken] = true
			res := f.serveWithResult(t, "fallback-"+broken+"-"+strategy)
			if res.StatusCode != 200 {
				t.Fatalf("%s: status %d body %s after failing %v", strategy, res.StatusCode, res.Body, broken)
			}
			if got := servedBy(t, res.Body); f.failing[got] {
				t.Fatalf("%s: served by failing member %q", strategy, got)
			}
		}
	}
}

// resetLogs clears request_logs so a follow-up request can be inspected alone.
func (f *groupFixture) resetLogs(t *testing.T) {
	t.Helper()
	if _, err := f.store.Exec(context.Background(), "DELETE FROM request_logs"); err != nil {
		t.Fatalf("clear request_logs: %v", err)
	}
}

// servedBy extracts the upstream model name from the echo response body.
func servedBy(t *testing.T, body string) string {
	t.Helper()
	const marker = "served-by:"
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("no marker in body: %s", body)
	}
	rest := body[i+len(marker):]
	if j := strings.IndexAny(rest, `"\`); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// setGroupRelEffort stores the entry-model -> group relation's default effort,
// mirroring what the admin endpoint writes.
func (f *groupFixture) setGroupRelEffort(t *testing.T, effort string) {
	t.Helper()
	if _, err := f.store.Exec(context.Background(),
		"UPDATE model_group_rels SET reasoning_effort = ? WHERE model_id = ? AND group_id = ?",
		effort, f.entryID, f.groupID); err != nil {
		t.Fatalf("set group rel effort: %v", err)
	}
}

// setMemberEffort stores one group member's own reasoning_effort.
func (f *groupFixture) setMemberEffort(t *testing.T, model string, effort string) {
	t.Helper()
	cmID, ok := f.modelIDs[model]
	if !ok {
		t.Fatalf("unknown model %q", model)
	}
	if _, err := f.store.Exec(context.Background(),
		"UPDATE model_group_members SET reasoning_effort = ? WHERE group_id = ? AND channel_model_id = ?",
		effort, f.groupID, cmID); err != nil {
		t.Fatalf("set member effort: %v", err)
	}
}

// TestGroupRelEffortAppliesWhenMemberUnset proves the group relation's default
// effort reaches upstream when the serving member has no effort of its own.
func TestGroupRelEffortAppliesWhenMemberUnset(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	f.setGroupRelEffort(t, "high")
	if got := f.serveOnce(t, "hello"); got != "m-a" {
		t.Fatalf("served by %q, want m-a", got)
	}
	if f.lastEffort != "high" {
		t.Errorf("upstream reasoning_effort = %q, want %q (group rel default)", f.lastEffort, "high")
	}
}

// TestMemberEffortOverridesGroupRelEffort proves the group member's own effort
// wins over the relation-level default: the group is a fallback, not an override.
func TestMemberEffortOverridesGroupRelEffort(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	f.setGroupRelEffort(t, "high")
	f.setMemberEffort(t, "m-a", "low")
	if got := f.serveOnce(t, "hello"); got != "m-a" {
		t.Fatalf("served by %q, want m-a", got)
	}
	if f.lastEffort != "low" {
		t.Errorf("upstream reasoning_effort = %q, want %q (member effort wins)", f.lastEffort, "low")
	}
}

// TestClientEffortOverridesGroupRelEffort proves an explicit client value still
// outranks the relation-level default, preserving the existing precedence.
func TestClientEffortOverridesGroupRelEffort(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	f.setGroupRelEffort(t, "high")
	body := `{"model":"entry","reasoning_effort":"max","messages":[{"role":"user","content":"hi"}]}`
	req, err := ParseRequest(body, ProtoOpenAI)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	res := f.core.RelayNonStream(context.Background(), req, "Bearer gw-key", "", body)
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, res.Body)
	}
	if f.lastEffort != "max" {
		t.Errorf("upstream reasoning_effort = %q, want %q (client value wins)", f.lastEffort, "max")
	}
}

// TestGroupRelWeightBiasesEntryRing 覆盖「入口模型 -> 小组」关联自身的粘性权重：
// 小组整体作为一条队列条目参与入口模型的一致性哈希环，权重越大分到的会话越多；
// 组内成员权重仍是另一层（此用例组内等权，只观察小组 vs 直连关联的份额）。
func TestGroupRelWeightBiasesEntryRing(t *testing.T) {
	f := setupGroupFixture(t, GroupStrategyFailover, nil)
	ctx := context.Background()

	// 额外加一条直连关联（sort_order 1），并把小组关联权重设为 20。
	chID, _ := f.store.Insert(ctx,
		"INSERT INTO channels (name, channel_type, base_url, enabled) VALUES ('ch-direct','openai',?,1)", f.upstream.URL)
	keyID, _ := f.store.Insert(ctx,
		"INSERT INTO channel_api_keys (channel_id, key_name, api_key, enabled, sort_order) VALUES (?, 'k', 'sk', 1, 0)", chID)
	directCM, _ := f.store.Insert(ctx,
		"INSERT INTO channel_models (channel_id, model_name, enabled, input, context_length, channel_api_key_id) VALUES (?, 'm-direct', 1, 'text', 200000, ?)",
		chID, keyID)
	if _, err := f.store.Exec(ctx,
		"INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, enabled) VALUES (?, ?, 1, 1)",
		f.entryID, directCM); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Exec(ctx,
		"UPDATE model_group_rels SET weight = 20 WHERE model_id = ?", f.entryID); err != nil {
		t.Fatal(err)
	}

	// 入口模型用粘性策略：候选首位由入口哈希环决定。
	if _, err := f.store.Exec(ctx, "UPDATE models SET strategy='sticky' WHERE id=?", f.entryID); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	const n = 200
	for i := 0; i < n; i++ {
		req, _ := ParseRequest(
			fmt.Sprintf(`{"model":"entry","messages":[{"role":"user","content":"prompt-%d"}]}`, i), ProtoOpenAI)
		first := f.core.RouteResolver.BuildCandidates(ctx, req)
		if len(first) == 0 {
			t.Fatal("no candidates")
		}
		// 命中小组时首位是组内成员 m-a；命中直连时首位是 m-direct。
		counts[first[0].ModelName]++
	}
	groupHits := counts["m-a"] + counts["m-b"] + counts["m-c"]
	if groupHits <= n/2 {
		t.Errorf("group rel weight 20 only attracted %d/%d sessions to the group: %v", groupHits, n, counts)
	}
}
