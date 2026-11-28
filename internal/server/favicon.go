package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 渠道 favicon：部署机从渠道 baseUrl 站点抓取真实图标，供管理端列表头像展示。
// 抓取走部署机网络，能拿到图标也侧面印证渠道站点可达。
// 结果按 host 缓存，失败同样缓存（短 TTL），避免列表每次渲染都重试外网。
// <img> 标签带不了 Authorization 头，前端通过 ?token= 查询参数鉴权（AdminAuth 首选校验项）。
//
// 抓取次序参照 magpie：每个站点先问 /api/status（new-api / one-api 面板在这报自己的
// logo，其 /favicon.ico 是各家都一样的面板默认图，不能用），再解析根页面 <link> 声明的
// 图标（SVG / apple-touch-icon 质量通常更好），最后才是约定路径 /favicon.ico；
// API 域名（api.xxx.com）的根路径常是 JSON 错误而非页面，逐级剥前缀到品牌主域再试。

const (
	faviconMaxBytes       = 256 << 10 // 图标响应体上限，超限视为异常
	faviconHTMLMaxBytes   = 512 << 10 // 根页面 HTML 读取上限，仅用于解析 <link>
	faviconStatusMaxBytes = 1 << 20   // /api/status 响应上限
	faviconSuccessTTL     = 24 * time.Hour
	faviconFailTTL        = 30 * time.Minute
	faviconFetchTimeout   = 5 * time.Second  // 单个抓取请求超时
	faviconTotalDeadline  = 20 * time.Second // 整个 handler 的抓取总预算（跨多个站点）
)

type faviconEntry struct {
	data        []byte
	contentType string
	fetchedAt   time.Time
	failed      bool
}

var (
	faviconCache sync.Map // host -> faviconEntry；渠道 host 由管理员配置，数量有限，无需过期清理
	// faviconClient 跟随重定向，但每一跳都重新过内网校验：公网站点 302 到
	// 内网地址同样挡住，避免图标接口被借道探测内网。域名解析到内网 IP 的
	// 情况不在此拦截——渠道本就是管理员配置的可达站点。
	faviconClient = &http.Client{
		Timeout: faviconFetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("favicon: stopped after 10 redirects")
			}
			if faviconLocalHost(req.URL.Hostname()) {
				return fmt.Errorf("favicon: redirect to local host %q blocked", req.URL.Hostname())
			}
			return nil
		},
	}
)

// faviconLocalHost 挡住对内网/回环地址的图标抓取：图标探测只面向公网站点，
// 也避免管理端 favicon 接口被用作内网扫描。测试可替换。
var faviconLocalHost = func(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".local") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

// faviconUA：部分站点（如 deepseek.com）会拒绝 Go 默认 UA，用常规浏览器 UA。
const faviconUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"

// serveChannelFavicon 按缓存优先返回站点图标；baseURL 配置无效或指向内网时直接
// 404（不缓存，改完配置即可重试），抓取失败则缓存失败结果以挡住后续重试。
func serveChannelFavicon(c *gin.Context, rawBaseURL string) {
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		faviconNotFound(c)
		return
	}
	if faviconLocalHost(u.Hostname()) {
		faviconNotFound(c)
		return
	}
	host := u.Host
	if e, ok := faviconCache.Load(host); ok {
		entry := e.(faviconEntry)
		ttl := faviconSuccessTTL
		if entry.failed {
			ttl = faviconFailTTL
		}
		if time.Since(entry.fetchedAt) < ttl {
			respondFaviconEntry(c, entry)
			return
		}
		faviconCache.Delete(host)
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), faviconTotalDeadline)
	defer cancel()
	data, contentType := fetchFaviconBytes(ctx, u.String())

	var entry faviconEntry
	if data == nil {
		entry = faviconEntry{failed: true, fetchedAt: time.Now()}
		slog.Debug("渠道 favicon 抓取失败", "host", host)
	} else {
		entry = faviconEntry{data: data, contentType: contentType, fetchedAt: time.Now()}
	}
	faviconCache.Store(host, entry)
	respondFaviconEntry(c, entry)
}

// faviconNotFound 带响应体返回 404：gin 的 c.Status 是惰性写入，无 body 时不保证刷出。
func faviconNotFound(c *gin.Context) {
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "public, max-age=300")
	c.Data(http.StatusNotFound, "application/json;charset=UTF-8",
		[]byte(`{"success":false,"error":"favicon 不可用"}`))
}

