package db

// v2 数据模型：请求日志拆分 + 统计预聚合立方体。
//
// 设计文档见 docs/architecture/data-model-redesign.md。核心变化：
//   - request_logs 瘦身为窄事件表，created_at 改为 UTC epoch 毫秒整数；
//   - request_headers / request_body 移入 request_log_payloads（按 trace 1:1）；
//   - 新增 request_traces（一次请求一行）：日志列表分页/筛选/计数只读它；
//   - 新增四张统计立方体（请求级 / 渠道尝试级 × 日 / 小时），统计查询不再扫明细。
//
// 迁移按「状态探测」幂等执行：request_logs 仍有 request_headers 列即视为旧结构，
// 事务内重建、回填、删除旧表与旧索引，并从 request_traces 重算立方体。

import (
	"database/sql"
	"fmt"
	"log/slog"
)

// v2TablesDDL 建表语句（不含索引，索引在旧表删除后创建以避免重名冲突）。
const v2TablesDDL = `
CREATE TABLE IF NOT EXISTS request_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    trace_id TEXT NOT NULL,
    phase TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT '',
    retry_index INTEGER NOT NULL DEFAULT 0,
    model_name TEXT NOT NULL DEFAULT '',
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT '',
    api_key_name TEXT NOT NULL DEFAULT '',
    gateway_api_key_id INTEGER,
    reasoning_effort TEXT,
    route_source TEXT,
    protocol TEXT,
    response_time_ms INTEGER,
    first_byte_ms INTEGER,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS request_log_payloads (
    trace_id TEXT PRIMARY KEY,
    log_id INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL DEFAULT 0,
    request_headers TEXT,
    request_body TEXT
);

CREATE TABLE IF NOT EXISTS request_traces (
    trace_id TEXT PRIMARY KEY,
    started_at INTEGER NOT NULL DEFAULT 0,
    ended_at INTEGER NOT NULL DEFAULT 0,
    model_name TEXT NOT NULL DEFAULT '',
    gateway_api_key_id INTEGER,
    api_key_name TEXT NOT NULL DEFAULT '',
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT '',
    attempted INTEGER NOT NULL DEFAULT 0,
    protocol TEXT,
    reasoning_effort TEXT,
    route_source TEXT,
    phase TEXT NOT NULL DEFAULT 'pending',
    status TEXT NOT NULL DEFAULT 'pending',
    retry_count INTEGER NOT NULL DEFAULT 0,
    skip_count INTEGER NOT NULL DEFAULT 0,
    fail_count INTEGER NOT NULL DEFAULT 0,
    response_time_ms INTEGER NOT NULL DEFAULT 0,
    first_byte_ms INTEGER,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    has_payload INTEGER NOT NULL DEFAULT 0
);

-- 渠道尝试事实表：路由过程明细（候选 start / skip / retry）按 TTL 清理时，
-- 其中的候选 start 行会先迁移到这里（log_id 主键幂等），供渠道尝试级统计
-- 继续按原口径计算；本表随日志保留天数一并清理。
CREATE TABLE IF NOT EXISTS channel_attempts (
    log_id INTEGER PRIMARY KEY,
    trace_id TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS log_stats_daily (
    day TEXT NOT NULL,
    model_name TEXT NOT NULL DEFAULT '',
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT '',
    gateway_api_key_id INTEGER NOT NULL DEFAULT 0,
    api_key_name TEXT NOT NULL DEFAULT '',
    requests INTEGER NOT NULL DEFAULT 0,
    success INTEGER NOT NULL DEFAULT 0,
    fail INTEGER NOT NULL DEFAULT 0,
    interrupted INTEGER NOT NULL DEFAULT 0,
    retry_traces INTEGER NOT NULL DEFAULT 0,
    attempted INTEGER NOT NULL DEFAULT 0,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    ttfb_sum INTEGER NOT NULL DEFAULT 0,
    ttfb_count INTEGER NOT NULL DEFAULT 0,
    response_ms_sum INTEGER NOT NULL DEFAULT 0,
    response_ms_count INTEGER NOT NULL DEFAULT 0,
    speed_sum REAL NOT NULL DEFAULT 0,
    speed_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (day, model_name, channel_name, channel_model_name, gateway_api_key_id, api_key_name)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS log_stats_hourly (
    hour_bucket INTEGER NOT NULL,
    model_name TEXT NOT NULL DEFAULT '',
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT '',
    gateway_api_key_id INTEGER NOT NULL DEFAULT 0,
    api_key_name TEXT NOT NULL DEFAULT '',
    requests INTEGER NOT NULL DEFAULT 0,
    success INTEGER NOT NULL DEFAULT 0,
    fail INTEGER NOT NULL DEFAULT 0,
    interrupted INTEGER NOT NULL DEFAULT 0,
    retry_traces INTEGER NOT NULL DEFAULT 0,
    attempted INTEGER NOT NULL DEFAULT 0,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    ttfb_sum INTEGER NOT NULL DEFAULT 0,
    ttfb_count INTEGER NOT NULL DEFAULT 0,
    response_ms_sum INTEGER NOT NULL DEFAULT 0,
    response_ms_count INTEGER NOT NULL DEFAULT 0,
    speed_sum REAL NOT NULL DEFAULT 0,
    speed_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (hour_bucket, model_name, channel_name, channel_model_name, gateway_api_key_id, api_key_name)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS channel_stats_daily (
    day TEXT NOT NULL,
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    success INTEGER NOT NULL DEFAULT 0,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    ttfb_sum INTEGER NOT NULL DEFAULT 0,
    ttfb_count INTEGER NOT NULL DEFAULT 0,
    response_ms_sum INTEGER NOT NULL DEFAULT 0,
    response_ms_count INTEGER NOT NULL DEFAULT 0,
    speed_sum REAL NOT NULL DEFAULT 0,
    speed_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (day, channel_name, channel_model_name)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS channel_stats_hourly (
    hour_bucket INTEGER NOT NULL,
    channel_name TEXT NOT NULL DEFAULT '',
    channel_model_name TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    success INTEGER NOT NULL DEFAULT 0,
    prompt_tokens INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    ttfb_sum INTEGER NOT NULL DEFAULT 0,
    ttfb_count INTEGER NOT NULL DEFAULT 0,
    response_ms_sum INTEGER NOT NULL DEFAULT 0,
    response_ms_count INTEGER NOT NULL DEFAULT 0,
    speed_sum REAL NOT NULL DEFAULT 0,
    speed_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (hour_bucket, channel_name, channel_model_name)
) WITHOUT ROWID
`

