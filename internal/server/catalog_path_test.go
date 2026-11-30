package server

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveCatalogPathConfinesWritesToDataDir(t *testing.T) {
	t.Run("默认值可用", func(t *testing.T) {
		got, err := ResolveCatalogPath("data/models.json")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.HasSuffix(got, filepath.Join("data", "models.json")) {
			t.Errorf("got %q, want a path ending in data/models.json", got)
		}
	})

	t.Run("数据目录内的子路径可用", func(t *testing.T) {
		for _, p := range []string{
			"data/uploads/models.json",
			filepath.Join("data", "uploads", "..", "models.json"),
		} {
			if _, err := ResolveCatalogPath(p); err != nil {
				t.Errorf("%q should be accepted: %v", p, err)
			}
		}
	})

	t.Run("数据目录外的路径被拒", func(t *testing.T) {
		for _, p := range []string{
			"/root/haha.txt",
			"../outside.json",
			"data/../../outside.json",
		} {
			if _, err := ResolveCatalogPath(p); err == nil {
				t.Errorf("%q should be rejected", p)
			}
		}
	})

	t.Run("空路径被拒", func(t *testing.T) {
		if _, err := ResolveCatalogPath("  "); err == nil {
			t.Error("blank path should be rejected")
		}
	})
}

func TestResolveCatalogPathHonoursDataDirEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DataDirEnv, dir)

	inside := filepath.Join(dir, "models.json")
	got, err := ResolveCatalogPath(inside)
	if err != nil {
		t.Fatalf("path inside the configured data dir should be accepted: %v", err)
	}
	// Windows may hand back an 8.3 short name for the temp directory; the
	// resolution step normalises it, so compare against the resolved form.
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		base = dir
	}
	if got != filepath.Join(base, "models.json") {
		t.Errorf("got %q, want %q", got, filepath.Join(base, "models.json"))
	}

	if _, err := ResolveCatalogPath(filepath.Join(dir, "..", "escape.json")); err == nil {
		t.Error("a sibling of the data dir should be rejected")
	}
}
