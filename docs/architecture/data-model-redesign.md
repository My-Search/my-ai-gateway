# 请求日志数据模型重构（参考 new-api）

> 目标：彻底解决请求日志（尤其统计类查询）在百万级数据下的性能问题。
> 允许推翻旧 schema 与旧查询，旧库在启动迁移时自动重建并回填，接口响应结构保持不变。

## 1. 旧设计的问题

旧方案只有一张 `request_logs` 宽表，所有问题都由它派生：

| 问题 | 影响 |
| --- | --- |
| `request_headers` / `request_body` 内联在主表 | 主表行极宽（实测 54 万行 1.4GB），任何回表都是随机大 IO，只能靠大量覆盖索引绕过 |
| 一条请求（trace）拆成多行（start / 候选 start / skip / retry / success / fail / interrupted） | 日志列表要 `GROUP BY trace_id` 分页、`COUNT(DISTINCT trace_id)` 计数，只能写流式 walk + 回退 pager 的复杂逻辑 |
| `created_at` 是混合格式文本（`T` 分隔 / 空格分隔、带不带小数位） | `datetime()` 包裹列不可走索引，所有时间范围查询都要「裸日期粗界 + 精确过滤」两层谓词 |
| 统计全部实时扫描明细行 | Dashboard、使用历史、模型统计、渠道/密钥用量、24h 性能样本各自写一堆 `COUNT(DISTINCT)` / 窗口函数 / 覆盖索引大查询 |
| 统计维度冗余存名称，名称变更后历史口径分裂 | 渠道 / 模型改名后排行出现重复项 |
| 清理原始日志会同时丢掉历史统计 | 保留 7 天后月度使用历史图表直接缺数据 |

## 2. 新设计总览

参考 new-api 的 `logs` 表思路（窄表、整数时间戳、按查询形态建索引），结合本网关的
「一次请求 = 一个 trace = 多行阶段事件」模型，拆成四层：

```
                 ┌──────────────────────────────┐
   写入（每次请求） │  request_logs（窄事件表）      │  每条阶段事件一行，只放小字段
                 │  request_log_payloads（冷数据）│  原始请求头/体单独一张表，1:1 按 trace
                 │  request_traces（trace 汇总）  │  一次请求一行，日志列表与筛选只读它
                 └──────────────┬───────────────┘
                                │ 终态（success/fail/interrupted）与候选尝试时增量维护
                 ┌──────────────▼───────────────┐
   统计（只读小表） │  log_stats_daily / hourly     │  请求级多维立方体（扩展列存）
                 │  channel_stats_daily / hourly │  渠道尝试级立方体
                 └──────────────────────────────┘
```

设计要点：

1. **整数毫秒时间戳**：所有新表的时间列为 `INTEGER`（UTC epoch ms），彻底消除文本时间格式
   歧义，范围查询天然可走索引，聚合不再需要 `datetime()/strftime()` 包裹列。
2. **冷热分离**：原始请求头/体移入 `request_log_payloads`，主表每行只有几十字节；
   原始数据 TTL 清理只删 payload，不影响事件表与统计。
3. **trace 物化**：`request_traces` 一次请求一行（主键 `trace_id`），列表分页 =
   `ORDER BY ended_at DESC, trace_id DESC LIMIT ? OFFSET ?` 单表单索引扫描；
   计数 = `COUNT(*)`；筛选维度（入口模型 / 网关密钥 / 渠道密钥 / 时间）直接建组合索引。
4. **统计预聚合立方体**：写入终态时按 delta `INSERT ... ON CONFLICT DO UPDATE` 累加；
   所有统计查询变成对「天 × 维度」小表的 `SUM()`，耗时与明细数据量无关。
   原始日志被 TTL 清理后，历史统计仍然保留。
5. **可随时重建**：立方体与 `request_traces` 都可以从明细重算（迁移回填 / 修复工具）。

## 3. 表结构

### 3.1 `request_logs`（事件明细，窄表）

| 列 | 说明 |
| --- | --- |
| `id INTEGER PK` | 自增，保持与旧 API 的 `log.id` 语义一致 |
| `trace_id TEXT NOT NULL` | 请求链路 ID |
| `phase TEXT NOT NULL` | `start` / `skip` / `retry` / `success` / `fail` / `interrupted` |
| `status` / `message` | 阶段状态与可读文案 |
| `retry_index INTEGER` | 当前候选序号 |
| `model_name` / `channel_name` / `channel_model_name` | 入口模型 / 渠道 / 渠道模型 |
| `api_key_name` | 渠道 API Key 名称（注意不是网关 Key 名） |
| `gateway_api_key_id INTEGER` | 网关 API Key 主键 |
| `reasoning_effort` / `route_source` / `protocol` | 路由与协议标记 |
| `response_time_ms` / `first_byte_ms` | 耗时 |
| `prompt_tokens` / `completion_tokens` / `total_tokens` | 用量 |
| `created_at INTEGER NOT NULL` | UTC epoch ms |

