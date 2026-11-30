package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/my-search/my-ai-gateway/internal/config"
)

// legacySecretEnv=1 keeps the pre-fix behaviour of signing with the published
// default secret. Intended only for a short rollback window.
const legacySecretEnv = "MAG_ALLOW_DEFAULT_JWT_SECRET"

// secretFileEnv mirrors the data directory used for the catalog cache; the
// generated signing key lives next to it.
const secretFileEnv = "MAG_DATA_DIR"

// resolveJWTSecret picks the token signing key.
//
// APP_JWT_SECRET wins when it is set to something other than the published
// default. Otherwise a random key is generated once and persisted under the
// data directory, so the service still starts with no configuration while no
// attacker can reproduce the signature.
func resolveJWTSecret(cfg *config.Config) (string, error) {
	secret := strings.TrimSpace(cfg.JWTSecret)
	if secret != "" && secret != config.DefaultJWTSecret {
		return cfg.JWTSecret, nil
	}
	if os.Getenv(legacySecretEnv) == "1" {
		// sloglint: intentionally loud, this re-opens token forgery on purpose.
		slog.Warn("⚠️ MAG_ALLOW_DEFAULT_JWT_SECRET=1：仍在使用内置默认 JWT 密钥，任何人都可伪造管理员令牌，" +
			"仅限临时回滚，请立即设置 APP_JWT_SECRET")
		return config.DefaultJWTSecret, nil
	}

	path := jwtSecretFile()
	if raw, err := os.ReadFile(path); err == nil {
		if stored := strings.TrimSpace(string(raw)); len(stored) >= 32 {
			slog.Info("已加载持久化的 JWT 密钥", "path", path)
			return stored, nil
		}
		slog.Warn("持久化的 JWT 密钥长度不足，将重新生成", "path", path)
	}

	buf := make([]byte, 48)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成 JWT 密钥失败: %w", err)
	}
	generated := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("创建密钥目录失败: %w", err)
	}
	if err := os.WriteFile(path, []byte(generated+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("写入 JWT 密钥失败: %w", err)
	}
	slog.Warn("未设置 APP_JWT_SECRET，已生成随机 JWT 密钥并保存；修复前签发的登录令牌已全部失效，请重新登录",
		"path", path)
	return generated, nil
}

// jwtSecretFile is where the generated key is persisted.
func jwtSecretFile() string {
	dir := strings.TrimSpace(os.Getenv(secretFileEnv))
	if dir == "" {
		dir = "data"
	}
	return filepath.Join(dir, "jwt_secret")
}
