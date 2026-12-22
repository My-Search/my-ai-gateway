package db

import (
	"strings"
	"testing"
)

func TestRewriteForMySQL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "insert or ignore",
			in:   "INSERT OR IGNORE INTO channel_models (channel_id, model_name) VALUES (?, ?)",
			want: "INSERT IGNORE INTO channel_models (channel_id, model_name) VALUES (?, ?)",
		},
		{
			name: "insert or replace",
			in:   "insert or replace INTO admin_config (config_key, config_value) VALUES (?, ?)",
			want: "REPLACE INTO admin_config (config_key, config_value) VALUES (?, ?)",
		},
		{
			name: "on conflict do update with excluded",
			in:   "INSERT INTO request_traces (trace_id, model_name, ended_at) VALUES (?, ?, ?) ON CONFLICT(trace_id) DO UPDATE SET model_name = CASE WHEN excluded.model_name != '' THEN excluded.model_name ELSE model_name END, ended_at = excluded.ended_at",
			want: "INSERT INTO request_traces (trace_id, model_name, ended_at) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE model_name = CASE WHEN VALUES(model_name) != '' THEN VALUES(model_name) ELSE model_name END, ended_at = VALUES(ended_at)",
		},
		{
			name: "on conflict with nested parens in conflict target",
			in:   "INSERT INTO t (a, b) VALUES (?, ?) ON CONFLICT(a, b) DO UPDATE SET b = excluded.b",
			want: "INSERT INTO t (a, b) VALUES (?, ?) ON DUPLICATE KEY UPDATE b = VALUES(b)",
		},
		{
			name: "scalar max min",
			in:   "UPDATE request_traces SET total_tokens = MAX(total_tokens, ?), min_value = MIN(min_value, ?) WHERE trace_id = ?",
			want: "UPDATE request_traces SET total_tokens = GREATEST(total_tokens, ?), min_value = LEAST(min_value, ?) WHERE trace_id = ?",
		},
		{
			name: "aggregate max min kept",
			in:   "SELECT MAX(started_at), MIN(started_at), COUNT(*) FROM request_traces",
			want: "SELECT MAX(started_at), MIN(started_at), COUNT(*) FROM request_traces",
		},
		{
			name: "nested scalar max",
			in:   "SELECT MAX(a, MAX(b, c)) FROM t",
			want: "SELECT GREATEST(a, GREATEST(b, c)) FROM t",
		},
		{
			name: "quoted literals untouched",
			in:   "SELECT 'INSERT OR IGNORE', 'excluded.x', 'MAX(a, b)', \"datetime('now')\" FROM t WHERE name = 'datetime(col)'",
			want: "SELECT 'INSERT OR IGNORE', 'excluded.x', 'MAX(a, b)', \"datetime('now')\" FROM t WHERE name = 'datetime(col)'",
		},
		{
			name: "datetime forms",
			in:   "SELECT COUNT(*) FROM circuit_breaker_state WHERE datetime(expire_at) <= datetime('now') AND datetime(?) > datetime(started_at)",
			want: "SELECT COUNT(*) FROM circuit_breaker_state WHERE expire_at <= UTC_TIMESTAMP(3) AND ? > started_at",
		},
		{
			name: "plain datetime(now) only",
			in:   "UPDATE t SET ts = datetime('now') WHERE id = ?",
			want: "UPDATE t SET ts = UTC_TIMESTAMP(3) WHERE id = ?",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RewriteForMySQL(tc.in); got != tc.want {
				t.Errorf("RewriteForMySQL()\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}

func TestMySQLConfigDefaults(t *testing.T) {
	mc, err := mysqlConfig(MySQLOptions{})
	if err != nil {
		t.Fatalf("mysqlConfig: %v", err)
	}
	if mc.User != "root" || mc.Addr != "127.0.0.1:3306" || mc.DBName != "my_ai_gateway" {
		t.Errorf("unexpected defaults: user=%q addr=%q db=%q", mc.User, mc.Addr, mc.DBName)
	}
	if mc.ParseTime {
		t.Errorf("ParseTime must be false to keep string timestamps")
	}
	if mc.Collation != "utf8mb4_bin" {
		t.Errorf("collation = %q", mc.Collation)
	}
	if mc.Params["charset"] != "utf8mb4" {
		t.Errorf("charset = %q", mc.Params["charset"])
	}
	if got := mc.Params["sql_mode"]; strings.Contains(got, "ONLY_FULL_GROUP_BY") || !strings.Contains(got, "STRICT_TRANS_TABLES") {
		t.Errorf("sql_mode = %q", got)
	}
	if got := mc.Params["time_zone"]; got != "'+00:00'" {
		t.Errorf("time_zone = %q", got)
	}
}

func TestMySQLConfigDSNOverridesDiscreteFields(t *testing.T) {
	mc, err := mysqlConfig(MySQLOptions{
		DSN:      "alice:secret@tcp(db.internal:3307)/custom_db",
		Host:     "ignored",
		Port:     "1111",
		User:     "ignored",
		Password: "ignored",
		Database: "ignored",
	})
	if err != nil {
		t.Fatalf("mysqlConfig: %v", err)
	}
	if mc.User != "alice" || mc.Passwd != "secret" || mc.Addr != "db.internal:3307" || mc.DBName != "custom_db" {
		t.Errorf("DSN fields not honoured: user=%q addr=%q db=%q", mc.User, mc.Addr, mc.DBName)
	}
	// Defaults still applied on top of a bare DSN.
	if mc.Params["charset"] != "utf8mb4" || mc.Collation != "utf8mb4_bin" {
		t.Errorf("defaults not applied to bare DSN: collation=%q params=%v", mc.Collation, mc.Params)
	}
}

func TestMySQLConfigRequiresDatabase(t *testing.T) {
	if _, err := mysqlConfig(MySQLOptions{DSN: "root:pw@tcp(127.0.0.1:3306)/"}); err == nil {
		t.Fatal("expected error when database name is missing")
	}
}

func TestMySQLDSNForLogMasksPassword(t *testing.T) {
	got := MySQLDSNForLog(MySQLOptions{
		Host:     "mysql",
		Port:     "3306",
		User:     "myai",
		Password: "super-secret-password",
		Database: "my_ai_gateway",
	})
	if strings.Contains(got, "super-secret-password") {
		t.Errorf("password leaked in log DSN: %s", got)
	}
	if !strings.Contains(got, "***") || !strings.Contains(got, "my_ai_gateway") {
		t.Errorf("unexpected masked DSN: %s", got)
	}
}

func TestSplitSQLStatements(t *testing.T) {
	script := `-- header comment
CREATE TABLE a (id INT);
-- another comment
CREATE TABLE b (name VARCHAR(32) DEFAULT 'x;y');
INSERT IGNORE INTO b (name) VALUES ('it''s;fine');
`
	got := splitSQLStatements(script)
	if len(got) != 3 {
		t.Fatalf("got %d statements: %#v", len(got), got)
	}
	if !strings.HasPrefix(got[0], "CREATE TABLE a") || !strings.HasPrefix(got[1], "CREATE TABLE b") {
		t.Errorf("unexpected statements: %#v", got)
	}
	if !strings.Contains(got[2], "it''s;fine") {
		t.Errorf("semicolon or quote inside literal split statement: %s", got[2])
	}
}
