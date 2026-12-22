package db

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

//go:embed mysql_schema.sql
var mysqlSchemaSQL string

//go:embed mysql_seed.sql
var mysqlSeedSQL string

// MySQLOptions carries the MySQL connection settings resolved from config.
// DSN, when non-empty, wins over the discrete fields.
type MySQLOptions struct {
	DSN      string
	Host     string
	Port     string
	User     string
	Password string
	Database string
}

// mysqlSQLMode keeps strict data validation but drops ONLY_FULL_GROUP_BY, which
// SQLite does not enforce (several aggregate queries select non-grouped columns
// or group by aliases/positions).
const mysqlSQLMode = "'STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION'"

// mysqlConfig resolves the driver config, applying the connection defaults the
// application depends on (utf8mb4 + binary collation for SQLite-compatible
// equality, UTC session timezone, tolerant sql_mode, no multi statements).
func mysqlConfig(opt MySQLOptions) (*mysql.Config, error) {
	var mc *mysql.Config
	if dsn := strings.TrimSpace(opt.DSN); dsn != "" {
		parsed, err := mysql.ParseDSN(dsn)
		if err != nil {
			return nil, fmt.Errorf("解析 MAG_MYSQL_DSN 失败: %w", err)
		}
		mc = parsed
	} else {
		host := strings.TrimSpace(opt.Host)
		if host == "" {
			host = "127.0.0.1"
		}
		port := strings.TrimSpace(opt.Port)
		if port == "" {
			port = "3306"
		}
		user := strings.TrimSpace(opt.User)
		if user == "" {
			user = "root"
		}
		dbname := strings.TrimSpace(opt.Database)
		if dbname == "" {
			dbname = "my_ai_gateway"
		}
		mc = mysql.NewConfig()
		mc.User = user
		mc.Passwd = opt.Password
		mc.Net = "tcp"
		mc.Addr = net.JoinHostPort(host, port)
		mc.DBName = dbname
	}
	if strings.TrimSpace(mc.DBName) == "" {
		return nil, fmt.Errorf("MySQL 未指定数据库名（请在 DSN 中指定或设置 MAG_MYSQL_DATABASE）")
	}
	// Keep DATETIME values as strings so the row helpers behave the same as on SQLite.
	mc.ParseTime = false
	mc.MultiStatements = false
	mc.InterpolateParams = false
	if mc.Collation == "" {
		mc.Collation = "utf8mb4_bin"
	}
	if mc.Params == nil {
		mc.Params = make(map[string]string)
	}
	if _, ok := mc.Params["charset"]; !ok {
		mc.Params["charset"] = "utf8mb4"
	}
	if _, ok := mc.Params["time_zone"]; !ok {
		mc.Params["time_zone"] = "'+00:00'"
	}
	if _, ok := mc.Params["sql_mode"]; !ok {
		mc.Params["sql_mode"] = mysqlSQLMode
	}
	return mc, nil
}

// MySQLDSNForLog strips credentials from a DSN so startup logs never leak
// passwords.
func MySQLDSNForLog(opt MySQLOptions) string {
	mc, err := mysqlConfig(opt)
	if err != nil {
		return "(invalid dsn)"
	}
	masked := mc.Clone()
	masked.Passwd = "***"
	return masked.FormatDSN()
}

// OpenMySQL opens and pings the MySQL pool.
func OpenMySQL(opt MySQLOptions) (*sql.DB, error) {
	mc, err := mysqlConfig(opt)
	if err != nil {
		return nil, err
	}
	conn, err := sql.Open("mysql", mc.FormatDSN())
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	conn.SetMaxOpenConns(25)
	conn.SetMaxIdleConns(5)
	conn.SetConnMaxLifetime(10 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := conn.PingContext(ctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("ping mysql (%s:%s/%s): %w", mc.Addr, mc.Net, mc.DBName, err)
	}
	return conn, nil
}

// MigrateMySQL creates the final MySQL schema and seeds the default rows.
//
// MySQL databases are always initialized directly to the final schema (see
// mysql_schema.sql), which is equivalent to replaying update.sql plus the v2
// log redesign on SQLite. Every statement is idempotent so restarts are cheap.
func MigrateMySQL(conn *sql.DB) error {
	slog.Info("=== 开始 MySQL 数据库初始化 ===")
	if err := execMySQLScript(conn, mysqlSchemaSQL, "创建 MySQL 表结构"); err != nil {
		return err
	}
	if err := execMySQLScript(conn, mysqlSeedSQL, "写入 MySQL 种子数据"); err != nil {
		return err
	}
	slog.Info("=== MySQL 数据库初始化完成 ===")
	return nil
}

func execMySQLScript(conn *sql.DB, script, what string) error {
	for _, stmt := range splitSQLStatements(script) {
		if _, err := conn.Exec(stmt); err != nil {
			return fmt.Errorf("%s失败: %w\nSQL: %s", what, err, truncateSQL(stmt))
		}
	}
	return nil
}

// splitSQLStatements splits a DDL/seed script on top-level semicolons, ignoring
// semicolons inside quoted strings and comments. The embedded scripts are
// authored without semicolons in literals, but keeping this parser quote-aware
// avoids surprises when seeds change.
func splitSQLStatements(script string) []string {
	var out []string
	start := 0
	i := 0
	for i < len(script) {
		c := script[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = skipSQLQuoted(script, i)
			continue
		case c == '-' && i+1 < len(script) && script[i+1] == '-' && (i+2 >= len(script) || isSQLSpace(script[i+2])):
			for i < len(script) && script[i] != '\n' {
				i++
			}
			continue
		case c == ';':
			if stmt := strings.TrimSpace(stripSQLComments(script[start:i])); stmt != "" {
				out = append(out, stmt)
			}
			start = i + 1
		}
		i++
	}
	if stmt := strings.TrimSpace(stripSQLComments(script[start:])); stmt != "" {
		out = append(out, stmt)
	}
	return out
}

// stripSQLComments removes leading full-line "--" comments from a statement
// chunk so the server receives bare SQL.
func stripSQLComments(chunk string) string {
	lines := strings.Split(chunk, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func truncateSQL(s string) string {
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}