索引：
- `idx_request_logs_trace(trace_id, created_at, id)` — 列表按 trace 批量取明细（按时间顺序）。
- `idx_request_logs_created(created_at)` — TTL 清理。
- `idx_logs_channel_phase_created(channel_name, phase, created_at, id, channel_model_name, first_byte_ms, completion_tokens, response_time_ms, prompt_tokens, total_tokens)` — 渠道详情页最近 30 样本 / 补算。
- `idx_logs_key_phase_created(gateway_api_key_id, phase, created_at, id, channel_model_name, ...)` — 密钥详情页最近 30 样本。
- `idx_logs_perf(phase, created_at, channel_name, channel_model_name, first_byte_ms, completion_tokens, response_time_ms)` — 24h 性能样本。

### 3.2 `request_log_payloads`（原始请求数据）

| 列 | 说明 |
| --- | --- |
| `trace_id TEXT PRIMARY KEY` | 一条 trace 一份原始请求（对应其 `start` 行） |
| `log_id INTEGER` | 对应 `request_logs.id`，`/logs/:logId/request-data` 直接查 |
| `created_at INTEGER NOT NULL` | 写入时刻（TTL 清理用） |
| `request_headers TEXT` / `request_body TEXT` | 原始请求头 / 请求体 |

索引：`idx_request_log_payloads_created(created_at)`。

### 3.3 `request_traces`（请求汇总，列表与统计的事实表）

| 列 | 说明 |
| --- | --- |
| `trace_id TEXT PRIMARY KEY` | 一次请求一行 |
| `started_at` / `ended_at INTEGER NOT NULL` | 首行 / 末行时间（UTC epoch ms） |
| `model_name` | 入口模型（来自 trace 起始行） |
| `gateway_api_key_id` / `api_key_name` | 网关 Key 主键 / 渠道 Key 名（成功行优先） |
| `channel_name` / `channel_model_name` | 成功落点渠道与渠道模型（未成功为空串） |
| `attempted INTEGER` | 是否至少尝试过一个带渠道模型的候选（渠道维度使用历史图用） |
| `protocol` / `reasoning_effort` / `route_source` | 标记字段 |
| `phase` / `status` | 终态：`pending` / `success` / `fail` / `interrupted` |
| `retry_count` / `skip_count` / `fail_count` | 各类阶段行计数 |
| `response_time_ms` / `first_byte_ms` | 终态耗时 |
| `prompt_tokens` / `completion_tokens` / `total_tokens` | 成功行用量 |
| `has_payload INTEGER` | 是否存在原始请求数据（列表 `hasRequestData` 直接读它） |

索引：
- `idx_traces_ended(ended_at, trace_id)` — 列表默认排序分页。
- `idx_traces_started(started_at)` — 时间范围计数 / 趋势 / 立方体补边。
- `idx_traces_model_ended(model_name, ended_at, trace_id)` / `idx_traces_key_ended(gateway_api_key_id, ended_at, trace_id)` / `idx_traces_apikey_ended(api_key_name, ended_at, trace_id)` — 带筛选的排序分页与计数（覆盖）。

### 3.4 `channel_attempts`（渠道尝试事实表）

路由过程明细（候选 `start` / `skip` / `retry`）按 `route_process_ttl_hours` 清理：默认留空时
跟随「原始请求数据」保留时长同步清理（普通 trace 按普通 TTL、重试/失败 trace 按重试/失败 TTL，
与 `request_log_payloads` 清理口径一致）；`0` 表示跟随日志保留天数；正整数按独立小时数清理。
清理时候选 `start` 行的尝试事实在同一事务内迁入本表，保证渠道尝试级统计（立方体重建、
首尾不足整点修正、仪表盘 `% 渠道模型` 趋势）的 `attempts` 口径不因清理而丢失。

| 列 | 说明 |
| --- | --- |
| `log_id INTEGER PRIMARY KEY` | 原 `request_logs.id`，幂等迁移（`INSERT OR IGNORE`） |
| `trace_id TEXT NOT NULL` | 请求链路 ID |
| `created_at INTEGER NOT NULL` | 原候选行时间（UTC epoch ms） |
| `channel_name` / `channel_model_name` | 渠道 / 渠道模型 |

- 索引：`idx_channel_attempts_created(created_at, channel_name, channel_model_name, trace_id)`、
  `idx_channel_attempts_trace(trace_id, channel_model_name)`。
- 与 `request_logs` 中未清理的候选 `start` 行按时间互斥（同一事务迁移并删除），统计查询
  两者取并集；本表随日志保留天数一并清理，不单独保留。

### 3.5 统计立方体

`log_stats_daily` / `log_stats_hourly`（请求级，粒度 = 入口模型 × 成功渠道 × 成功渠道模型 × 网关 Key × 渠道 Key）：

