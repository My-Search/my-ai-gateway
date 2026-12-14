// Package relay implements the core AI gateway request relay engine.
// This file contains the RouteResolver and RelayService definitions.
package relay

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/my-search/my-ai-gateway/internal/store"
)

// RouteResolver resolves model context and builds candidates.
type RouteResolver struct {
	Store DataStore
}

func NewRouteResolver(store DataStore) *RouteResolver {
	return &RouteResolver{Store: store}
}

// RoutingContext holds per-request routing metadata.
//
// The entry model's strategy is not carried here: candidate ordering (including the
// entry-model strategy) is decided by BuildCandidates, which resolves it alongside
// the relations it needs anyway.
type RoutingContext struct {
	ModelID     int64
	MaxAttempts int
	RetryCount  int
}

// ResolveModelRouting mirrors RouteResolver.resolveModelRouting: a missing model
// yields the defaultEmpty context (maxAttempts = 1), and a missing breaker config
// row is created with the Java defaults so retryCount becomes 3.
func (r *RouteResolver) ResolveModelRouting(ctx context.Context, modelName string) RoutingContext {
	row, _ := r.Store.QueryOne(ctx, "SELECT id FROM models WHERE model_name = ?", modelName)
	if row == nil {
		return RoutingContext{MaxAttempts: 1}
	}
	modelID := row.I64("id", 0)
	retryCount := 0
	cfg, _ := r.Store.QueryOne(ctx, "SELECT retry_count, enabled FROM circuit_breaker_configs WHERE model_id = ?", modelID)
	if cfg == nil {
		// Java CircuitBreakerConfigManager.getCircuitBreakerConfig inserts the
		// default row (retry_count=3, enabled=1) when absent.
		r.insertDefaultCircuitConfig(ctx, modelID)
		cfg, _ = r.Store.QueryOne(ctx, "SELECT retry_count, enabled FROM circuit_breaker_configs WHERE model_id = ?", modelID)
	}
	if cfg != nil && cfg.Int("enabled", 0) == 1 {
		if rc := cfg.Int("retry_count", 0); rc > 0 {
			retryCount = rc
		}
	}
	return RoutingContext{
		ModelID:     modelID,
		RetryCount:  retryCount,
		MaxAttempts: maxInt(1, retryCount+1),
	}
}

func (r *RouteResolver) insertDefaultCircuitConfig(ctx context.Context, modelID int64) {
	now := store.NowApp()
	_, _ = r.Store.Exec(ctx,
		"INSERT OR IGNORE INTO circuit_breaker_configs (model_id, retry_count, circuit_break_duration, circuit_break_scope, enabled, created_at, updated_at) VALUES (?, 3, 60, 'model', 1, ?, ?)",
		modelID, now, now)
}

// ResolveModelID mirrors RouteResolver.resolveModelId.
func (r *RouteResolver) ResolveModelID(ctx context.Context, modelName string) int64 {
	row, _ := r.Store.QueryOne(ctx, "SELECT id FROM models WHERE model_name = ?", modelName)
	if row == nil {
		return 0
	}
	return row.I64("id", 0)
}

