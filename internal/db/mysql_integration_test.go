package db_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/my-search/my-ai-gateway/internal/db"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// TestMySQLIntegration exercises the real MySQL schema, idempotent migration and
// store-level SQLite->MySQL dialect translation. It is opt-in so normal test
// runs stay dependency-free; point MAG_TEST_MYSQL_DSN at a disposable MySQL 8+
// database (e.g. root:testpass@tcp(127.0.0.1:33306)/my_ai_gateway) to run it.
func TestMySQLIntegration(t *testing.T) {
	dsn := os.Getenv("MAG_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("MAG_TEST_MYSQL_DSN not set; skipping MySQL integration test")
	}
	conn, err := db.OpenMySQL(db.MySQLOptions{DSN: dsn})
	if err != nil {
		t.Fatalf("OpenMySQL: %v", err)
	}
	defer conn.Close()

	// Migration must succeed twice (idempotent restart).
	for i := 0; i < 2; i++ {
		if err := db.MigrateMySQL(conn); err != nil {
			t.Fatalf("MigrateMySQL run %d: %v", i+1, err)
		}
	}

	var tables int
	if err := conn.QueryRow(
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()").Scan(&tables); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tables < 23 {
		t.Errorf("table count = %d, want at least 23", tables)
	}
	for table, min := range map[string]int{"db_schema_version": 55, "admin_config": 14} {
		var n int
		if err := conn.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n < min {
			t.Errorf("%s seed count = %d, want at least %d", table, n, min)
		}
	}

	ctx := context.Background()
	st := store.NewWithDialect(db.DialectMySQL, conn, nil)
	if !st.IsMySQL() || st.IsSQLite() {
		t.Fatal("store dialect not reported as MySQL")
	}

	probe := fmt.Sprintf("dialect_probe_%d", time.Now().UnixNano())
	mustExec := func(q string, args ...any) int64 {
		t.Helper()
		n, err := st.Exec(ctx, q, args...)
		if err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
		return n
	}
	mustQuery := func(q string, args ...any) store.Row {
		t.Helper()
		row, err := st.QueryOne(ctx, q, args...)
		if err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
		return row
	}
	mustExec("CREATE TABLE " + probe + " (id INT PRIMARY KEY, name VARCHAR(64) NOT NULL DEFAULT '', n INT NOT NULL DEFAULT 0, ts DATETIME(3) NULL)")
	defer conn.Exec("DROP TABLE IF EXISTS " + probe)

	// INSERT OR IGNORE: duplicate key must be ignored, not fail.
	if n := mustExec("INSERT OR IGNORE INTO "+probe+" (id, name, n) VALUES (?, ?, ?)", 1, "first", 5); n != 1 {
		t.Errorf("first insert affected %d rows", n)
	}
	if n := mustExec("INSERT OR IGNORE INTO "+probe+" (id, name, n) VALUES (?, ?, ?)", 1, "second", 9); n != 0 {
		t.Errorf("ignored insert affected %d rows", n)
	}

	// ON CONFLICT ... DO UPDATE with excluded.* and scalar MAX -> GREATEST.
	mustExec("INSERT INTO "+probe+" (id, name, n) VALUES (?, ?, ?) ON CONFLICT(id) DO UPDATE SET name = excluded.name, n = MAX(n, excluded.n)", 1, "updated", 3)
	row := mustQuery("SELECT name, n FROM "+probe+" WHERE id = ?", 1)
	if got := row.Str("name"); got != "updated" {
		t.Errorf("name = %q, want updated", got)
	}
	if got := fmt.Sprint(row["n"]); got != "5" {
		t.Errorf("n = %v, want 5 (GREATEST keeps max)", got)
	}

	// datetime('now') / datetime(col) rewrites.
	mustExec("UPDATE "+probe+" SET ts = datetime('now') WHERE id = ?", 1)
	row = mustQuery("SELECT COUNT(*) AS c FROM " + probe + " WHERE datetime(ts) <= datetime('now')")
	if got := fmt.Sprint(row["c"]); got != "1" {
		t.Errorf("datetime comparison count = %v, want 1", got)
	}

	// INSERT OR REPLACE.
	mustExec("INSERT OR REPLACE INTO "+probe+" (id, name, n) VALUES (?, ?, ?)", 1, "replaced", 7)
	row = mustQuery("SELECT name, n FROM "+probe+" WHERE id = ?", 1)
	if row.Str("name") != "replaced" || fmt.Sprint(row["n"]) != "7" {
		t.Errorf("unexpected replaced row: %v", row)
	}

	// Aggregate MAX/MIN must remain aggregates.
	row = mustQuery("SELECT MAX(n) AS mx, MIN(n) AS mn FROM " + probe)
	if fmt.Sprint(row["mx"]) != "7" || fmt.Sprint(row["mn"]) != "7" {
		t.Errorf("aggregate values: %v", row)
	}
}
