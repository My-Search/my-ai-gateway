-- ========================================
-- VERSION:v1.0.0
-- 初始版本 - 创建基础表结构
-- ========================================

-- 渠道表
CREATE TABLE IF NOT EXISTS channels (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT UNIQUE NOT NULL,
    channel_type TEXT NOT NULL DEFAULT 'openai',
    api_key TEXT DEFAULT '',
    base_url TEXT DEFAULT '',
    enabled INTEGER DEFAULT 1,
    sort_order INTEGER DEFAULT 0,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- 渠道模型表（渠道下的具体模型）
CREATE TABLE IF NOT EXISTS channel_models (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    channel_id INTEGER NOT NULL,
    model_name TEXT NOT NULL,
    display_name TEXT DEFAULT '',
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE,
    UNIQUE(channel_id, model_name)
);

-- 自定义/对外模型表
CREATE TABLE IF NOT EXISTS models (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    model_name TEXT UNIQUE NOT NULL,
    description TEXT DEFAULT '',
    strategy TEXT DEFAULT 'failover',
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- 模型与渠道模型关联表
CREATE TABLE IF NOT EXISTS model_channel_rels (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    model_id INTEGER NOT NULL,
    channel_model_id INTEGER NOT NULL,
    weight INTEGER DEFAULT 1,
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (model_id) REFERENCES models(id) ON DELETE CASCADE,
    FOREIGN KEY (channel_model_id) REFERENCES channel_models(id) ON DELETE CASCADE,
    UNIQUE(model_id, channel_model_id)
);

-- 熔断配置表
CREATE TABLE IF NOT EXISTS circuit_breaker_configs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    model_id INTEGER NOT NULL,
    retry_count INTEGER DEFAULT 3,
    circuit_break_duration INTEGER DEFAULT 60,
    circuit_break_scope TEXT DEFAULT 'model',
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (model_id) REFERENCES models(id) ON DELETE CASCADE,
    UNIQUE(model_id)
);

-- 熔断状态表（记录当前熔断状态）
CREATE TABLE IF NOT EXISTS circuit_breaker_states (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    channel_id INTEGER,
    channel_model_id INTEGER,
    is_open INTEGER DEFAULT 0,
    fail_count INTEGER DEFAULT 0,
    opened_at TIMESTAMP,
    expire_at TIMESTAMP,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- API密钥表（网关层面的API密钥）
CREATE TABLE IF NOT EXISTS api_keys (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    key_name TEXT NOT NULL,
    key_value TEXT NOT NULL UNIQUE,
    enabled INTEGER DEFAULT 1,
    last_used_at TIMESTAMP,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- 请求日志表
CREATE TABLE IF NOT EXISTS request_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    trace_id TEXT NOT NULL,
    api_key_name TEXT DEFAULT '',
    model_name TEXT DEFAULT '',
    channel_model_name TEXT DEFAULT '',
    channel_name TEXT DEFAULT '',
    phase TEXT NOT NULL,
    status TEXT DEFAULT 'pending',
    message TEXT DEFAULT '',
    response_time_ms INTEGER DEFAULT 0,
    first_byte_ms INTEGER,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- 数据库版本表
CREATE TABLE IF NOT EXISTS db_schema_version (
    version TEXT PRIMARY KEY,
    applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    description TEXT DEFAULT ''
);

-- ========================================
-- VERSION:v1.1.0
-- 添加索引优化查询性能
-- ========================================

CREATE INDEX IF NOT EXISTS idx_channel_models_channel_id ON channel_models(channel_id);
CREATE INDEX IF NOT EXISTS idx_model_channel_rels_model_id ON model_channel_rels(model_id);
CREATE INDEX IF NOT EXISTS idx_model_channel_rels_channel_model_id ON model_channel_rels(channel_model_id);
CREATE INDEX IF NOT EXISTS idx_request_logs_trace_id ON request_logs(trace_id);
CREATE INDEX IF NOT EXISTS idx_request_logs_created_at ON request_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_circuit_breaker_states_channel ON circuit_breaker_states(channel_id);
CREATE INDEX IF NOT EXISTS idx_circuit_breaker_states_model ON circuit_breaker_states(channel_model_id);

-- ========================================
-- VERSION:v1.2.0
-- 请求日志添加重试索引字段（用于缩进显示重试链路）
-- ========================================

ALTER TABLE request_logs ADD COLUMN retry_index INTEGER DEFAULT 0;

-- ========================================
-- VERSION:v1.3.0
-- 添加管理员配置表
-- ========================================

CREATE TABLE IF NOT EXISTS admin_config (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    config_key TEXT NOT NULL UNIQUE,
    config_value TEXT NOT NULL,
    description TEXT DEFAULT '',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- 初始化管理员账号配置（username 和 password 两条记录）
INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('username', '', '管理员用户名');
INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('password', '', '管理员密码(加密存储)');

-- ========================================
-- VERSION:v1.5.0
-- 模型关联渠道模型支持自定义排序
-- ========================================

-- 修改 model_channel_rels 表，添加 sort_order 字段（越小越优先）
ALTER TABLE model_channel_rels ADD COLUMN sort_order INTEGER DEFAULT 0;

-- 初始化现有关联的 sort_order 为创建时间的倒序（新创建的排前面）
-- 通过子查询更新：将现有数据按创建时间倒序排，然后设置 sort_order
-- 注意：SQLite 不支持 UPDATE ... ORDER BY，这里用临时方案：不处理历史数据，默认都是0，按创建时间正序（最旧的最小）

-- ========================================
-- VERSION:v1.4.0
-- 渠道支持多 API Key
-- ========================================

-- 删除旧表（如存在）
DROP TABLE IF EXISTS channel_api_keys;

-- 渠道 API Keys 表（一个渠道可以有多个 API Key）
CREATE TABLE IF NOT EXISTS channel_api_keys (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    channel_id INTEGER NOT NULL,
    key_name TEXT NOT NULL,
    api_key TEXT NOT NULL,
    enabled INTEGER DEFAULT 1,
    sort_order INTEGER DEFAULT 0,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE,
    UNIQUE(channel_id, key_name)
);

-- 修改 channels 表，移除旧的 api_key 字段（SQLite 不支持 DROP COLUMN，用其他方式）
-- 注意：SQLite 原生不支持 DROP COLUMN，但我们可以通过重建表来实现
-- 这里我们保留原字段但不使用它，新逻辑全部走 channel_api_keys 表

-- 修改 channel_models 表，添加关联到 channel_api_keys（SQLite 不支持 ALTER TABLE ADD CONSTRAINT）
ALTER TABLE channel_models ADD COLUMN channel_api_key_id INTEGER;

-- 修改熔断状态表，添加 channel_api_key_id 字段
ALTER TABLE circuit_breaker_states ADD COLUMN channel_api_key_id INTEGER;

-- 索引优化
CREATE INDEX IF NOT EXISTS idx_channel_api_keys_channel_id ON channel_api_keys(channel_id);
CREATE INDEX IF NOT EXISTS idx_channel_models_api_key ON channel_models(channel_api_key_id);
CREATE INDEX IF NOT EXISTS idx_circuit_breaker_states_api_key ON circuit_breaker_states(channel_api_key_id);

-- ========================================
-- VERSION:v1.6.0
-- 熔断层级重构为两级：渠道级（按 API Key）/ 模型级
-- ========================================

-- 1. 将熔断配置表中旧的 'apikey' 范围归一化为 'channel'
UPDATE circuit_breaker_configs SET circuit_break_scope = 'channel' WHERE circuit_break_scope = 'apikey';

-- 2. 将旧的 API Key 级熔断状态补充 channel_id（按 API Key 熔断的新语义需要 channel_id + channel_api_key_id）
UPDATE circuit_breaker_states
SET channel_id = (
    SELECT channel_id FROM channel_api_keys WHERE channel_api_keys.id = circuit_breaker_states.channel_api_key_id
)
WHERE channel_id IS NULL AND channel_api_key_id IS NOT NULL;

-- 3. 添加联合索引以加速新的两级熔断查询
CREATE INDEX IF NOT EXISTS idx_circuit_breaker_states_channel_key_model
    ON circuit_breaker_states(channel_id, channel_api_key_id, channel_model_id);

-- ========================================
-- VERSION:v1.7.0
-- 请求日志添加 token 用量字段，用于统计渠道/模型的 token 消耗
-- ========================================

ALTER TABLE request_logs ADD COLUMN prompt_tokens INTEGER DEFAULT 0;
ALTER TABLE request_logs ADD COLUMN completion_tokens INTEGER DEFAULT 0;
ALTER TABLE request_logs ADD COLUMN total_tokens INTEGER DEFAULT 0;

-- 为 token 统计查询添加索引
CREATE INDEX IF NOT EXISTS idx_request_logs_channel_name ON request_logs(channel_name);
CREATE INDEX IF NOT EXISTS idx_request_logs_channel_model ON request_logs(channel_model_name);

-- ========================================
-- VERSION:v1.8.0
-- API密钥添加分享码字段，用于生成不可预测的分享链接
-- ========================================

-- 添加分享码字段
ALTER TABLE api_keys ADD COLUMN share_code TEXT;

-- 为分享码添加唯一索引
CREATE UNIQUE INDEX IF NOT EXISTS idx_api_keys_share_code ON api_keys(share_code);

-- ========================================
-- VERSION:v1.9.0
-- API密钥添加分享开关字段，支持可撤销分享
-- ========================================

-- 添加分享开关字段（1=启用分享，0=关闭分享）
ALTER TABLE api_keys ADD COLUMN shared INTEGER DEFAULT 1;

-- 为历史数据设置默认值（已有记录的 shared 设为 0，需要手动开启）
UPDATE api_keys SET shared = 0 WHERE shared IS NULL;

-- ========================================
-- VERSION:v1.10.0
-- channel_models 添加 last_used_at 字段，支持 LRU 轮询（按模型最后的最后使用时间排序）
-- ========================================

-- ========================================
-- VERSION:v1.11.0
-- channel_models 添加 source 字段，区分手动添加 / API 获取的模型
-- ========================================

ALTER TABLE channel_models ADD COLUMN source TEXT DEFAULT 'manual';

-- 为历史数据设置默认值：手动创建的设为 'manual'，自动获取的这里不做覆盖
-- 新版本创建/加载时会正确设置 source 字段

-- ========================================
-- VERSION:v1.12.0
-- 修复请求日志 response_time_ms 默认值为 0 导致前端显示异常的问题
-- phase 为 start/retry/skip/reroute 的记录本无时间数据，不应显示响应时间
-- ========================================

-- 清除 phase 日志（非 success/fail 终结记录）中误存的 0 值，设为 NULL
-- 这些记录本无响应时间，SQLite 默认值 0 导致前端错误显示 "0ms"
UPDATE request_logs SET response_time_ms = NULL WHERE phase NOT IN ('success', 'fail') AND response_time_ms = 0;
-- 同时清理 success/fail 记录中可能误存的 0（真实响应时间至少 >0ms）
UPDATE request_logs SET response_time_ms = NULL WHERE phase IN ('success', 'fail') AND response_time_ms = 0;

-- ========================================
-- VERSION:v1.13.0
-- 模型关联支持「继承」模式：入口模型可继承另一个入口模型的关联
-- ========================================

-- rel_mode: 'self_add' (默认) | 'inherit'
--   self_add: 使用本模型在 model_channel_rels 中的自有关联
--   inherit: 关联列表实时映射自 inherit_from_model_id 所指向的源模型（只读）
ALTER TABLE models ADD COLUMN rel_mode TEXT DEFAULT 'self_add';

-- inherit_from_model_id: 仅在 rel_mode='inherit' 时有效，指向被继承的源入口模型
-- 注意：使用外键约束时 SQLite 会强制引用完整性，源模型被删除需由应用层处理（阻止删除）
ALTER TABLE models ADD COLUMN inherit_from_model_id INTEGER;

-- 为历史数据确保默认模式为 self_add
UPDATE models SET rel_mode = 'self_add' WHERE rel_mode IS NULL;

-- 为继承查询添加索引（按源模型查找继承者）
CREATE INDEX IF NOT EXISTS idx_models_inherit_from ON models(inherit_from_model_id);

-- ========================================
-- VERSION:v1.15.0
-- 模型关联支持默认 reasoning_effort（思考强度）
-- 每个关联的渠道模型可独立配置默认 reasoning_effort，
-- 如果请求中传了 reasoning_effort 则覆盖默认值
-- ========================================

ALTER TABLE model_channel_rels ADD COLUMN reasoning_effort TEXT;

-- ========================================
-- VERSION:v1.14.0
-- 系统配置：日志管理配置项（保留天数、定时清理开关）
-- ========================================

-- 日志保留天数（默认30天）
INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('log_retention_days', '7', '日志保留天数，超过此天数的日志将被自动清理');
-- 日志定时清理开关（1=开启，0=关闭）
INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('log_cleanup_enabled', '1', '日志定时清理开关，1=开启，0=关闭');

-- ========================================
-- VERSION:v1.16.0
-- 添加 (created_at, phase) 复合索引优化 Dashboard 统计查询性能
-- 所有 Dashboard 聚合查询均按 created_at 范围过滤 + phase 条件筛选，
-- 复合索引可大幅减少索引扫描范围
-- ========================================

CREATE INDEX IF NOT EXISTS idx_request_logs_created_at_phase ON request_logs(created_at, phase);

-- ========================================
-- VERSION:v1.17.0
-- 多模态规则表 + 渠道模型 input 类型字段
-- ========================================

-- 多模态规则表：通过正则匹配模型名称，自动标记模型支持的输入类型
CREATE TABLE IF NOT EXISTS multimodal_rules (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    pattern TEXT NOT NULL,
    append_type TEXT NOT NULL DEFAULT 'image',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- 渠道模型 input 类型字段：标记模型支持的输入模态，如 'text' / 'text,image'
ALTER TABLE channel_models ADD COLUMN input TEXT DEFAULT 'text';

-- ========================================
-- VERSION:v1.18.0
-- request_logs 新增 request_headers / request_body 字段，用于查看原始请求
-- ========================================

ALTER TABLE request_logs ADD COLUMN request_headers TEXT;
ALTER TABLE request_logs ADD COLUMN request_body TEXT;

-- ========================================
-- VERSION:v1.19.0
-- 入口模型添加多模态失效会话数字段（图片/视频/音频独立配置）
-- ========================================

ALTER TABLE models ADD COLUMN image_invalidate_count INTEGER DEFAULT 0;
ALTER TABLE models ADD COLUMN video_invalidate_count INTEGER DEFAULT 0;
ALTER TABLE models ADD COLUMN audio_invalidate_count INTEGER DEFAULT 0;

-- ========================================
-- VERSION:v1.20.0
-- 系统配置：原始请求数据保留时长（request_headers / request_body 的 TTL）
-- request_body_ttl_hours: 超过此小时数的原始请求数据将被定时清理（request_headers/body 置 NULL）
-- 0=跟随日志保留天数（日志删除时一并清理），>0 表示保留 N 小时后清理
-- ========================================

INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('request_body_ttl_hours', '4', '请求数据保留时长（小时），超过此时间的 request_headers/body 将被清理，0=跟随日志保留天数');

-- ========================================
-- VERSION:v1.21.0
-- request_logs 新增 gateway_api_key_id 字段（网关 API Key 主键）
-- 用途：让"使用历史"图表和"请求日志"按网关 API Key 过滤时，按 id 精确匹配，
--      避免网关 API Key 名称与渠道 API Key 名称同名时筛选错乱。
-- 历史数据该列为 NULL（无法回填网关 Key），过滤时不命中历史记录。
-- ========================================

ALTER TABLE request_logs ADD COLUMN gateway_api_key_id INTEGER;

-- 为按网关 Key 过滤的查询加索引（图表聚合 / 日志列表）
CREATE INDEX IF NOT EXISTS idx_request_logs_gateway_api_key_id ON request_logs(gateway_api_key_id);

-- ========================================
-- VERSION:v1.22.0
-- 系统配置：重试/失败请求数据保留时长（retry_fail_ttl_hours）
-- 普通请求数据保留时长为 request_body_ttl_hours（默认 4 小时）
-- 重试/失败请求数据保留时长为 retry_fail_ttl_hours（默认 空 = 跟随请求数据保留时长，0 = 跟随日志保留天数）
-- ========================================

INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('retry_fail_ttl_hours', '', '重试/失败请求数据保留时长（小时），超过此时间的失败/重试记录的 request_headers/body 将被清理，留空=跟随请求数据保留时长，0=跟随日志保留天数');

-- ========================================
-- VERSION:v1.23.0
-- 入口模型添加 hidden（隐藏）字段
-- hidden=1 表示该模型在获取模型列表时不可见，但通过模型ID仍可直接调用
-- 仅影响对外 API 的模型列表（/v1/models、分享接口），管理后台始终可见
-- ========================================

ALTER TABLE models ADD COLUMN hidden INTEGER DEFAULT 0;
UPDATE models SET hidden = 0 WHERE hidden IS NULL;
  
  
-- ========================================  
-- VERSION:v1.24.0  
-- Prompt ע  
-- ְ֧ģԶע system/user/assistant Ϣ  
-- ========================================  
  
CREATE TABLE IF NOT EXISTS prompt_injections (  
    id INTEGER PRIMARY KEY AUTOINCREMENT,  
    model_id INTEGER NOT NULL,  
    name TEXT NOT NULL DEFAULT '',  
    inject_role TEXT NOT NULL DEFAULT 'system',  
    inject_position TEXT NOT NULL DEFAULT 'prepend',  
    content TEXT NOT NULL DEFAULT '',  
    enabled INTEGER DEFAULT 1,  
    priority INTEGER DEFAULT 0,  
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,  
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,  
    FOREIGN KEY (model_id) REFERENCES models(id) ON DELETE CASCADE  
);  
  
CREATE INDEX IF NOT EXISTS idx_prompt_injections_model_id ON prompt_injections(model_id);

-- ========================================
-- VERSION:v1.25.0
-- 系统配置：渠道模型请求超时上下限（可配置）
-- 默认最小 20 秒，最大 60 秒，替代 LatencyTracker 中的硬编码常量
-- ========================================

INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('timeout_min_seconds', '20', '渠道模型请求最小超时时间（秒），自适应超时的下限，默认 20 秒');
INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('timeout_max_seconds', '60', '渠道模型请求最大超时时间（秒），自适应超时的上限，默认 60 秒');

-- ========================================
-- VERSION:v1.26.0
-- 系统配置：原始请求数据保存级别
-- info=全部保存, warn=仅重试/错误时保存, error=仅失败时保存, none=从不保存
-- ========================================

INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('request_data_save_level', 'info', '原始请求数据保存级别：info=全部保存，warn=重试/错误时保存，error=仅失败时保存，none=从不保存');

-- ========================================
-- VERSION:v1.27.0
-- 入口模型添加 force_override_reasoning_effort（强制覆盖思考强度）字段
-- force_override_reasoning_effort=1 时，忽略客户端请求中携带的 reasoning_effort，
-- 强制使用关联关系中配置的默认思考强度
-- ========================================

ALTER TABLE models ADD COLUMN force_override_reasoning_effort INTEGER DEFAULT 0;
UPDATE models SET force_override_reasoning_effort = 0 WHERE force_override_reasoning_effort IS NULL;

-- ========================================
-- VERSION:v1.28.0
-- 渠道模型自动刷新：channels 支持按渠道开关自动刷新模型
-- model_refresh_enabled=1 定时任务按系统配置间隔刷新（默认 30 分钟），0=不刷新
-- 刷新间隔在 admin_config 的 channel_model_refresh_interval_minutes 配置（默认 30 分钟）
-- ========================================

ALTER TABLE channels ADD COLUMN model_refresh_enabled INTEGER DEFAULT 1;
UPDATE channels SET model_refresh_enabled = 1 WHERE model_refresh_enabled IS NULL;

INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('channel_model_refresh_interval_minutes', '30', '渠道模型自动刷新间隔（分钟），默认 30 分钟');

-- ========================================
-- VERSION:v1.29.0
-- 请求日志新增首字节响应时间字段
-- first_byte_ms：从请求发出到收到首个响应字节的毫秒数（未收到响应字节时为 NULL）
-- "模型关联/渠道模型"列表的"首字节平均响应"基于该字段统计
-- ========================================

ALTER TABLE request_logs ADD COLUMN first_byte_ms INTEGER;

-- ========================================
-- VERSION:v1.30.0
-- 统计查询性能优化：新增覆盖索引
-- idx_request_logs_created_at_phase_trace：
--   覆盖 Dashboard 各类按时间范围 + phase 过滤的 trace 去重计数聚合
--   （COUNT(DISTINCT CASE WHEN phase=... THEN trace_id END)），纯索引扫描零回表
--   同时覆盖原 idx_request_logs_created_at 与 idx_request_logs_created_at_phase 的场景，后两者删除以降低写入放大
-- idx_request_logs_channel_phase：
--   覆盖渠道维度用量聚合（phase='success' + channel_name 过滤的 GROUP BY channel_model_name）
-- retry_fail_ttl_hours 语义变更：0 从"永久保留"改为"跟随日志保留天数"，
--   同步更新存量库中的配置描述（INSERT OR IGNORE 对已存在的行不会生效）
-- ========================================

CREATE INDEX IF NOT EXISTS idx_request_logs_created_at_phase_trace ON request_logs(created_at, phase, trace_id);
CREATE INDEX IF NOT EXISTS idx_request_logs_channel_phase ON request_logs(channel_name, phase);
DROP INDEX IF EXISTS idx_request_logs_created_at;
DROP INDEX IF EXISTS idx_request_logs_created_at_phase;

UPDATE admin_config SET description = '重试/失败请求数据保留时长（小时），超过此时间的失败/重试记录的 request_headers/body 将被清理，0=跟随日志保留天数' WHERE config_key = 'retry_fail_ttl_hours';

-- ========================================
-- VERSION:v1.31.0
-- 请求日志新增思考强度字段：请求开始记录客户端值，路由阶段记录实际值
-- ========================================
ALTER TABLE request_logs ADD COLUMN reasoning_effort TEXT;

-- ========================================
-- VERSION:v1.33.0
-- 渠道支持自定义请求头：channels 新增 custom_headers TEXT 字段（JSON 键值对）
-- ========================================
ALTER TABLE channels ADD COLUMN custom_headers TEXT;

-- ========================================
-- VERSION:v1.35.0
-- 界面合并展示：request_body_ttl_hours 与 retry_fail_ttl_hours 合并为一行双输入（普通 / 重试失败）。
-- 语义变更：request_body_ttl_hours 的 0 从"永久保留"改为"跟随日志保留天数"（日志删除时一并清理）；
--   retry_fail_ttl_hours：留空=跟随请求数据保留时长，0=跟随日志保留天数。
--   存量已保存的值保持不变，仅同步更新配置描述（INSERT OR IGNORE 对已存在的行不会生效）
-- ========================================
UPDATE admin_config SET description = '请求数据保留时长（小时），超过此时间的 request_headers/body 将被清理，0=跟随日志保留天数' WHERE config_key = 'request_body_ttl_hours';
UPDATE admin_config SET description = '重试/失败请求数据保留时长（小时），超过此时间的失败/重试记录的 request_headers/body 将被清理，留空=跟随请求数据保留时长，0=跟随日志保留天数' WHERE config_key = 'retry_fail_ttl_hours';

-- ========================================
-- VERSION:v1.36.0
-- 性能优化：为请求日志 trace 分页/分组极值查询新增 (trace_id, created_at) 复合索引。
--   request_logs 的"日志列表按 trace 分页""按 trace 分组取最新时间"等查询原先基于
--   idx_request_logs_trace_id(trace_id) 单列索引，GROUP BY trace_id 后仍需回表取
--   created_at 做 MAX/ORDER BY，数据量大时回表随机 IO 显著（每行一次 B-Tree 查找）。
--   复合索引使 MAX(created_at) / ORDER BY created_at 直接在索引内完成（覆盖索引，零回表）。
-- ========================================
CREATE INDEX IF NOT EXISTS idx_request_logs_trace_id_created_at ON request_logs(trace_id, created_at);

-- ========================================
-- VERSION:v1.37.0
-- 熔断探测信息展示：circuit_breaker_states 新增最近一次探测结果字段（供入口模型关联页气泡展示）。
--   last_probe_at：最近一次探测时间。熔断记录不会自动过期，探测失败会续期并写入；
--                  探测成功时记录即被删除，因此存续记录上的探测结果通常为失败信息。
--   last_probe_status：探测响应的 HTTP 状态码（连接失败/超时等无响应时为 NULL）。
--   last_probe_detail：探测失败详情（响应体摘要或网络错误信息，原样展示）。
-- ========================================
ALTER TABLE circuit_breaker_states ADD COLUMN last_probe_at TIMESTAMP;
ALTER TABLE circuit_breaker_states ADD COLUMN last_probe_status INTEGER;
ALTER TABLE circuit_breaker_states ADD COLUMN last_probe_detail TEXT;

-- ========================================
-- VERSION:v1.38.0
-- 性能优化：新增 log_stats_hourly 预聚合表，用于 Dashboard 小时级统计查询，
-- 避免每次仪表盘加载都对 request_logs 执行 6~8 条全表范围聚合扫描。
-- ========================================
CREATE TABLE IF NOT EXISTS log_stats_hourly (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    hour_bucket TEXT NOT NULL,                -- 聚合小时桶 "yyyy-MM-ddTHH:00:00"（UTC）
    model_name TEXT NOT NULL DEFAULT '',
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT '',
    phase TEXT NOT NULL DEFAULT '',           -- 统计阶段：'start' / 'success'
    requests INTEGER NOT NULL DEFAULT 0,      -- 该桶该维度的 trace_id 去重计数
    first_byte_ms_sum REAL NOT NULL DEFAULT 0, -- first_byte_ms 总和（用于重新计算均值）
    first_byte_ms_count INTEGER NOT NULL DEFAULT 0, -- first_byte_ms 非空计数
    response_time_ms_sum REAL NOT NULL DEFAULT 0,  -- response_time_ms 总和（用于计算生成速度）
    completion_tokens_sum INTEGER NOT NULL DEFAULT 0, -- completion_tokens 总和
    total_tokens_sum INTEGER NOT NULL DEFAULT 0,      -- total_tokens 总和
    UNIQUE(hour_bucket, model_name, channel_name, channel_model_name, phase)
);

CREATE INDEX IF NOT EXISTS idx_log_stats_hourly_bucket ON log_stats_hourly(hour_bucket);

-- ========================================
-- VERSION:v1.39.0
-- 系统配置：原始请求数据保存级别新增 none（从不保存原始请求头/请求体）
-- v1.26.0 的种子行使用 INSERT OR IGNORE，已迁移的库不会重跑，故此处显式刷新描述文案
-- ========================================

UPDATE admin_config SET description = '原始请求数据保存级别：info=全部保存，warn=重试/错误时保存，error=仅失败时保存，none=从不保存' WHERE config_key = 'request_data_save_level';

-- ========================================
-- VERSION:v1.40.0
-- 性能优化：「使用历史」图表聚合查询改造 + 清理无用的 log_stats_hourly 预聚合表
--
-- 背景：该图表原先的谓词写作 datetime(created_at) >= datetime(?)，函数包裹列导致
--   SQLite 无法使用 created_at 索引，每次请求都退化为全表扫描（实测 600 万行下单月
--   视图约 6.6 秒），而前端每 15 秒静默轮询一次、翻月/切筛选又各触发一次。
--   查询已改为裸列范围比较（sargable），并新增下面的部分覆盖索引消除回表。
--
-- 索引设计：列顺序 created_at -> model_name -> phase -> total_tokens -> trace_id 使范围
--   扫描 + GROUP BY DATE(created_at), model_name + 聚合所需的列全部落在索引内，
--   产生 COVERING INDEX 计划，彻底消除回表（这是数据量大时的主要开销来源）。
--
--   部分索引条件必须是查询 WHERE 能"蕴含"的谓词，否则 SQLite 不会使用该索引。
--   这里刻意选 model_name IS NOT NULL AND model_name != ''（查询本身就有这一条），
--   而 NOT 选 phase='success' —— 虽然聚合只看 success 行，但 phase 仅出现在 CASE
--   内部而不在 WHERE 中，带 phase 条件的部分索引对本查询完全不可用；若把
--   phase='success' 提到 WHERE 里又会改变结果语义（只失败过的模型当前会产出一行
--   0 token / 0 请求，属刻意保留的 Java 对齐行为，不能被过滤掉）。
--
-- 注意：索引仅服务于入口模型查询。渠道模型模式通过 trace 子查询聚合，
--   仅靠谓词改造即可获得约 2 倍提升，额外加索引会显著加重写入放大，故不添加。
--
-- 清理：log_stats_hourly 由 v1.38.0 引入，曾计划供 Dashboard 小时级统计使用，
--   但代码库中从无任何查询读取它（仅后台任务每小时写入），属于无效预聚合，
--   在此移除该表与对应后台任务，省掉每小时一次的全范围聚合扫描。
-- ========================================

DROP TABLE IF EXISTS log_stats_hourly;

CREATE INDEX IF NOT EXISTS idx_usage_entry
    ON request_logs(created_at, model_name, phase, total_tokens, trace_id)
    WHERE model_name IS NOT NULL AND model_name != '';

-- 刷新查询规划器统计信息。缺省情况下从未执行过 ANALYZE，sqlite_stat1 不存在，
-- 规划器只能按经验猜测索引代价，在数据量增长后容易误选索引或退化为全表扫描。
ANALYZE;

-- ========================================
-- VERSION:v1.41.0
-- 模型配置规则（多模态规则 + 上下文规则的合并）+ 渠道模型上下文长度
--
-- 背景：入口模型路由原先只按多模态规则（channel_models.input）跳过不支持媒体类型的
--   候选。现新增上下文维度：请求估算 token 超过 候选上下文窗口 + 5K 容差时跳过。
--
-- 规则模型：model_config_rules 一条规则 = 正则 + 输入模态 + 上下文大小，
--   两个字段都可选，留空表示不覆盖该维度。
--
-- 数据来源优先级（我们的规则始终优先于三方 API 数据）：
--   channel_models.input          = 上传模态基线 + 规则追加（去重）
--   channel_models.context_length = 规则匹配值 > 上传上下文 > NULL（未知，不做过滤）
--
-- 模态/上下文基线来自 models.dev 数据文件的本地缓存（model_config_rules 的
--   “上传”部分），由后台任务定时更新该文件，更新成功后触发一次重新应用。
--   文件路径在 admin_config 的 models_dev_file 中配置。
--
-- 迁移说明：多模态规则被合并进新表，历史规则原样搬过来（context_length 留空）。
--   旧表与旧 context_rules 表（若曾由开发版建过）一并清理。
-- ========================================

CREATE TABLE IF NOT EXISTS model_config_rules (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    pattern TEXT NOT NULL,
    append_type TEXT NOT NULL DEFAULT '',
    context_length INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

INSERT OR IGNORE INTO model_config_rules (pattern, append_type, context_length, created_at, updated_at)
    SELECT pattern, append_type, 0, created_at, updated_at FROM multimodal_rules;

ALTER TABLE channel_models ADD COLUMN context_length INTEGER;

DROP TABLE IF EXISTS context_rules;
DROP TABLE IF EXISTS model_context_catalog;

INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('models_dev_enabled', '1', '是否启用 models.dev 数据文件缓存（1=启用，0=关闭）');
INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('models_dev_file', 'data/models.json', 'models.dev 数据文件的本地缓存路径（models.json / api.json），仅读取本地文件');
INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('models_dev_source_url', 'https://models.dev/models.json', '用于更新本地缓存文件的下载地址（定时拉取写入 models_dev_file）');
INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES ('models_dev_refresh_interval_minutes', '30', 'models.dev 数据文件更新间隔（分钟），默认 30 分钟；更新成功后自动重新应用模型配置');

-- 合并后旧的独立多模态规则表不再使用
DROP TABLE IF EXISTS multimodal_rules;

-- ========================================
-- VERSION:v1.42.0
-- 熔断记录保存触发失败的入站协议（openai-chat / anthropic-messages /
--   openai-responses / embeddings），用于：
--   1) 恢复探测时按同一协议请求对应上游端点（从哪摔倒从哪站起来）；
--   2) 入口模型关联页熔断气泡按 API Key 展示各自命中的协议。
--   后续失败会覆盖为最近一次协议；历史记录为 NULL，探测回退为默认对话协议。
-- ========================================
ALTER TABLE circuit_breaker_states ADD COLUMN protocol TEXT;


-- ========================================
-- VERSION:v1.43.0
-- 模型小组（Model Group）：入口模型的关联目标除渠道模型外，还可选择「模型小组」。
--
-- 背景：能力相近、分布在不同渠道的同一类模型原先只能逐个关联到入口模型，
--   再由入口模型的单一策略（故障转移/随机/轮询）决定先后。小组把「同一能力的多个
--   渠道模型」聚合成一层子路由，拥有自己的路由方式（随机加权/轮询/故障转移），
--   从而把同一能力的请求分散到多个渠道，降低单渠道压力。
--
-- 关系模型：
--   model_group_rels     入口模型 -> 小组（与 model_channel_rels 共用同一
--                        sort_order 序号空间，路由时按 sort_order 合并成一条候选队列）
--   model_group_members  小组 -> 渠道模型（weight=组内路由权重，reasoning_effort=成员默认思考强度）
--
-- 会话粘性（model_groups.sticky=1）：对请求的消息前缀做一致性哈希，把同一会话稳定
--   映射到组内同一成员，命中上游 prompt cache；成员 weight 决定哈希环虚拟节点数，
--   权重越大分到的会话越多。哈希全内存计算：不写库、不随重启变化、并发会话互不干扰。
-- ========================================

CREATE TABLE IF NOT EXISTS model_groups (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT UNIQUE NOT NULL,
    description TEXT DEFAULT '',
    strategy TEXT DEFAULT 'sticky',
    sticky INTEGER DEFAULT 1,
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS model_group_members (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    group_id INTEGER NOT NULL,
    channel_model_id INTEGER NOT NULL,
    weight INTEGER DEFAULT 1,
    reasoning_effort TEXT,
    sort_order INTEGER DEFAULT 0,
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (group_id) REFERENCES model_groups(id) ON DELETE CASCADE,
    FOREIGN KEY (channel_model_id) REFERENCES channel_models(id) ON DELETE CASCADE,
    UNIQUE(group_id, channel_model_id)
);

CREATE TABLE IF NOT EXISTS model_group_rels (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    model_id INTEGER NOT NULL,
    group_id INTEGER NOT NULL,
    sort_order INTEGER DEFAULT 0,
    weight INTEGER DEFAULT 1,
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (model_id) REFERENCES models(id) ON DELETE CASCADE,
    FOREIGN KEY (group_id) REFERENCES model_groups(id) ON DELETE CASCADE,
    UNIQUE(model_id, group_id)
);

CREATE INDEX IF NOT EXISTS idx_model_group_members_group_id ON model_group_members(group_id);
CREATE INDEX IF NOT EXISTS idx_model_group_members_channel_model_id ON model_group_members(channel_model_id);
CREATE INDEX IF NOT EXISTS idx_model_group_rels_model_id ON model_group_rels(model_id);
CREATE INDEX IF NOT EXISTS idx_model_group_rels_group_id ON model_group_rels(group_id);

-- ========================================
-- VERSION:v1.44.0
-- 请求日志记录本次路由的来源标记（route_source），用于标注「小组粘性命中」。
--
-- 背景：开启会话粘性的模型小组会对请求的消息前缀做一致性哈希，把同一会话稳定
--   映射到组内同一成员（命中上游 prompt cache）。排障时需要看出某次请求究竟是不是
--   由粘性命中的，以及命中成员失败后是否回退到了组内其他成员。
--
-- 取值（NULL = 非粘性：直连关联、未开启粘性、或请求无法计算会话前缀）：
--   sticky           本次由粘性哈希命中的成员承接（该成员排在组内首位）
--   sticky_fallback  粘性命中成员失败后，由组内其他成员承接
--
-- 仅作展示与筛选用途，不参与路由决策。
-- ========================================

ALTER TABLE request_logs ADD COLUMN route_source TEXT;

-- ========================================
-- VERSION:v1.45.0
-- 入口模型 -> 小组 关联支持默认思考强度（reasoning_effort）。
--
-- 背景：小组把「同一能力的多个渠道模型」聚合成一层子路由，入口模型通过
--   model_group_rels 关联小组。此前思考强度只能在小组内每个成员上单独配置，
--   若一个小组下多数成员使用同一强度，需要在每个成员上重复填写。
--
-- 新增 model_group_rels.reasoning_effort 作为「该入口模型关联这个小组」时的默认值，
-- 优先级从高到低为：
--   1) 客户端请求中显式携带的 reasoning_effort（沿用既有逻辑）
--   2) 小组成员的 reasoning_effort（model_group_members.reasoning_effort）
--   3) 小组关联的默认值（本列）；为空表示不设置
-- 这条默认值只对该入口模型的这条关联生效，同一小组被其他入口模型关联时可各自配置。
-- ========================================

ALTER TABLE model_group_rels ADD COLUMN reasoning_effort TEXT;


-- ========================================
-- VERSION:v1.46.0
-- 请求日志记录入站协议（protocol），用于在「请求开始」行标注客户端使用的 API 协议。
--
-- 背景：网关同时暴露多个入站端点（/v1/chat/completions、/v1/messages、
--   /v1/responses、/v1/embeddings），排障时需要一眼看出某次请求走的是哪种协议，
--   而原先日志里只能看到模型名与渠道，无法区分协议。
--
-- 取值（与熔断记录 circuit_breaker_states.protocol 同一套 slug）：
--   openai-chat         OpenAI Chat Completions
--   anthropic-messages  Anthropic Messages
--   openai-responses    OpenAI Responses
--   embeddings          OpenAI Embeddings
--
-- 仅写入每个 trace 的起始行（phase='start' 且无渠道的 WriteStart 行）；历史行与
--   候选行保持 NULL，前端据此不显示协议徽章。
-- ========================================

ALTER TABLE request_logs ADD COLUMN protocol TEXT;


-- ========================================
-- VERSION:v1.47.0
-- 渠道 / 密钥用量统计的覆盖索引。
--
-- 背景：/admin/api/channels/{id}/usage-stats 与 /api-keys/{id}/usage-stats 都要
--   按 (channel_name | gateway_api_key_id) 扫描一个渠道/密钥的行，做「按模型
--   汇总 + 今日/本周/本月窗口 + 最近 30 条平均」三类聚合。
--   旧索引只覆盖前半段：idx_request_logs_channel_phase(channel_name, phase)
--   与 idx_request_logs_gateway_api_key_id(gateway_api_key_id) 都只定位于渠道/
--   密钥，随后每行都要回表取 created_at / channel_model_name / 三个 token 列。
--   在 240 万行、单渠道 20 万行的数据上，一次全量汇总实测 2.1s。
--
-- 新索引把 (定位列, phase, created_at, id, channel_model_name, 三个 token 列)
--   全部装进索引，聚合完全在覆盖索引上完成，不回表：全量汇总 2.1s → 0.066s。
--
-- 更重要的是它让「最近 30 条」摆脱窗口函数。原来的
--   ROW_NUMBER() OVER (… ORDER BY created_at DESC, id DESC) … rn <= 30
-- 会先给整个窗口的每一行编号再丢弃，等于读完整段历史（实测 3.3s）。改成
--   ORDER BY created_at DESC, id DESC LIMIT 30
-- 后，(定位列, phase, created_at, id) 这个前缀让排序由索引直接提供，读 30 条
--   即停（实测 0.00ms）。
--
-- 注意：phase 必须写成等值条件（phase = 'success' / phase = 'fail'），不能写成
--   phase IN ('success','fail')。IN 不是等值约束，会在索引前缀里留下空洞，
--   SQLite 无法用索引满足 ORDER BY，退回「扫全渠道 + 临时 B 树排序」（实测
--   2.7s，和不改一样慢）。所以 recent-30 的平均值按 phase 拆成两条语句查，
--   再在 Go 里按 (created_at DESC, id DESC) 合并，样本集与窗口函数完全一致。
--
-- 代价：两个索引各约 160MB（240 万行），写入每行多两棵 B 树。
--   实测 2 万行插入 0.44s → 0.73s，换取管理后台两个详情页从秒级降到毫秒级。
--   created_at 放在 phase 之后而非最前，是为了让 phase 的等值条件继续作为前缀。
--   已试过并否决的方案：(channel_name, created_at) 全量汇总仍要 2.1s；
--   (channel_name, channel_model_name, created_at) 让窗口函数更慢（5.8s）；
--   created_at 打头的索引在全时段汇总上输给 idx_request_logs_channel_phase。
-- ========================================

CREATE INDEX IF NOT EXISTS idx_request_logs_channel_phase_created
    ON request_logs(channel_name, phase, created_at, id, channel_model_name,
                    prompt_tokens, completion_tokens, total_tokens);

CREATE INDEX IF NOT EXISTS idx_request_logs_key_phase_created
    ON request_logs(gateway_api_key_id, phase, created_at, id, channel_model_name,
                    prompt_tokens, completion_tokens, total_tokens);

ANALYZE;

-- ========================================
-- VERSION:v1.51.0
-- 1) 修复小组表缺失：曾运行过「小组转普通模型」实验迁移的库会把
--    model_groups / model_group_members / model_group_rels 三张表删除
--    （原小组已转换为普通模型，隐藏镜像一并转正），而建表的 v1.43.0 已记为
--    完成不会重跑，导致小组接口在旧库上直接报错。这里以幂等方式重建为
--    最终表结构（含 reasoning_effort），保证小组功能可用；表为空，
--    原小组数据无法回填（已在转换时成为普通模型）。
--    编号 v1.48.0~v1.50.0 已被该实验迁移占用，故从 v1.51.0 继续。
-- 2) 路由策略统一为两种：顺序（failover）/ 粘性（sticky，按权重一致性哈希）。
--    · 入口模型与小组共用同一套策略取值；
--    · 历史 random / round_robin 都依赖权重分布，统一按粘性处理；
--    · 旧小组若开启了会话粘性（sticky=1），同样归为粘性策略；
--    · 其余未知值回退为 failover（顺序）。
-- ========================================

