<template>
  <div class="log-page">
  <PageHeader :title="t('nav.logs')" :subtitle="t('log.page.subtitle')">
    <template #actions>
      <button class="btn btn-secondary" @click="loadLogs" :disabled="loading" :title="t('common.refresh')">
        <SvgIcon name="refresh" :size="14" /> {{ t('common.refresh') }}
      </button>
    </template>
  </PageHeader>

  <!-- 使用历史（堆叠柱状图） -->
  <div class="card usage-history-card">
    <div class="card-header">
      <div>
        <div class="card-title">{{ t('log.chart.title') }}</div>
        <div class="card-subtitle">{{ t('log.chart.subtitle') }}</div>
      </div>
      <div class="usage-history-controls">
        <TabSwitch v-model="chartModelType" :tabs="[
          { value: 'entry', label: t('dashboard.entryModel') },
          { value: 'channel', label: t('dashboard.channelModel') },
        ]" class="chart-model-type-switch" />
        <div class="month-nav">
          <button class="month-nav-btn" :disabled="chartLoading" @click="prevChartMonth" :title="t('log.chart.prevMonth')">
            <SvgIcon name="arrow-left" :size="14" />
          </button>
          <span class="month-nav-label">{{ chartMonthLabel }}</span>
          <button class="month-nav-btn" :disabled="chartLoading" @click="nextChartMonth" :title="t('log.chart.nextMonth')">
            <SvgIcon name="arrow-left" :size="14" style="transform: rotate(180deg);" />
          </button>
        </div>
        <select class="form-input form-input-sm chart-filter" v-model="chartModelName" :disabled="chartLoading">
          <option value="">{{ t('log.chart.allModels') }}</option>
          <option v-for="m in entryModels" :key="m.id" :value="m.modelName">{{ m.modelName }}</option>
        </select>
        <select class="form-input form-input-sm chart-filter" v-model="chartApiKeyId" :disabled="chartLoading">
          <option :value="null">{{ t('log.chart.allKeys') }}</option>
          <option v-for="k in chartApiKeyOptions" :key="k.id" :value="k.id">{{ k.keyName }}</option>
        </select>
        <!-- 静默刷新失败：保留旧图但明确标记数据已过期，避免把旧数字当成最新结果 -->
        <span v-if="chartError && usageChartData" class="chart-stale-badge" :title="t('log.chart.refreshFailed')">
          {{ t('log.chart.stale') }}
          <button type="button" class="chart-retry-link" @click="reloadChart">{{ t('common.retry') }}</button>
        </span>
      </div>
    </div>

    <div class="chart-wrapper" @mouseleave="hideUsageTooltip">
      <!-- 加载中：首屏/翻月/切筛选时显示加载提示，响应回来前不显示「暂无数据」。
           已有数据时叠加遮罩，避免旧图被误读为新筛选条件的结果。 -->
      <div v-if="chartLoading" class="chart-overlay" :class="{ 'chart-overlay-mask': chartHasRendered }">
        <LoadingSpinner :text="t('common.loading')" />
      </div>
      <!-- 查询失败（超时/5xx）必须与「无数据」区分，否则会谎报当月没有用量 -->
      <div v-else-if="chartError && !usageChartData" class="chart-overlay chart-overlay-error">
        <span>{{ t('log.chart.loadFailed') }}</span>
        <button type="button" class="btn btn-sm btn-ghost chart-retry-btn" @click="reloadChart">
          {{ t('common.retry') }}
        </button>
      </div>
      <!-- 无数据叠加空状态提示（仅在加载成功且确无数据时判定），图表骨架依然可见 -->
      <div v-else-if="usageChartData && usageChartData.models.length === 0" class="chart-overlay">
        {{ t('log.chart.empty') }}
      </div>
      <svg :viewBox="`0 0 ${CHART_SVG_WIDTH} ${CHART_SVG_HEIGHT}`" class="chart-svg" preserveAspectRatio="none">
        <!-- Y 网格线 + 刻度 -->
        <g class="chart-y-axis">
          <line v-for="tick in chartYAxis" :key="`g-${tick.value}`"
                :x1="CHART_PLOT_LEFT" :x2="CHART_PLOT_RIGHT" :y1="tick.y" :y2="tick.y"
                class="chart-grid-line" />
          <text v-for="tick in chartYAxis" :key="`l-${tick.value}`"
                :x="CHART_PLOT_LEFT - 8" :y="tick.y + 4"
                class="chart-y-label" text-anchor="end">
            {{ formatCompactNumber(tick.value) }}
          </text>
        </g>
        <!-- X 标签 -->
        <g class="chart-x-axis">
          <text v-for="lab in chartXLabels" :key="lab.date"
                :x="lab.cx" :y="CHART_PLOT_BOTTOM + 18"
                class="chart-x-label" text-anchor="middle">
            {{ lab.short }}
          </text>
        </g>
        <!-- 柱体（按模型堆叠） -->
        <g v-for="bar in chartBars" :key="`bar-${bar.date}`">
          <rect v-for="(seg, i) in bar.segments" :key="`seg-${bar.date}-${i}`"
                :x="bar.x" :y="seg.y" :width="CHART_BAR_WIDTH" :height="Math.max(seg.h, 0.5)"
                :fill="seg.color" class="chart-bar-seg">
            <title>{{ bar.date }} {{ seg.model }}: {{ formatCompactNumber(seg.value) }} {{ t('log.chart.tokensUnit') }}</title>
          </rect>
        </g>
        <!-- 透明 hover 探测区（每列一个，用于精确定位 tooltip） -->
        <g>
          <rect v-for="bar in chartBars" :key="`hover-${bar.date}`"
                :x="bar.slotX" :y="CHART_PLOT_TOP"
                :width="bar.slotWidth" :height="CHART_PLOT_HEIGHT"
                fill="transparent" style="cursor: crosshair;"
                @mouseenter="onBarHover(bar, $event)"
                @mousemove="onBarHover(bar, $event)" />
        </g>
      </svg>

      <!-- 图例（无数据时隐藏） -->
      <div v-if="usageChartData?.models?.length" class="chart-legend">
        <div v-for="m in usageChartData.models" :key="`leg-${m}`" class="chart-legend-item">
          <span class="chart-legend-swatch" :style="{ background: modelColor(m) }"></span>
          <span class="chart-legend-name">{{ m }}</span>
        </div>
      </div>

      <!-- Tooltip -->
      <div v-if="usageTooltip.visible"
           class="chart-tooltip"
           :style="{ left: usageTooltip.x + 'px', top: usageTooltip.y + 'px' }">
        <div class="chart-tooltip-date">{{ usageTooltip.date }}</div>
        <div v-if="usageTooltip.rows.length === 0" class="chart-tooltip-empty">—</div>
        <div v-else class="chart-tooltip-rows">
          <div class="chart-tooltip-row chart-tooltip-head">
            <span></span>
            <span class="chart-tooltip-model">{{ t('log.chart.colModel') }}</span>
            <span class="chart-tooltip-value">{{ t('log.chart.colTokens') }}</span>
            <span class="chart-tooltip-value">{{ t('log.chart.colRequests') }}</span>
          </div>
          <div v-for="row in usageTooltip.rows" :key="`tt-${row.model}`" class="chart-tooltip-row">
            <span class="chart-legend-swatch" :style="{ background: row.color }"></span>
            <span class="chart-tooltip-model" :title="row.model">{{ row.model }}</span>
            <span class="chart-tooltip-value">{{ formatCompactNumber(row.tokens) }}</span>
            <span class="chart-tooltip-value">{{ formatCompactNumber(row.requests) }}</span>
          </div>
          <div class="chart-tooltip-row chart-tooltip-total-row">
            <span></span>
            <span class="chart-tooltip-model">{{ t('log.chart.total') }}</span>
            <span class="chart-tooltip-value">{{ formatCompactNumber(usageTooltip.totalTokens) }}</span>
            <span class="chart-tooltip-value">{{ formatCompactNumber(usageTooltip.totalRequests) }}</span>
          </div>
        </div>
      </div>
    </div>
  </div>

  <div class="card log-card">
    <div class="card-header">
      <div class="card-title">
        {{ t('log.list.title') }}
        <span v-if="sseReconnecting" class="badge badge-sse-connecting">{{ t('log.list.connecting') }}</span>
        <span v-else-if="sseConnected" class="badge badge-sse">{{ t('log.list.realtime') }}</span>
      </div>
      <span class="log-filter-summary" :title="t('log.list.filterSummaryTitle')">{{ logFilterSummary }}</span>
    </div>
    <div v-if="loading" style="text-align:center;padding:40px;color:var(--text-muted);">{{ t('common.loading') }}</div>

    <template v-for="trace in traces" :key="trace.traceId" v-memo="[
      localeStore.locale,
      trace.startTime, trace.endTime, trace.modelName,
      trace.retryCount, trace.successCount, trace.failCount, trace.interruptedCount, trace.totalTimeMs,
      trace.hasRequestData, trace.logs.length, expandedTraces.has(trace.traceId),
    ]">
      <div class="log-trace" @click="toggleTrace(trace.traceId)">
        <div class="trace-header">
          <span class="trace-id" :title="trace.traceId">{{ shortenId(trace.traceId) }}</span>
          <span class="trace-model">
            <code class="model-tag">{{ trace.modelName || '-' }}</code>
          </span>
          <span class="trace-stats">
            <span v-if="trace.failCount > 0" class="badge badge-danger">{{ t('log.list.fail') }}</span>
            <span v-else-if="trace.successCount > 0" class="badge badge-success">{{ t('log.list.success') }}</span>
            <span v-else-if="trace.interruptedCount" class="badge badge-danger">{{ t('log.phase.interrupted') }}</span>
            <span v-if="trace.retryCount > 0" class="badge badge-warning">{{ t('log.list.retry', { count: trace.retryCount }) }}</span>
          </span>
          <span class="trace-time">{{ trace.displayTime }}</span>
          <span class="trace-duration" v-if="trace.totalTimeMs > 0">{{ trace.totalTimeMs }}ms</span>
          <button v-if="trace.hasRequestData" class="btn btn-sm btn-ghost trace-view-btn" @click.stop="openRequestView(trace.traceId)">
            <SvgIcon name="code" :size="12" /> {{ t('log.list.viewRequest') }}
          </button>
          <span class="trace-toggle">{{ expandedTraces.has(trace.traceId) ? '▲' : '▼' }}</span>
        </div>
      </div>
      <div v-if="expandedTraces.has(trace.traceId)" class="trace-detail">
        <div v-for="(group, gIdx) in groupedTraceLogs.get(trace.traceId) || []" :key="group.key + '-' + gIdx" class="log-entry" :class="{ 'log-entry-clickable': group.hasMessage }" :style="{ paddingLeft: `calc(var(--indent-base, 12px) + min(${gIdx} * var(--indent-step, 16px), var(--indent-max)))` }" @click.stop="openLogDetail(group)">
          <PhaseBadge :phase="group.logs[0].phase" :count="group.logs.length > 1 ? group.logs.length : undefined" />
          <span class="log-info">
            <template v-if="group.protocol">
              <span
                class="protocol-badge"
                :title="protocolTitle(group.protocol)"
              >{{ protocolLabel(group.protocol) }}</span>{{ ' ' }}
            </template>
            <template v-if="group.logs[0].channelName">{{ group.logs[0].channelName }}/</template>
            <template v-if="group.logs[0].apiKeyName">{{ group.logs[0].apiKeyName }}/</template>
            <template v-if="group.logs[0].channelModelName">{{ group.logs[0].channelModelName }}</template>
            <template v-else-if="group.logs[0].modelName">{{ group.logs[0].modelName }}</template><span v-if="group.logs[0].reasoningEffort" class="reasoning-effort">({{ group.logs[0].reasoningEffort }})</span>{{ ' ' }}
            <span
              v-if="group.routeSource"
              class="route-source-badge"
              :class="routeSourceBadgeClass(group)"
              :title="routeSourceTitle(group.routeSource)"
            >{{ routeSourceLabel(group.routeSource) }}</span>
            {{ group.durationText }}
            <span v-if="group.logs[0].message" class="log-message" :class="{
              'log-message-error': group.logs[0].phase === 'fail',
              'log-message-interrupted': group.logs[0].phase === 'interrupted',
            }"> — {{ group.logs[0].message }}</span>
          </span>
          <span class="log-time">{{ group.timeText }}</span>
        </div>
      </div>
    </template>

    <div v-if="!loading && !traces.length" class="empty-state">{{ t('log.list.empty') }}</div>

    <div v-if="hasMore && !loading && !reachedTraceCap" ref="loadMoreTrigger" class="load-more">
      <span v-if="loadingMore">{{ t('common.loading') }}</span>
      <template v-else-if="loadMoreError">
        <span class="load-more-error">{{ t('log.list.loadMoreFailed') }}</span>
        <button class="btn btn-sm btn-ghost load-more-retry" @click="retryLoadMore">{{ t('log.list.loadMoreRetry') }}</button>
      </template>
      <span v-else>{{ t('log.list.loadMore') }}</span>
    </div>
    <div v-else-if="reachedTraceCap" class="load-more load-more-cap">
      {{ t('log.list.traceCapReached', { max: String(MAX_TRACES) }) }}
    </div>
    <div v-if="!hasMore && traces.length > 0" class="load-more">
      {{ totalKnown && total > 0 ? t('log.list.loadedAll', { total }) : t('log.list.loadedAllPlain') }}
    </div>
  </div>
  </div>

  <Dialog
    v-model="visible"
    :title="title"
    :type="type"
    :confirm-class="confirmClass"
    @confirm="onConfirm"
  >
    <pre class="dialog-pre">{{ message }}</pre>
  </Dialog>

  <Dialog
    v-model="requestDialogVisible"
    :title="requestDialogTitle"
    type="alert"
    confirm-class="btn-primary"
    :width="requestDialogWidth"
  >
    <div class="request-viewer">
      <div v-if="requestDataLoading" class="request-loading">
        <LoadingSpinner :text="t('common.loading')" />
      </div>
      <template v-else>
        <div v-if="requestHeadersText" class="request-section">
          <div class="request-section-title">{{ t('log.list.requestHeaders') }}</div>
          <div class="request-pre">
            <JsonTreeViewer :json="requestHeadersText" />
          </div>
        </div>
        <div v-if="requestBodyText" class="request-section">
          <div class="request-section-title">
            <span>{{ t('log.list.requestBody') }}</span>
            <button class="btn-download-json" @click="downloadRequestBody" :title="t('log.list.downloadJson')">
              <SvgIcon name="download" :size="12" />
            </button>
          </div>
          <div class="request-pre">
            <JsonTreeViewer :json="requestBodyText" />
          </div>
        </div>
        <div v-if="!requestHeadersText && !requestBodyText && !requestDataLoading" class="empty-state">
          {{ requestDataExpired ? t('log.list.requestDataExpired') : t('log.list.noRequestData') }}
        </div>
      </template>
    </div>
  </Dialog>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, reactive, shallowRef, triggerRef, watch } from 'vue'
