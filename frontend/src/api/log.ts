import http from './index'

/** 本次路由的来源：粘性命中 / 粘性回退；非粘性为 null */
export type RouteSource = 'sticky' | 'sticky_fallback'

/** 客户端入站协议 slug（与熔断记录同一套取值） */
export type ClientProtocol = 'openai-chat' | 'anthropic-messages' | 'openai-responses' | 'embeddings'

export interface RequestLog {
  id: number
  traceId: string
  apiKeyName?: string
  channelName?: string
  channelModelName?: string
  modelName?: string
  /** 网关 API Key 主键；后端列表/SSE 均会返回，用于按当前筛选实时过滤推送 */
  gatewayApiKeyId?: number | null
  phase: string
  status?: string
  message?: string
  /** 请求开始为客户端传入值，路由阶段为实际使用值 */
  reasoningEffort?: string
  retryIndex?: number
  responseTimeMs?: number
  requestHeaders?: string
  requestBody?: string
  /**
   * 小组粘性来源标记：sticky=哈希命中的成员，sticky_fallback=命中成员失败后
   * 由组内其他成员承接。仅小组路由会产生该值，其余为 null/undefined。
   */
  routeSource?: RouteSource | null
  /**
   * 本次请求的入站协议 slug，仅写在 trace 的「请求开始」行上；
   * 候选行与历史行为 null/undefined，此时不展示协议徽章。
   */
  protocol?: ClientProtocol | null
  createdAt: string
}

export interface LogTrace {
  traceId: string
  logs: RequestLog[]
  retryCount: number
  successCount: number
  failCount: number
  /** 被中断（调用方/连接消失导致取消）的终态行数，不计入 failCount */
  interruptedCount?: number
  modelName: string
  totalTimeMs: number
  startTime?: string
  endTime?: string
  hasRequestData?: boolean
  /** 前端预计算的本地时间展示文本（列表渲染时避免每行重复格式化） */
  displayTime?: string
}

export interface LogFilters {
  modelName?: string
  /** 网关 API Key 主键（按 id 精确匹配，区别于渠道 API Key） */
  gatewayApiKeyId?: number
  /** 兼容旧版：API Key 名（精确匹配，可选）。新代码请优先使用 gatewayApiKeyId */
  apiKeyName?: string
  startTime?: string
  endTime?: string
}

export interface LogsResponse {
  data: LogTrace[]
  total: number
  /** false 表示服务端冷计数仍在后台进行（首屏不再被 total 阻塞），total 暂为 0 */
  totalKnown?: boolean
  offset: number
  limit: number
  hasMore: boolean
}

export const logApi = {
  list(offset = 0, limit = 50, filters?: LogFilters, signal?: AbortSignal) {
    const params: Record<string, string | number> = { offset, limit }
    if (filters?.modelName) params.modelName = filters.modelName
    if (filters?.gatewayApiKeyId != null) params.gatewayApiKeyId = filters.gatewayApiKeyId
    if (filters?.apiKeyName) params.apiKeyName = filters.apiKeyName
    if (filters?.startTime) params.startTime = filters.startTime
    if (filters?.endTime) params.endTime = filters.endTime
    // 服务端对单次请求最多等 90s（超时返回可读的 504 提示）。默认 30s 会在
    // 大数据量筛选/深翻页时提前打断，用户只看到模糊的「网络错误/加载失败」。
    // 正常首页仍是毫秒级返回，不影响交互。
    return http.get<LogsResponse>('/logs', { params, signal, timeout: 120_000 })
  },
  clean() {
    return http.post<{ success: boolean; message: string }>('/logs/clean')
  },
  /**
   * 获取"使用历史"堆叠柱状图数据。
   * @param params.year 目标年份（不传则后端取当前年）
   * @param params.month 目标月份 1-12（不传则后端取当前月）
   * @param params.modelType 模型类型：'entry'（入口模型，默认）或 'channel'（渠道模型）
   * @param params.modelName 可选：按入口模型名过滤
   * @param params.gatewayApiKeyId 可选：按网关 API Key 主键过滤（按 id 精确匹配）
   * @param params.apiKeyName 兼容旧版：按 API Key 名过滤（仅作旧数据兜底）
   */
  /**
   * 按日志 ID 获取原始请求数据（requestHeaders / requestBody）
   * 列表接口不返回这两个大字段，点击"查看原始请求"时按需加载。
   */
  getRequestData(logId: number) {
    return http.get<{ requestHeaders: string | null; requestBody: string | null }>(`/logs/${logId}/request-data`)
  },
  usageChart(params: { year?: number; month?: number; modelType?: string; modelName?: string; gatewayApiKeyId?: number; apiKeyName?: string } = {}) {
    const query: Record<string, string | number> = {}
    if (params.year != null) query.year = params.year
    if (params.month != null) query.month = params.month
    if (params.modelType) query.modelType = params.modelType
    if (params.modelName) query.modelName = params.modelName
    if (params.gatewayApiKeyId != null) query.gatewayApiKeyId = params.gatewayApiKeyId
    if (params.apiKeyName) query.apiKeyName = params.apiKeyName
    // 月度聚合在百万级 request_logs 上首次可能要几十秒（缓存未命中时）。
    // 默认 30s 会在服务端返回前中断，页面只能显示「使用历史加载失败」；
    // 这里单独放宽超时。命中服务端缓存时依然是毫秒级返回。
    return http.get<LogUsageChart>('/logs/usage-chart', { params: query, timeout: 120_000 })
  }
}