func respondFaviconEntry(c *gin.Context, entry faviconEntry) {
	// 图标内容来自外部站点，不可信：禁止嗅探改型。
	c.Header("X-Content-Type-Options", "nosniff")
	if entry.failed {
		faviconNotFound(c)
		return
	}
	c.Header("Cache-Control", "public, max-age=86400")
	if entry.contentType == "image/svg+xml" {
		// SVG 被当作文档直接打开时其中的脚本会在管理端源上执行：加
		// sandbox 沙箱化。经 <img> 引用不受影响（子资源响应的 CSP 不生效）。
		c.Header("Content-Security-Policy", "sandbox")
	}
	c.Data(http.StatusOK, entry.contentType, entry.data)
}

// faviconSites 是探测图标的站点列表：baseUrl 站点在前（保留端口/路径），然后逐级
// 剥离一级前缀的品牌主域（非 IP 域名时，最多再探 3 个）：
// api.deepseek.com → deepseek.com，ark.cn-beijing.volces.com → cn-beijing.volces.com → volces.com。
func faviconSites(origin string) []string {
	sites := []string{strings.TrimRight(origin, "/")}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return sites
	}
	host := u.Hostname()
	if strings.Contains(host, ":") || strings.Trim(host, "0123456789.") == "" { // 带端口或纯 IP
		return sites
	}
	labels := strings.Split(host, ".")
	for i := 1; len(labels)-i >= 2 && len(sites) < 4; i++ {
		sites = append(sites, u.Scheme+"://"+strings.Join(labels[i:], "."))
	}
	return sites
}

// fetchFaviconBytes 逐站点尝试，拿到可用图标即返回。
func fetchFaviconBytes(ctx context.Context, origin string) ([]byte, string) {
	ctx, cancel := context.WithTimeout(ctx, faviconTotalDeadline)
	defer cancel()
	for _, site := range faviconSites(origin) {
		panel, logo := faviconStatusLogo(ctx, site)
		if data, ct := fetchSiteIcon(ctx, site, panel, logo); data != nil {
			return data, ct
		}
		// 面板站点没有自定义图标时不取其通用默认图，继续向品牌主域走
	}
	return nil, ""
}

// fetchSiteIcon 抓取单个站点的图标：页面 <link> 声明的优先，约定路径 /favicon.ico
// 兜底（仅非面板站点；面板的默认图标各家一样，没有展示价值）。
func fetchSiteIcon(ctx context.Context, site string, panel bool, logo string) ([]byte, string) {
	var cands []string
	if logo != "" {
		cands = append(cands, logo)
	}
	for _, cand := range faviconPageIcons(ctx, site) {
		if panel && isFaviconPanelDefault(cand) {
			continue
		}
		cands = append(cands, cand)
	}
	if !panel {
		cands = append(cands, site+"/favicon.ico")
	}
	for _, cand := range cands {
		// data URI：图标内联在页面 / /api/status 里，无需再发请求
		if data, ct, ok := decodeFaviconDataURI(cand); ok {
			return data, ct
		}
		if data, ct := tryFetchFaviconImage(ctx, cand); data != nil {
			return data, ct
		}
	}
	return nil, ""
}

// isFaviconPanelDefault 识别 new-api / one-api 面板的默认图标路径。
func isFaviconPanelDefault(iconURL string) bool {
	ref, err := url.Parse(iconURL)
	if err != nil {
		return false
	}
	p := path.Clean("/" + ref.Path)
	return p == "/favicon.ico" || p == "/logo.png"
}