| 指标列 | 含义 |
| --- | --- |
| `requests` | 完成请求数（trace 数） |
| `success` / `fail` / `interrupted` | 成功 / 非成功（`requests - success`）/ 被中断 |
| `retry_traces` | 发生过 `retry` 的请求数 |
| `attempted` | 尝试过渠道候选的请求数（失败 trace 归入「请求失败」用） |
| `prompt_tokens` / `completion_tokens` / `total_tokens` | 成功请求 token 合计 |
| `ttfb_sum` / `ttfb_count` | 首字节耗时合计 / 有效样本数（成功且 >0） |
| `response_ms_sum` / `response_ms_count` | 响应耗时合计 / 样本数 |
| `speed_sum` / `speed_count` | 输出速度 `completion*1000/response_ms` 合计 / 样本数 |

- 主键：`(day | hour_bucket, model_name, channel_name, channel_model_name, gateway_api_key_id, api_key_name)`，
  `WITHOUT ROWID`。
- `day` 为上海日历日 `YYYY-MM-DD`（与全部后台展示口径一致）；`hour_bucket` 为 UTC 整点
  epoch 秒（任意时刻窗口用）。

`channel_stats_daily` / `channel_stats_hourly`（尝试级，粒度 = 渠道 × 渠道模型）：

| 指标列 | 含义 |
| --- | --- |
| `attempts` | 候选路由开始次数（对应 `phase='start'` 的候选行） |
| `success` | 成功次数 |
| tokens / ttfb / response_ms / speed | 成功行合计与样本数 |

## 4. 写入路径（增量维护）

- `WriteStart`：插入 `start` 行 → upsert `request_traces`（pending 初始状态）。
- 候选 `PhaseStart`：插入 `start` 行 → 更新 trace `attempted=1 / ended_at`，并给
  `channel_stats_*` 的 `attempts += 1`。
- `skip` / `retry`：插入行 → 更新 trace 计数与 `ended_at`。
- `success`：插入行 → 更新 trace 终态（渠道、token、耗时、`phase='success'`）→
  仅当此前不是终态时，对 `log_stats_*` 与 `channel_stats_*` 做一次 delta upsert。
- `fail` / `interrupted`：同上，记录非成功终态与 `interrupted` 标记。
- 原始请求数据落库：upsert `request_log_payloads`，并置 trace `has_payload=1`。

所有 upsert 均为幂等增量（以 trace 终态迁移做一次判断，避免重复计数）。

## 5. 查询映射（全部统计不再扫明细）

| 接口 | 数据来源 |
| --- | --- |
| `GET /logs` 列表 / 总数 | `request_traces` 单表分页 + 计数；明细 `request_logs WHERE trace_id IN (...)` |
| `GET /logs/:logId/request-data` | `request_log_payloads`（经 `request_logs.trace_id` 关联） |
| `GET /logs/usage-chart` | `log_stats_daily`（入口模型按 `SUM(success)/SUM(total_tokens)`；渠道模型按成功 `channel_model_name` 与 `attempted` 失败归并「请求失败」） |
| `GET /dashboard/stats` 总量 | `log_stats_hourly` 整点求和 + 首尾不足整点用 `request_traces` 修正 |
| Dashboard 排行 | 入口模型 / 网关 Key 读 `log_stats_*`；渠道 / 渠道模型读 `channel_stats_*` |
| Dashboard 趋势 / 迷你曲线 | ≤48h 用 `request_traces` 视图聚合；更长窗口用 `log_stats_hourly` |
| 入口模型列表统计 / 趋势 | `log_stats_daily` + `request_traces`（当日 10 分钟桶） |
| 渠道 / 密钥用量详情 | 累计与今日/本周/本月读立方体；「最近 30 条」均值读窄明细表覆盖索引 |
| 入口模型关联 24h 性能 | `request_logs` 窄表 + `idx_logs_perf` 覆盖索引 |
| 清理过期日志 | 删 `request_logs` / `request_traces` / `request_log_payloads` / `channel_attempts`，**保留统计立方体**；`route_process_ttl_hours` 留空（默认）跟随原始请求数据 TTL 同步清理、`0` 随日志保留天数、正整数按独立 TTL 清理，到期时只删路由过程明细，候选尝试先迁入 `channel_attempts`，统计不受影响 |

## 6. 迁移（v2.0.0，启动时自动执行，幂等）

`db.migrateLogSchemaV2` 在 `Migrate()` 末尾按「状态探测」运行：

1. 探测 `request_logs` 是否仍有 `request_headers` 列（旧结构）。
2. 事务内：旧表改名 → 建新表 → 复制事件行（文本时间按 UTC 解析为 epoch ms，
   保留原 id）→ `start` 行的请求头/体搬入 `request_log_payloads` →
   按 `trace_id` 聚合生成 `request_traces` → 删除旧表与旧索引 → 建新索引 →
   从 `request_traces` 重算 4 张统计立方体。
3. 新库：v1 迁移块照常执行（建旧结构），随后 v2 立即重建为空的新结构。

## 7. 前端

前端 UI 以 new-api 的设计语言重做（oklch 主题变量、浅/深色同源色板、圆角卡片、
紧凑表格与统一的状态徽章/统计卡），保留现有全部路由与 API 契约。