// v2IndexesDDL 新表的全部索引（按查询形态设计，见设计文档第 3 节）。
const v2IndexesDDL = `
CREATE INDEX IF NOT EXISTS idx_request_logs_trace ON request_logs(trace_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_request_logs_created ON request_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_logs_channel_phase_created ON request_logs(
    channel_name, phase, created_at, id, channel_model_name,
    first_byte_ms, completion_tokens, response_time_ms, prompt_tokens, total_tokens);
CREATE INDEX IF NOT EXISTS idx_logs_key_phase_created ON request_logs(
    gateway_api_key_id, phase, created_at, id, channel_model_name,
    first_byte_ms, completion_tokens, response_time_ms, prompt_tokens, total_tokens);
CREATE INDEX IF NOT EXISTS idx_logs_perf ON request_logs(
    phase, created_at, channel_name, channel_model_name,
    first_byte_ms, completion_tokens, response_time_ms, prompt_tokens, total_tokens);

CREATE INDEX IF NOT EXISTS idx_request_log_payloads_created ON request_log_payloads(created_at);

CREATE INDEX IF NOT EXISTS idx_traces_ended ON request_traces(ended_at, trace_id);
CREATE INDEX IF NOT EXISTS idx_traces_started ON request_traces(started_at);
CREATE INDEX IF NOT EXISTS idx_traces_model_ended ON request_traces(model_name, ended_at, trace_id);
CREATE INDEX IF NOT EXISTS idx_traces_key_ended ON request_traces(gateway_api_key_id, ended_at, trace_id);
CREATE INDEX IF NOT EXISTS idx_traces_apikey_ended ON request_traces(api_key_name, ended_at, trace_id);
CREATE INDEX IF NOT EXISTS idx_traces_phase_ended ON request_traces(phase, ended_at);
CREATE INDEX IF NOT EXISTS idx_traces_has_payload ON request_traces(ended_at) WHERE has_payload = 1;

CREATE INDEX IF NOT EXISTS idx_channel_attempts_created ON channel_attempts(
    created_at, channel_name, channel_model_name, trace_id);
CREATE INDEX IF NOT EXISTS idx_channel_attempts_trace ON channel_attempts(trace_id, channel_model_name);
`