import { logApi, subscribeLogStream, type LogTrace, type RequestLog, type LogSseSubscription, type LogUsageChart, type RouteSource, type ClientProtocol } from '@/api/log'
import { modelApi, type CustomModel } from '@/api/model'
import { apikeyApi, type ApiKey } from '@/api/apikey'
import { systemApi } from '@/api/system'
import Dialog from '@/components/common/Dialog.vue'
import JsonTreeViewer from '@/components/common/JsonTreeViewer.vue'
import TabSwitch from '@/components/common/TabSwitch.vue'
import PageHeader from '@/components/common/PageHeader.vue'
import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import { useI18n } from '@/composables/useI18n'
import { useDialog } from '@/composables/useDialog'
import { useLocaleStore } from '@/stores/locale'
import { formatLocalDateTime, formatLocalFullTime, shanghaiMonthRange, shanghaiYearMonth } from '@/utils/date'

const { t } = useI18n()
// 语言参与列表行 v-memo 的依赖：切换语言时强制已缓存的行重新渲染（t() 结果变了）
const localeStore = useLocaleStore()

// 使用 shallowRef 避免对海量日志对象做深层响应式追踪（同 ChatPlayground 的模式）：
// 列表内容原地变更后需手动 triggerRef，整体赋值（loadLogs）自动触发。
const traces = shallowRef<LogTrace[]>([])
const expandedTraces = ref(new Set<string>())
const loading = ref(false)
const loadingMore = ref(false)
const loadMoreError = ref(false)
const sseConnected = ref(false)
const sseReconnecting = ref(false)

/**
 * 列表最多保留的 trace 数（无限滚动 + SSE 实时推送共用同一上限）。
 * 数据量大等于流量高：页面长时间打开时 SSE 会持续把新 trace 插到顶部，
 * 若不封顶 traces 会累积到几千上万条，每 80ms 一批的全量 sort + v-memo
 * diff 越来越慢；后端越往下翻也越慢。到顶后新日志顶替最旧的、停止继续
 * 翻页，并提示用筛选缩小范围。
 */
const MAX_TRACES = 2000

/** traceId → trace 的 O(1) 索引，避免每条 SSE 日志对全量列表做 O(n) find */
const traceIndex = new Map<string, LogTrace>()

/** 整体替换列表并同步索引（loadLogs 用） */
function setTraceList(list: LogTrace[]) {
  traces.value = list
  traceIndex.clear()
  for (const t of list) traceIndex.set(t.traceId, t)
}

/** 超出上限时从末尾（最旧）裁剪，并清理所有关联缓存 */
function trimTracesToCap() {
  if (traces.value.length <= MAX_TRACES) return
  for (let i = traces.value.length - 1; i >= MAX_TRACES; i--) {
    const dropped = traces.value[i]
    traceIndex.delete(dropped.traceId)
    groupedTraceLogs.delete(dropped.traceId)
    expandedTraces.value.delete(dropped.traceId)
  }
  traces.value.length = MAX_TRACES
}

// 图表自动刷新定时器（历史图表不要求实时性，60s 一次即可）
let chartRefreshTimer: ReturnType<typeof setInterval> | null = null
const CHART_REFRESH_INTERVAL_MS = 60_000

