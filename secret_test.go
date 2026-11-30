package main

import (
	"testing"

	"github.com/my-search/my-ai-gateway/internal/config"
)

func TestResolveJWTSecretGeneratesAndPersists(t *testing.T) {
	t.Setenv(secretFileEnv, t.TempDir())
	t.Setenv(legacySecretEnv, "0")

	first, err := resolveJWTSecret(&config.Config{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(first) < 64 {
		t.Errorf("generated secret is %d chars, want >= 64", len(first))
	}
	second, err := resolveJWTSecret(&config.Config{})
	if err != nil {
		t.Fatalf("unexpected error on reload: %v", err)
	}
	if first != second {
		t.Error("generated secret was not reused across restarts")
	}
}

func TestResolveJWTSecretKeepsConfiguredValue(t *testing.T) {
	t.Setenv(secretFileEnv, t.TempDir())
	const configured = "configured-secret-that-is-long-enough"
	got, err := resolveJWTSecret(&config.Config{JWTSecret: configured})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != configured {
		t.Errorf("got %q, want the configured value", got)
	}
}

func TestResolveJWTSecretLegacyEscapeHatch(t *testing.T) {
	t.Setenv(secretFileEnv, t.TempDir())
	t.Setenv(legacySecretEnv, "1")
	got, err := resolveJWTSecret(&config.Config{JWTSecret: config.DefaultJWTSecret})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != config.DefaultJWTSecret {
		t.Errorf("got %q, want the legacy default", got)
	}
}
