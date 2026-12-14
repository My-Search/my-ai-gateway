import http from './index'

/** 关联模式：自添加（手动配置） / 继承（从源模型实时映射，只读） */
export type RelMode = 'self_add' | 'inherit'

/** 路由策略：顺序（failover）/ 粘性（sticky，按权重一致性哈希） */
export type ModelStrategy = 'failover' | 'sticky'

export interface CustomModel {
  id?: number
  modelName: string
  description?: string
  /** 路由策略：failover 顺序 / sticky 粘性（按权重一致性哈希，会话前缀固定候选） */
  strategy?: ModelStrategy
  enabled: number
  /** 是否隐藏（hidden=1 时不在模型列表中展示，但通过模型ID仍可直接调用） */
  hidden?: number
  createdAt?: string
  /** 关联模式：self_add | inherit，默认 self_add */
  relMode?: RelMode
  /** 继承源模型 ID（relMode='inherit' 时为当前继承源；relMode='self_add' 时保留为上次继承源，切回继承时自动沿用） */
  inheritFromModelId?: number | null
  /** 图片失效会话数：0=关闭；N>0 表示最近一个含图片的 user 消息后有 N 个 user 消息时，图片失效被移除 */
  imageInvalidateCount?: number
  /** 视频失效会话数：0=关闭 */
  videoInvalidateCount?: number
  /** 音频失效会话数：0=关闭 */
  audioInvalidateCount?: number
  /** 强制覆盖思考强度：1=忽略请求中的 reasoning_effort，使用关联配置的默认值 */
  forceOverrideReasoningEffort?: number
}

export interface ModelChannelRel {
  id: number
  modelId: number
  channelModelId: number
  sortOrder: number
  /** 粘性权重（1-1000，<=0 视为 1）：决定一致性哈希环上的份额；顺序策略忽略 */
  weight?: number
  enabled?: number
  channelName?: string
  channelModelName?: string
  channelType?: string
  channelId?: number
  /** 渠道是否启用 */
  channelEnabled?: number
  /** 是否有可用 API Key：0=无可用密钥（渠道无 Key 或全部禁用，含指定 Key 不可用） */
  apiKeyAvailable?: number
  /** 该渠道模型最近30次请求的首字节平均响应时间 (ms) */
  ttftMs?: number | null
  /** 样本数 */
  sampleCount?: number | null
  /** 该渠道模型最近30次请求的平均生成速度 (tokens/s) */
  outputSpeed?: number | null
  /** 支持的输入模态（text/image/video/audio，逗号分隔） */
  input?: string
  /** 上下文窗口 (tokens)，来自模型配置规则 / models.dev；未知时为 null */
  contextLength?: number | null
  /** 默认思考强度（reasoning_effort） */
  reasoningEffort?: string | null
  /** 是否处于熔断状态：1=熔断中（模型级或渠道级） */
  circuitBroken?: number
  /** 熔断级别：model=模型级，channel=渠道级，both=两者都有 */
  circuitBrokenScope?: 'model' | 'channel' | 'both' | null
  /** 熔断最早到期时间 */
  circuitBrokenExpireAt?: string | null
  /** 最近一次熔断探测时间（熔断续期时写入；探测成功即恢复，不再携带探测信息） */
  circuitBrokenLastProbeAt?: string | null
  /** 最近一次探测的 HTTP 状态码（连接失败/超时等无响应时为 null） */
  circuitBrokenLastProbeStatus?: number | null
  /** 最近一次探测的响应详情（响应体摘要或网络错误，原样展示） */
  circuitBrokenLastProbeDetail?: string | null
  /** 各 API Key 熔断时命中的入站协议（不同 Key 可能协议不同） */
  circuitBrokenProtocols?: APIKeyProtocol[] | null
}

/** 某个 API Key 熔断时命中的入站协议 */
export interface APIKeyProtocol {
  keyId: number
  keyName: string
  /** openai-chat | anthropic-messages | openai-responses | embeddings */
  protocol: string
}

export interface CircuitBreakerConfig {
  id?: number
  modelId: number
  enabled: number
  /** 重试次数 */
  retryCount?: number
  /** 熔断持续时间（秒） */
  circuitBreakDuration?: number
  /** 熔断范围：channel（渠道级，按 API Key 熔断）/ model（模型级） */
  circuitBreakScope?: 'channel' | 'model'
}

export interface ModelStatsItem {
  modelName: string
  requests: number
  successRate: number
  avgResponseTime: number
  avgOutputSpeed: number
}

export interface ModelStatsResponse {
  stats: ModelStatsItem[]
  trends: Record<string, number[]>
  buckets: string[]
}