// SSE 缓冲队列：合并短时间内的多条事件，减少重复计算和渲染次数
const sseBuffer: RequestLog[] = []
let sseFlushTimer: ReturnType<typeof setTimeout> | null = null

function flushSseBuffer() {
  sseFlushTimer = null
  const batch = sseBuffer.splice(0)
  if (batch.length === 0) return
  let changed = false
  for (const log of batch) {
    if (upsertTraceFromSse(log)) changed = true
  }
  if (!changed) return
  // 整批只排一次序、只触发一次渲染（原先在 recalcTrace 内每更新一个 trace
  // 就对全量数组 sort 一次，一批 M 个 trace 就是 M 次 O(n log n)）
  sortTracesByTime()
  triggerRef(traces)
}

/** 按最新时间倒序排 traces（原地排序，调用方负责触发渲染） */
function sortTracesByTime() {
  traces.value.sort((a, b) => {
    const ta = a.endTime || a.startTime || ''
    const tb = b.endTime || b.startTime || ''
    return tb.localeCompare(ta)
  })
}

function scheduleSseFlush() {
  if (sseFlushTimer) return
  sseFlushTimer = setTimeout(flushSseBuffer, 80)
}

// 入口模型列表（供下拉选择）
const entryModels = ref<CustomModel[]>([])
async function fetchEntryModels() {
  try {
    const res = await modelApi.list()
    entryModels.value = res.data
  } catch { /* 静默失败，下拉为空不影响使用 */ }
}

/**
 * 原始请求数据保存级别（系统配置 request_data_save_level）。
 * 用于判断一个已完成的 trace 是否应保留「查看原始请求」入口：
 * 后端只按级别决定是否落库，前端必须用同一规则才能与其保持一致。
 * 读取失败时按 info 兜底（即从不清除），避免误隐藏已保存的数据。
 */
const requestDataSaveLevel = ref<'info' | 'warn' | 'error' | 'none'>('info')
async function fetchRequestDataSaveLevel() {
  try {
    const res = await systemApi.getConfig()
    const level = res.data?.data?.request_data_save_level
    if (level === 'info' || level === 'warn' || level === 'error' || level === 'none') {
      requestDataSaveLevel.value = level
    }
  } catch { /* 静默失败，保持 info 兜底（不清除） */ }
}

/* ========== 使用历史图表 ========== */

// 月份导航：与后端统计口径一致，使用上海时区的年月（避免月初跨时区错位）
const initialMonth = shanghaiYearMonth()
const chartYear = ref(initialMonth.year)
const chartMonth = ref(initialMonth.month) // 1-12
const chartModelName = ref('')
const chartModelType = ref<'entry' | 'channel'>('entry')
const chartApiKeyId = ref<number | null>(null)
const usageChartData = ref<LogUsageChart | null>(null)
const chartLoading = ref(false)
/** 是否已经成功渲染过一次图表数据（用于区分「首次加载中」与「已有数据翻月刷新」） */
const chartHasRendered = ref(false)
/** 最近一次图表请求是否失败：失败不能被当成「当月无数据」 */
const chartError = ref(false)
const chartApiKeyOptions = ref<ApiKey[]>([])

/**
 * 图表请求序号：快速连续切换筛选（翻月/切类型/换下拉）时，
 * 只允许最后一次请求的结果落到图表上，避免旧响应覆盖新筛选的数据。
 */
let chartRequestSeq = 0

/** API Key 列表（供图表 Key 下拉） */
async function fetchChartApiKeys() {
  try {
    const res = await apikeyApi.list()
    chartApiKeyOptions.value = res.data
  } catch { /* 静默失败，下拉为空不影响图表 */ }
}

// 月份标签：跟随 i18n
const chartMonthLabel = computed(() =>
  t('log.chart.monthLabel', { year: chartYear.value, month: chartMonth.value })
)

/** 月份翻页：跨年时自动调整年份 */
function prevChartMonth() {
  if (chartMonth.value === 1) {
    chartYear.value -= 1
    chartMonth.value = 12
  } else {
    chartMonth.value -= 1
  }
}
function nextChartMonth() {
  if (chartMonth.value === 12) {
    chartYear.value += 1
    chartMonth.value = 1
  } else {
    chartMonth.value += 1
  }
}

/**
 * 加载图表数据。
 * @param silent 静默刷新（60s 定时器）：不显示加载态，避免周期性闪烁；
 *               用户主动切换筛选时始终显示加载态。
 */
async function loadUsageChart(silent = false) {
  const seq = ++chartRequestSeq
  if (!silent) chartLoading.value = true
  try {
    const res = await logApi.usageChart({
      year: chartYear.value,
      month: chartMonth.value,
      modelType: chartModelType.value,
      modelName: chartModelName.value || undefined,
      gatewayApiKeyId: chartApiKeyId.value ?? undefined,
    })
    // 过期响应（期间又切换过筛选）直接丢弃，防止旧数据覆盖新筛选结果
    if (seq !== chartRequestSeq) return
    usageChartData.value = res.data
    chartHasRendered.value = true
    chartError.value = false
  } catch (e) {
    console.warn('Failed to load usage chart:', e)
    if (seq === chartRequestSeq) {
      chartError.value = true
      // 静默轮询失败保留上一张图（内容仍是同一筛选条件，只是可能过期）；
      // 用户切换月份/筛选失败则必须清掉旧图，否则会把上个月的数据当成新月份。
      if (!silent) usageChartData.value = null
    }
  } finally {
    if (seq === chartRequestSeq) chartLoading.value = false
  }
}

/** 手动重试图表（用于首屏失败后的恢复入口） */
function reloadChart() {
  loadUsageChart()
}

/* --- SVG 几何常量 --- */
const CHART_SVG_WIDTH = 800
const CHART_SVG_HEIGHT = 280
const CHART_PLOT_LEFT = 60
const CHART_PLOT_RIGHT = CHART_SVG_WIDTH - 16
const CHART_PLOT_TOP = 20
const CHART_PLOT_BOTTOM = CHART_SVG_HEIGHT - 40
const CHART_PLOT_WIDTH = CHART_PLOT_RIGHT - CHART_PLOT_LEFT
const CHART_PLOT_HEIGHT = CHART_PLOT_BOTTOM - CHART_PLOT_TOP
const CHART_BAR_WIDTH = 14

/**
 * 固定 9 色调色板（与后端按月总用量降序对应：TopN 模型固定拿主色，保证视觉稳定）。
 * <p>
 * 色系选择要点：
 * <ul>
 *   <li>深色主题下需保证足够亮度，避开低饱和/低明度的"浊色"，否则柱体在背景上几乎不可见。</li>
 *   <li>色相分布均匀，相邻槽位颜色对比足够，避免堆叠时产生混淆。</li>
 *   <li>保持中明度（55-70%），兼顾浅色主题下的可读性。</li>
 * </ul>
 */
const CHART_COLOR_PALETTE = [
  '#5b9bd5', // sky blue
  '#c98a5a', // sienna / amber
  '#7ab55c', // sage green
  '#d87093', // rose pink
  '#4ec5b9', // cyan-teal
  '#9b86cc', // light purple
  '#e57373', // coral red
  '#c5b358', // mustard / gold
  '#7986cb', // indigo
]

/**
 * 模型 → 色板下标 的查找表。
 * 原先 modelColor() 每次调用都做 models.indexOf(model)，而它在 chartBars 的
 * days.map(models.forEach()) 内层被调用，整体退化为 O(天数 × 模型数²)（实测 400 个
 * 模型时单次重算约 12ms）。预建一次 Map 后查表为 O(1)。
 */
const modelColorIndex = computed(() => {
  const map = new Map<string, number>()
  usageChartData.value?.models.forEach((m, i) => map.set(m, i))
  return map
})

function modelColor(model: string): string {
  if (model === '请求失败') return '#e57373'
  const idx = modelColorIndex.value.get(model) ?? 0
  return CHART_COLOR_PALETTE[idx % CHART_COLOR_PALETTE.length]
}

/**
 * Y 轴 5 个等距刻度（0/25/50/75/100%）。
 * 顶端 = 当月最大单日总量（maxValue）：让"历史用量最多"的那根柱恰好占满图表高度（100%），
 * 其余柱子按同一比例相对它缩放；无数据时仍显示 5 条网格线让图表骨架可见。
 */
const chartYAxis = computed<{ value: number; y: number }[]>(() => {
  if (!usageChartData.value || usageChartData.value.maxValue === 0) {
    // 无数据时显示 0-4 共 5 条网格线，让图表框架依然可见
    return [0, 1, 2, 3, 4].map(i => ({
      value: i,
      y: CHART_PLOT_BOTTOM - (i / 4) * CHART_PLOT_HEIGHT,
    }))
  }
  const max = usageChartData.value.maxValue
  return [0, 1, 2, 3, 4].map(i => ({
    value: (i * max) / 4,
    y: CHART_PLOT_BOTTOM - (i / 4) * CHART_PLOT_HEIGHT,
  }))
})

