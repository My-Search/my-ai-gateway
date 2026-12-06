package server

import (
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// allowLocalFaviconHost 放行 httptest 的回环地址（抓取守卫默认拒绝内网）。
func allowLocalFaviconHost(t *testing.T) {
	t.Helper()
	orig := faviconLocalHost
	faviconLocalHost = func(host string) bool { return false }
	t.Cleanup(func() { faviconLocalHost = orig })
}

func TestSniffFaviconType(t *testing.T) {
	cases := []struct {
		name    string
		data    []byte
		declare string
		want    string
	}{
		{"ico", []byte("\x00\x00\x01\x00xxxx"), "", "image/x-icon"},
		{"png", []byte("\x89PNG\r\n\x1a\nrest"), "", "image/png"},
		{"gif87", []byte("GIF87a..."), "", "image/gif"},
		{"gif89", []byte("GIF89a..."), "", "image/gif"},
		{"jpeg", []byte("\xff\xd8\xff\xe0rest"), "", "image/jpeg"},
		{"webp", []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), "", "image/webp"},
		{"svg-by-body", []byte("<?xml version=\"1.0\"?><svg xmlns=\"...\"/>"), "", "image/svg+xml"},
		{"svg-by-header", []byte("<not-an-svg-magic>"), "image/svg+xml", "image/svg+xml"},
		{"html-rejected", []byte("<!DOCTYPE html><html></html>"), "text/html", ""},
	}
	for _, tc := range cases {
		if got := sniffFaviconType(tc.data, tc.declare); got != tc.want {
			t.Errorf("%s: sniffFaviconType = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFaviconSites(t *testing.T) {
	cases := []struct {
		origin string
		want   []string
	}{
		{"https://api.deepseek.com", []string{"https://api.deepseek.com"}},
		{"https://api.deepseek.com/v1", []string{"https://api.deepseek.com/v1", "https://api.deepseek.com"}},
		{"https://ark.cn-beijing.volces.com", []string{"https://ark.cn-beijing.volces.com"}},
		{"https://openai.com", []string{"https://openai.com"}},
		{"http://127.0.0.1:3000/v1", []string{"http://127.0.0.1:3000/v1", "http://127.0.0.1:3000"}},
		{"http://localhost:8080", []string{"http://localhost:8080"}},
		// 子站只探自己，不向父域 / 根域降级（721579.xyz 是所有子站共享的根域图标）
		{"https://freellmapi.721579.xyz/v1", []string{"https://freellmapi.721579.xyz/v1", "https://freellmapi.721579.xyz"}},
		{"https://a.b.c.d.com", []string{"https://a.b.c.d.com"}},
	}
	for _, tc := range cases {
		got := faviconSites(tc.origin)
		if len(got) != len(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.origin, got, tc.want)
			continue
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Errorf("%s[%d]: got %q, want %q", tc.origin, i, got[i], tc.want[i])
			}
		}
	}
}

func TestDecodeFaviconDataURI(t *testing.T) {
	// 1x1 PNG
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	data, ct, ok := decodeFaviconDataURI("data:image/png;base64," + png)
	if !ok || ct != "image/png" || len(data) == 0 {
		t.Fatalf("decodeFaviconDataURI png failed: ok=%v ct=%q len=%d", ok, ct, len(data))
	}
	if data, ct, ok := decodeFaviconDataURI("data:image/svg+xml,%3Csvg%20xmlns%3D%22x%22%3E%3C%2Fsvg%3E"); !ok || ct != "image/svg+xml" || len(data) == 0 {
		t.Fatalf("url-encoded svg data URI should decode: ok=%v ct=%q len=%d", ok, ct, len(data))
	}
	if _, _, ok := decodeFaviconDataURI("data:text/html;base64,PGh0bWw+"); ok {
		t.Error("non-image data URI should be rejected")
	}
	if _, _, ok := decodeFaviconDataURI("/normal/path.png"); ok {
		t.Error("plain path should be rejected")
	}
}

func TestIsFaviconPanelDefault(t *testing.T) {
	for _, u := range []string{"https://x.com/favicon.ico", "https://x.com/logo.png", "/favicon.ico", "/logo.png?v=2"} {
		if !isFaviconPanelDefault(u) {
			t.Errorf("%s should be a panel default icon", u)
		}
	}
	for _, u := range []string{"https://x.com/custom.png", "/static/favicon.ico", "https://x.com/my-logo.png"} {
		if isFaviconPanelDefault(u) {
			t.Errorf("%s should not be a panel default icon", u)
		}
	}
}

func TestFetchFaviconBytes(t *testing.T) {
	allowLocalFaviconHost(t)
	icoBody := []byte("\x00\x00\x01\x00\x01\x00")
	pngBody := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDRrest")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/plain/favicon.ico":
			_, _ = w.Write(icoBody)
		case r.URL.Path == "/plain/" || r.URL.Path == "/plain":
			w.WriteHeader(http.StatusNotFound) // 无页面声明，约定路径兜底
		case r.URL.Path == "/alternative-root/favicon.ico":
			w.WriteHeader(http.StatusNotFound) // 约定路径 404，逼走页面 <link> 分支
		case r.URL.Path == "/alternative-root/":
			_, _ = w.Write([]byte(`<html><head><link rel="icon" href="icon.png"></head></html>`))
		case r.URL.Path == "/alternative-root/icon.png":
			_, _ = w.Write(pngBody)
		case r.URL.Path == "/html-root/":
			_, _ = w.Write([]byte(`<html><head><link rel="icon" href="data:image/x-icon;base64,` +
				base64.StdEncoding.EncodeToString(icoBody) + `"></head></html>`))
		case r.URL.Path == "/panel/api/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"system_name":"relay"}}`))
		case r.URL.Path == "/panel/":
			// 面板默认图标声明必须被排除，不能被抓取
			_, _ = w.Write([]byte(`<html><head><link rel="icon" href="/favicon.ico"><link rel="icon" href="/logo.png"></head></html>`))
		case r.URL.Path == "/panel/favicon.ico", r.URL.Path == "/panel/logo.png":
			t.Errorf("panel default icon %s must not be fetched", r.URL.Path)
			_, _ = w.Write(icoBody)
		case r.URL.Path == "/panel-logo/api/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"system_name":"relay","logo":"/custom.png"}}`))
		case r.URL.Path == "/panel-logo/":
			_, _ = w.Write([]byte(`<html><body>panel page</body></html>`))
		case r.URL.Path == "/custom.png":
			// /api/status 声明的 logo 是绝对路径，按 URL 规则解析到站点根
			_, _ = w.Write(pngBody)
		case r.URL.Path == "/html-only/" || r.URL.Path == "/html-only/favicon.ico":
			// 拦截页风格：任何路径都回 200 的 HTML，无图片魔数，必须被拒
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body>blocked</body></html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	if data, ct := fetchFaviconBytes(context.Background(), srv.URL+"/plain"); data == nil || ct != "image/x-icon" {
		t.Errorf("favicon.ico branch: data=%v ct=%q", data, ct)
	}
	if data, ct := fetchFaviconBytes(context.Background(), srv.URL+"/alternative-root"); !strings.HasPrefix(ct, "image/png") || data == nil {
		t.Errorf("page link branch: ct=%q", ct)
	}
	if data, ct := fetchFaviconBytes(context.Background(), srv.URL+"/html-root"); data == nil || ct != "image/x-icon" {
		t.Errorf("data URI branch: data=%v ct=%q", data, ct)
	}
	if data, _ := fetchFaviconBytes(context.Background(), srv.URL+"/html-only"); data != nil {
		t.Error("HTML body served as icon must be rejected")
	}
	if data, _ := fetchFaviconBytes(context.Background(), srv.URL+"/panel"); data != nil {
		t.Error("panel without own logo must not fall back to the generic panel icon")
	}
	if data, ct := fetchFaviconBytes(context.Background(), srv.URL+"/panel-logo"); data == nil || !strings.HasPrefix(ct, "image/png") {
		t.Errorf("panel /api/status logo branch: data=%v ct=%q", data, ct)
	}
}

// 重定向跳向内网地址必须被 CheckRedirect 拦下（初始站点放行、跳转目标被
// 拦），抓取以失败告终；跳向放行形式的合法跳转不受影响。
func TestFaviconRedirectLocalCheck(t *testing.T) {
	// 假守卫只拦 localhost：初始站点与合法跳转都是 127.*，跳向 localhost
	// 的那一跳代表内网目标。
	orig := faviconLocalHost
	faviconLocalHost = func(host string) bool { return host == "localhost" }
	t.Cleanup(func() { faviconLocalHost = orig })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/icon.ico" {
			_, _ = w.Write([]byte("\x00\x00\x01\x00\x01\x00"))
			return
		}
		// 服务端 r.URL 不含 host:port，从 r.Host 取端口拼出可达的 localhost 目标
		_, port, _ := net.SplitHostPort(r.Host)
		http.Redirect(w, r, "http://localhost:"+port+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	if data, _ := fetchFaviconBytes(context.Background(), srv.URL); data != nil {
		t.Error("redirect to local host must be blocked")
	}

	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/icon.ico" {
			_, _ = w.Write([]byte("\x00\x00\x01\x00\x01\x00"))
			return
		}
		http.Redirect(w, r, "http://"+r.Host+"/icon.ico", http.StatusFound)
	}))
	defer allowed.Close()
	if data, ct := fetchFaviconBytes(context.Background(), allowed.URL); data == nil || ct != "image/x-icon" {
		t.Errorf("redirect within allowed hosts must work: data=%v ct=%q", data, ct)
	}
}