/**
 * "使用历史"图表数据形状。
 * - days: 当月所有日期（yyyy-MM-dd），固定长度（28/29/30/31），便于前端稳定渲染 X 轴
 * - models: 当月出现过的模型（入口模型或渠道模型，随 modelType），按总 token 用量降序
 *   （前端按顺序分配固定色板，保证 TopN 模型颜色稳定）
 * - tokenValues: model -> 长度为 days.length 的数组，柱高口径，两种 modelType 下均为该日 token 用量
 * - requestValues: 同形状的并列维度，供 tooltip 同时展示 tokens 与次数
 * - maxValue: 当月「每日堆叠总量」的最大值（即最高柱的值），前端以它为 Y 轴顶端，使最高柱恰好占满图表高度
 * - totalValue: 当月所有单元格总和
 *
 * 注：历史上还有一个与 tokenValues 完全相同的 `values` 字段，因纯属重复已从接口移除。
 */
export interface LogUsageChart {
  year: number
  month: number
  days: string[]
  models: string[]
  tokenValues: Record<string, number[]>
  requestValues: Record<string, number[]>
  maxValue: number
  totalValue: number
}

/** SSE 日志事件回调 */
export interface LogSseCallbacks {
  onLog: (log: RequestLog) => void
  onError?: (err: Event) => void
  /** 正在尝试重连 */
  onReconnecting?: () => void
  /** 连接已（重）建立 */
  onReconnected?: () => void
}

export interface LogSseSubscription {
  close: () => void
}

/** 订阅 SSE 日志流，支持自动重连（指数退避） */
export function subscribeLogStream(callbacks: LogSseCallbacks): LogSseSubscription {
  // EventSource 不支持自定义请求头，通过 query param 传递 JWT Token 用于认证
  const MAX_RETRY_DELAY = 30000 // 最大重试间隔 30s
  let retryCount = 0
  let retryTimer: ReturnType<typeof setTimeout> | null = null
  let es: EventSource | null = null
  let stopped = false

  function connect() {
    if (stopped) return

    const token = localStorage.getItem('admin_token') || ''
    es = new EventSource(`/admin/api/logs/stream?token=${encodeURIComponent(token)}`)

    es.addEventListener('log', (event: MessageEvent) => {
      try {
        const log: RequestLog = JSON.parse(event.data)
        callbacks.onLog(log)
      } catch {
        // SSE 事件解析失败，跳过该事件继续处理后续数据
      }
    })

    es.addEventListener('open', () => {
      retryCount = 0
      callbacks.onReconnected?.()
    })

    es.addEventListener('error', (err: Event) => {
      callbacks.onError?.(err)
      if (stopped) return
      // 关闭当前连接（防止 EventSource 内置重连干扰），由我们自己统一管理重连
      es?.close()
      scheduleReconnect()
    })
  }

  function scheduleReconnect() {
    if (stopped) return
    callbacks.onReconnecting?.()
    const delay = Math.min(2000 * (2 ** retryCount), MAX_RETRY_DELAY)
    retryCount++
    retryTimer = setTimeout(() => {
      if (!stopped) connect()
    }, delay)
  }

  function close() {
    stopped = true
    if (retryTimer) clearTimeout(retryTimer)
    es?.close()
    es = null
  }

  connect()

  return { close }
}
