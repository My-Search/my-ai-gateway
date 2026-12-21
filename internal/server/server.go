// Package server wires the HTTP surface. Route paths, response shapes and
// status codes reproduce the Java controllers exactly.
package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/my-search/my-ai-gateway/internal/auth"
	"github.com/my-search/my-ai-gateway/internal/config"
	"github.com/my-search/my-ai-gateway/internal/httpx"
	"github.com/my-search/my-ai-gateway/internal/metrics"
	"github.com/my-search/my-ai-gateway/internal/relay"
	"github.com/my-search/my-ai-gateway/internal/relay/logsvc"
	"github.com/my-search/my-ai-gateway/internal/service"
	"github.com/my-search/my-ai-gateway/internal/store"
)

// Deps are the shared dependencies handed to every handler group.
type Deps struct {
	DashCache *dashCache
	Cfg       *config.Config
	Store     *store.Store
	Config    *service.ConfigService
	Sessions  *auth.SessionStore
	Tokens    *auth.TokenProvider
	Metrics   *metrics.Registry
	Relay     *relay.RelayCore
	LogSSE    *logsvc.LogSseService
	// HeavySem bounds how many expensive read-only aggregations (usage chart,
	// dashboard stats) run at once on the shared read pool. A month-long
	// aggregation can hold a connection for tens of seconds on a multi-million
	// row request_logs table; without a cap a few of them starve the log list's
	// short queries, which then trip the browser timeout. nil = unlimited
	// (tests that construct Deps directly).
	HeavySem chan struct{}
}

// heavyQueryConcurrency is how many slow aggregations may occupy the read pool
// simultaneously. The rest of the (now 8-connection) pool stays available for
// the log list, its count and per-trace detail lookups.
const heavyQueryConcurrency = 2

// App holds registered handlers and background services.
type App struct {
	deps Deps
}

// New creates the application.
func New(d Deps) *App {
	if d.HeavySem == nil {
		d.HeavySem = make(chan struct{}, heavyQueryConcurrency)
	}
	return &App{deps: d}
}

// Shutdown stops background services (async log writer, schedulers, workers).
func (a *App) Shutdown() {
	if a.deps.LogSSE != nil {
		a.deps.LogSSE.Shutdown()
	}
}

// Register mounts every route.
func (a *App) Register(r *gin.Engine) {
	d := a.deps

	r.Use(httpx.ActuatorToken(d.Cfg.ActuatorToken))

	// --- Actuator ---------------------------------------------------------
	// HEAD is registered alongside GET so `wget --spider` (which issues HEAD)
	// health probes succeed, matching Spring Boot's actuator behaviour.
	healthHandler := func(c *gin.Context) {
		httpx.JSON(c, http.StatusOK, gin.H{"status": "UP"})
	}
	r.GET("/actuator/health", healthHandler)
	r.HEAD("/actuator/health", healthHandler)
	r.GET("/actuator/prometheus", gin.WrapH(promhttp.HandlerFor(d.Metrics.Reg, promhttp.HandlerOpts{})))

	// --- Static: Vue front-end entry points (MAG_STATIC_DIR) ---------------
	a.registerFrontendRoutes(r)

	// --- Static: uploaded files -------------------------------------------
	uploads := r.Group("/uploads")
	uploads.Use(noCacheProxied())
	uploads.GET("/*filepath", a.serveUpload)

	// --- API groups --------------------------------------------------------
	admin := r.Group("/admin/api")
	admin.Use(httpx.Gzip())
	admin.Use(httpx.AdminAuth(d.Tokens, d.Sessions))
	registerAuthRoutes(admin, d)
	registerAPIKeyRoutes(admin, d)
	registerChannelRoutes(admin, d)
	registerModelRoutes(admin, d)
	registerModelGroupRoutes(admin, d)
	registerLogRoutes(admin, d)
	registerConfigRoutes(admin, d)
	registerMultiModalRoutes(admin, d)
	registerChatRoutes(admin, d)

	v1 := r.Group("/v1")
	registerV1Routes(v1, d)

	share := r.Group("/api/share")
	registerShareRoutes(share, d)

	// --- SPA fallback ------------------------------------------------------
	r.NoRoute(a.spaFallback)
	r.NoMethod(func(c *gin.Context) {
		c.String(http.StatusMethodNotAllowed, "Method Not Allowed")
	})
}

func noCacheProxied() gin.HandlerFunc {
	return func(c *gin.Context) { c.Next() }
}

// serveUpload serves data/uploads/** like the Java resource handler.
func (a *App) serveUpload(c *gin.Context) {
	rel := strings.TrimPrefix(c.Param("filepath"), "/")
	if rel == "" || strings.Contains(rel, "..") {
		c.Status(http.StatusNotFound)
		return
	}
	full := filepath.Join(a.deps.Cfg.UploadDir, filepath.FromSlash(rel))
	if st, err := os.Stat(full); err != nil || st.IsDir() {
		c.Status(http.StatusNotFound)
		return
	}
	c.File(full)
}

// spaFallback serves the Vue bundle when one is configured. Hashed assets are
// served directly while unknown page routes fall back to index.html.
func (a *App) spaFallback(c *gin.Context) {
	uri := c.Request.URL.Path

	if isBackendOnlyPath(uri) {
		c.String(http.StatusNotFound, "Not Found")
		return
	}

	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.String(http.StatusNotFound, "Not Found")
		return
	}

	if a.serveStaticFile(c, uri) {
		return
	}
	// Missing build artifacts must stay 404 instead of being replaced by the
	// HTML shell, otherwise browsers cache the wrong content type.
	if strings.HasPrefix(uri, "/assets/") || isStaticAssetLike(uri) {
		c.String(http.StatusNotFound, "Not Found")
		return
	}
	if a.serveStaticIndex(c) {
		return
	}
	c.String(http.StatusNotFound, "Not Found")
}

// ---------------------------------------------------------------------------
// Small helpers shared by handlers
// ---------------------------------------------------------------------------

// successEnvelope is the `{success:true,...}` shape used by mutations.
func successEnvelope() *httpx.OrderedMap { return httpx.NewOrderedMap().Set("success", true) }

// failureEnvelope is the `{success:false,error:...}` shape.
func failureEnvelope(msg string) *httpx.OrderedMap {
	return httpx.NewOrderedMap().Set("success", false).Set("error", msg)
}

// pathID parses a numeric path parameter.
func pathID(c *gin.Context, name string) (int64, bool) {
	v := c.Param(name)
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// notFound writes the 404 shape used by admin detail endpoints.
func notFound(c *gin.Context, msg string) {
	httpx.JSON(c, http.StatusNotFound, httpx.NewOrderedMap().Set("error", msg))
}
