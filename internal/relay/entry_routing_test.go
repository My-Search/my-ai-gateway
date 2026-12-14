package relay

import (
	"context"
	"testing"
)

// insertEntryTestChannelModel 建一条最小的可用渠道模型（渠道 + 启用 Key）。
func insertEntryTestChannelModel(t *testing.T, st DataStore, channelName, modelName string) int64 {
	t.Helper()
	ctx := context.Background()
	chID, err := st.Insert(ctx,
		"INSERT INTO channels (name, channel_type, base_url, enabled) VALUES (?, 'openai', 'http://example.test', 1)",
		channelName)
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
		chID, modelName, keyID)
	if err != nil {
		t.Fatal(err)
	}
	return cmID
}

func entryTestModel(t *testing.T, st DataStore, name, strategy string) int64 {
	t.Helper()
	id, err := st.Insert(context.Background(),
		"INSERT INTO models (model_name, strategy, enabled) VALUES (?, ?, 1)", name, strategy)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func candidateModelNames(cands []RoutingCandidate) []string {
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.ModelName)
	}
	return out
}

// TestEntryModelReferenceFollowsSourceLive 覆盖引用式关联的核心语义：只保存源
// 模型 ID，源模型之后修改关联（删旧增新）会自动反映到父模型的候选里，无需重聚合。
func TestEntryModelReferenceFollowsSourceLive(t *testing.T) {
	st := newGroupTestStore(t)
	ctx := context.Background()
	cm1 := insertEntryTestChannelModel(t, st, "ch-a", "model-a")
	cm2 := insertEntryTestChannelModel(t, st, "ch-b", "model-b")

	parent := entryTestModel(t, st, "parent", "failover")
	child := entryTestModel(t, st, "child", "failover")
	if _, err := st.Exec(ctx,
		"INSERT INTO model_entry_rels (model_id, source_model_id, sort_order, enabled) VALUES (?, ?, 0, 1)",
		parent, child); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Exec(ctx,
		"INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, enabled) VALUES (?, ?, 0, 1)",
		child, cm1); err != nil {
		t.Fatal(err)
	}

	resolver := NewRouteResolver(st)
	req := &InternalRequest{Model: "parent"}
	if got := candidateModelNames(resolver.BuildCandidates(ctx, req)); len(got) != 1 || got[0] != "model-a" {
		t.Fatalf("candidates = %v, want [model-a]", got)
	}

	// 源模型改为指向另一条渠道模型：父模型下一次请求立即跟随。
	if _, err := st.Exec(ctx, "DELETE FROM model_channel_rels WHERE model_id=?", child); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Exec(ctx,
		"INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, enabled) VALUES (?, ?, 0, 1)",
		child, cm2); err != nil {
		t.Fatal(err)
	}
	if got := candidateModelNames(resolver.BuildCandidates(ctx, req)); len(got) != 1 || got[0] != "model-b" {
		t.Fatalf("candidates after source change = %v, want [model-b]", got)
	}

	// 源模型被禁用时整条引用不再产生候选。
	if _, err := st.Exec(ctx, "UPDATE models SET enabled=0 WHERE id=?", child); err != nil {
		t.Fatal(err)
	}
	if got := resolver.BuildCandidates(ctx, req); len(got) != 0 {
		t.Fatalf("disabled source candidates = %v, want empty", got)
	}
}

// TestEntryModelReferenceCycleDoesNotRecurse 覆盖环路防御：A 引用 B、B 又引用 A
// 时解析必须在回到 A 的那一段截止（B 自己的直连关联仍然有效），而不是无限递归。
func TestEntryModelReferenceCycleDoesNotRecurse(t *testing.T) {
	st := newGroupTestStore(t)
	ctx := context.Background()
	cm := insertEntryTestChannelModel(t, st, "ch-a", "model-a")
	a := entryTestModel(t, st, "a", "failover")
	b := entryTestModel(t, st, "b", "failover")
	for _, edge := range [][2]int64{{a, b}, {b, a}} {
		if _, err := st.Exec(ctx,
			"INSERT INTO model_entry_rels (model_id, source_model_id, sort_order, enabled) VALUES (?, ?, 0, 1)",
			edge[0], edge[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Exec(ctx,
		"INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, enabled) VALUES (?, ?, 0, 1)",
		b, cm); err != nil {
		t.Fatal(err)
	}

	resolver := NewRouteResolver(st)
	// B 的直连候选只出现一次；回到 A 的引用被环路检测截断，不会再次展开。
	got := candidateModelNames(resolver.BuildCandidates(ctx, &InternalRequest{Model: "a"}))
	if len(got) != 1 || got[0] != "model-a" {
		t.Fatalf("cyclic candidates = %v, want [model-a] once", got)
	}
}

// TestEntryModelReferenceAppliesDefaultEffort 覆盖引用关联的默认思考强度：只回填
// 到自身未配置的候选上，候选自己的配置优先。
func TestEntryModelReferenceAppliesDefaultEffort(t *testing.T) {
	st := newGroupTestStore(t)
	ctx := context.Background()
	cm1 := insertEntryTestChannelModel(t, st, "ch-a", "model-a")
	cm2 := insertEntryTestChannelModel(t, st, "ch-b", "model-b")

	parent := entryTestModel(t, st, "parent", "failover")
	child := entryTestModel(t, st, "child", "failover")
	if _, err := st.Exec(ctx,
		"INSERT INTO model_entry_rels (model_id, source_model_id, sort_order, reasoning_effort, enabled) VALUES (?, ?, 0, 'low', 1)",
		parent, child); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Exec(ctx,
		"INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, reasoning_effort, enabled) VALUES (?, ?, 0, NULL, 1)",
		child, cm1); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Exec(ctx,
		"INSERT INTO model_channel_rels (model_id, channel_model_id, sort_order, reasoning_effort, enabled) VALUES (?, ?, 1, 'high', 1)",
		child, cm2); err != nil {
		t.Fatal(err)
	}

	resolver := NewRouteResolver(st)
	cands := resolver.BuildCandidates(ctx, &InternalRequest{Model: "parent"})
	if len(cands) != 2 {
		t.Fatalf("candidates = %v, want 2", candidateModelNames(cands))
	}
	if cands[0].ReasoningEffort == nil || *cands[0].ReasoningEffort != "low" {
		t.Errorf("first effort = %v, want low (reference default)", cands[0].ReasoningEffort)
	}
	if cands[1].ReasoningEffort == nil || *cands[1].ReasoningEffort != "high" {
		t.Errorf("second effort = %v, want high (candidate's own value)", cands[1].ReasoningEffort)
	}
}