// 图标内容来自外部站点：响应必须带 nosniff，SVG 还须沙箱化，普通图片不携带 CSP。
func TestServeChannelFaviconHeaders(t *testing.T) {
	allowLocalFaviconHost(t)
	gin.SetMode(gin.TestMode)

	newSrv := func(body []byte) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/favicon.ico") {
				_, _ = w.Write(body)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	do := func(baseURL string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/channels/1/favicon", nil)
		serveChannelFavicon(c, baseURL)
		return w
	}

	svgSrv := newSrv([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
	defer faviconCache.Delete(strings.TrimPrefix(svgSrv.URL, "http://"))
	w := do(svgSrv.URL)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("svg fetch: code=%d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("svg response missing X-Content-Type-Options: nosniff")
	}
	if w.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Error("svg response missing Content-Security-Policy: sandbox")
	}

	icoSrv := newSrv([]byte("\x00\x00\x01\x00\x01\x00"))
	defer faviconCache.Delete(strings.TrimPrefix(icoSrv.URL, "http://"))
	w = do(icoSrv.URL)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/x-icon" {
		t.Fatalf("ico fetch: code=%d ct=%q", w.Code, w.Header().Get("Content-Type"))
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("ico response missing X-Content-Type-Options: nosniff")
	}
	if w.Header().Get("Content-Security-Policy") != "" {
		t.Error("ico response must not carry CSP sandbox")
	}
}

