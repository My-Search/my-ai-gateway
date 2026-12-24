-- MySQL 最终结构（与 SQLite 迁移 update.sql + schema_v2.go 的最终状态等价）。
--
-- 仅用于 MySQL 后端首次初始化（以及后续启动时幂等补表），不参与 SQLite 迁移。
-- 与 SQLite 的差异：
--   * INTEGER 统一为 BIGINT（SQLite INTEGER 是 64 位，epoch 毫秒 / token 数需要 64 位）；
--   * TEXT 按用途映射为 VARCHAR(n)（可索引 / 有默认值）或 LONGTEXT（大文本）；
--   * TIMESTAMP 映射为 DATETIME(3)（应用写入的是 UTC 时间字符串，带毫秒精度）；
--   * REAL 映射为 DOUBLE；
--   * SQLite 部分索引 idx_traces_has_payload(ended_at) WHERE has_payload=1 改为普通复合索引 (has_payload, ended_at)；
--   * 表字符集 utf8mb4 + utf8mb4_bin，保持与 SQLite BINARY 比较一致的等值/唯一语义。
--
-- 注意：修改 update.sql / schema_v2.go 的表结构时，必须同步更新本文件（新库直接按本文件建最终结构）。

CREATE TABLE IF NOT EXISTS db_schema_version (
    version VARCHAR(64) NOT NULL,
    applied_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    description VARCHAR(1024) NOT NULL DEFAULT '',
    PRIMARY KEY (version)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS admin_config (
    id BIGINT NOT NULL AUTO_INCREMENT,
    config_key VARCHAR(191) NOT NULL,
    config_value LONGTEXT NOT NULL,
    description VARCHAR(1024) NOT NULL DEFAULT '',
    created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uq_admin_config_key (config_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS channels (
    id BIGINT NOT NULL AUTO_INCREMENT,
    name VARCHAR(255) NOT NULL,
    channel_type VARCHAR(32) NOT NULL DEFAULT 'openai',
    api_key VARCHAR(2048) DEFAULT '',
    base_url VARCHAR(1024) DEFAULT '',
    enabled BIGINT DEFAULT 1,
    sort_order BIGINT DEFAULT 0,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    model_refresh_enabled BIGINT DEFAULT 1,
    custom_headers LONGTEXT NULL,
    models_url VARCHAR(1024) DEFAULT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_channels_name (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS api_keys (
    id BIGINT NOT NULL AUTO_INCREMENT,
    key_name VARCHAR(191) NOT NULL,
    key_value VARCHAR(512) NOT NULL,
    enabled BIGINT DEFAULT 1,
    last_used_at DATETIME(3) NULL,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    share_code VARCHAR(128) NULL,
    shared BIGINT DEFAULT 1,
    PRIMARY KEY (id),
    UNIQUE KEY uq_api_keys_key_value (key_value),
    UNIQUE KEY idx_api_keys_share_code (share_code)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS models (
    id BIGINT NOT NULL AUTO_INCREMENT,
    model_name VARCHAR(255) NOT NULL,
    description VARCHAR(1024) DEFAULT '',
    strategy VARCHAR(32) DEFAULT 'failover',
    enabled BIGINT DEFAULT 1,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    rel_mode VARCHAR(32) DEFAULT 'self_add',
    inherit_from_model_id BIGINT NULL,
    image_invalidate_count BIGINT DEFAULT 0,
    video_invalidate_count BIGINT DEFAULT 0,
    audio_invalidate_count BIGINT DEFAULT 0,
    hidden BIGINT DEFAULT 0,
    force_override_reasoning_effort BIGINT DEFAULT 0,
    PRIMARY KEY (id),
    UNIQUE KEY uq_models_model_name (model_name),
    KEY idx_models_inherit_from (inherit_from_model_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS channel_api_keys (
    id BIGINT NOT NULL AUTO_INCREMENT,
    channel_id BIGINT NOT NULL,
    key_name VARCHAR(191) NOT NULL,
    api_key VARCHAR(2048) NOT NULL,
    enabled BIGINT DEFAULT 1,
    sort_order BIGINT DEFAULT 0,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uq_channel_api_keys_channel_key (channel_id, key_name),
    KEY idx_channel_api_keys_channel_id (channel_id),
    CONSTRAINT fk_channel_api_keys_channel FOREIGN KEY (channel_id) REFERENCES channels (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS channel_models (
    id BIGINT NOT NULL AUTO_INCREMENT,
    channel_id BIGINT NOT NULL,
    model_name VARCHAR(255) NOT NULL,
    display_name VARCHAR(255) DEFAULT '',
    enabled BIGINT DEFAULT 1,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    channel_api_key_id BIGINT NULL,
    source VARCHAR(32) DEFAULT 'manual',
    input VARCHAR(255) DEFAULT 'text',
    context_length BIGINT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_channel_models_channel_model (channel_id, model_name),
    KEY idx_channel_models_channel_id (channel_id),
    KEY idx_channel_models_api_key (channel_api_key_id),
    CONSTRAINT fk_channel_models_channel FOREIGN KEY (channel_id) REFERENCES channels (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS circuit_breaker_configs (
    id BIGINT NOT NULL AUTO_INCREMENT,
    model_id BIGINT NOT NULL,
    retry_count BIGINT DEFAULT 3,
    circuit_break_duration BIGINT DEFAULT 60,
    circuit_break_scope VARCHAR(32) DEFAULT 'model',
    enabled BIGINT DEFAULT 1,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uq_circuit_breaker_configs_model (model_id),
    CONSTRAINT fk_circuit_breaker_configs_model FOREIGN KEY (model_id) REFERENCES models (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS circuit_breaker_states (
    id BIGINT NOT NULL AUTO_INCREMENT,
    channel_id BIGINT NULL,
    channel_model_id BIGINT NULL,
    is_open BIGINT DEFAULT 0,
    fail_count BIGINT DEFAULT 0,
    opened_at DATETIME(3) NULL,
    expire_at DATETIME(3) NULL,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    channel_api_key_id BIGINT NULL,
    last_probe_at DATETIME(3) NULL,
    last_probe_status BIGINT NULL,
    last_probe_detail LONGTEXT NULL,
    protocol VARCHAR(64) NULL,
    PRIMARY KEY (id),
    KEY idx_circuit_breaker_states_channel (channel_id),
    KEY idx_circuit_breaker_states_model (channel_model_id),
    KEY idx_circuit_breaker_states_api_key (channel_api_key_id),
    KEY idx_circuit_breaker_states_channel_key_model (channel_id, channel_api_key_id, channel_model_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS prompt_injections (
    id BIGINT NOT NULL AUTO_INCREMENT,
    model_id BIGINT NOT NULL,
    name VARCHAR(255) NOT NULL DEFAULT '',
    inject_role VARCHAR(32) NOT NULL DEFAULT 'system',
    inject_position VARCHAR(32) NOT NULL DEFAULT 'prepend',
    content LONGTEXT NOT NULL,
    enabled BIGINT DEFAULT 1,
    priority BIGINT DEFAULT 0,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY idx_prompt_injections_model_id (model_id),
    CONSTRAINT fk_prompt_injections_model FOREIGN KEY (model_id) REFERENCES models (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS model_groups (
    id BIGINT NOT NULL AUTO_INCREMENT,
    name VARCHAR(255) NOT NULL,
    description VARCHAR(1024) DEFAULT '',
    strategy VARCHAR(32) DEFAULT 'sticky',
    sticky BIGINT DEFAULT 1,
    enabled BIGINT DEFAULT 1,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    type VARCHAR(16) DEFAULT 'manual',
    pattern VARCHAR(4096) DEFAULT '',
    channel_ids VARCHAR(2048) DEFAULT '',
    PRIMARY KEY (id),
    UNIQUE KEY uq_model_groups_name (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS model_channel_rels (
    id BIGINT NOT NULL AUTO_INCREMENT,
    model_id BIGINT NOT NULL,
    channel_model_id BIGINT NOT NULL,
    weight BIGINT DEFAULT 1,
    enabled BIGINT DEFAULT 1,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    sort_order BIGINT DEFAULT 0,
    reasoning_effort VARCHAR(64) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_model_channel_rels_pair (model_id, channel_model_id),
    KEY idx_model_channel_rels_model_id (model_id),
    KEY idx_model_channel_rels_channel_model_id (channel_model_id),
    CONSTRAINT fk_model_channel_rels_model FOREIGN KEY (model_id) REFERENCES models (id) ON DELETE CASCADE,
    CONSTRAINT fk_model_channel_rels_channel_model FOREIGN KEY (channel_model_id) REFERENCES channel_models (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS model_group_members (
    id BIGINT NOT NULL AUTO_INCREMENT,
    group_id BIGINT NOT NULL,
    channel_model_id BIGINT NOT NULL,
    weight BIGINT DEFAULT 1,
    reasoning_effort VARCHAR(64) NULL,
    sort_order BIGINT DEFAULT 0,
    enabled BIGINT DEFAULT 1,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uq_model_group_members_pair (group_id, channel_model_id),
    KEY idx_model_group_members_group_id (group_id),
    KEY idx_model_group_members_channel_model_id (channel_model_id),
    CONSTRAINT fk_model_group_members_group FOREIGN KEY (group_id) REFERENCES model_groups (id) ON DELETE CASCADE,
    CONSTRAINT fk_model_group_members_channel_model FOREIGN KEY (channel_model_id) REFERENCES channel_models (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS model_group_rels (
    id BIGINT NOT NULL AUTO_INCREMENT,
    model_id BIGINT NOT NULL,
    group_id BIGINT NOT NULL,
    sort_order BIGINT DEFAULT 0,
    weight BIGINT DEFAULT 1,
    enabled BIGINT DEFAULT 1,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    reasoning_effort VARCHAR(64) NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_model_group_rels_pair (model_id, group_id),
    KEY idx_model_group_rels_model_id (model_id),
    KEY idx_model_group_rels_group_id (group_id),
    CONSTRAINT fk_model_group_rels_model FOREIGN KEY (model_id) REFERENCES models (id) ON DELETE CASCADE,
    CONSTRAINT fk_model_group_rels_group FOREIGN KEY (group_id) REFERENCES model_groups (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS model_entry_rels (
    id BIGINT NOT NULL AUTO_INCREMENT,
    model_id BIGINT NOT NULL,
    source_model_id BIGINT NOT NULL,
    weight BIGINT DEFAULT 1,
    reasoning_effort VARCHAR(64) NULL,
    enabled BIGINT DEFAULT 1,
    sort_order BIGINT DEFAULT 0,
    created_at DATETIME(3) DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uq_model_entry_rels_pair (model_id, source_model_id),
    KEY idx_model_entry_rels_model_id (model_id),
    KEY idx_model_entry_rels_source_model_id (source_model_id),
    CONSTRAINT fk_model_entry_rels_model FOREIGN KEY (model_id) REFERENCES models (id) ON DELETE CASCADE,
    CONSTRAINT fk_model_entry_rels_source_model FOREIGN KEY (source_model_id) REFERENCES models (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS model_config_rules (
    id BIGINT NOT NULL AUTO_INCREMENT,
    pattern VARCHAR(4096) NOT NULL,
    append_type VARCHAR(512) NOT NULL DEFAULT '',
    context_length BIGINT NOT NULL DEFAULT 0,
    created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS request_logs (
    id BIGINT NOT NULL AUTO_INCREMENT,
    trace_id VARCHAR(128) NOT NULL,
    phase VARCHAR(32) NOT NULL,
    status VARCHAR(64) NOT NULL DEFAULT '',
    message LONGTEXT NOT NULL,
    retry_index BIGINT NOT NULL DEFAULT 0,
    model_name VARCHAR(191) NOT NULL DEFAULT '',
    channel_name VARCHAR(191) NOT NULL DEFAULT '',
    channel_model_name VARCHAR(191) NOT NULL DEFAULT '',
    api_key_name VARCHAR(191) NOT NULL DEFAULT '',
    gateway_api_key_id BIGINT NULL,
    reasoning_effort VARCHAR(64) NULL,
    route_source VARCHAR(64) NULL,
    protocol VARCHAR(64) NULL,
    response_time_ms BIGINT NULL,
    first_byte_ms BIGINT NULL,
    prompt_tokens BIGINT NOT NULL DEFAULT 0,
    completion_tokens BIGINT NOT NULL DEFAULT 0,
    total_tokens BIGINT NOT NULL DEFAULT 0,
    created_at BIGINT NOT NULL,
    PRIMARY KEY (id),
    KEY idx_request_logs_trace (trace_id, created_at, id),
    KEY idx_request_logs_created (created_at),
    KEY idx_logs_channel_phase_created (channel_name, phase, created_at, id, channel_model_name, first_byte_ms, completion_tokens, response_time_ms, prompt_tokens, total_tokens),
    KEY idx_logs_key_phase_created (gateway_api_key_id, phase, created_at, id, channel_model_name, first_byte_ms, completion_tokens, response_time_ms, prompt_tokens, total_tokens),
    KEY idx_logs_perf (phase, created_at, channel_name, channel_model_name, first_byte_ms, completion_tokens, response_time_ms, prompt_tokens, total_tokens)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS request_log_payloads (
    trace_id VARCHAR(128) NOT NULL,
    log_id BIGINT NOT NULL DEFAULT 0,
    created_at BIGINT NOT NULL DEFAULT 0,
    request_headers LONGTEXT NULL,
    request_body LONGTEXT NULL,
    PRIMARY KEY (trace_id),
    KEY idx_request_log_payloads_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS request_traces (
    trace_id VARCHAR(128) NOT NULL,
    started_at BIGINT NOT NULL DEFAULT 0,
    ended_at BIGINT NOT NULL DEFAULT 0,
    model_name VARCHAR(191) NOT NULL DEFAULT '',
    gateway_api_key_id BIGINT NULL,
    api_key_name VARCHAR(191) NOT NULL DEFAULT '',
    channel_name VARCHAR(191) NOT NULL DEFAULT '',
    channel_model_name VARCHAR(191) NOT NULL DEFAULT '',
    attempted BIGINT NOT NULL DEFAULT 0,
    protocol VARCHAR(64) NULL,
    reasoning_effort VARCHAR(64) NULL,
    route_source VARCHAR(64) NULL,
    phase VARCHAR(32) NOT NULL DEFAULT 'pending',
    status VARCHAR(64) NOT NULL DEFAULT 'pending',
    retry_count BIGINT NOT NULL DEFAULT 0,
    skip_count BIGINT NOT NULL DEFAULT 0,
    fail_count BIGINT NOT NULL DEFAULT 0,
    response_time_ms BIGINT NOT NULL DEFAULT 0,
    first_byte_ms BIGINT NULL,
    prompt_tokens BIGINT NOT NULL DEFAULT 0,
    completion_tokens BIGINT NOT NULL DEFAULT 0,
    total_tokens BIGINT NOT NULL DEFAULT 0,
    has_payload BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (trace_id),
    KEY idx_traces_ended (ended_at, trace_id),
    KEY idx_traces_started (started_at),
    KEY idx_traces_model_ended (model_name, ended_at, trace_id),
    KEY idx_traces_key_ended (gateway_api_key_id, ended_at, trace_id),
    KEY idx_traces_apikey_ended (api_key_name, ended_at, trace_id),
    KEY idx_traces_phase_ended (phase, ended_at),
    KEY idx_traces_has_payload (has_payload, ended_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS channel_attempts (
    log_id BIGINT NOT NULL,
    trace_id VARCHAR(128) NOT NULL,
    created_at BIGINT NOT NULL,
    channel_name VARCHAR(191) NOT NULL DEFAULT '',
    channel_model_name VARCHAR(191) NOT NULL DEFAULT '',
    PRIMARY KEY (log_id),
    KEY idx_channel_attempts_created (created_at, channel_name, channel_model_name, trace_id),
    KEY idx_channel_attempts_trace (trace_id, channel_model_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS log_stats_daily (
    day VARCHAR(10) NOT NULL,
    model_name VARCHAR(128) NOT NULL DEFAULT '',
    channel_name VARCHAR(128) NOT NULL DEFAULT '',
    channel_model_name VARCHAR(128) NOT NULL DEFAULT '',
    gateway_api_key_id BIGINT NOT NULL DEFAULT 0,
    api_key_name VARCHAR(128) NOT NULL DEFAULT '',
    requests BIGINT NOT NULL DEFAULT 0,
    success BIGINT NOT NULL DEFAULT 0,
    fail BIGINT NOT NULL DEFAULT 0,
    interrupted BIGINT NOT NULL DEFAULT 0,
    retry_traces BIGINT NOT NULL DEFAULT 0,
    attempted BIGINT NOT NULL DEFAULT 0,
    prompt_tokens BIGINT NOT NULL DEFAULT 0,
    completion_tokens BIGINT NOT NULL DEFAULT 0,
    total_tokens BIGINT NOT NULL DEFAULT 0,
    ttfb_sum BIGINT NOT NULL DEFAULT 0,
    ttfb_count BIGINT NOT NULL DEFAULT 0,
    response_ms_sum BIGINT NOT NULL DEFAULT 0,
    response_ms_count BIGINT NOT NULL DEFAULT 0,
    speed_sum DOUBLE NOT NULL DEFAULT 0,
    speed_count BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (day, model_name, channel_name, channel_model_name, gateway_api_key_id, api_key_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS log_stats_hourly (
    hour_bucket BIGINT NOT NULL,
    model_name VARCHAR(128) NOT NULL DEFAULT '',
    channel_name VARCHAR(128) NOT NULL DEFAULT '',
    channel_model_name VARCHAR(128) NOT NULL DEFAULT '',
    gateway_api_key_id BIGINT NOT NULL DEFAULT 0,
    api_key_name VARCHAR(128) NOT NULL DEFAULT '',
    requests BIGINT NOT NULL DEFAULT 0,
    success BIGINT NOT NULL DEFAULT 0,
    fail BIGINT NOT NULL DEFAULT 0,
    interrupted BIGINT NOT NULL DEFAULT 0,
    retry_traces BIGINT NOT NULL DEFAULT 0,
    attempted BIGINT NOT NULL DEFAULT 0,
    prompt_tokens BIGINT NOT NULL DEFAULT 0,
    completion_tokens BIGINT NOT NULL DEFAULT 0,
    total_tokens BIGINT NOT NULL DEFAULT 0,
    ttfb_sum BIGINT NOT NULL DEFAULT 0,
    ttfb_count BIGINT NOT NULL DEFAULT 0,
    response_ms_sum BIGINT NOT NULL DEFAULT 0,
    response_ms_count BIGINT NOT NULL DEFAULT 0,
    speed_sum DOUBLE NOT NULL DEFAULT 0,
    speed_count BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (hour_bucket, model_name, channel_name, channel_model_name, gateway_api_key_id, api_key_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS channel_stats_daily (
    day VARCHAR(10) NOT NULL,
    channel_name VARCHAR(128) NOT NULL DEFAULT '',
    channel_model_name VARCHAR(128) NOT NULL DEFAULT '',
    attempts BIGINT NOT NULL DEFAULT 0,
    success BIGINT NOT NULL DEFAULT 0,
    prompt_tokens BIGINT NOT NULL DEFAULT 0,
    completion_tokens BIGINT NOT NULL DEFAULT 0,
    total_tokens BIGINT NOT NULL DEFAULT 0,
    ttfb_sum BIGINT NOT NULL DEFAULT 0,
    ttfb_count BIGINT NOT NULL DEFAULT 0,
    response_ms_sum BIGINT NOT NULL DEFAULT 0,
    response_ms_count BIGINT NOT NULL DEFAULT 0,
    speed_sum DOUBLE NOT NULL DEFAULT 0,
    speed_count BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (day, channel_name, channel_model_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS channel_stats_hourly (
    hour_bucket BIGINT NOT NULL,
    channel_name VARCHAR(128) NOT NULL DEFAULT '',
    channel_model_name VARCHAR(128) NOT NULL DEFAULT '',
    attempts BIGINT NOT NULL DEFAULT 0,
    success BIGINT NOT NULL DEFAULT 0,
    prompt_tokens BIGINT NOT NULL DEFAULT 0,
    completion_tokens BIGINT NOT NULL DEFAULT 0,
    total_tokens BIGINT NOT NULL DEFAULT 0,
    ttfb_sum BIGINT NOT NULL DEFAULT 0,
    ttfb_count BIGINT NOT NULL DEFAULT 0,
    response_ms_sum BIGINT NOT NULL DEFAULT 0,
    response_ms_count BIGINT NOT NULL DEFAULT 0,
    speed_sum DOUBLE NOT NULL DEFAULT 0,
    speed_count BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (hour_bucket, channel_name, channel_model_name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;