CREATE TABLE IF NOT EXISTS model_groups (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT UNIQUE NOT NULL,
    description TEXT DEFAULT '',
    strategy TEXT DEFAULT 'sticky',
    sticky INTEGER DEFAULT 1,
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS model_group_members (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    group_id INTEGER NOT NULL,
    channel_model_id INTEGER NOT NULL,
    weight INTEGER DEFAULT 1,
    reasoning_effort TEXT,
    sort_order INTEGER DEFAULT 0,
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (group_id) REFERENCES model_groups(id) ON DELETE CASCADE,
    FOREIGN KEY (channel_model_id) REFERENCES channel_models(id) ON DELETE CASCADE,
    UNIQUE(group_id, channel_model_id)
);

CREATE TABLE IF NOT EXISTS model_group_rels (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    model_id INTEGER NOT NULL,
    group_id INTEGER NOT NULL,
    sort_order INTEGER DEFAULT 0,
    reasoning_effort TEXT,
    weight INTEGER DEFAULT 1,
    enabled INTEGER DEFAULT 1,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (model_id) REFERENCES models(id) ON DELETE CASCADE,
    FOREIGN KEY (group_id) REFERENCES model_groups(id) ON DELETE CASCADE,
    UNIQUE(model_id, group_id)
);

CREATE INDEX IF NOT EXISTS idx_model_group_members_group_id ON model_group_members(group_id);
CREATE INDEX IF NOT EXISTS idx_model_group_members_channel_model_id ON model_group_members(channel_model_id);
CREATE INDEX IF NOT EXISTS idx_model_group_rels_model_id ON model_group_rels(model_id);
CREATE INDEX IF NOT EXISTS idx_model_group_rels_group_id ON model_group_rels(group_id);

UPDATE models SET strategy = 'sticky' WHERE strategy IN ('random', 'round_robin');
UPDATE models SET strategy = 'failover' WHERE strategy NOT IN ('failover', 'sticky');

UPDATE model_groups SET strategy = 'sticky' WHERE strategy IN ('random', 'round_robin') OR sticky = 1;
UPDATE model_groups SET strategy = 'failover' WHERE strategy NOT IN ('failover', 'sticky');


-- ========================================
-- VERSION:v1.52.0
-- 入口模型关联新增「规则匹配」（动态模型集合）：
--   · 一条 rule rel = 一个名称 + 一个匹配表达式（普通词 / /正则/ / 混合）；
--   · 命中的渠道模型在路由时动态解析，渠道模型增减后自动跟随，无需重新维护；
--   · 与直连关联、小组关联共用 sort_order 序号空间，按顺序参与候选队列。
-- ========================================

CREATE TABLE IF NOT EXISTS model_rule_rels (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    model_id INTEGER NOT NULL,
    name TEXT NOT NULL DEFAULT '',
    pattern TEXT NOT NULL DEFAULT '',
    weight INTEGER DEFAULT 1,
    strategy TEXT DEFAULT 'sticky',
    enabled INTEGER DEFAULT 1,
    sort_order INTEGER DEFAULT 0,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (model_id) REFERENCES models(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_model_rule_rels_model_id ON model_rule_rels(model_id);
-- ========================================
-- VERSION:v1.53.0
-- 「规则匹配」关联支持粘性权重（1-1000）：与直连关联、小组一样参与入口模型的
-- 一致性哈希环——权重决定该动态集合分到的会话份额（failover 策略忽略该值）。
-- 幂等：新库由 v1.52.0 建表时已带 weight，重复 ADD COLUMN 由迁移器容忍。
-- ========================================

ALTER TABLE model_rule_rels ADD COLUMN weight INTEGER DEFAULT 1;
-- ========================================
-- VERSION:v1.54.0
-- 「规则匹配」关联支持独立路由策略：failover（顺序）/ sticky（粘性，集合内按
-- 会话前缀哈希固定到同一渠道模型，命中失败后按命中集合的稳定顺序回退）。
-- 空值与历史数据按粘性处理（与小组策略语义一致）。幂等：新库由 v1.52.0 建表
-- 时已带 strategy，重复 ADD COLUMN 由迁移器容忍。
-- ========================================

ALTER TABLE model_rule_rels ADD COLUMN strategy TEXT DEFAULT 'sticky';
-- ========================================
-- VERSION:v1.55.0
-- 「入口模型 -> 小组」关联支持粘性权重（1-1000）：小组整体作为候选队列里的
-- 一个条目参与入口模型的一致性哈希环，权重决定分到的会话份额。组内成员的
-- 权重继续独立作用于小组内部排序，两者互不影响。failover 策略忽略该值。
-- 幂等：新库由 v1.43.0 / v1.51.0 建表时已带 weight，重复 ADD COLUMN 由
-- 迁移器容忍。
-- ========================================

ALTER TABLE model_group_rels ADD COLUMN weight INTEGER DEFAULT 1;
-- ========================================
-- VERSION:v1.56.0
-- 「规则匹配」并入小组体系：规则就是一种小组——动态小组（type='rule'，成员由
-- 匹配表达式从启用的渠道模型中自动得出，跟随渠道模型的增删改/刷新而更新），
-- 原有小组即手动小组（type='manual'，成员手动维护）。入口模型统一通过
-- model_group_rels 关联小组，model_rule_rels 废弃。
-- 动态小组成员的顺序语义：新命中的渠道模型追加到成员表末尾；因渠道刷新移除的
-- 成员行删除，之后重新出现时按新加入处理（排在最后）。成员物化由应用层在
-- 渠道模型变更/小组保存/启动时同步（internal/groups）。
-- ========================================

ALTER TABLE model_groups ADD COLUMN type TEXT DEFAULT 'manual';
ALTER TABLE model_groups ADD COLUMN pattern TEXT DEFAULT '';
-- ========================================
-- VERSION:v1.57.0
-- 渠道支持自定义获取模型列表的接口：channels 新增 models_url TEXT 字段。
-- 填 http:// 或 https:// 开头的完整 URL 时直接使用（不再与 base_url 拼接）；
-- 填相对路径（如 /v1/model-list）时与 base_url 拼接；为空保持默认的 base_url + /models。
-- ========================================

ALTER TABLE channels ADD COLUMN models_url TEXT;
-- ========================================
-- VERSION:v1.58.0
-- 动态小组支持限定规则匹配的渠道范围：model_groups 新增 channel_ids TEXT，
-- 存逗号分隔的渠道 ID；空串（默认）= 全部渠道。成员同步时先按渠道范围过滤
-- 候选（仅启用渠道参与），再对「模型名 (渠道名)」求值匹配表达式；范围内的
-- 渠道被禁用/删除后自然不再命中。手动小组该列为休眠值，改回动态小组时恢复。
-- ========================================

ALTER TABLE model_groups ADD COLUMN channel_ids TEXT DEFAULT '';
-- ========================================
-- VERSION:v1.59.0
-- 入口模型支持直接关联其它入口模型：新增 model_entry_rels（引用式，不复制快照）。
-- 一条关联只保存源入口模型 ID，路由时实时展开源模型当前生效的关联（沿继承链
-- 解析），因此源模型之后修改关联会自动跟随。与直连关联、小组关联共用同一
-- sort_order 序号空间，按顺序参与候选队列；weight / reasoning_effort 的语义与
-- 「入口模型 -> 小组」关联一致（weight 是整段嵌套候选在入口哈希环上的份额，
-- reasoning_effort 只回填到自身未配置思考强度的候选上）。
-- 环路（含继承链）由应用层在新增/切换继承源时检测并拒绝；删除被引用模型时
-- 引用行级联删除（应用层显式清理 + 外键 ON DELETE CASCADE 兜底）。
-- ========================================

CREATE TABLE IF NOT EXISTS model_entry_rels (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    model_id INTEGER NOT NULL,
    source_model_id INTEGER NOT NULL,
    weight INTEGER DEFAULT 1,
    reasoning_effort TEXT,
    enabled INTEGER DEFAULT 1,
    sort_order INTEGER DEFAULT 0,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (model_id) REFERENCES models(id) ON DELETE CASCADE,
    FOREIGN KEY (source_model_id) REFERENCES models(id) ON DELETE CASCADE,
    UNIQUE(model_id, source_model_id)
);

CREATE INDEX IF NOT EXISTS idx_model_entry_rels_model_id ON model_entry_rels(model_id);
CREATE INDEX IF NOT EXISTS idx_model_entry_rels_source_model_id ON model_entry_rels(source_model_id);

-- ========================================
-- VERSION:v1.60.0
-- 请求日志列表「按模型 / API Key 筛选」时的覆盖索引。
--
-- 背景：日志列表的快速分页（StreamWalk）与 COUNT(DISTINCT trace_id) 只 SELECT
--   trace_id，无筛选时走 idx_request_logs_created_at_phase_trace 覆盖索引，
--   不回表。一旦图表筛选器把 modelName / gatewayApiKeyId 带进列表查询，
--   该索引里没有这些筛选列，SQLite 只能逐行回主表取列再过滤。
--   request_logs 内联 request_headers / request_body，主表行极宽（实测 54 万行
--   即 1.4GB），随机回表比纯索引扫描慢 10~50 倍；筛选越稀有、翻得越深越慢，
--   最终撞上前端 30s 超时表现为「加载失败」。
--
-- 索引列顺序 (筛选列, created_at, id, trace_id, 其余筛选列...)：
--   - 筛选列等值 + created_at 范围定位，索引直接覆盖 WHERE，不回表；
--   - id 紧跟在 created_at 之后，ORDER BY created_at DESC, id DESC 可按索引
--     反向扫描，不再需要临时 B 树排序；
--   - trace_id 与其余筛选列都在索引内，单筛选与组合筛选都全程覆盖
--     （组合时由规划器选更 selective 的那棵索引，另一条件从索引列求值）。
--
-- 代价：新增 2 棵 B 树，每行约 100 字节（含 trace_id 文本），写入放大与
--   磁盘占用随之增加；换来带筛选的日志列表/计数从秒级~分钟级回到毫秒级。
--   apiKeyName（旧版兼容字段）不单独建索引，仅作为尾列被覆盖。
-- ========================================

CREATE INDEX IF NOT EXISTS idx_request_logs_model_created_id_trace
    ON request_logs(model_name, created_at, id, trace_id, gateway_api_key_id, api_key_name);

CREATE INDEX IF NOT EXISTS idx_request_logs_key_created_id_trace
    ON request_logs(gateway_api_key_id, created_at, id, trace_id, model_name, api_key_name);

ANALYZE;

-- ========================================
-- VERSION:v1.61.0
-- 系统配置：路由过程保留时长（route_process_ttl_hours）+ 渠道尝试事实表 channel_attempts。
--
-- 路由过程明细指一次请求在路由阶段的中间事件行：候选「路由到渠道」（phase='start'
-- 且 channel_name != ''）、跳过（skip）、重试（retry）。它们只用于日志详情展示，
-- 量级却随候选数与重试次数成倍放大，因此新增独立 TTL（留空或 0 = 跟随日志保留
-- 天数，日志清理时一并删除；正整数 = 按小时提前清理）。
--
-- 清理这些行的同时不能影响任何统计口径：渠道尝试级统计（channel_stats_* 立方体
-- 重建、仪表盘 % 渠道模型趋势、首尾不足整点的明细修正）原先直接从 request_logs 的
-- 候选 start 行计算 attempts。新增窄表 channel_attempts 保存被清理候选的
-- (log_id, trace_id, created_at, channel_name, channel_model_name)，清理时在同一
-- 事务里先迁入再删除明细；统计查询同时读取「未清理的 request_logs 候选行」与
-- channel_attempts（两者按时间互斥），口径与清理前完全一致。本表随日志保留天数清理。
-- ========================================

CREATE TABLE IF NOT EXISTS channel_attempts (
    log_id INTEGER PRIMARY KEY,
    trace_id TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_channel_attempts_created
    ON channel_attempts(created_at, channel_name, channel_model_name, trace_id);
CREATE INDEX IF NOT EXISTS idx_channel_attempts_trace
    ON channel_attempts(trace_id, channel_model_name);

INSERT OR IGNORE INTO admin_config (config_key, config_value, description) VALUES
('route_process_ttl_hours', '', '路由过程保留时长（小时），超过此时间的路由过程明细（路由到候选/跳过/重试）将被清理，留空=跟随原始请求数据保留时长同步清理，0=跟随日志保留天数，随日志一并清理');

ANALYZE;

-- ========================================
-- VERSION:v1.62.0
-- 调整路由过程保留时长（route_process_ttl_hours）默认语义：
-- 留空 = 跟随「原始请求数据」保留时长同步清理（普通 trace 按普通 TTL、
-- 重试/失败 trace 按重试/失败 TTL），0 = 跟随日志保留天数，正整数 = 独立按小时清理。
-- 更新已存在配置的说明文案；无表结构变更。
-- ========================================

UPDATE admin_config
   SET description = '路由过程保留时长（小时），超过此时间的路由过程明细（路由到候选/跳过/重试）将被清理，留空=跟随原始请求数据保留时长同步清理，0=跟随日志保留天数，随日志一并清理'
 WHERE config_key = 'route_process_ttl_hours';

ANALYZE;