export const modelApi = {
  list() {
    return http.get<CustomModel[]>('/models')
  },
  getStats(date?: string) {
    return http.get<ModelStatsResponse>('/models/stats', { params: date ? { date } : undefined })
  },
  get(id: number) {
    return http.get<CustomModel>(`/models/${id}`)
  },
  create(data: Partial<CustomModel>) {
    return http.post<{ success: boolean; id?: number }>('/models', data)
  },
  update(id: number, data: Partial<CustomModel>) {
    return http.put<{ success: boolean }>(`/models/${id}`, data)
  },
  delete(id: number) {
    return http.delete<{ success: boolean }>(`/models/${id}`)
  },
  getRels(id: number) {
    return http.get<{
      model: CustomModel
      rels: ModelChannelRel[]
      /** 关联的模型小组（与 rels 共用 sort_order 序号空间） */
      groupRels?: ModelGroupRel[]
      /** 关联的入口模型（引用式，路由时实时展开；与 rels 共用 sort_order 序号空间） */
      entryRels?: ModelEntryRel[]
      availableModels: any[]
      /** 可关联的模型小组（未关联且启用） */
      availableGroups?: AvailableModelGroup[]
      /** 继承模式下，源模型名（用于展示） */
      inheritFromModelName?: string | null
    }>(`/models/${id}/rels`)
  },
  /**
   * 获取可作为继承源的入口模型（不含自身）
   */
  getInheritableModels(id: number) {
    return http.get<CustomModel[]>(`/models/${id}/inheritable`)
  },
  /**
   * 获取可新增为「入口模型引用」的候选（启用、未关联、不会形成环路）
   */
  getEntryModelCandidates(id: number) {
    return http.get<CustomModel[]>(`/models/${id}/entry-candidates`)
  },
  /**
   * 切换关联模式。
   * @param id 目标模型 ID
   * @param mode self_add | inherit
   * @param sourceModelId 仅 mode='inherit' 时必填
   */
  setRelMode(id: number, mode: RelMode, sourceModelId?: number) {
    return http.put<{
      success: boolean
      model?: CustomModel
      /** 若本次切换会形成循环继承，后端已自动解除闭环；此处为被重置为自添加的闭环模型 */
      cycleBrokenModel?: { id: number; modelName: string }
      error?: string
    }>(
      `/models/${id}/rel-mode`,
      { mode, sourceModelId }
    )
  },
  batchAddRels(modelId: number, channelModelIds: number[], sortedRelIds?: string) {
    return http.post<{ success: boolean; count: number; error?: string }>(`/models/${modelId}/rels`, { channelModelIds, sortedRelIds })
  },
  /**
   * 入口模型引用：把所选入口模型作为一条关联加入当前模型（只保存源模型 ID，
   * 路由时实时展开，源模型之后修改关联会自动跟随）。
   */
  addEntryModelRels(modelId: number, entryModelIds: number[]) {
    return http.post<{ success: boolean; count: number; error?: string }>(`/models/${modelId}/rels`, { entryModelIds })
  },
  removeEntryRel(relId: number) {
    return http.delete<{ success: boolean; error?: string }>(`/models/entry-rels/${relId}`)
  },
  removeRel(relId: number) {
    return http.delete<{ success: boolean; error?: string }>(`/models/rels/${relId}`)
  },
  /**
   * 批量删除关联（仅自添加模式）。后端整体校验：任一关联不存在或处于继承模式则全部不删除。
   * relIds 接受 "cm:<id>" / "g:<id>" / "m:<id>" / "r:<id>" 前缀引用（裸数字按渠道模型关联处理）。
   */
  batchRemoveRels(relIds: (number | string)[]) {
    return http.post<{ success: boolean; count: number; error?: string }>('/models/rels/batch-delete', { relIds })
  },
  updateRelSort(relId: number, sortOrder: number) {
    return http.put<{ success: boolean; error?: string }>(`/models/rels/${relId}/sort`, { sortOrder })
  },
  /** sortedRelIds 接受混合引用（"cm:<id>" / "g:<id>" / "m:<id>"，裸数字按渠道模型关联处理） */
  batchUpdateSortOrders(sortedRelIds: (number | string)[]) {
    return http.put<{ success: boolean; error?: string }>('/models/rels/sort', { sortedRelIds })
  },
  updateRelReasoningEffort(relId: number, reasoningEffort: string | null) {
    return http.put<{ success: boolean; error?: string }>(`/models/rels/${relId}/reasoning-effort`, { reasoningEffort })
  },
  /** 直连关联的粘性权重（1-1000，仅粘性策略使用） */
  updateRelWeight(relId: number, weight: number) {
    return http.put<{ success: boolean; error?: string }>(`/models/rels/${relId}/weight`, { weight })
  },
  /** 入口模型 -> 小组 关联的默认思考强度（成员未单独配置时生效，成员配置优先） */
  updateGroupRelReasoningEffort(relId: number, reasoningEffort: string | null) {
    return http.put<{ success: boolean; error?: string }>(`/models/group-rels/${relId}/reasoning-effort`, { reasoningEffort })
  },
  /** 入口模型 -> 小组 关联的粘性权重（1-1000）：小组整体在入口哈希环上的份额 */
  updateGroupRelWeight(relId: number, weight: number) {
    return http.put<{ success: boolean; error?: string }>(`/models/group-rels/${relId}/weight`, { weight })
  },
  /** 入口模型引用关联的默认思考强度（嵌套候选未单独配置时生效） */
  updateEntryRelReasoningEffort(relId: number, reasoningEffort: string | null) {
    return http.put<{ success: boolean; error?: string }>(`/models/entry-rels/${relId}/reasoning-effort`, { reasoningEffort })
  },
  /** 入口模型引用关联的粘性权重（1-1000）：整段嵌套候选在入口哈希环上的份额 */
  updateEntryRelWeight(relId: number, weight: number) {
    return http.put<{ success: boolean; error?: string }>(`/models/entry-rels/${relId}/weight`, { weight })
  },
  /**
   * 手动解除关联的熔断状态（若渠道级熔断存在则一并解除）
   */
  clearRelCircuitBreaker(relId: number) {
    return http.delete<{ success: boolean; recovered?: number; error?: string }>(`/models/rels/${relId}/circuit-breaker`)
  },
  getCircuitBreaker(id: number) {
    return http.get<{ model: CustomModel; config: CircuitBreakerConfig }>(`/models/${id}/circuit-breaker`)
  },
  saveCircuitBreaker(id: number, config: Partial<CircuitBreakerConfig>) {
    return http.put<{ success: boolean }>(`/models/${id}/circuit-breaker`, config)
  }
}