// legacyTimestampMs 把旧表的文本时间（'2026-01-02T03:04:05.123' / '2026-01-02 03:04:05'，
// 均按 UTC 解释）转换成 epoch 毫秒。julianday 同时接受 T/空格分隔和任意小数位；
// substr(...,1,23) 截到毫秒精度，避免 9 位纳秒浮点误差。
const legacyTimestampMs = `COALESCE(CAST(ROUND((julianday(substr(replace(COALESCE(created_at, ''), 'T', ' '), 1, 23)) - 2440587.5) * 86400000.0) AS INTEGER), 0)`

// migrateLogSchemaV2 按状态幂等地把日志相关表升级到 v2 结构。
func migrateLogSchemaV2(conn *sql.DB) error {
	var hasPayloadCol int
	if err := conn.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info('request_logs') WHERE name='request_headers'`).Scan(&hasPayloadCol); err != nil {
		return fmt.Errorf("探测 request_logs 旧结构: %w", err)
	}
	if hasPayloadCol == 0 {
		// 已是新结构（或全新库）：补齐可能缺失的表/索引后返回。
		return execDDLScript(conn, v2TablesDDL, v2IndexesDDL)
	}

	slog.Info("检测到旧版请求日志结构，开始 v2 重建与回填")
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 1) 旧表改名（旧索引随表保留，删除旧表时一并释放名字）
	if _, err := tx.Exec(`ALTER TABLE request_logs RENAME TO request_logs_legacy`); err != nil {
		return fmt.Errorf("重命名旧 request_logs: %w", err)
	}
	// 2) 建新表
	if err := execDDLScriptTx(tx, v2TablesDDL); err != nil {
		return fmt.Errorf("创建 v2 表: %w", err)
	}
	// 3) 复制事件明细（保留原 id，时间文本 -> epoch ms）
	logCopySQL := fmt.Sprintf(`INSERT INTO request_logs (
		id, trace_id, phase, status, message, retry_index,
		model_name, channel_name, channel_model_name, api_key_name, gateway_api_key_id,
		reasoning_effort, route_source, protocol,
		response_time_ms, first_byte_ms, prompt_tokens, completion_tokens, total_tokens, created_at)
	SELECT id, trace_id, phase, COALESCE(status, ''), COALESCE(message, ''), COALESCE(retry_index, 0),
		COALESCE(model_name, ''), COALESCE(channel_name, ''), COALESCE(channel_model_name, ''), COALESCE(api_key_name, ''),
		gateway_api_key_id, reasoning_effort, route_source, protocol,
		response_time_ms, first_byte_ms,
		COALESCE(prompt_tokens, 0), COALESCE(completion_tokens, 0), COALESCE(total_tokens, 0),
		%s
	FROM request_logs_legacy`, legacyTimestampMs)
	if _, err := tx.Exec(logCopySQL); err != nil {
		return fmt.Errorf("复制事件明细: %w", err)
	}
	// 4) 原始请求头/体拆到 payload 表（旧表上它们只写在 trace 起始行）
	payloadCopySQL := fmt.Sprintf(`INSERT OR REPLACE INTO request_log_payloads
		(trace_id, log_id, created_at, request_headers, request_body)
	SELECT trace_id, id, %s, request_headers, request_body
	FROM request_logs_legacy
	WHERE phase = 'start' AND (request_headers IS NOT NULL OR request_body IS NOT NULL)`, legacyTimestampMs)
	if _, err := tx.Exec(payloadCopySQL); err != nil {
		return fmt.Errorf("拆分原始请求数据: %w", err)
	}
	// 5) 按 trace 聚合生成 request_traces
	if _, err := tx.Exec(traceBuildSQL("request_logs_legacy")); err != nil {
		return fmt.Errorf("聚合 request_traces: %w", err)
	}
	// 6) 删除旧表（连同其上的全部旧索引）
	if _, err := tx.Exec(`DROP TABLE request_logs_legacy`); err != nil {
		return fmt.Errorf("删除旧 request_logs: %w", err)
	}
	// 7) 建新索引
	if err := execDDLScriptTx(tx, v2IndexesDDL); err != nil {
		return fmt.Errorf("创建 v2 索引: %w", err)
	}
	// 8) 从明细重算统计立方体
	if err := rebuildStatsCubesTx(tx); err != nil {
		return fmt.Errorf("回填统计立方体: %w", err)
	}
	if _, err := tx.Exec(`ANALYZE`); err != nil {
		slog.Warn("ANALYZE 失败（忽略）", "error", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交 v2 迁移: %w", err)
	}
	slog.Info("请求日志 v2 结构迁移完成")
	return nil
}

// rebuildStatsCubesTx 从 request_traces / request_logs 全量重算四张统计立方体。
// 迁移回填与「统计修复」共用。
func rebuildStatsCubesTx(tx *sql.Tx) error {
	for _, t := range []string{"log_stats_daily", "log_stats_hourly", "channel_stats_daily", "channel_stats_hourly"} {
		if _, err := tx.Exec("DELETE FROM " + t); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(traceCubeInsertSQL("log_stats_daily", "date(started_at / 1000, 'unixepoch', '+8 hours')", "day")); err != nil {
		return err
	}
	if _, err := tx.Exec(traceCubeInsertSQL("log_stats_hourly", "(started_at / 3600000) * 3600", "hour_bucket")); err != nil {
		return err
	}
	if _, err := tx.Exec(channelCubeInsertSQL("channel_stats_daily", "date(created_at / 1000, 'unixepoch', '+8 hours')", "day")); err != nil {
		return err
	}
	if _, err := tx.Exec(channelCubeInsertSQL("channel_stats_hourly", "(created_at / 3600000) * 3600", "hour_bucket")); err != nil {
		return err
	}
	return nil
}

// traceCubeInsertSQL 生成请求级立方体的全量回填 SQL。
func traceCubeInsertSQL(table, bucketExpr, bucketCol string) string {
	return `INSERT INTO ` + table + ` (
		` + bucketCol + `, model_name, channel_name, channel_model_name, gateway_api_key_id, api_key_name,
		requests, success, fail, interrupted, retry_traces, attempted,
		prompt_tokens, completion_tokens, total_tokens,
		ttfb_sum, ttfb_count, response_ms_sum, response_ms_count, speed_sum, speed_count)
	SELECT
		` + bucketExpr + `,
		model_name, channel_name, channel_model_name, COALESCE(gateway_api_key_id, 0), api_key_name,
		COUNT(*),
		SUM(CASE WHEN phase = 'success' THEN 1 ELSE 0 END),
		SUM(CASE WHEN phase = 'success' THEN 0 ELSE 1 END),
		SUM(CASE WHEN phase = 'interrupted' THEN 1 ELSE 0 END),
		SUM(CASE WHEN retry_count > 0 THEN 1 ELSE 0 END),
		SUM(attempted),
		SUM(prompt_tokens), SUM(completion_tokens), SUM(total_tokens),
		SUM(CASE WHEN phase = 'success' AND first_byte_ms IS NOT NULL AND first_byte_ms > 0 THEN first_byte_ms ELSE 0 END),
		SUM(CASE WHEN phase = 'success' AND first_byte_ms IS NOT NULL AND first_byte_ms > 0 THEN 1 ELSE 0 END),
		SUM(CASE WHEN phase = 'success' THEN response_time_ms ELSE 0 END),
		SUM(CASE WHEN phase = 'success' THEN 1 ELSE 0 END),
		SUM(CASE WHEN phase = 'success' AND completion_tokens > 0 AND response_time_ms > 0
		         THEN completion_tokens * 1000.0 / response_time_ms ELSE 0 END),
		SUM(CASE WHEN phase = 'success' AND completion_tokens > 0 AND response_time_ms > 0 THEN 1 ELSE 0 END)
	FROM request_traces
	GROUP BY 1, 2, 3, 4, 5, 6`
}

// channelCubeInsertSQL 生成渠道尝试级立方体的全量回填 SQL。
// 候选尝试有两个互斥来源：尚未被路由过程清理的 request_logs 候选 start 行，
// 以及清理时迁移出来的 channel_attempts；成功指标仍来自 request_logs 终态行。
func channelCubeInsertSQL(table, bucketExpr, bucketCol string) string {
	return `INSERT INTO ` + table + ` (
		` + bucketCol + `, channel_name, channel_model_name,
		attempts, success, prompt_tokens, completion_tokens, total_tokens,
		ttfb_sum, ttfb_count, response_ms_sum, response_ms_count, speed_sum, speed_count)
	SELECT
		bucket_col, channel_name, channel_model_name,
		SUM(attempts), SUM(success),
		SUM(prompt_tokens), SUM(completion_tokens), SUM(total_tokens),
		SUM(ttfb_sum), SUM(ttfb_count), SUM(response_ms_sum), SUM(response_ms_count),
		SUM(speed_sum), SUM(speed_count)
	FROM (
		SELECT ` + bucketExpr + ` AS bucket_col, channel_name, channel_model_name,
		       1 AS attempts, 0 AS success, 0 AS prompt_tokens, 0 AS completion_tokens, 0 AS total_tokens,
		       0 AS ttfb_sum, 0 AS ttfb_count, 0 AS response_ms_sum, 0 AS response_ms_count,
		       0.0 AS speed_sum, 0 AS speed_count
		  FROM channel_attempts
		 WHERE channel_name != ''
		UNION ALL
		SELECT ` + bucketExpr + ` AS bucket_col, channel_name, channel_model_name,
		       1 AS attempts, 0 AS success, 0 AS prompt_tokens, 0 AS completion_tokens, 0 AS total_tokens,
		       0 AS ttfb_sum, 0 AS ttfb_count, 0 AS response_ms_sum, 0 AS response_ms_count,
		       0.0 AS speed_sum, 0 AS speed_count
		  FROM request_logs
		 WHERE phase = 'start' AND channel_name != ''
		UNION ALL
		SELECT ` + bucketExpr + ` AS bucket_col, channel_name, channel_model_name,
		       0 AS attempts, 1 AS success, prompt_tokens, completion_tokens, total_tokens,
		       CASE WHEN first_byte_ms IS NOT NULL AND first_byte_ms > 0 THEN first_byte_ms ELSE 0 END AS ttfb_sum,
		       CASE WHEN first_byte_ms IS NOT NULL AND first_byte_ms > 0 THEN 1 ELSE 0 END AS ttfb_count,
		       COALESCE(response_time_ms, 0) AS response_ms_sum,
		       1 AS response_ms_count,
		       CASE WHEN completion_tokens > 0 AND response_time_ms > 0
		            THEN completion_tokens * 1000.0 / response_time_ms ELSE 0 END AS speed_sum,
		       CASE WHEN completion_tokens > 0 AND response_time_ms > 0 THEN 1 ELSE 0 END AS speed_count
		  FROM request_logs
		 WHERE phase = 'success' AND channel_name != ''
	) t
	GROUP BY 1, 2, 3`
}

// RebuildStatsCubes 供维护接口/测试使用：在写连接上全量重算统计立方体。
func RebuildStatsCubes(conn *sql.DB) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := rebuildStatsCubesTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// traceBuildSQL 从事件明细表（from: request_logs_legacy 或 request_logs）
// 按 trace_id 聚合重建 request_traces 行的 SQL。
func traceBuildSQL(from string) string {
	return `INSERT OR REPLACE INTO request_traces (
		trace_id, started_at, ended_at, model_name, gateway_api_key_id, api_key_name,
		channel_name, channel_model_name, attempted, protocol, reasoning_effort, route_source,
		phase, status, retry_count, skip_count, fail_count,
		response_time_ms, first_byte_ms, prompt_tokens, completion_tokens, total_tokens, has_payload)
	SELECT
		trace_id,
		MIN(created_at), MAX(created_at),
		COALESCE(MAX(CASE WHEN phase = 'start' AND COALESCE(channel_name, '') = '' THEN model_name END), MAX(model_name), ''),
		COALESCE(MAX(CASE WHEN phase = 'start' AND COALESCE(channel_name, '') = '' THEN gateway_api_key_id END), MAX(gateway_api_key_id)),
		COALESCE(MAX(CASE WHEN phase = 'success' THEN NULLIF(api_key_name, '') END), MAX(NULLIF(api_key_name, '')), ''),
		COALESCE(MAX(CASE WHEN phase = 'success' THEN channel_name END), ''),
		COALESCE(MAX(CASE WHEN phase = 'success' THEN channel_model_name END), ''),
		CASE WHEN MAX(CASE WHEN COALESCE(channel_model_name, '') != '' THEN 1 ELSE 0 END) = 1
		       OR EXISTS (SELECT 1 FROM channel_attempts a
		                   WHERE a.trace_id = ` + from + `.trace_id AND a.channel_model_name != '')
		     THEN 1 ELSE 0 END,
		MAX(protocol),
		COALESCE(NULLIF(MAX(CASE WHEN phase = 'success' THEN reasoning_effort END), ''), MAX(NULLIF(reasoning_effort, ''))),
		MAX(route_source),
		CASE WHEN MAX(CASE WHEN phase = 'success' THEN 1 ELSE 0 END) = 1 THEN 'success'
		     WHEN MAX(CASE WHEN phase = 'interrupted' THEN 1 ELSE 0 END) = 1 THEN 'interrupted'
		     WHEN MAX(CASE WHEN phase = 'fail' THEN 1 ELSE 0 END) = 1 THEN 'fail'
		     ELSE 'pending' END,
		CASE WHEN MAX(CASE WHEN phase = 'success' THEN 1 ELSE 0 END) = 1 THEN 'success'
		     WHEN MAX(CASE WHEN phase = 'interrupted' THEN 1 ELSE 0 END) = 1 THEN 'interrupted'
		     WHEN MAX(CASE WHEN phase = 'fail' THEN 1 ELSE 0 END) = 1 THEN COALESCE(MAX(CASE WHEN phase = 'fail' THEN status END), 'error')
		     ELSE 'pending' END,
		SUM(CASE WHEN phase = 'retry' THEN 1 ELSE 0 END),
		SUM(CASE WHEN phase = 'skip' THEN 1 ELSE 0 END),
		SUM(CASE WHEN phase = 'fail' THEN 1 ELSE 0 END),
		COALESCE(MAX(CASE WHEN phase IN ('success', 'fail', 'interrupted') THEN response_time_ms END), 0),
		COALESCE(MAX(CASE WHEN phase = 'success' THEN first_byte_ms END), MAX(first_byte_ms)),
		COALESCE(MAX(CASE WHEN phase = 'success' THEN prompt_tokens END), 0),
		COALESCE(MAX(CASE WHEN phase = 'success' THEN completion_tokens END), 0),
		COALESCE(MAX(CASE WHEN phase = 'success' THEN total_tokens END), 0),
		CASE WHEN EXISTS (SELECT 1 FROM request_log_payloads p WHERE p.trace_id = ` + from + `.trace_id) THEN 1 ELSE 0 END
	FROM ` + from + `
	WHERE trace_id IS NOT NULL AND trace_id != ''
	GROUP BY trace_id`
}

// RebuildLogAggregates 从 request_logs 全量重建 request_traces 与四张统计立方体
// （修复工具 / 测试夹具使用）。
func RebuildLogAggregates(conn *sql.DB) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM request_traces`); err != nil {
		return err
	}
	if _, err := tx.Exec(traceBuildSQL("request_logs")); err != nil {
		return err
	}
	if err := rebuildStatsCubesTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func execDDLScript(conn *sql.DB, scripts ...string) error {
	for _, s := range scripts {
		for _, stmt := range splitStatements(s) {
			if _, err := conn.Exec(stmt); err != nil {
				return fmt.Errorf("执行 DDL 失败: %w", err)
			}
		}
	}
	return nil
}

func execDDLScriptTx(tx *sql.Tx, scripts ...string) error {
	for _, s := range scripts {
		for _, stmt := range splitStatements(s) {
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("执行 DDL 失败: %w", err)
			}
		}
	}
	return nil
}

func splitStatements(script string) []string {
	var out []string
	start := 0
	for i := 0; i < len(script); i++ {
		if script[i] == ';' {
			if s := trimSpace(script[start:i]); s != "" {
				out = append(out, s)
			}
			start = i + 1
		}
	}
	if s := trimSpace(script[start:]); s != "" {
		out = append(out, s)
	}
	return out
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\n' || s[0] == '\r' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 {
		c := s[len(s)-1]
		if c == ' ' || c == '\n' || c == '\r' || c == '\t' {
			s = s[:len(s)-1]
		} else {
			break
		}
	}
	return s
}