/** 每天的堆叠柱信息（含每个模型段的几何信息）。 */
const chartBars = computed(() => {
  if (!usageChartData.value) return []
  const { days, models, tokenValues } = usageChartData.value
  if (days.length === 0) return []
  const slotWidth = CHART_PLOT_WIDTH / days.length
  const top = chartYAxis.value[4]?.value ?? 0
  return days.map((date, dayIdx) => {
    const slotX = CHART_PLOT_LEFT + dayIdx * slotWidth
    const barX = slotX + (slotWidth - CHART_BAR_WIDTH) / 2
    const segments: { model: string; y: number; h: number; color: string; value: number }[] = []
    let stackY = CHART_PLOT_BOTTOM
    let totalValue = 0
    for (const model of models) {
      const value = tokenValues[model]?.[dayIdx] ?? 0
      if (value === 0) continue
      const h = top > 0 ? (value / top) * CHART_PLOT_HEIGHT : 0
      stackY -= h
      segments.push({ model, y: stackY, h, color: modelColor(model), value })
      totalValue += value
    }
    return { date, dayIdx, x: barX, slotX, slotWidth, segments, totalValue }
  })
})

/** X 轴标签：每两天一个 + 末日，确保不重叠。 */
const chartXLabels = computed<{ date: string; cx: number; short: string }[]>(() => {
  if (!usageChartData.value || usageChartData.value.days.length === 0) return []
  const days = usageChartData.value.days
  const slotWidth = CHART_PLOT_WIDTH / days.length
  const labels: { date: string; cx: number; short: string }[] = []
  for (let i = 0; i < days.length; i++) {
    if (i % 2 !== 0 && i !== days.length - 1) continue
    const slotX = CHART_PLOT_LEFT + i * slotWidth
    const cx = slotX + slotWidth / 2
    const parts = days[i].split('-')
    const short = parts.length === 3 ? `${parseInt(parts[1])}/${parseInt(parts[2])}` : days[i]
    labels.push({ date: days[i], cx, short })
  }
  return labels
})

/** 压缩数字显示（K / M）。 */
function formatCompactNumber(n: number): string {
  if (!isFinite(n) || n === 0) return '0'
  if (Math.abs(n) >= 1_000_000) return (n / 1_000_000).toFixed(1) + 'M'
  if (Math.abs(n) >= 1_000) return (n / 1_000).toFixed(1) + 'K'
  return Math.round(n).toString()
}

/* --- Tooltip --- */
const usageTooltip = reactive({
  visible: false,
  x: 0,
  y: 0,
  date: '',
  rows: [] as { model: string; color: string; tokens: number; requests: number }[],
  totalTokens: 0,
  totalRequests: 0,
})

/**
 * 上一次计算 tooltip 行所依据的数据与列。
 * 模板同时绑定了 mouseenter 与 mousemove，鼠标在同一根柱上移动会反复触发；
 * 行内容只取决于 (data, dayIdx)，故同一组合只需算一次。这里记录 data 对象引用
 * 而不只是日期：60s 静默刷新会替换 usageChartData，此时即使鼠标没动也必须重算，
 * 否则会一直显示刷新前的旧数值。
 */
let tooltipRowsFor: { data: LogUsageChart | null; dayIdx: number } | null = null

function onBarHover(bar: { date: string; segments: { model: string; color: string; value: number }[]; totalValue: number; dayIdx: number }, evt: MouseEvent) {
  const target = evt.currentTarget as Element
  const container = target.closest('.chart-wrapper') as HTMLElement | null
  if (!container) return
  const rect = container.getBoundingClientRect()
  // 限定 tooltip 在容器内（避免超出右侧）
  const x = Math.min(evt.clientX - rect.left + 12, rect.width - 240)
  const y = Math.min(evt.clientY - rect.top + 12, rect.height - 140)
  usageTooltip.x = Math.max(0, x)
  usageTooltip.y = Math.max(0, y)

  const data = usageChartData.value
  if (usageTooltip.visible && tooltipRowsFor && tooltipRowsFor.data === data && tooltipRowsFor.dayIdx === bar.dayIdx) {
    return // 同一列且数据未变：坐标已更新，行内容无需重算
  }
  tooltipRowsFor = { data, dayIdx: bar.dayIdx }

  usageTooltip.date = bar.date
  // 悬浮行覆盖当日所有"有 token 用量或有请求次数"的模型：
  // 柱段只包含 token>0 的模型，而渠道模式下失败 trace 的 token 为 0（无柱段），
  // 其请求次数仍需在 tooltip 中可见，因此这里从全量 models 构建而不是仅遍历柱段。
  const rows: typeof usageTooltip.rows = []
  let totalTokens = 0
  let totalRequests = 0
  if (data) {
    for (const model of data.models) {
      const tokens = data.tokenValues[model]?.[bar.dayIdx] ?? 0
      const requests = data.requestValues[model]?.[bar.dayIdx] ?? 0
      // 合计在单遍中累计，省掉原先两次独立的 reduce 遍历
      totalTokens += tokens
      totalRequests += requests
      if (tokens === 0 && requests === 0) continue
      // 必须复用 modelColor()（而非直接查色板）：它把 '请求失败' 特判为固定红色，
      // 直接查色板会让 tooltip 色块与柱体颜色不一致。modelColor 现已 O(1)。
      rows.push({ model, color: modelColor(model), tokens, requests })
    }
  }
  usageTooltip.rows = rows
  usageTooltip.totalTokens = totalTokens
  usageTooltip.totalRequests = totalRequests
  usageTooltip.visible = rows.length > 0
}

function hideUsageTooltip() {
  usageTooltip.visible = false
  // 清空记忆，避免下次进入同一列时被误判为"已算过"而跳过
  tooltipRowsFor = null
}

// 分页状态
const offset = ref(0)
const limit = 50
const hasMore = ref(true)
const total = ref(0)
/** 服务端是否已给出精确总数；冷计数在后台进行时首屏可能暂缺 total */
const totalKnown = ref(true)
const loadMoreTrigger = ref<HTMLElement | null>(null)
let observer: IntersectionObserver | null = null
/** 达到前端保留上限：停止继续翻页，提示用筛选缩小范围 */
const reachedTraceCap = computed(() => hasMore.value && traces.value.length >= MAX_TRACES)

const { visible, title, message, type, confirmClass, open, onConfirm } = useDialog()

/* ========== 原始请求查看对话框（按需加载） ========== */
const requestDialogVisible = ref(false)
const requestDialogTitle = ref('')
const requestDialogWidth = ref('720px')
const requestHeadersText = ref('')
const requestBodyText = ref('')
const requestDataExpired = ref(false)
const requestDataLoading = ref(false)

/** 打开原始请求查看对话框（通过 API 按需加载原始请求数据） */
async function openRequestView(traceId: string) {
  const trace = traceIndex.get(traceId)
  if (!trace) return
  const startLog = trace.logs.find(l => l.phase === 'start')
  if (!startLog) {
    requestDataExpired.value = true
    requestHeadersText.value = ''
    requestBodyText.value = ''
    requestDialogTitle.value = `原始请求 [${shortenId(traceId)}]`
    requestDialogVisible.value = true
    return
  }

  requestDataExpired.value = false
  requestDataLoading.value = true
  requestDialogTitle.value = `原始请求 [${shortenId(traceId)}]`
  requestHeadersText.value = ''
  requestBodyText.value = ''
  requestDialogVisible.value = true

  try {
    const res = await logApi.getRequestData(startLog.id)
    const data = res.data
    if (data.requestHeaders || data.requestBody) {
      requestHeadersText.value = data.requestHeaders ?? ''
      requestBodyText.value = data.requestBody ?? ''
    } else {
      // requestHeaders 和 requestBody 均为 null → 数据已被 TTL 清理
      requestDataExpired.value = true
    }
  } catch (e) {
    console.warn('Failed to load request data:', e)
    requestDataExpired.value = true
  } finally {
    requestDataLoading.value = false
  }
}