// faviconStatusLogo 问站点的 /api/status：new-api / one-api 面板在这里报自己的
// 站名与 logo。返回是否是面板，以及 logo 地址（data URI 原样保留）。
func faviconStatusLogo(ctx context.Context, site string) (panel bool, logo string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, site+"/api/status", nil)
	if err != nil {
		return false, ""
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", faviconUA)
	resp, err := faviconClient.Do(req)
	if err != nil {
		return false, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, ""
	}
	var st struct {
		Success bool `json:"success"`
		Data    struct {
			SystemName *string `json:"system_name"`
			Logo       string  `json:"logo"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, faviconStatusMaxBytes)).Decode(&st) != nil ||
		!st.Success || st.Data.SystemName == nil {
		return false, ""
	}
	logo = strings.TrimSpace(st.Data.Logo)
	if logo != "" && !strings.HasPrefix(logo, "data:") {
		ref, err := url.Parse(logo)
		if err != nil {
			return true, ""
		}
		// 相对 logo 以重定向后的最终地址为基准解析（面板可能整体跳转过域）
		logo = resp.Request.URL.ResolveReference(ref).String()
	}
	return true, logo
}

// faviconPageIcons 抓取站点根页面 <link> 声明的图标地址，质量从高到低：
// SVG、apple-touch-icon（分辨率通常更大）、其余按页面顺序。
func faviconPageIcons(ctx context.Context, site string) []string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, site+"/", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "text/html")
	req.Header.Set("User-Agent", faviconUA)
	resp, err := faviconClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, faviconHTMLMaxBytes))
	if err != nil {
		return nil
	}
	html := string(data)
	if i := faviconHeadDoneRe.FindStringIndex(html); i != nil {
		html = html[:i[0]] // <link> 只在 <head> 里，超出部分不必扫描
	}
	var svg, touch, rest []string
	for _, tag := range faviconLinkTagRe.FindAllString(html, 32) {
		attrs := map[string]string{}
		for _, m := range faviconAttrRe.FindAllStringSubmatch(tag, -1) {
			attrs[strings.ToLower(m[1])] = m[3] + m[4] + m[5]
		}
		href := strings.TrimSpace(attrs["href"])
		if href == "" {
			continue
		}
		isIcon, isTouch := false, false
		for _, r := range strings.Fields(strings.ToLower(attrs["rel"])) {
			switch r {
			case "icon":
				isIcon = true
			case "apple-touch-icon", "apple-touch-icon-precomposed":
				isTouch = true
			}
		}
		if !isIcon && !isTouch {
			continue
		}
		if !strings.HasPrefix(href, "data:") {
			ref, err := url.Parse(href)
			if err != nil {
				continue
			}
			href = resp.Request.URL.ResolveReference(ref).String()
		}
		switch {
		case strings.EqualFold(attrs["type"], "image/svg+xml") || strings.HasSuffix(strings.ToLower(strings.SplitN(href, "?", 2)[0]), ".svg"):
			svg = append(svg, href)
		case isTouch:
			touch = append(touch, href)
		default:
			rest = append(rest, href)
		}
	}
	return append(append(svg, touch...), rest...)
}

func tryFetchFaviconImage(ctx context.Context, rawURL string) ([]byte, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, ""
	}
	req.Header.Set("User-Agent", faviconUA)
	resp, err := faviconClient.Do(req)
	if err != nil {
		return nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, faviconMaxBytes+1))
	if err != nil || len(data) == 0 || len(data) > faviconMaxBytes {
		return nil, ""
	}
	if ct := sniffFaviconType(data, resp.Header.Get("Content-Type")); ct != "" {
		return data, ct
	}
	return nil, ""
}

// sniffFaviconType 用魔数识别图片类型；拦截页返回的 HTML 因为没有图片魔数会被拒掉。
func sniffFaviconType(data []byte, declared string) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x00\x00\x01\x00")):
		return "image/x-icon"
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	if bytes.Contains(bytes.ToLower(head), []byte("<svg")) || strings.Contains(strings.ToLower(declared), "image/svg") {
		return "image/svg+xml"
	}
	return ""
}

// decodeFaviconDataURI 处理 href="data:image/...,..." 形式的内联图标，
// 兼容 base64 与 URL 编码两种负载。
func decodeFaviconDataURI(href string) ([]byte, string, bool) {
	meta, payload, ok := strings.Cut(strings.TrimSpace(href), ",")
	if !ok || !strings.HasPrefix(strings.ToLower(meta), "data:") {
		return nil, "", false
	}
	ct := meta[len("data:"):]
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = ct[:i]
	}
	if !strings.HasPrefix(ct, "image/") {
		return nil, "", false
	}
	if strings.HasSuffix(strings.ToLower(meta), ";base64") {
		data, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, "", false
		}
		return checkFaviconData(data, ct)
	}
	decoded, err := url.PathUnescape(payload)
	if err != nil {
		return nil, "", false
	}
	return checkFaviconData([]byte(decoded), ct)
}

func checkFaviconData(data []byte, ct string) ([]byte, string, bool) {
	if len(data) == 0 || len(data) > faviconMaxBytes {
		return nil, "", false
	}
	return data, ct, true
}

var (
	faviconLinkTagRe  = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	faviconAttrRe     = regexp.MustCompile(`(?i)(rel|href|type)\s*=\s*("([^"]*)"|'([^']*)'|([^\s>]+))`)
	faviconHeadDoneRe = regexp.MustCompile(`(?i)</head>|<body\b`)
)
