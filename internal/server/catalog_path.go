package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DataDirEnv overrides the directory the gateway owns files in. It defaults to
// "data", the same directory the compose file bind-mounts.
const DataDirEnv = "MAG_DATA_DIR"

// DefaultCatalogPath is the models.dev cache location used when admin_config
// holds no usable value.
const DefaultCatalogPath = "data/models.json"

// dataDir returns the directory the process is allowed to write inside.
func dataDir() string {
	if v := strings.TrimSpace(os.Getenv(DataDirEnv)); v != "" {
		return v
	}
	return "data"
}

// ResolveCatalogPath validates an operator-supplied models.dev data-file path
// and returns the absolute path that may be written.
//
// The configured value used to be handed straight to os.MkdirAll/os.WriteFile,
// so an admin_config entry could point the refresher at any path the process
// could reach (including /root). Confining it to the data directory keeps every
// legitimate value working ("data/models.json", "data/uploads/…") while making
// the write path fixed in advance.
func ResolveCatalogPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("models.dev 数据文件路径为空")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("models.dev 数据文件路径非法")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("models.dev 数据文件路径非法: %w", err)
	}
	base, err := filepath.Abs(dataDir())
	if err != nil {
		return "", fmt.Errorf("数据目录配置非法: %w", err)
	}
	if realBase, err := filepath.EvalSymlinks(base); err == nil {
		base = realBase
	}
	// Resolve symlinks on the part of the target that already exists, so a link
	// planted on the way to the destination cannot smuggle the write outside.
	if resolved, err := resolveExistingPrefix(abs); err == nil {
		abs = resolved
	}
	rel, err := filepath.Rel(base, abs)
	if err != nil || filepath.IsAbs(rel) || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("models.dev 数据文件路径必须位于数据目录内（%s）", base)
	}
	return abs, nil
}

// resolveExistingPrefix resolves symlinks on the longest existing prefix of p
// and re-appends the not-yet-existing remainder.
func resolveExistingPrefix(p string) (string, error) {
	var rest string
	cur := p
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(real, rest), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("无法解析路径 %s", p)
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}
