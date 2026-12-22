// Package config holds all runtime configuration for the gateway.
//
// Values mirror the original Spring Boot application.yml so that an existing
// deployment can be replaced without touching docker-compose.yml or .env files.
package config

import (
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultPort matches server.port in the original application.yml.
	DefaultPort = 1399

	// DefaultDBPath is where SQLite lives inside the container.
	// The compose file bind-mounts ./data -> /app/data, so this survives rebuilds.
	DefaultDBPath = "data/gateway.db"

	// DefaultJWTSecret is the value the Java build shipped as the app.jwt.secret
	// fallback. It is no longer used for signing: it is public, so anyone able to
	// read this repository could forge admin tokens. It is kept only so startup
	// can detect the legacy value and replace it (see resolveJWTSecret).
	DefaultJWTSecret = "my-ai-gateway-jwt-secret-key-2024-change-in-production"

	// DefaultJWTExpirationMs matches app.jwt.expiration (365 days).
	DefaultJWTExpirationMs = int64(31536000000)

	// ApplicationName is used as the Prometheus `application` tag.
	ApplicationName = "my-ai-gateway"
)

// Database drivers accepted by MAG_DB_DRIVER. SQLite stays the default so an
// unconfigured deployment behaves exactly as before.
const (
	DBDriverSQLite = "sqlite"
	DBDriverMySQL  = "mysql"
)

// Config is the fully resolved runtime configuration.
type Config struct {
	Port          int
	DBDriver      string // "sqlite" (default) or "mysql"
	DBPath        string
	JWTSecret     string
	JWTExpiration int64 // milliseconds
	ActuatorToken string
	UploadDir     string
	StaticDir     string

	// MySQL settings, only used when DBDriver == "mysql". MySQLDSN, when set,
	// takes precedence over the discrete host/port/user/password/database fields.
	MySQLDSN      string
	MySQLHost     string
	MySQLPort     string
	MySQLUser     string
	MySQLPassword string
	MySQLDatabase string
}

// IsMySQL reports whether the MySQL backend is selected.
func (c *Config) IsMySQL() bool { return c.DBDriver == DBDriverMySQL }

// Load reads configuration from the environment, falling back to the same
// defaults the Java build used. Environment variable names are preserved
// (APP_JWT_SECRET, ACTUATOR_ACCESS_TOKEN) plus a few Go-specific additions.
func Load() *Config {
	c := &Config{
		Port:          DefaultPort,
		DBDriver:      DBDriverSQLite,
		DBPath:        DefaultDBPath,
		JWTSecret:     "",
		JWTExpiration: DefaultJWTExpirationMs,
		UploadDir:     "data/uploads",
		MySQLHost:     "127.0.0.1",
		MySQLPort:     "3306",
		MySQLUser:     "root",
		MySQLDatabase: "my_ai_gateway",
	}

	// Database driver: unset or "sqlite" keeps the SQLite file backend; "mysql"
	// (or "mariadb") switches to MySQL using MAG_MYSQL_DSN or MAG_MYSQL_* fields.
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("MAG_DB_DRIVER"))); v != "" {
		switch v {
		case "mariadb":
			c.DBDriver = DBDriverMySQL
		default:
			c.DBDriver = v
		}
	}
	c.MySQLDSN = strings.TrimSpace(os.Getenv("MAG_MYSQL_DSN"))
	if v := strings.TrimSpace(os.Getenv("MAG_MYSQL_HOST")); v != "" {
		c.MySQLHost = v
	}
	if v := strings.TrimSpace(os.Getenv("MAG_MYSQL_PORT")); v != "" {
		c.MySQLPort = v
	}
	if v := strings.TrimSpace(os.Getenv("MAG_MYSQL_USER")); v != "" {
		c.MySQLUser = v
	}
	c.MySQLPassword = os.Getenv("MAG_MYSQL_PASSWORD")
	if v := strings.TrimSpace(os.Getenv("MAG_MYSQL_DATABASE")); v != "" {
		c.MySQLDatabase = v
	}

	// Port: MAG_PORT is preferred; SPRING-style SERVER_PORT also honoured so an
	// operator can keep the old env file working unchanged.
	if v := firstNonEmpty(os.Getenv("MAG_PORT"), os.Getenv("SERVER_PORT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Port = n
		}
	}

	// Database path. MAG_DB_PATH wins; otherwise derive from SPRING_DATASOURCE_URL
	// (the compose file still sets that variable for the Java build).
	if v := os.Getenv("MAG_DB_PATH"); v != "" {
		c.DBPath = v
	} else if v := os.Getenv("SPRING_DATASOURCE_URL"); v != "" {
		if p := parseSQLiteURL(v); p != "" {
			c.DBPath = p
		}
	}

	if v := os.Getenv("APP_JWT_SECRET"); v != "" {
		c.JWTSecret = v
	}
	if v := os.Getenv("MAG_JWT_EXPIRATION_MS"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			c.JWTExpiration = n
		}
	}
	c.ActuatorToken = strings.TrimSpace(os.Getenv("ACTUATOR_ACCESS_TOKEN"))

	if v := os.Getenv("MAG_UPLOAD_DIR"); v != "" {
		c.UploadDir = v
	}
	c.StaticDir = os.Getenv("MAG_STATIC_DIR")

	return c
}

// parseSQLiteURL extracts the file path from a JDBC-style SQLite URL such as
// jdbc:sqlite:/app/data/gateway.db?transaction_mode=IMMEDIATE
func parseSQLiteURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "jdbc:sqlite:")
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
