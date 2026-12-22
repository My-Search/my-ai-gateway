// Command my-ai-gateway is a drop-in replacement for the Java/Spring Boot
// backend of My AI Gateway. It serves the same REST API on the same port with
// the same SQLite database, so upgrades and rollbacks are transparent.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/my-search/my-ai-gateway/internal/auth"
	"github.com/my-search/my-ai-gateway/internal/config"
	"github.com/my-search/my-ai-gateway/internal/db"
	"github.com/my-search/my-ai-gateway/internal/groups"
	"github.com/my-search/my-ai-gateway/internal/httpx"
	"github.com/my-search/my-ai-gateway/internal/metrics"
	"github.com/my-search/my-ai-gateway/internal/relay"
	"github.com/my-search/my-ai-gateway/internal/relay/logsvc"
	"github.com/my-search/my-ai-gateway/internal/server"
	"github.com/my-search/my-ai-gateway/internal/service"
	"github.com/my-search/my-ai-gateway/internal/store"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg := config.Load()
	secret, err := resolveJWTSecret(cfg)
	if err != nil {
		slog.Error("JWT 密钥初始化失败", "error", err)
		os.Exit(1)
	}
	cfg.JWTSecret = secret
	validateSecret(cfg.JWTSecret)

	var (
		conn     *sql.DB
		readConn *sql.DB
		dialect  = db.DialectSQLite
	)
	switch cfg.DBDriver {
	case config.DBDriverSQLite:
		conn, err = db.Open(cfg.DBPath)
		if err != nil {
			slog.Error("打开数据库失败", "error", err)
			os.Exit(1)
		}
		defer conn.Close()

		if err := db.Migrate(conn); err != nil {
			slog.Error("数据库迁移失败", "error", err)
			os.Exit(1)
		}

		// Reclaim the space past log cleanups left stranded inside the file and arm
		// incremental auto-vacuum so future deletions are released automatically.
		// No-op once the database is already in incremental mode. Runs before the
		// read-only pool is opened so VACUUM has exclusive access.
		if err := db.EnsureIncrementalVacuum(conn, cfg.DBPath); err != nil {
			slog.Error("启用数据库增量回收失败", "error", err)
			os.Exit(1)
		}

		readConn = db.OpenReadOnly(cfg.DBPath)
		if readConn != nil {
			defer readConn.Close()
		}
		slog.Info("数据库已连接", "driver", "sqlite", "path", cfg.DBPath)

	case config.DBDriverMySQL:
		dialect = db.DialectMySQL
		opt := db.MySQLOptions{
			DSN:      cfg.MySQLDSN,
			Host:     cfg.MySQLHost,
			Port:     cfg.MySQLPort,
			User:     cfg.MySQLUser,
			Password: cfg.MySQLPassword,
			Database: cfg.MySQLDatabase,
		}
		conn, err = db.OpenMySQL(opt)
		if err != nil {
			slog.Error("打开 MySQL 数据库失败", "error", err)
			os.Exit(1)
		}
		defer conn.Close()

		if err := db.MigrateMySQL(conn); err != nil {
			slog.Error("MySQL 数据库初始化失败", "error", err)
			os.Exit(1)
		}
		// MySQL uses one pool for reads and writes: the server side is built for
		// concurrent connections, so the SQLite WAL read-only pool is unnecessary.
		slog.Info("数据库已连接", "driver", "mysql", "dsn", db.MySQLDSNForLog(opt))

	default:
		slog.Error("不支持的数据库驱动", "MAG_DB_DRIVER", cfg.DBDriver, "supported", "sqlite, mysql")
		os.Exit(1)
	}

	st := store.NewWithDialect(dialect, conn, readConn)

	// 动态小组成员物化：启动时兜底同步一次（渠道模型变更路径上也会增量触发）。
	if n, err := groups.SyncAll(context.Background(), st); err != nil {
		slog.Warn("动态小组成员启动同步失败", "error", err)
	} else if n > 0 {
		slog.Info("动态小组成员启动同步完成", "changedMembers", n)
	}

	cfgSvc := service.NewConfigService(st)

	metricsRegistry := metrics.NewRegistry()
	sessions := auth.NewSessionStore()
	tokens := auth.NewTokenProvider(cfg.JWTSecret, cfg.JWTExpiration)

	relayCore := relay.NewRelayCore(st)

	// 数据脱敏开关：与超时上下限一致，逐请求读取系统配置（masking_enabled，
	// 默认关闭），设置页改动即时生效。
	relayCore.MaskingEnabledFn = func() bool {
		return cfgSvc.GetValue(context.Background(), service.KeyMaskingEnabled, "0") == "1"
	}

	logSSE := logsvc.NewLogSseService()
	logWriter := logsvc.NewLogWriter(st, logSSE, cfgSvc)
	relayCore.LogWriter = logWriter

	dashCache := server.NewDashCache()

	app := server.New(server.Deps{
		DashCache: dashCache,
		Cfg:       cfg,
		Store:     st,
		Config:    cfgSvc,
		Sessions:  sessions,
		Tokens:    tokens,
		Metrics:   metricsRegistry,
		Relay:     relayCore,
		LogSSE:    logSSE,
	})

	// --- Circuit breaker + background tasks (Java services + schedule package) ---
	circuitBreaker := server.WireRelayRuntime(relayCore, st, cfgSvc, metricsRegistry)
	stopTasks := server.StartBackgroundTasks(relayCore, st, cfgSvc, circuitBreaker)

	// Background maintenance: expire idle sessions.
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for range t.C {
			sessions.Cleanup()
		}
	}()

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
	r.RedirectTrailingSlash = false
	r.RedirectFixedPath = false
	r.HandleMethodNotAllowed = true
	r.MaxMultipartMemory = 10 << 20

	app.Register(r)

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           r,
		ReadHeaderTimeout: 30 * time.Second,
		// Streaming responses manage their own timeouts, mirroring
		// spring.mvc.async.request-timeout=-1.
		IdleTimeout: 0,
	}

	go func() {
		dbInfo := cfg.DBPath
	if cfg.IsMySQL() {
		dbInfo = db.MySQLDSNForLog(db.MySQLOptions{
			DSN: cfg.MySQLDSN, Host: cfg.MySQLHost, Port: cfg.MySQLPort,
			User: cfg.MySQLUser, Password: cfg.MySQLPassword, Database: cfg.MySQLDatabase,
		})
	}
	slog.Info("My AI Gateway 启动", "port", cfg.Port, "dbDriver", cfg.DBDriver, "db", dbInfo)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("HTTP 服务异常", "error", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	slog.Info("正在关闭服务...")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		slog.Warn("优雅关闭超时", "error", err)
	}
	stopTasks()
	app.Shutdown()
	slog.Info("服务已停止")
}

func validateSecret(secret string) {
	const defaultSecret = "my-ai-gateway-jwt-secret-key-2024-change-in-production"
	if secret == "" {
		slog.Warn("⚠️ app.jwt.secret 为空！JWT 签名将失败，请通过环境变量 APP_JWT_SECRET 配置密钥")
		return
	}
	if secret == defaultSecret {
		slog.Warn("⚠️ 检测到 JWT 密钥仍为内置默认值！生产环境存在被伪造管理后台 Token 的风险，" +
			"请通过环境变量 APP_JWT_SECRET 设置一个高熵随机密钥（建议 ≥ 64 字节）")
	}
	if len([]byte(secret)) < 32 {
		slog.Warn("⚠️ app.jwt.secret 长度不足 32 字节，无法满足 HS256 安全强度要求，请设置更长的密钥")
	}
}

var _ = httpx.OK