func TestServeChannelFaviconCache(t *testing.T) {
	allowLocalFaviconHost(t)
	gin.SetMode(gin.TestMode)

	fetches := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		_, _ = w.Write([]byte("\x00\x00\x01\x00\x01\x00"))
	}))
	defer srv.Close()

	// 用唯一 host 隔离，清掉其他用例可能留下的缓存
	host := strings.TrimPrefix(srv.URL, "http://")
	faviconCache.Delete(host)
	defer faviconCache.Delete(host)

	do := func(baseURL string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/admin/api/channels/1/favicon", nil)
		serveChannelFavicon(c, baseURL)
		return w
	}

	w1 := do(srv.URL)
	if w1.Code != http.StatusOK || w1.Header().Get("Content-Type") != "image/x-icon" {
		t.Fatalf("first fetch: code=%d ct=%q", w1.Code, w1.Header().Get("Content-Type"))
	}
	afterFirst := fetches
	w2 := do(srv.URL)
	if fetches != afterFirst {
		t.Errorf("second request should be served from cache, fetches=%d", fetches)
	}
	if w2.Header().Get("Cache-Control") == "" {
		t.Error("missing Cache-Control header")
	}

	// 失败结果缓存期内直接 404，不发起外网请求
	faviconCache.Store(host, faviconEntry{failed: true, fetchedAt: time.Now()})
	w3 := do(srv.URL)
	if w3.Code != http.StatusNotFound || w3.Header().Get("Cache-Control") == "" {
		t.Errorf("failed entry: code=%d cache-control=%q", w3.Code, w3.Header().Get("Cache-Control"))
	}
	if fetches != afterFirst {
		t.Errorf("failed entry must not trigger refetch, fetches=%d", fetches)
	}

	// 缓存过期后重新抓取（站点返回图片 → 恢复 200）
	faviconCache.Store(host, faviconEntry{failed: true, fetchedAt: time.Now().Add(-faviconFailTTL - time.Minute)})
	w4 := do(srv.URL)
	if w4.Code != http.StatusOK {
		t.Errorf("expired entry should be refetched and succeed, code=%d", w4.Code)
	}
	if fetches == afterFirst {
		t.Errorf("expired entry should trigger refetch, fetches=%d", fetches)
	}

	// 无效/内网 baseURL：404 且不写缓存
	for _, bad := range []string{"", "not-a-url", "http://127.0.0.1:1/v1", "ftp://x.com"} {
		w := do(bad)
		if w.Code != http.StatusNotFound {
			t.Errorf("baseURL %q: code=%d, want 404", bad, w.Code)
		}
	}
}