// BuildCandidates mirrors RouteResolver.getAvailableCandidates. Only enabled
// filters are applied here; circuit-broken candidates still enter the list and
// are skipped by the routing loop so each skip is visible in the request log.
//
// 候选来源有三类，按 sort_order 合并成一条队列，展平后顺序即尝试顺序：
//   - 直接关联的渠道模型（model_channel_rels）
//   - 关联的模型小组（model_group_rels）：组内成员按小组自己的策略排序后
//     展平到该位置，使小组成为入口模型的一层子路由
//   - 关联的入口模型（model_entry_rels）：引用式关联，路由时实时解析源模型
//     当前生效的条目（沿继承链），再按源模型自己的策略排序后整段展平到该位置
//
// 入口模型的 balancer 不再二次打乱（见 core 循环）。
func (r *RouteResolver) BuildCandidates(ctx context.Context, req *InternalRequest) []RoutingCandidate {
	modelID, strategy := r.resolveEntryModel(ctx, req.Model)
	if modelID == 0 {
		slog.Warn("找不到自定义模型", "model", req.Model)
		return nil
	}
	entries := r.resolveRoutingEntries(ctx, modelID, make(map[int64]bool))
	if len(entries) == 0 {
		return nil
	}
	// 入口模型策略作用于「条目」（直连关联 / 小组 / 入口模型整体），复合条目
	// 在队列中保持连续。继承模式下策略取自入口模型本身（与候选来源的继承无关）。
	strategy = normalizeModelStrategy(strategy)

	// stickyKey 供入口模型粘性排序与组内/嵌套入口模型粘性排序共用；仅在确实
	// 需要哈希时计算，避免每个请求都做前缀哈希。
	stickyKey := ""
	if strategy == ModelStrategySticky || entriesNeedStickyKey(entries) {
		stickyKey = StickyKey(req)
	}
	return r.flattenEntries(ctx, entries, modelID, strategy, stickyKey)
}

// flattenEntries orders one model's entries by its own strategy and expands them
// into a flat candidate queue. Nested entry models are resolved recursively with
// their own strategy, so a referenced model keeps its sub-routing semantics at
// the position where the parent references it.
func (r *RouteResolver) flattenEntries(ctx context.Context, entries []routingEntry, modelID int64, strategy, stickyKey string) []RoutingCandidate {
	ordered := orderEntries(normalizeModelStrategy(strategy), entries, modelID, stickyKey)
	var candidates []RoutingCandidate
	for _, e := range ordered {
		if e.isEntryModel {
			nested := r.flattenEntries(ctx, e.nestedEntries, e.entryModelID, e.entryStrategy, stickyKey)
			if len(nested) == 0 {
				continue
			}
			// 引用关联的默认思考强度与小组关联同义：只回填到自身未配置思考强度
			// 的候选上，候选自己配置的值优先。
			for i := range nested {
				if e.entryReasoningEffort != nil &&
					(nested[i].ReasoningEffort == nil || *nested[i].ReasoningEffort == "") {
					nested[i].ReasoningEffort = e.entryReasoningEffort
				}
			}
			candidates = append(candidates, nested...)
			continue
		}
		if e.isGroup {
			groupCandidates, weights := r.groupMemberCandidates(ctx, e.groupID)
			if len(groupCandidates) == 0 {
				continue
			}
			ordered := orderGroupCandidates(groupOrdering{
				candidates: groupCandidates,
				weights:    weights,
				strategy:   e.groupStrategy,
				stickyKey:  stickyKey,
				groupID:    e.groupID,
			})
			// 小组来源信息只用于请求日志标注（小组名/策略/粘性命中），不参与路由。
			// 小组关联的默认思考强度只回填到「自身未设置」的候选上：成员单独配置的
			// reasoning_effort 优先级更高，因此天然不被覆盖。
			for i := range ordered {
				ordered[i].GroupID = e.groupID
				ordered[i].GroupName = e.groupName
				ordered[i].GroupStrategy = e.groupStrategy
				if e.groupReasoningEffort != nil &&
					(ordered[i].ReasoningEffort == nil || *ordered[i].ReasoningEffort == "") {
					ordered[i].ReasoningEffort = e.groupReasoningEffort
				}
			}
			// 组内排序结果作为「入口模型候选顺序」的一段整体拼接，组内失败会先
			// 尝试组内下一个成员，再回到入口模型的下一条关联。
			candidates = append(candidates, ordered...)
			continue
		}
		candidates = append(candidates, e.candidates...)
	}
	return candidates
}

// resolveEntryModel resolves an entry model name to its id plus routing strategy
// in one query (normalized to failover / sticky; blank → failover). Returns 0
// when the model is unknown.
func (r *RouteResolver) resolveEntryModel(ctx context.Context, modelName string) (int64, string) {
	row, _ := r.Store.QueryOne(ctx, "SELECT id, strategy FROM models WHERE model_name = ?", modelName)
	if row == nil {
		return 0, ModelStrategyFailover
	}
	return row.I64("id", 0), normalizeModelStrategy(row.Str("strategy"))
}