/** 入口模型关联的模型小组（展示字段由后端补充） */
export interface ModelGroupRel {
  id: number
  modelId: number
  groupId: number
  sortOrder: number
  enabled?: number
  /** 该小组关联在入口模型粘性哈希环上的份额（1-1000，<=0 视为 1） */
  weight?: number
  /** 该入口模型关联此小组时的默认思考强度：仅当组内成员未单独配置时对其生效（成员配置优先） */
  reasoningEffort?: string | null
  groupName?: string
  /** failover | sticky（粘性按成员权重一致性哈希） */
  groupStrategy?: string
  /** 1 = 会话粘性（按消息前缀哈希固定组内成员） */
  groupSticky?: number
  groupEnabled?: number
  groupDescription?: string
  memberCount?: number
  /** 可用成员数（静态可路由：成员启用 + 渠道模型启用 + 渠道启用 + 有可用 Key） */
  availableCount?: number
  /** 熔断成员数（可路由成员中处于熔断状态的个数），熔断列展示 n/m 用 */
  brokenCount?: number
  /** 可路由成员输入模态并集（text 优先、去重，逗号分隔） */
  input?: string
  /** 可路由成员的最大正值上下文；全未知为 null（显示 -） */
  maxContextLength?: number | null
  /** 可路由成员 24h 性能样本的总体平均；无样本为 null */
  ttftMs?: number | null
  /** 参与 TTFT 平均的样本数 */
  sampleCount?: number | null
  /** 可路由成员的平均生成速度 (tokens/s)；无样本为 null */
  outputSpeed?: number | null
  /** 1 = 组内可路由成员全部熔断（才显示「熔断中」，无解除/详情按钮） */
  circuitBroken?: number
  /** 全部熔断时的聚合熔断级别：model=模型级 / channel=渠道级 / both=两者（成员混合取最广一档） */
  circuitBrokenScope?: 'model' | 'channel' | 'both' | null
  /** 可路由成员的上游模型名（去重、按成员顺序），模型列逐行展示 */
  memberModelNames?: string[]
}

/** 可关联的模型小组（availableGroups 列表项） */
export interface AvailableModelGroup {
  id: number
  name: string
  description?: string
  strategy?: string
  sticky?: number
  memberCount?: number | null
}

/**
 * 入口模型 -> 入口模型 的引用关联（展示字段由后端补充）。
 *
 * 引用只保存源模型 ID，路由时实时展开源模型当前生效的关联，因此源模型之后
 * 修改关联会自动跟随；摘要字段口径与小组行一致。
 */
export interface ModelEntryRel {
  id: number
  modelId: number
  /** 被引用的源入口模型 ID */
  sourceModelId: number
  sortOrder: number
  enabled?: number
  /** 整段嵌套候选在入口模型粘性哈希环上的份额（1-1000，<=0 视为 1） */
  weight?: number
  /** 该引用关联的默认思考强度：嵌套候选未单独配置时生效 */
  reasoningEffort?: string | null
  sourceModelName?: string
  sourceModelStrategy?: string
  sourceModelEnabled?: number
  /** 有效渠道模型引用总数 */
  memberCount?: number
  /** 静态可路由的渠道模型数（渠道模型启用 + 渠道启用 + 有可用 Key） */
  availableCount?: number
  /** 熔断的可路由成员数 */
  brokenCount?: number
  input?: string
  maxContextLength?: number | null
  ttftMs?: number | null
  sampleCount?: number | null
  outputSpeed?: number | null
  /** 1 = 可路由成员全部熔断 */
  circuitBroken?: number
  circuitBrokenScope?: 'model' | 'channel' | 'both' | null
  /** 有效渠道模型的上游模型名（去重、按关联顺序） */
  memberModelNames?: string[]
}

