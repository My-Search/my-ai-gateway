package store

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// newSemaphoreStore builds a Store over an in-memory database. The semaphore is
// independent of the database, so the schema does not matter here.
func newSemaphoreStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:?_pragma=busy_timeout(30000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(8)
	t.Cleanup(func() { db.Close() })
	return New(db, nil)
}

// TestHeavySemaphoreCapsConcurrency pins the cap: at most
// heavyQueryConcurrency heavy queries may hold a slot at once, and the cap is
// actually reached (so the test would fail if the semaphore were a no-op).
func TestHeavySemaphoreCapsConcurrency(t *testing.T) {
	st := newSemaphoreStore(t)

	var inFlight, peak int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := st.acquireHeavy(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			// 计数必须在拿到槽位之后：这才是"同时在跑的重量级查询数"。
			cur := atomic.AddInt64(&inFlight, 1)
			for {
				p := atomic.LoadInt64(&peak)
				if cur <= p || atomic.CompareAndSwapInt64(&peak, p, cur) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			atomic.AddInt64(&inFlight, -1)
			release()
		}()
	}
	wg.Wait()

	if peak > heavyQueryConcurrency {
		t.Errorf("peak concurrent heavy queries = %d, want <= %d", peak, heavyQueryConcurrency)
	}
	if peak < heavyQueryConcurrency {
		t.Errorf("peak concurrent heavy queries = %d, want it to reach %d (cap not exercised)", peak, heavyQueryConcurrency)
	}
}

// TestHeavySemaphoreHonoursContext pins that a cancelled context does not wait
// forever for a slot.
func TestHeavySemaphoreHonoursContext(t *testing.T) {
	st := newSemaphoreStore(t)

	releases := make([]func(), 0, heavyQueryConcurrency)
	for i := 0; i < heavyQueryConcurrency; i++ {
		r, err := st.acquireHeavy(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, r)
	}
	defer func() {
		for _, r := range releases {
			r()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := st.acquireHeavy(ctx); err == nil {
		t.Error("acquireHeavy returned nil error, want context deadline exceeded")
	}
}

// TestHeavySemaphoreReleasedOnQueryError pins that a failing query still frees
// its slot, otherwise one error would permanently shrink the pool.
func TestHeavySemaphoreReleasedOnQueryError(t *testing.T) {
	st := newSemaphoreStore(t)

	if _, err := st.QueryReadOnlyHeavy(context.Background(), "SELECT * FROM does_not_exist"); err == nil {
		t.Fatal("query on a missing table returned no error")
	}

	// 所有槽位都应已释放：能连续拿满 heavyQueryConcurrency 次。
	releases := make([]func(), 0, heavyQueryConcurrency)
	for i := 0; i < heavyQueryConcurrency; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		r, err := st.acquireHeavy(ctx)
		cancel()
		if err != nil {
			t.Fatalf("slot %d not released after a failed query: %v", i, err)
		}
		releases = append(releases, r)
	}
	for _, r := range releases {
		r()
	}
}