// entriesNeedStickyKey reports whether any entry in the queue (recursively) needs
// the request's session fingerprint: a sticky group or a nested entry model that
// is sticky itself / contains one.
func entriesNeedStickyKey(entries []routingEntry) bool {
	for _, e := range entries {
		if e.isGroup && normalizeGroupStrategy(e.groupStrategy) == GroupStrategySticky {
			return true
		}
		if e.isEntryModel {
			if normalizeModelStrategy(e.entryStrategy) == ModelStrategySticky || entriesNeedStickyKey(e.nestedEntries) {
				return true
			}
		}
	}
	return false
}

// groupMemberCandidates loads one group's enabled members as routing candidates,
// returning them alongside their weights (parallel slices).
func (r *RouteResolver) groupMemberCandidates(ctx context.Context, groupID int64) ([]RoutingCandidate, []int) {
	rows, _ := r.Store.Query(ctx,
		`SELECT m.id, m.channel_model_id, m.weight, m.reasoning_effort, m.sort_order
		   FROM model_group_members m
		  WHERE m.group_id = ? AND m.enabled = 1
		  ORDER BY m.sort_order ASC, m.id ASC`, groupID)
	if len(rows) == 0 {
		return nil, nil
	}
	var candidates []RoutingCandidate
	var weights []int
	for _, row := range rows {
		expanded, weight := r.expandChannelModel(ctx, channelModelRef{
			ChannelModelID:  row.I64("channel_model_id", 0),
			SortOrder:       row.Int("sort_order", 0),
			ReasoningEffort: row.StrPtr("reasoning_effort"),
			Weight:          row.Int("weight", 1),
			GroupMemberID:   row.I64("id", 0),
		})
		if len(expanded) == 0 {
			continue
		}
		candidates = append(candidates, expanded...)
		for range expanded {
			weights = append(weights, weight)
		}
	}
	return candidates, weights
}

// channelModelRef is one channel-model reference (from an entry-model relation or
// a group membership) that still needs its channel + API keys expanded.
type channelModelRef struct {
	ChannelModelID  int64
	SortOrder       int
	ReasoningEffort *string
	Weight          int
	GroupMemberID   int64
}

// expandChannelModel resolves one channel-model reference into concrete routing
// candidates (one per usable API key). It returns nil when the channel model, its
// channel or every key is disabled.
func (r *RouteResolver) expandChannelModel(ctx context.Context, ref channelModelRef) ([]RoutingCandidate, int) {
	weight := normalizeWeight(ref.Weight)
	cm, _ := r.Store.QueryOne(ctx, "SELECT id, channel_id, channel_api_key_id, model_name, enabled, input, context_length FROM channel_models WHERE id = ?", ref.ChannelModelID)
	if cm == nil || cm.Int("enabled", 1) != 1 {
		return nil, weight
	}
	ch, _ := r.Store.QueryOne(ctx, "SELECT id, name, channel_type, base_url, enabled, custom_headers FROM channels WHERE id = ?", cm.I64("channel_id", 0))
	if ch == nil || ch.Int("enabled", 1) != 1 {
		return nil, weight
	}
	var specKeyID *int64
	if v := cm.I64Ptr("channel_api_key_id"); v != nil {
		specKeyID = v
	}
	keys := getKeys(ctx, r.Store, ch.I64("id", 0), specKeyID)
	out := make([]RoutingCandidate, 0, len(keys))
	for _, key := range keys {
		if key.Enabled != 1 {
			continue
		}
		out = append(out, RoutingCandidate{
			ChannelModelID:  cm.I64("id", 0),
			ChannelID:       ch.I64("id", 0),
			ChannelName:     ch.Str("name"),
			ChannelType:     ch.Str("channel_type"),
			ModelName:       cm.Str("model_name"),
			APIKey:          key.APIKey,
			APIKeyID:        key.ID,
			APIKeyName:      key.KeyName,
			BaseURL:         ch.Str("base_url"),
			CustomHeaders:   ch.Str("custom_headers"),
			SortOrder:       ref.SortOrder,
			ReasoningEffort: ref.ReasoningEffort,
			Input:           cm.Str("input"),
			ContextLength:   cm.I64("context_length", 0),
			Weight:          weight,
			GroupMemberID:   ref.GroupMemberID,
		})
	}
	return out, weight
}