/** 下载请求体为 JSON 文件 */
function downloadRequestBody() {
  if (!requestBodyText.value) return
  try {
    // 尝试格式化为美观 JSON
    const formatted = JSON.stringify(JSON.parse(requestBodyText.value), null, 2)
    const blob = new Blob([formatted], { type: 'application/json' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `request-body-${Date.now()}.json`
    a.click()
    URL.revokeObjectURL(url)
  } catch {
    // 若非合法 JSON 则直接下载原始文本
    const blob = new Blob([requestBodyText.value], { type: 'text/plain' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `request-body-${Date.now()}.txt`
    a.click()
    URL.revokeObjectURL(url)
  }
}

/** 打开日志详情弹框，完整展示日志消息内容 */
function openLogDetail(group: LogGroup) {
  if (!group.logs.some(l => l.message)) return
  const first = group.logs[0]
  const parts: string[] = []
  parts.push(`阶段: ${first.phase}`)
  const modelParts: string[] = []
  if (first.channelName) modelParts.push(first.channelName)
  if (first.apiKeyName) modelParts.push(first.apiKeyName)
  if (first.channelModelName) modelParts.push(first.channelModelName)
  else if (first.modelName) modelParts.push(first.modelName)
  if (modelParts.length) parts.push(`路由: ${modelParts.join(' / ')}`)

  // 入站协议：说明客户端本次请求走的是哪种 API 协议。
  if (group.protocol) {
    parts.push(`${t('log.list.protocolLabel')}: ${protocolLabel(group.protocol)}`)
  }

  // 小组粘性来源：说明本次是命中了会话粘性成员，还是命中失败后回退。
  if (group.routeSource) {
    parts.push(`${t('log.list.routeLabel')}: ${routeSourceLabel(group.routeSource)}（${routeSourceTitle(group.routeSource)}）`)
  }

  // 构建完整消息内容
  let detailText = ''
  for (const log of group.logs) {
    if (log.message) {
      if (detailText) detailText += '\n---\n'
      detailText += log.message
    }
  }
  if (detailText) {
    parts.push('')
    parts.push(detailText)
  }

  // 显示耗时
  const durations = group.logs
    .filter(l => l.responseTimeMs != null && l.responseTimeMs > 0)
    .map(l => l.responseTimeMs)
  if (durations.length) {
    parts.push(`\n耗时: ${durations.map(d => d + 'ms').join(' / ')}`)
  }

  open({
    title: `请求详情 [${first.phase}]`,
    message: parts.join('\n'),
    type: 'alert',
    confirmClass: 'btn-primary',
  })
}

let eventSource: LogSseSubscription | null = null

function startSse() {
  stopSse()
  eventSource = subscribeLogStream({
    onLog: (log) => {
      sseBuffer.push(log)
      scheduleSseFlush()
    },
    onError: () => {
      sseConnected.value = false
    },
    onReconnecting: () => {
      sseConnected.value = false
      sseReconnecting.value = true
    },
    onReconnected: () => {
      sseConnected.value = true
      sseReconnecting.value = false
    },
  })
}

function stopSse() {
  sseConnected.value = false
  sseReconnecting.value = false
  eventSource?.close()
  eventSource = null
}

/** 判断 trace 是否还在进行中（尚未以成功/失败/中断终结） */
function isTraceInProgress(trace: LogTrace): boolean {
  return !trace.logs.some(l => l.phase === 'success' || l.phase === 'fail' || l.phase === 'interrupted')
}

/** SSE 推送日志的分组缓存条目（展示字段在构建时一次性预计算，模板只插值） */
interface LogGroup {
  key: string
  logs: RequestLog[]
  durationText: string
  timeText: string
  hasMessage: boolean
  /** 组内首个带粘性标记的 routeSource（同组连续行标记一致，取首个即可） */
  routeSource?: RouteSource
  /** 组内首个带协议标记的 protocol（只写在起始行，取首个非空值即可） */
  protocol?: ClientProtocol
}

/** 将日志插入已按 createdAt 排序的数组：绝大多数 SSE 日志按序到达，走末尾追加快路径 */
function insertLogSorted(logs: RequestLog[], log: RequestLog) {
  const last = logs[logs.length - 1]
  if (!last || last.createdAt <= log.createdAt) {
    logs.push(log)
    return
  }
  // 乱序到达时才做二分插入，避免每次 push 都整体 sort
  let lo = 0
  let hi = logs.length
  while (lo < hi) {
    const mid = (lo + hi) >> 1
    if (logs[mid].createdAt <= log.createdAt) lo = mid + 1
    else hi = mid
  }
  logs.splice(lo, 0, log)
}

/**
 * SSE 日志是否属于当前筛选视图（月份区间 + 入口模型 + 网关 Key）。
 * 日志列表与图表共用筛选器；此前 SSE 推送不校验筛选，会把其他模型/别的
 * 月份的日志混进当前列表，既造成数据错位又让列表无限膨胀。
 * 元数据缺失的行（如终态行)只在字段存在时校验，宁可宽一点也不要漏掉
 * 匹配 trace 的后续行——已存在 trace 的更新不经过此函数。
 */
function sseLogInCurrentView(log: RequestLog): boolean {
  const filters = getCurrentFilters()
  if (filters.modelName && log.modelName && log.modelName !== filters.modelName) return false
  if (filters.gatewayApiKeyId != null && log.gatewayApiKeyId != null && log.gatewayApiKeyId !== filters.gatewayApiKeyId) return false
  if (filters.startTime || filters.endTime) {
    const ts = new Date(log.createdAt).getTime()
    if (Number.isNaN(ts)) return false
    if (filters.startTime && ts < new Date(filters.startTime).getTime()) return false
    if (filters.endTime && ts > new Date(filters.endTime).getTime()) return false
  }
  return true
}

/**
 * 将 SSE 推送的单条日志合并到 traces 列表中（原地修改，由 flushSseBuffer 统一触发渲染）。
 * @returns 是否有内容变化（需要排序/重渲染）；被筛选丢弃或重复的日志返回 false
 */
function upsertTraceFromSse(log: RequestLog): boolean {
  // 收到任何数据都说明连接活跃，清除重连状态（即使日志被当前筛选过滤掉）
  sseConnected.value = true
  sseReconnecting.value = false
  let trace = traceIndex.get(log.traceId)
  if (trace) {
    // 防止已存在（SSE 重连后可能重复收到）
    if (trace.logs.some(l => l.id === log.id)) return false
    const wasInProgress = isTraceInProgress(trace)
    insertLogSorted(trace.logs, log)
    recalcTrace(trace)
    if (wasInProgress && !isTraceInProgress(trace)) {
      // 由进行中刚完成 → 自动折叠
      expandedTraces.value.delete(trace.traceId)
    } else if (isTraceInProgress(trace)) {
      // 仍进行中 → 展开
      expandedTraces.value.add(trace.traceId)
    }
  } else {
    // 新 trace 不属于当前筛选视图 → 直接丢弃，不污染列表
    if (!sseLogInCurrentView(log)) return false
    trace = {
      traceId: log.traceId,
      logs: [log],
      retryCount: 0,
      successCount: 0,
      failCount: 0,
      interruptedCount: 0,
      modelName: log.modelName || '',
      totalTimeMs: 0,
      hasRequestData: !!(log.requestHeaders || log.requestBody),
    }
    recalcTrace(trace)
    traces.value.unshift(trace)
    traceIndex.set(trace.traceId, trace)
    // 新推送的 trace 必然是进行中的，默认展开
    expandedTraces.value.add(trace.traceId)
    // 列表到顶后新日志顶替最旧的，保持 DOM 规模有界
    trimTracesToCap()
  }
  return true
}

/** 重新计算 trace 的统计摘要 */
function recalcTrace(trace: LogTrace) {
  trace.retryCount = trace.logs.filter(l => l.phase === 'retry').length
  trace.successCount = trace.logs.filter(l => l.phase === 'success').length
  trace.failCount = trace.logs.filter(l => l.phase === 'fail').length
  trace.interruptedCount = trace.logs.filter(l => l.phase === 'interrupted').length
  trace.totalTimeMs = trace.logs
    .filter(l => (l.phase === 'success' || l.phase === 'fail' || l.phase === 'interrupted') && l.responseTimeMs != null)
    .reduce((sum, l) => sum + (l.responseTimeMs || 0), 0)
  const first = trace.logs[0]
  const last = trace.logs[trace.logs.length - 1]
  trace.startTime = first?.createdAt
  trace.endTime = last?.createdAt
  trace.modelName = trace.logs.find(l => l.modelName)?.modelName || ''

  // 如果 trace 已结束，按当前保存级别判断后端是否保留了原始请求数据。
  // 规则与后端 flushPendingRequestData 保持一致：
  //   info  → 始终保留
  //   warn  → 仅出现过真实重试（retry 阶段）或最终失败才保留
  //   error → 仅最终失败才保留
  //   none  → 从不保留
  // 注意：熔断/400/媒体不支持等 skip 会递增 retryIndex，但不计入 retryCount，
  // 与后端 markRetryIfNeeded 的口径一致（skip 不算真实重试）。
  // SSE 推送的 start 行不含原始请求体（后端在终态才落库），因此这里必须在 trace
  // 结束时按级别把 hasRequestData 校正为 kept，否则实时刷新出的 trace 会一直不显示入口。
  if (!isTraceInProgress(trace)) {
    const level = requestDataSaveLevel.value
    const retried = trace.retryCount > 0
    // 中断与失败同属「未成功终结」，后端 flushPendingRequestData 也按同样口径保留数据
    const failed = trace.failCount > 0 || (trace.interruptedCount ?? 0) > 0
    const kept =
      level === 'info' ? true
      : level === 'none' ? false
      : level === 'error' ? failed
      : (retried || failed)
    trace.hasRequestData = kept
  }

  // 仅更新当前 trace 的分组缓存，避免全量重计算
  updateTraceGroups(trace)
  trace.displayTime = formatLocalDateTime(trace.startTime)
  // 全量排序与渲染触发已移至 flushSseBuffer：一批 SSE 只排一次、只渲染一次
}

/** 列表接口返回的 trace：补全前端预计算字段（分组缓存 + 展示时间） */
function hydrateTrace(trace: LogTrace) {
  updateTraceGroups(trace)
  trace.displayTime = formatLocalDateTime(trace.startTime)
}

/* ========== 工具函数 ========== */

/** 获取日志条目的模型标识（channelName/apiKeyName/channelModelName 或 modelName） */
function getModelKey(log: RequestLog): string {
  if (log.channelName && log.channelModelName) {
    if (log.apiKeyName) return `${log.channelName}/${log.apiKeyName}/${log.channelModelName}`
    return `${log.channelName}/${log.channelModelName}`
  }
  return log.modelName || '-'
}

/**
 * 将 trace 的 logs 按连续相同 phase+model 分组，用于合并显示重试。
 * 展示文本（耗时、时间、是否可点详情）在这里一次性预计算挂到 group 上，
 * 避免模板每行每次渲染都重复 filter/map/日期格式化。
 */
function groupLogs(logs: RequestLog[]): LogGroup[] {
  const groups: LogGroup[] = []
  for (const log of logs) {
    const key = `${log.phase}::${getModelKey(log)}`
    const last = groups[groups.length - 1]
    if (last && last.key === key) {
      last.logs.push(log)
    } else {
      groups.push({ key, logs: [log], durationText: '', timeText: '', hasMessage: false })
    }
  }
  for (const g of groups) {
    g.durationText = computeDurationText(g.logs)
    g.timeText = formatLocalFullTime(g.logs[g.logs.length - 1].createdAt)
    g.hasMessage = g.logs.some(l => l.message)
    // 粘性标记取组内首个非空值：合并行属于同一候选，标记一致。
    g.routeSource = g.logs.find(l => l.routeSource)?.routeSource ?? undefined
    // 协议标记同样取首个非空值（只写在 trace 起始行）。
    g.protocol = g.logs.find(l => l.protocol)?.protocol ?? undefined
  }
  return groups
}

/** 粘性标记的展示文案（无标记返回空串，模板据 falsy 隐藏徽章）。 */
function routeSourceLabel(source?: RouteSource): string {
  if (source === 'sticky') return t('log.list.routeSticky')
  if (source === 'sticky_fallback') return t('log.list.routeStickyFallback')
  return ''
}

function routeSourceBadgeClass(group: LogGroup): string {
  const base = 'route-source-badge--' + group.routeSource
  // 徽章配色跟随行的最终状态：候选已以「跳过」终结时追加 --skip 修饰类降为灰色，
  // 避免已终结的跳过行仍用绿/黄强调色误导为「正在回退」。
  return group.logs[0].phase === 'skip' ? `${base} route-source-badge--skip` : base
}

/** 粘性标记的悬浮说明。 */
function routeSourceTitle(source?: RouteSource): string {
  if (source === 'sticky') return t('log.list.routeStickyTitle')
  if (source === 'sticky_fallback') return t('log.list.routeStickyFallbackTitle')
  return ''
}

/** 协议 slug → 展示文案（未知值原样回退显示，保证新协议不消失）。 */
const PROTOCOL_LABEL_KEYS: Record<string, string> = {
  'openai-chat': 'log.list.protocolOpenaiChat',
  'anthropic-messages': 'log.list.protocolAnthropicMessages',
  'openai-responses': 'log.list.protocolOpenaiResponses',
  'embeddings': 'log.list.protocolEmbeddings',
}

function protocolLabel(protocol: ClientProtocol): string {
  const key = PROTOCOL_LABEL_KEYS[protocol]
  return key ? t(key) : protocol
}

/** 协议徽章的悬浮说明。 */
function protocolTitle(protocol: ClientProtocol): string {
  return t('log.list.protocolTitle', { protocol: protocolLabel(protocol) })
}

/**
 * 获取 group 的耗时展示文本。
 * 后端会在 retry 失败时记录本次尝试的耗时、在 success/fail 时记录最后一次的耗时，
 * 因此一个 group 内可能有 1..N 个耗时值：单一 phase 行展示 1 个，合并的 (xN) retry 行展示 N 个，
 * 用 " / " 拼接以体现"每次真实模型请求的用时"。
 * 无耗时数据时返回空字符串（模板中可直接 {{ }} 插值，无需额外 v-if 判断）。
 */
function computeDurationText(logs: RequestLog[]): string {
  const durations = logs
    .filter(l => l.responseTimeMs != null && l.responseTimeMs > 0)
    .map(l => l.responseTimeMs as number)
  if (durations.length === 0) return ''
  return ' · ' + durations.map(d => d + 'ms').join(' / ')
}

/**
 * 每个 trace 的分组结果缓存，仅更新变更的 trace，避免全量重计算。
 * 普通 Map（非响应式）：分组只随 traces 一起变化，渲染由 traces 的 triggerRef /
 * 展开态 ref 触发，模板读取它不产生依赖追踪，省掉每字段 Proxy 开销。
 */
const groupedTraceLogs = new Map<string, LogGroup[]>()

function updateTraceGroups(trace: LogTrace) {
  groupedTraceLogs.set(trace.traceId, groupLogs(trace.logs))
}

function shortenId(id: string) {
  if (!id) return '-'
  return id.length > 16 ? id.substring(0, 8) + '...' : id
}

function toggleTrace(id: string) {
  if (expandedTraces.value.has(id)) {
    expandedTraces.value.delete(id)
  } else {
    expandedTraces.value.add(id)
  }
}

// 语言切换时列表行的 t() 文案必须更新：行块的 v-memo 依赖含 localeStore.locale，
// 这里显式 triggerRef 确保渲染作用域感知变化，跳过 memo 的行也会随语言切换重渲染。
watch(() => localeStore.locale, () => triggerRef(traces))

/**
 * 从图表状态派生日志列表的过滤条件。
 * <p>
 * 设计要点：日志列表与图表共用同一组筛选器（chartYear / chartMonth / chartModelName / chartApiKeyId），
 * 保证"看哪个时间段的图表 / 哪些模型的用量"与"看哪些日志"始终一致。月份翻页/模型/Key 一变，
 * 日志列表立即按新条件重拉，无需用户额外点击。
 * </p>
 */
function getCurrentFilters(): import('@/api/log').LogFilters {
  const filters: import('@/api/log').LogFilters = {}
  if (chartModelName.value.trim()) filters.modelName = chartModelName.value.trim()
  if (chartApiKeyId.value != null) filters.gatewayApiKeyId = chartApiKeyId.value
  // 月份 → 半开区间 [since, until)：上海时区本月 1 日 00:00 → 次月 1 日 00:00。
  // 必须与使用历史图表的月份窗口完全一致，否则两者会给出不同的统计结果。
  const range = shanghaiMonthRange(chartYear.value, chartMonth.value)
  filters.startTime = range.start
  filters.endTime = range.end
  return filters
}

/**
 * 列表请求序号 + 取消句柄：
 * 翻月/换筛选会立刻重新拉第一页，如果上一页请求还在路上（大库上可能几秒），
 * 它的响应可能后到并覆盖新筛选的数据。这里用序号丢弃过期响应，
 * 并用 AbortController 直接取消旧请求，避免服务端白白跑完一次大查询。
 */
let logsRequestSeq = 0
let logsAbort: AbortController | null = null

async function loadLogs() {
  const seq = ++logsRequestSeq
  logsAbort?.abort()
  const controller = new AbortController()
  logsAbort = controller
  loading.value = true
  loadMoreError.value = false
  offset.value = 0
  hasMore.value = true
  try {
    const filters = getCurrentFilters()
    const res = await logApi.list(0, limit, filters, controller.signal)
    if (seq !== logsRequestSeq) return
    const list = res.data.data
    for (const t of list) {
      hydrateTrace(t)
    }
    setTraceList(list)
    total.value = res.data.total
    totalKnown.value = res.data.totalKnown !== false
    hasMore.value = res.data.hasMore
    offset.value = list.length
    // 初始加载时，进行中的 trace 默认展开
    for (const t of list) {
      if (isTraceInProgress(t)) {
        expandedTraces.value.add(t.traceId)
      }
    }
  } catch (e: any) {
    // 主动取消不是错误，也不该弹窗
    if (seq !== logsRequestSeq || e?.code === 'ERR_CANCELED' || e?.name === 'CanceledError') return
    open({ title: t('error.loadFailed'), message: e.message })
  } finally {
    if (seq === logsRequestSeq) loading.value = false
  }
}

async function loadMoreLogs() {
  if (loading.value || loadingMore.value || !hasMore.value) return
  // 达到前端保留上限后不再翻页（后端深翻页成本线性增长，DOM 也会失控）
  if (traces.value.length >= MAX_TRACES) return
  // 记录发起时的筛选序号：翻月/换筛选期间旧分页请求的结果必须丢弃，
  // 否则会把上一筛选的下一页数据追加到新列表里。
  const seq = logsRequestSeq
  loadingMore.value = true
  loadMoreError.value = false
  try {
    const filters = getCurrentFilters()
    const res = await logApi.list(offset.value, limit, filters)
    if (seq !== logsRequestSeq) return
    const newTraces = res.data.data
    // 避免重复添加（SSE 可能已提前插入相同 trace）：走 O(1) 索引，不再全量建 Set
    const uniqueNewTraces = newTraces.filter(t => !traceIndex.has(t.traceId))
    for (const t of uniqueNewTraces) {
      traceIndex.set(t.traceId, t)
      hydrateTrace(t)
    }
    // shallowRef 原地 push 不会自动触发渲染，需手动 triggerRef
    traces.value.push(...uniqueNewTraces)
    trimTracesToCap()
    triggerRef(traces)
    hasMore.value = res.data.hasMore
    total.value = res.data.total
    totalKnown.value = res.data.totalKnown !== false
    // offset 按 backend 返回总数递增（与后端分页语义对齐）
    offset.value += newTraces.length
  } catch (e) {
    // 分页失败不再静默：记录失败态，页面显示重试入口（原先只 console.warn，
    // 无限滚动会停在「滚动加载更多」却永远不再发起请求）
    console.warn('Failed to load more logs:', e)
    if (seq === logsRequestSeq) loadMoreError.value = true
  } finally {
    loadingMore.value = false
  }
}

/** 加载更多失败后的手动重试 */
function retryLoadMore() {
  loadMoreError.value = false
  loadMoreLogs()
}

/**
 * 模型类型切换时仅重载图表（modelType 不属于日志列表过滤条件，不影响列表）。
 * 注意：必须用箭头函数包裹，否则 Vue 会把新值作为第一个参数传给
 * loadUsageChart 的 silent 参数，导致切换时静默加载（不显示加载态）。
 */
watch(chartModelType, () => loadUsageChart())

/**
 * 图表筛选状态变化时，图表与日志列表一起按新条件重拉。
 * 监听来源：月份翻页、All Models / All Keys 下拉。
 *
 * 注意：这里必须同步触发 loadUsageChart。此前只调用 loadLogs()，而日志列表请求
 * 通常远快于图表聚合查询，导致翻月/换筛选后表现为"列表先刷新、图表不动"，
 * 只能等自动刷新定时器才会更新（期间图表与筛选条件不一致）。
 */
watch(
  [chartYear, chartMonth, chartModelName, chartApiKeyId],
  () => {
    // 翻月/换过滤时丢弃已展开状态，避免残留 trace id 跨过滤误命中
    expandedTraces.value.clear()
    loadUsageChart()
    loadLogs()
  }
)

/** 日志列表当前应用的过滤条件简述（仅展示用，真实值在 getCurrentFilters 中读取） */
const logFilterSummary = computed(() => {
  const parts: string[] = []
  parts.push(`${chartYear.value}-${String(chartMonth.value).padStart(2, '0')}`)
  if (chartModelName.value) parts.push(chartModelName.value)
  if (chartApiKeyId.value != null) {
    const key = chartApiKeyOptions.value.find(k => k.id === chartApiKeyId.value)
    if (key) parts.push(key.keyName)
  }
  return `· ${parts.join(' · ')}`
})

onMounted(() => {
  fetchEntryModels()
  fetchChartApiKeys()
  fetchRequestDataSaveLevel()
  loadUsageChart()
  // 60s 静默自动刷新：历史图表不要求实时性，降低大库上的聚合压力；
  // 只在后台更新数据，不弹加载遮罩；页面不可见时跳过，回到前台后下个周期自然恢复
  chartRefreshTimer = setInterval(() => {
    if (!document.hidden) loadUsageChart(true)
  }, CHART_REFRESH_INTERVAL_MS)
  loadLogs()
  startSse()

  // 设置无限滚动观察器
  observer = new IntersectionObserver((entries) => {
    if (entries[0].isIntersecting && hasMore.value && !loadingMore.value) {
      loadMoreLogs()
    }
  }, { threshold: 0.1 })
})

// 哨兵元素位于 v-if="hasMore" 内，加载下一页/切筛选导致其销毁重建时，
// 必须重新 observe 新节点，否则无限滚动静默失效（原先只在 mount 后 setTimeout 绑定一次）
watch(loadMoreTrigger, (el, oldEl) => {
  if (!observer) return
  if (oldEl) observer.unobserve(oldEl)
  if (el) observer.observe(el)
})

onUnmounted(() => {
  if (chartRefreshTimer) clearInterval(chartRefreshTimer)
  if (sseFlushTimer) clearTimeout(sseFlushTimer)
  stopSse()
  observer?.disconnect()
})
</script>

<style scoped>
.log-page {
  min-width: 0;
}

/* 筛选摘要：从卡片标题行挪到卡片头部右侧，单独一行不再挤标题 */
.log-filter-summary {
  font-size: 12px;
  color: var(--text-muted);
  font-variant-numeric: tabular-nums;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  max-width: 52%;
  text-align: right;
}

.log-card {
  padding: 0;
}

.log-card > .card-header {
  padding: 15px 18px 13px;
  margin-bottom: 0;
}

.log-trace {
  cursor: pointer; border-bottom: 1px solid var(--border-color);
  transition: background 0.15s;
  /* 长列表滚动优化：屏外行跳过布局/绘制；auto 记住最近一次实际高度，滚动条不跳动 */
  content-visibility: auto;
  contain-intrinsic-size: auto 39px;
}
.log-trace:hover { background: var(--bg-hover); }
.trace-header {
  display: flex; align-items: center; gap: 12px; padding: 10px 12px; font-size: 13px;
}
.trace-id { font-family: 'SF Mono', 'Fira Code', monospace; font-size: 12px; color: var(--text-muted); min-width: 100px; }
.trace-model { flex: 0 0 auto; }
.model-tag {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  max-width: 180px;
  display: inline-block;
}
.trace-stats { display: flex; gap: 4px; flex: 1; }
.trace-time { font-size: 11px; color: var(--text-muted); white-space: nowrap; }
.trace-duration { font-size: 11px; color: var(--text-muted); font-family: monospace; }
.trace-toggle { color: var(--text-muted); font-size: 10px; }

.trace-detail {
  background: var(--bg-primary);
  border-bottom: 1px solid var(--border-color);
  border-left: 2px solid var(--border-color);
  margin-left: 20px;
  --indent-base: 12px;
  --indent-step: 16px;
  /* 缩进上限：链路层级过深时封顶，避免整行被推出可视区 */
  --indent-max: 96px;
  content-visibility: auto;
  contain-intrinsic-size: auto 120px;
}
.log-entry {
  padding: 8px 12px;
  border-bottom: 1px solid var(--border-color);
  font-family: 'SF Mono', 'Fira Code', 'Consolas', monospace;
  font-size: 12px;
  line-height: 1.6;
  display: flex;
  align-items: center;
  gap: 8px;
}
.log-entry:last-child { border-bottom: none; }
.log-entry-clickable { cursor: pointer; }
.log-entry-clickable:hover { background: var(--bg-hover); }
/* min-width: 0 允许该列收缩，长文本不会把行撑出容器、时间列不会被挤出可视区 */
.log-info { color: var(--text-secondary); flex: 1; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.log-time { color: var(--text-muted); font-size: 11px; white-space: nowrap; }
.log-message { color: var(--text-muted); font-size: 11px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 320px; flex-shrink: 1; }
.log-message-error { color: var(--accent-red); }
/* 中断与失败同为「未成功终结」，统一用红色 */
.log-message-interrupted { color: var(--accent-red); }
.reasoning-effort { color: var(--accent-purple); font-size: 11px; white-space: nowrap; margin-left: 2px; }
/* 入站协议徽章：跟随正文色系，弱于渠道信息，仅用于标注客户端协议 */
.protocol-badge {
  display: inline-flex;
  align-items: center;
  font-size: 10px;
  line-height: 1.5;
  padding: 0 6px;
  border-radius: 4px;
  white-space: nowrap;
  margin-left: 4px;
  vertical-align: middle;
  background: color-mix(in srgb, var(--accent-blue) 15%, transparent);
  color: var(--accent-blue);
}
/* 小组粘性来源徽章：命中（绿）与回退（黄）区分开，一眼看出为何没命中粘性成员。
   --skip 修饰类必须排在最后（同特异性靠后者胜出）：候选已以「跳过」终结时
   覆盖上面的强调色，与 skip 徽章同色（灰），把已终结状态降为低视觉优先级。 */
.route-source-badge {
  display: inline-flex;
  align-items: center;
  font-size: 10px;
  line-height: 1.5;
  padding: 0 6px;
  border-radius: 4px;
  white-space: nowrap;
  margin-left: 4px;
  vertical-align: middle;
}
.route-source-badge--sticky {
  background: color-mix(in srgb, var(--accent-green) 15%, transparent);
  color: var(--accent-green);
}
.route-source-badge--sticky_fallback {
  background: color-mix(in srgb, var(--accent-yellow) 18%, transparent);
  color: var(--accent-yellow);
}
.route-source-badge--skip {
  background: color-mix(in srgb, var(--text-muted) 20%, transparent);
  color: var(--text-muted);
}

.dialog-pre {
  margin: 0;
  padding: 12px;
  border: 1px solid var(--border-color);
  border-radius: 6px;
  font-size: 12px;
  line-height: 1.6;
  white-space: pre-wrap;
  word-break: break-all;
  max-height: 60vh;
  overflow-y: auto;
  color: var(--text-primary);
  font-family: 'SF Mono', 'Fira Code', 'Consolas', monospace;
}

/* ========== 原始请求查看器 ========== */
.request-viewer {
  display: flex;
  flex-direction: column;
  gap: 12px;
  max-height: 70vh;
  overflow-y: auto;
}
.request-section {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.request-section-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--text-secondary);
  padding: 4px 8px;
  border: 1px solid var(--border-color);
  border-radius: 4px;
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.btn-download-json {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 20px;
  height: 20px;
  border: none;
  background: transparent;
  color: var(--text-muted);
  cursor: pointer;
  border-radius: 3px;
  transition: background 0.15s, color 0.15s;
}
.btn-download-json:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.request-pre {
  margin: 0;
  overflow: auto;
  padding: 8px;
  border: 1px solid var(--border-color);
  border-radius: 6px;
}
.trace-view-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 8px;
  font-size: 11px;
  white-space: nowrap;
  flex-shrink: 0;
}

.request-loading {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 40px 20px;
  color: var(--text-muted);
  font-size: 13px;
}

.badge-sse {
  background: color-mix(in srgb, var(--accent-green) 20%, transparent);
  color: var(--accent-green);
  font-size: 11px;
  font-weight: 600;
  padding: 2px 8px;
  border-radius: 3px;
  margin-left: 8px;
  vertical-align: middle;
  animation: pulse-badge 2s ease-in-out infinite;
}
.badge-sse-connecting {
  background: color-mix(in srgb, var(--accent-yellow) 20%, transparent);
  color: var(--accent-yellow);
  font-size: 11px;
  font-weight: 600;
  padding: 2px 8px;
  border-radius: 3px;
  margin-left: 8px;
  vertical-align: middle;
  animation: pulse-badge 1s ease-in-out infinite;
}
@keyframes pulse-badge {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.6; }
}

/* ========== 移动端适配 ========== */
/* 旧的 .filter-bar / .filter-item / .form-input-sm 等样式已删除：日志列表改用图表筛选 */
.btn-ghost {
  background: transparent;
  border: 1px solid transparent;
  color: var(--text-muted);
  cursor: pointer;
  padding: 4px 10px;
  font-size: 12px;
  border-radius: 4px;
}
.btn-ghost:hover {
  background: var(--bg-hover);
  color: var(--text-primary);
}

@media (max-width: 768px) {
  .trace-header {
    gap: 8px;
    flex-wrap: wrap;
  }
  .model-tag {
    max-width: 120px;
  }
  .trace-detail {
    margin-left: 8px;
    --indent-base: 8px;
    --indent-step: 12px;
    /* 窄屏缩进上限更小：路由条数多时靠缩进叠加会超屏宽，右侧时间被推出可视区 */
    --indent-max: 48px;
  }
  .log-entry {
    padding: 6px 8px;
    gap: 6px;
    font-size: 11px;
  }
  /* 路由/重试较多时单行内容会远超屏宽：中间信息区改为横向滚动，
     左侧阶段徽章与右侧时间保持可见，避免行尾内容被 ellipsis 永久裁掉 */
  .log-info {
    min-width: 0;
    overflow-x: auto;
    overflow-y: hidden;
    text-overflow: clip;
    -webkit-overflow-scrolling: touch;
    overscroll-behavior-x: contain;
    scrollbar-width: none;
  }
  .log-info::-webkit-scrollbar {
    display: none;
  }
  .log-filter-summary {
    max-width: 100%;
    white-space: normal;
    text-align: left;
  }
  .log-card > .card-header {
    flex-wrap: wrap;
  }
}

@media (max-width: 480px) {
  .trace-header {
    gap: 4px;
  }
  .model-tag {
    max-width: 80px;
  }
  .log-entry {
    padding: 4px 6px;
    gap: 4px;
    font-size: 10px;
  }
}

.load-more {
  text-align: center;
  padding: 20px;
  color: var(--text-muted);
  font-size: 13px;
  border-top: 1px solid var(--border-color);
}

/* ========== 使用历史图表 ========== */
.usage-history-card {
  position: relative;
}
.usage-history-card .card-header {
  border-bottom: none;
  padding-bottom: 8px;
  margin-bottom: 4px;
  align-items: flex-start;
}
.card-subtitle {
  font-size: 12px;
  color: var(--text-muted);
  margin-top: 4px;
  font-weight: 400;
}
/* 图表右上角模型类型切换 */
.chart-model-type-switch {
  flex-shrink: 0;
}
.usage-history-controls {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.month-nav {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  border: 1px solid var(--border-color);
  border-radius: 6px;
  padding: 2px 4px;
}
.month-nav-btn {
  background: transparent;
  border: none;
  padding: 2px 6px;
  cursor: pointer;
  color: var(--text-secondary);
  border-radius: 4px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  transition: background 0.15s;
}
.month-nav-btn:hover:not(:disabled) {
  background: var(--bg-hover);
  color: var(--text-primary);
}
.month-nav-btn:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.month-nav-label {
  font-size: 13px;
  font-weight: 600;
  color: var(--text-primary);
  padding: 0 6px;
  min-width: 110px;
  text-align: center;
  font-variant-numeric: tabular-nums;
}
.chart-filter {
  min-width: 140px;
  max-width: 200px;
}

.usage-history-loading {
  text-align: center;
  padding: 60px 20px;
  color: var(--text-muted);
  font-size: 13px;
}
/* 图表空/加载状态覆盖层：叠加在图表 SVG 之上，不隐藏图表骨架 */
.chart-overlay {
  position: absolute;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--text-muted);
  font-size: 13px;
  pointer-events: none;
  z-index: 5;
}
/* 已有数据时的刷新遮罩：轻微压暗旧图，明确提示「正在加载新筛选的数据」 */
.chart-overlay-mask {
  background: color-mix(in srgb, var(--bg-secondary) 70%, transparent);
}
.chart-overlay-error {
  gap: 10px;
  pointer-events: auto;
}
.chart-retry-btn {
  font-size: 12px;
}
.chart-stale-badge {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 8px;
  border-radius: 3px;
  font-size: 11px;
  color: var(--accent-yellow);
  background: color-mix(in srgb, var(--accent-yellow) 16%, transparent);
  white-space: nowrap;
}
.chart-retry-link {
  border: none;
  background: transparent;
  padding: 0;
  color: var(--accent-blue);
  font-size: 11px;
  cursor: pointer;
  font-family: inherit;
}
.chart-retry-link:hover {
  text-decoration: underline;
}
.chart-wrapper {
  position: relative;
  margin-top: 8px;
}
.chart-svg {
  display: block;
  width: 100%;
  height: 280px;
  user-select: none;
}
.chart-grid-line {
  stroke: var(--border-color);
  stroke-width: 1;
  stroke-dasharray: 3 3;
  opacity: 0.6;
}
.chart-y-label,
.chart-x-label {
  fill: var(--text-muted);
  font-size: 11px;
  font-family: 'SF Mono', 'Fira Code', 'Consolas', monospace;
}
.chart-bar-seg {
  opacity: 0.5;
  transition: opacity 0.15s;
}
.chart-bar-seg:hover {
  opacity: 1;
}

.chart-legend {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 16px;
  padding: 12px 8px 4px;
  justify-content: center;
}
.chart-legend-item {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--text-secondary);
  max-width: 220px;
}
.chart-legend-swatch {
  width: 12px;
  height: 12px;
  border-radius: 2px;
  flex-shrink: 0;
  display: inline-block;
}
.chart-legend-name {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  font-family: 'SF Mono', 'Fira Code', monospace;
}

.chart-tooltip {
  position: absolute;
  pointer-events: none;
  background: var(--bg-primary);
  border: 1px solid var(--border-color);
  border-radius: 6px;
  padding: 8px 10px;
  min-width: 220px;
  max-width: 300px;
  box-shadow: 0 4px 12px rgba(0, 0, 0, 0.25);
  font-size: 12px;
  z-index: 10;
}
.chart-tooltip-date {
  font-weight: 600;
  color: var(--text-primary);
  margin-bottom: 6px;
  font-family: 'SF Mono', 'Fira Code', monospace;
  font-size: 11px;
}
.chart-tooltip-empty {
  color: var(--text-muted);
  font-style: italic;
}
.chart-tooltip-rows {
  display: flex;
  flex-direction: column;
  gap: 3px;
}
.chart-tooltip-row {
  display: grid;
  grid-template-columns: 12px minmax(0, 1fr) 52px 40px;
  align-items: center;
  gap: 6px;
}
.chart-tooltip-head {
  color: var(--text-muted);
  font-size: 11px;
  margin-bottom: 2px;
}
.chart-tooltip-row .chart-legend-swatch {
  width: 8px;
  height: 8px;
}
.chart-tooltip-model {
  color: var(--text-secondary);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.chart-tooltip-value {
  color: var(--text-primary);
  font-family: 'SF Mono', 'Fira Code', monospace;
  font-weight: 500;
  text-align: right;
}
.chart-tooltip-head .chart-tooltip-model,
.chart-tooltip-head .chart-tooltip-value {
  color: var(--text-muted);
  font-weight: 400;
}
.chart-tooltip-total-row {
  margin-top: 5px;
  padding-top: 6px;
  border-top: 1px solid var(--border-color);
}
.chart-tooltip-total-row .chart-tooltip-model,
.chart-tooltip-total-row .chart-tooltip-value {
  color: var(--text-primary);
  font-weight: 600;
}

@media (max-width: 768px) {
  .usage-history-card .card-header {
    flex-direction: column;
    align-items: flex-start;
  }
  .usage-history-controls {
    width: 100%;
  }
  .chart-filter {
    flex: 1;
    min-width: 0;
    max-width: none;
  }
  .month-nav-label {
    min-width: 90px;
    font-size: 12px;
  }
}
</style>
