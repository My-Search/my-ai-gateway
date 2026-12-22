package config_test

import (
	"testing"

	"github.com/my-search/my-ai-gateway/internal/config"
)

func clearEnv(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		t.Setenv(k, "")
	}
}

func TestConfigDefaultsToSQLite(t *testing.T) {
	clearEnv(t, "MAG_DB_DRIVER", "MAG_MYSQL_DSN", "MAG_MYSQL_HOST", "MAG_MYSQL_PORT",
		"MAG_MYSQL_USER", "MAG_MYSQL_PASSWORD", "MAG_MYSQL_DATABASE")
	cfg := config.Load()
	if cfg.DBDriver != config.DBDriverSQLite {
		t.Errorf("default DBDriver = %q, want sqlite", cfg.DBDriver)
	}
	if cfg.IsMySQL() {
		t.Error("IsMySQL must be false by default")
	}
	if cfg.MySQLHost != "127.0.0.1" || cfg.MySQLPort != "3306" || cfg.MySQLUser != "root" || cfg.MySQLDatabase != "my_ai_gateway" {
		t.Errorf("unexpected MySQL defaults: %+v", cfg)
	}
}

func TestConfigMySQLFromEnv(t *testing.T) {
	clearEnv(t, "MAG_DB_DRIVER", "MAG_MYSQL_DSN")
	t.Setenv("MAG_DB_DRIVER", "mysql")
	t.Setenv("MAG_MYSQL_HOST", "db.internal")
	t.Setenv("MAG_MYSQL_PORT", "3307")
	t.Setenv("MAG_MYSQL_USER", "gateway")
	t.Setenv("MAG_MYSQL_PASSWORD", "s3cret")
	t.Setenv("MAG_MYSQL_DATABASE", "gateway_db")
	t.Setenv("MAG_MYSQL_DSN", "  gateway:s3cret@tcp(db.internal:3307)/gateway_db  ")

	cfg := config.Load()
	if cfg.DBDriver != config.DBDriverMySQL || !cfg.IsMySQL() {
		t.Fatalf("DBDriver = %q, want mysql", cfg.DBDriver)
	}
	if cfg.MySQLHost != "db.internal" || cfg.MySQLPort != "3307" || cfg.MySQLUser != "gateway" ||
		cfg.MySQLPassword != "s3cret" || cfg.MySQLDatabase != "gateway_db" {
		t.Errorf("discrete fields not parsed: %+v", cfg)
	}
	if cfg.MySQLDSN != "gateway:s3cret@tcp(db.internal:3307)/gateway_db" {
		t.Errorf("MySQLDSN = %q", cfg.MySQLDSN)
	}
}

func TestConfigMariaDBNormalisedToMySQL(t *testing.T) {
	clearEnv(t, "MAG_MYSQL_DSN")
	t.Setenv("MAG_DB_DRIVER", "  MariaDB ")
	cfg := config.Load()
	if cfg.DBDriver != config.DBDriverMySQL || !cfg.IsMySQL() {
		t.Errorf("mariadb not normalised: %q", cfg.DBDriver)
	}
}

func TestConfigExplicitSQLite(t *testing.T) {
	clearEnv(t, "MAG_MYSQL_DSN")
	t.Setenv("MAG_DB_DRIVER", "SQLite")
	t.Setenv("MAG_DB_PATH", "/tmp/x.db")
	cfg := config.Load()
	if cfg.IsMySQL() || cfg.DBDriver != config.DBDriverSQLite {
		t.Errorf("explicit sqlite not honoured: %q", cfg.DBDriver)
	}
	if cfg.DBPath != "/tmp/x.db" {
		t.Errorf("DBPath = %q", cfg.DBPath)
	}
}