// routingEntry is one slot in the entry model's candidate queue: either a single
// channel model relation, a whole group, or a referenced entry model (to be
// flattened at that position).
type routingEntry struct {
	isGroup       bool
	groupID       int64
	groupName     string
	groupStrategy string
	// groupReasoningEffort 是这条「入口模型 -> 小组」关联配置的默认思考强度，
	// 仅回填到组内未单独配置思考强度的成员候选上（成员配置优先）。
	groupReasoningEffort *string
	// groupWeight 是这条「入口模型 -> 小组」关联的粘性权重：小组整体作为一个
	// 条目参与入口模型哈希环的份额。组内成员的权重由 groupMemberCandidates
	// 单独维护，不在这里使用。
	groupWeight int
	// isEntryModel 表示该条目是「入口模型 -> 入口模型」的引用关联。nestedEntries
	// 是源模型当前生效的条目（已在解析时沿继承链展开），flattenEntries 会按
	// entryStrategy 再排序后整段拼接，语义与小组一致。
	isEntryModel         bool
	entryModelID         int64
	entryStrategy        string
	entryReasoningEffort *string
	entryWeight          int
	nestedEntries        []routingEntry
	sortOrder            int
	candidates           []RoutingCandidate
}

// resolveRoutingEntries merges model_channel_rels, model_group_rels and
// model_entry_rels of one entry model into a single sort_order-ordered queue,
// expanding inheritance the same way resolveRels does. Group entries and nested
// entry models are flattened afterwards by flattenEntries (they need the request
// for the sticky prefix hash).
//
// visiting is path-scoped and unmarked on return: a diamond reference may expand
// a shared model twice (matching how two groups may contain the same channel
// model), while a true cycle is cut off instead of recursing forever.
func (r *RouteResolver) resolveRoutingEntries(ctx context.Context, modelID int64, visiting map[int64]bool) []routingEntry {
	if modelID == 0 || visiting[modelID] {
		return nil
	}
	visiting[modelID] = true
	defer delete(visiting, modelID)
	md, _ := r.Store.QueryOne(ctx, "SELECT id, rel_mode, inherit_from_model_id FROM models WHERE id = ?", modelID)
	if md == nil {
		return nil
	}
	if md.Str("rel_mode") == "inherit" {
		if v := md.I64Ptr("inherit_from_model_id"); v != nil {
			return r.resolveRoutingEntries(ctx, *v, visiting)
		}
	}

	var entries []routingEntry
	rows, _ := r.Store.Query(ctx, "SELECT id, model_id, channel_model_id, sort_order, reasoning_effort, enabled FROM model_channel_rels WHERE model_id = ? ORDER BY sort_order ASC, created_at ASC", modelID)
	for _, row := range rows {
		if row.Int("enabled", 1) != 1 {
			continue
		}
		expanded, _ := r.expandChannelModel(ctx, channelModelRef{
			ChannelModelID:  row.I64("channel_model_id", 0),
			SortOrder:       row.Int("sort_order", 0),
			ReasoningEffort: row.StrPtr("reasoning_effort"),
			Weight:          row.Int("weight", 1),
		})
		if len(expanded) == 0 {
			continue
		}
		entries = append(entries, routingEntry{
			sortOrder:  row.Int("sort_order", 0),
			candidates: expanded,
		})
	}

	groupRows, _ := r.Store.Query(ctx,
		`SELECT rel.sort_order, rel.reasoning_effort, rel.weight, g.id, g.name, g.strategy, g.enabled
		   FROM model_group_rels rel
		   JOIN model_groups g ON g.id = rel.group_id
		  WHERE rel.model_id = ? AND rel.enabled = 1
		  ORDER BY rel.sort_order ASC, rel.created_at ASC`, modelID)
	for _, row := range groupRows {
		if row.Int("enabled", 1) != 1 {
			continue
		}
		entries = append(entries, routingEntry{
			isGroup:              true,
			groupID:              row.I64("id", 0),
			groupName:            row.Str("name"),
			groupStrategy:        normalizeGroupStrategy(row.Str("strategy")),
			groupReasoningEffort: row.StrPtr("reasoning_effort"),
			groupWeight:          normalizeWeight(row.Int("weight", 1)),
			sortOrder:            row.Int("sort_order", 0),
		})
	}

	// 入口模型引用：只保存源模型 ID，路由时实时解析其当前生效的条目。
	// 源模型被禁用时跳过（与小组禁用一致），避免引用关掉的入口模型继续出候选。
	entryRows, _ := r.Store.Query(ctx,
		`SELECT rel.sort_order, rel.reasoning_effort, rel.weight, m.id, m.strategy, m.enabled
		   FROM model_entry_rels rel
		   JOIN models m ON m.id = rel.source_model_id
		  WHERE rel.model_id = ? AND rel.enabled = 1
		  ORDER BY rel.sort_order ASC, rel.created_at ASC`, modelID)
	for _, row := range entryRows {
		if row.Int("enabled", 1) != 1 {
			continue
		}
		nested := r.resolveRoutingEntries(ctx, row.I64("id", 0), visiting)
		if len(nested) == 0 {
			continue
		}
		entries = append(entries, routingEntry{
			isEntryModel:         true,
			entryModelID:         row.I64("id", 0),
			entryStrategy:        row.Str("strategy"),
			entryReasoningEffort: row.StrPtr("reasoning_effort"),
			entryWeight:          normalizeWeight(row.Int("weight", 1)),
			nestedEntries:        nested,
			sortOrder:            row.Int("sort_order", 0),
		})
	}

	sortEntriesByOrder(entries)
	return entries
}

