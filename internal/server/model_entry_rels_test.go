package server

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/my-search/my-ai-gateway/internal/store"
)

// newEntryRelTestStore 建立入口模型引用校验所需的最小 schema。
func newEntryRelTestStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:?_pragma=busy_timeout(30000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for _, stmt := range []string{
		`CREATE TABLE models (
			id INTEGER PRIMARY KEY AUTOINCREMENT, model_name TEXT NOT NULL,
			rel_mode TEXT DEFAULT 'self_add', inherit_from_model_id INTEGER,
			enabled INTEGER DEFAULT 1, strategy TEXT DEFAULT 'failover')`,
		`CREATE TABLE model_entry_rels (
			id INTEGER PRIMARY KEY AUTOINCREMENT, model_id INTEGER NOT NULL,
			source_model_id INTEGER NOT NULL, weight INTEGER DEFAULT 1,
			reasoning_effort TEXT, enabled INTEGER DEFAULT 1,
			sort_order INTEGER DEFAULT 0, created_at TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("schema: %v", err)
		}
	}
	return store.New(db, nil)
}

func addEntryTestModel(t *testing.T, st *store.Store, name, relMode string, inheritFrom int64, enabled int) int64 {
	t.Helper()
	var inherit any
	if inheritFrom != 0 {
		inherit = inheritFrom
	}
	id, err := st.Insert(context.Background(),
		"INSERT INTO models (model_name, rel_mode, inherit_from_model_id, enabled) VALUES (?, ?, ?, ?)",
		name, relMode, inherit, enabled)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func addEntryRef(t *testing.T, st *store.Store, modelID, sourceID int64) {
	t.Helper()
	if _, err := st.Exec(context.Background(),
		"INSERT INTO model_entry_rels (model_id, source_model_id, sort_order, enabled) VALUES (?, ?, 0, 1)",
		modelID, sourceID); err != nil {
		t.Fatal(err)
	}
}

func TestValidateEntryModelAdditionsRejectsCycle(t *testing.T) {
	st := newEntryRelTestStore(t)
	ctx := context.Background()
	a := addEntryTestModel(t, st, "a", "self_add", 0, 1)
	b := addEntryTestModel(t, st, "b", "self_add", 0, 1)
	addEntryRef(t, st, a, b)

	if ids, errMsg := validateEntryModelAdditions(ctx, st, b, []int64{a}); errMsg == "" || len(ids) != 0 {
		t.Fatalf("cycle add accepted: ids=%v errMsg=%q", ids, errMsg)
	}
	if _, errMsg := validateEntryModelAdditions(ctx, st, a, []int64{a}); errMsg == "" {
		t.Fatal("self reference accepted")
	}
	// 已存在的引用是幂等的：不报错，也不返回新增 ID。
	if ids, errMsg := validateEntryModelAdditions(ctx, st, a, []int64{b}); errMsg != "" || len(ids) != 0 {
		t.Fatalf("duplicate add = ids=%v errMsg=%q, want no-op", ids, errMsg)
	}
}

// TestValidateEntryModelAdditionsRejectsCycleThroughInheritance 覆盖「引用 + 继承」
// 混合成环：B 引用 C、C 继承 A，所以 A 不能再引用 B（A -> B -> C -> A）。
func TestValidateEntryModelAdditionsRejectsCycleThroughInheritance(t *testing.T) {
	st := newEntryRelTestStore(t)
	ctx := context.Background()
	a := addEntryTestModel(t, st, "a", "self_add", 0, 1)
	b := addEntryTestModel(t, st, "b", "self_add", 0, 1)
	c := addEntryTestModel(t, st, "c", "inherit", a, 1)
	addEntryRef(t, st, b, c)

	if ids, errMsg := validateEntryModelAdditions(ctx, st, a, []int64{b}); errMsg == "" || len(ids) != 0 {
		t.Fatalf("cycle through inheritance accepted: ids=%v errMsg=%q", ids, errMsg)
	}
}

func TestValidateEntryModelAdditionsRejectsDisabledSource(t *testing.T) {
	st := newEntryRelTestStore(t)
	ctx := context.Background()
	a := addEntryTestModel(t, st, "a", "self_add", 0, 1)
	b := addEntryTestModel(t, st, "b", "self_add", 0, 0)

	if ids, errMsg := validateEntryModelAdditions(ctx, st, a, []int64{b}); errMsg == "" || len(ids) != 0 {
		t.Fatalf("disabled source accepted: ids=%v errMsg=%q", ids, errMsg)
	}
}