// normalizeGroupStrategy 把小组策略归一为 failover / sticky 两种。
// 空值与历史 random / round_robin 一律按粘性处理（都曾依赖权重分布）。
func normalizeGroupStrategy(s string) string {
	if strings.TrimSpace(s) == GroupStrategyFailover {
		return GroupStrategyFailover
	}
	return GroupStrategySticky
}

type apiKeyRow struct {
	ID        int64
	KeyName   string
	APIKey    string
	Enabled   int
	SortOrder int
}

func getKeys(ctx context.Context, store DataStore, channelID int64, specKeyID *int64) []apiKeyRow {
	if specKeyID != nil {
		r, err := store.QueryOne(ctx, "SELECT id, key_name, api_key, enabled, sort_order FROM channel_api_keys WHERE id = ? AND enabled = 1", *specKeyID)
		if err != nil {
			return nil
		}
		return []apiKeyRow{{ID: r.I64("id", 0), KeyName: r.Str("key_name"), APIKey: r.Str("api_key"), Enabled: r.Int("enabled", 1)}}
	}
	rows, _ := store.Query(ctx, "SELECT id, key_name, api_key, enabled, sort_order FROM channel_api_keys WHERE channel_id = ? AND enabled = 1 ORDER BY sort_order", channelID)
	var keys []apiKeyRow
	for _, row := range rows {
		keys = append(keys, apiKeyRow{ID: row.I64("id", 0), KeyName: row.Str("key_name"), APIKey: row.Str("api_key"), Enabled: row.Int("enabled", 1)})
	}
	return keys
}

// ---------------------------------------------------------------------------
// Balancers (Java LoadBalancerFactory)
// ---------------------------------------------------------------------------

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

var (
	_ = fmt.Sprintf
	_ = time.Second
)
