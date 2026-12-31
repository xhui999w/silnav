package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type orderData struct {
	Version int                            `json:"version"`
	Modes   map[string]map[string][]string `json:"modes"`
}

type stateData struct {
	Version   int                       `json:"version"`
	Revision  int64                     `json:"revision"`
	UserLinks []map[string]any          `json:"userLinks"`
	Overrides map[string]map[string]any `json:"overrides"`
	Hidden    []string                  `json:"hidden"`
}

type server struct {
	publicDir      string
	dataFile       string
	stateFile      string
	backupDir      string
	configFiles    []string
	token          string
	allowLANIcons  bool
	static         http.Handler
	iconClient     *http.Client
	siteIconClient *http.Client
	iconSem        chan struct{}
	speedBuf       []byte
	speedSem       chan struct{}
	speedLimiter   *rateLimiter
	mu             sync.Mutex
}

func main() {
	publicDir := envOr("SILNAV_PUBLIC_DIR", "/app/public")
	dataDir := envOr("SILNAV_DATA_DIR", "/data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatal(err)
	}
	allowLANIcons := envBoolOr("SILNAV_ALLOW_LAN_ICONS", true)

	s := &server{
		publicDir: publicDir,
		dataFile:  filepath.Join(dataDir, "order.json"),
		stateFile: filepath.Join(dataDir, "state.json"),
		backupDir: filepath.Join(dataDir, "backups"),
		configFiles: []string{
			envOr("SILNAV_CONFIG_FILE", "/config/sites.js"),
			"/usr/share/nginx/html/config/sites.js",
		},
		token:          os.Getenv("SILNAV_ADMIN_TOKEN"),
		allowLANIcons:  allowLANIcons,
		static:         http.FileServer(http.Dir(publicDir)),
		iconClient:     newIconClient(false),
		siteIconClient: newIconClient(allowLANIcons),
		iconSem:        make(chan struct{}, 4),
		speedBuf:       newSpeedBuffer(1 << 20),
		speedSem:       make(chan struct{}, 4),
		speedLimiter:   newRateLimiter(64, time.Minute),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("/api/order", s.handleOrder)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/backups", s.handleBackups)
	mux.HandleFunc("/api/restore", s.handleRestore)
	mux.HandleFunc("/api/icon", s.handleIcon)
	mux.HandleFunc("/api/speedtest/ping", s.handleSpeedPing)
	mux.HandleFunc("/api/speedtest/down", s.handleSpeedDownload)
	mux.Handle("/", s)

	httpServer := &http.Server{
		Addr:              ":" + envOr("SILNAV_PORT", "80"),
		Handler:           securityHeaders(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("Silnav listening on %s", httpServer.Addr)
	log.Fatal(httpServer.ListenAndServe())
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envBoolOr(key string, fallback bool) bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" || r.URL.Path == "/index.html" || r.URL.Path == "/sites.js" || r.URL.Path == "/config/sites.js" {
		w.Header().Set("Cache-Control", "no-store")
	}
	if r.URL.Path == "/config/sites.js" {
		for _, configFile := range s.configFiles {
			if file, err := os.Open(configFile); err == nil {
				if info, statErr := file.Stat(); statErr == nil && !info.IsDir() {
					w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
					http.ServeContent(w, r, "sites.js", info.ModTime(), file)
					file.Close()
					return
				}
				file.Close()
			}
		}
	}
	if r.URL.Path != "/" {
		path := filepath.Join(s.publicDir, filepath.FromSlash(strings.TrimPrefix(r.URL.Path, "/")))
		if info, err := os.Stat(path); errors.Is(err, os.ErrNotExist) || (err == nil && info.IsDir()) {
			http.ServeFile(w, r, filepath.Join(s.publicDir, "index.html"))
			return
		}
	}
	s.static.ServeHTTP(w, r)
}

func (s *server) authorized(r *http.Request) bool {
	if s.token == "" {
		return true
	}
	provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return len(provided) == len(s.token) && subtle.ConstantTimeCompare([]byte(provided), []byte(s.token)) == 1
}

func writeAtomic(path string, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmp)
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmpFile.Write(append(encoded, '\n')); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (s *server) backupState() error {
	data, err := os.ReadFile(s.stateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.backupDir, 0o755); err != nil {
		return err
	}
	name := "state-" + time.Now().Format("20060102-150405.000000000") + ".json"
	if err := os.WriteFile(filepath.Join(s.backupDir, name), data, 0o600); err != nil {
		return err
	}
	entries, _ := os.ReadDir(s.backupDir)
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "state-") && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	for len(names) > 10 {
		_ = os.Remove(filepath.Join(s.backupDir, names[0]))
		names = names[1:]
	}
	return nil
}

func (s *server) currentState() (stateData, error) {
	data, err := os.ReadFile(s.stateFile)
	if errors.Is(err, os.ErrNotExist) {
		return stateData{Version: 1, UserLinks: []map[string]any{}, Overrides: map[string]map[string]any{}, Hidden: []string{}}, nil
	}
	if err != nil {
		return stateData{}, err
	}
	var state stateData
	if err := json.Unmarshal(data, &state); err != nil || !validState(state) {
		return stateData{}, errors.New("invalid state")
	}
	return state, nil
}

func (s *server) handleBackups(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	authReq := fmt.Sprintf("%t", s.token != "")
	w.Header().Set("X-Silnav-Auth-Required", authReq)
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeError(w, http.StatusMethodNotAllowed, "不支持此请求方法")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "管理令牌不正确")
		return
	}
	entries, err := os.ReadDir(s.backupDir)
	if errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusOK, map[string]any{"backups": []any{}})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法读取备份")
		return
	}
	items := []map[string]any{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "state-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err == nil {
			items = append(items, map[string]any{"name": entry.Name(), "time": info.ModTime(), "size": info.Size()})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i]["name"].(string) > items[j]["name"].(string) })
	writeJSON(w, http.StatusOK, map[string]any{"backups": items})
}

func (s *server) handleRestore(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "不支持此请求方法")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "管理令牌不正确")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || filepath.Base(req.Name) != req.Name || !strings.HasPrefix(req.Name, "state-") || !strings.HasSuffix(req.Name, ".json") {
		writeError(w, http.StatusBadRequest, "备份名称无效")
		return
	}
	data, err := os.ReadFile(filepath.Join(s.backupDir, req.Name))
	if err != nil {
		writeError(w, http.StatusNotFound, "备份不存在")
		return
	}
	var restored stateData
	if err := json.Unmarshal(data, &restored); err != nil || !validState(restored) {
		writeError(w, http.StatusBadRequest, "备份格式错误")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.currentState()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法读取当前网址数据")
		return
	}
	if err := s.backupState(); err != nil {
		writeError(w, http.StatusInternalServerError, "无法备份当前数据")
		return
	}
	restored.Revision = current.Revision + 1
	if err := writeAtomic(s.stateFile, restored); err != nil {
		writeError(w, http.StatusInternalServerError, "无法恢复备份")
		return
	}
	writeJSON(w, http.StatusOK, restored)
}

func allowedIconHost(host string) bool {
	switch strings.ToLower(host) {
	case "api.iowen.cn", "favicon.im", "icons.duckduckgo.com", "www.google.com":
		return true
	}
	return false
}

func isBlockedIP(ip net.IP) bool {
	return isBlockedIconIP(ip, false)
}

func isBlockedIconIP(ip net.IP, allowLAN bool) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return true
	}
	if !allowLAN && ip.IsPrivate() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 { // 100.64.0.0/10 CGNAT
			return true
		}
		if v4[0] == 192 && v4[1] == 0 && v4[2] == 0 { // 192.0.0.0/24
			return true
		}
		if v4[0] == 198 && (v4[1] == 18 || v4[1] == 19) { // 198.18.0.0/15
			return true
		}
		return false
	}
	if len(ip) == net.IPv6len {
		if ip[0] == 0x20 && ip[1] == 0x02 { // 2002::/16 6to4
			return true
		}
		if ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0x00 && ip[3] == 0x00 { // 2001::/32 Teredo
			return true
		}
	}
	return false
}

func safeIconURL(target *url.URL) bool {
	return safeIconURLCtxWithLAN(context.Background(), target, false)
}

// guardedDialContext 在建立 TCP 连接前校验目标 IP，并直接使用该 IP 拨号。
// 校验与拨号共用同一次解析结果，避免 DNS Rebinding 绕过地址检查。
func guardedDialContext(dialer *net.Dialer, allowLAN bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if !allowedIconHost(host) {
			if ip := net.ParseIP(host); ip != nil {
				if isBlockedIconIP(ip, allowLAN) {
					return nil, errors.New("blocked address")
				}
			} else {
				ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
				if err != nil || len(ips) == 0 {
					return nil, errors.New("cannot resolve host")
				}
				for _, ip := range ips {
					if isBlockedIconIP(ip, allowLAN) {
						return nil, errors.New("blocked address")
					}
				}
				host = ips[0].String()
			}
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
	}
}

func newIconClient(allowLAN bool) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           guardedDialContext(dialer, allowLAN),
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		MaxIdleConns:          16,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Timeout:   8 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 || !safeIconURLCtxWithLAN(req.Context(), req.URL, allowLAN) {
				return errors.New("redirect rejected")
			}
			return nil
		},
	}
}

func safeIconURLCtx(ctx context.Context, target *url.URL) bool {
	return safeIconURLCtxWithLAN(ctx, target, false)
}

func safeIconURLCtxWithLAN(ctx context.Context, target *url.URL, allowLAN bool) bool {
	if target == nil || target.Hostname() == "" || target.User != nil {
		return false
	}
	if target.Scheme != "https" && target.Scheme != "http" {
		return false
	}
	if allowedIconHost(target.Hostname()) {
		return true
	}
	if ip := net.ParseIP(target.Hostname()); ip != nil {
		return !isBlockedIconIP(ip, allowLAN)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(
		lookupCtx, "ip", target.Hostname(),
	)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if isBlockedIconIP(ip, allowLAN) {
			return false
		}
	}
	return true
}

func isAllowedIconTarget(ctx context.Context, target *url.URL) bool {
	if target == nil {
		return false
	}
	allowed := allowedIconHost(target.Hostname()) ||
		strings.EqualFold(target.Path, "/favicon.ico")
	return allowed && safeIconURLCtx(ctx, target)
}

func isSameOriginIconRequest(r *http.Request) bool {
	site := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if site != "" && !strings.EqualFold(site, "same-origin") {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		u, err := url.Parse(ref)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func allowedIconMediaType(rawHeader string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(rawHeader)
	if err != nil {
		return "", false
	}
	mt := strings.ToLower(mediaType)
	switch mt {
	case "image/png", "image/jpeg", "image/jpg", "image/gif",
		"image/webp", "image/x-icon", "image/vnd.microsoft.icon",
		"image/bmp", "image/avif":
		return mt, true
	default:
		return "", false
	}
}

func looksLikeMarkupOrSVG(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	trimmed = bytes.TrimPrefix(trimmed, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 || trimmed[0] == '<' {
		return true
	}
	detected := strings.ToLower(http.DetectContentType(data))
	return strings.HasPrefix(detected, "text/html") ||
		strings.HasPrefix(detected, "text/xml") ||
		strings.HasPrefix(detected, "application/xml") ||
		strings.Contains(detected, "svg")
}

func writeIconError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	writeError(w, status, msg)
}

var (
	linkTagRe       = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	htmlAttrRe      = regexp.MustCompile(`(?is)([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	htmlTitleRe     = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	svgDangerousTag = regexp.MustCompile(`(?is)<\s*(script|foreignObject|iframe|object|embed)\b[^>]*>.*?<\s*/\s*(script|foreignObject|iframe|object|embed)\s*>|<\s*(script|foreignObject|iframe|object|embed)\b[^>]*/?\s*>`)
	svgEventAttr    = regexp.MustCompile(`(?is)\s+on[a-z]+\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+)`)
	svgJSProto      = regexp.MustCompile(`(?is)javascript\s*:`)
	errIconAuthGate = errors.New("icon behind auth gate")
)

func isAuthGatePage(finalURL *url.URL, pageHTML string) bool {
	if finalURL != nil {
		h := strings.ToLower(finalURL.Hostname())
		if h == "cloudflareaccess.com" || strings.HasSuffix(h, ".cloudflareaccess.com") {
			return true
		}
	}
	if m := htmlTitleRe.FindStringSubmatch(pageHTML); len(m) > 1 {
		title := strings.ToLower(html.UnescapeString(strings.TrimSpace(m[1])))
		if strings.Contains(title, "cloudflare access") ||
			strings.Contains(title, "just a moment") ||
			strings.Contains(title, "attention required! | cloudflare") {
			return true
		}
	}
	return false
}

type iconCandidate struct {
	href  string
	score int
}

func extractIconCandidates(pageHTML string) []string {
	var list []iconCandidate
	seen := make(map[string]struct{})
	for _, tag := range linkTagRe.FindAllString(pageHTML, 64) {
		attrs := make(map[string]string)
		for _, m := range htmlAttrRe.FindAllStringSubmatch(tag, -1) {
			key := strings.ToLower(m[1])
			val := m[2]
			if val == "" {
				val = m[3]
			}
			if val == "" {
				val = m[4]
			}
			attrs[key] = html.UnescapeString(strings.TrimSpace(val))
		}
		rel := strings.ToLower(attrs["rel"])
		href := strings.TrimSpace(attrs["href"])
		if href == "" || rel == "" {
			continue
		}
		isIcon := false
		score := 10
		for _, tok := range strings.Fields(rel) {
			switch tok {
			case "icon":
				isIcon = true
				score = 30
			case "apple-touch-icon", "apple-touch-icon-precomposed":
				isIcon = true
				score = 45
			case "mask-icon":
				isIcon = true
				score = 15
			}
		}
		if !isIcon {
			continue
		}
		lowerHref := strings.ToLower(href)
		typ := strings.ToLower(attrs["type"])
		if strings.Contains(typ, "png") || strings.HasSuffix(lowerHref, ".png") || strings.Contains(typ, "webp") || strings.HasSuffix(lowerHref, ".webp") {
			score += 20
		} else if strings.Contains(typ, "svg") || strings.HasSuffix(lowerHref, ".svg") || strings.HasPrefix(lowerHref, "data:image/svg+xml") {
			score += 18
		}
		if sizes := strings.ToLower(attrs["sizes"]); sizes != "" && sizes != "any" {
			if parts := strings.SplitN(sizes, "x", 2); len(parts) == 2 {
				if n, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil && n >= 64 {
					score += 12
				}
			}
		}
		if _, dup := seen[href]; dup {
			continue
		}
		seen[href] = struct{}{}
		list = append(list, iconCandidate{href: href, score: score})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].score > list[j].score })
	out := make([]string, 0, len(list))
	for _, c := range list {
		out = append(out, c.href)
	}
	return out
}

func sanitizeSVGPayload(data []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(data), []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 || len(trimmed) > 512<<10 {
		return nil, false
	}
	headLower := strings.ToLower(string(trimmed[:min(len(trimmed), 256)]))
	if strings.HasPrefix(headLower, "<!doctype html") || strings.HasPrefix(headLower, "<html") {
		return nil, false
	}
	if !strings.HasPrefix(headLower, "<svg") && !(strings.HasPrefix(headLower, "<?xml") && strings.Contains(headLower, "<svg")) {
		return nil, false
	}
	clean := svgDangerousTag.ReplaceAll(trimmed, nil)
	clean = svgEventAttr.ReplaceAll(clean, nil)
	clean = svgJSProto.ReplaceAll(clean, nil)
	if len(bytes.TrimSpace(clean)) == 0 {
		return nil, false
	}
	return clean, true
}

func detectSiteIconMediaType(headerCT string, data []byte) (string, []byte, bool) {
	if cleanSVG, ok := sanitizeSVGPayload(data); ok {
		return "image/svg+xml", cleanSVG, true
	}
	if looksLikeMarkupOrSVG(data) {
		return "", nil, false
	}
	if mt, ok := allowedIconMediaType(headerCT); ok {
		return mt, data, true
	}
	if len(data) >= 4 && data[0] == 0x00 && data[1] == 0x00 && (data[2] == 0x01 || data[2] == 0x02) && data[3] == 0x00 {
		return "image/x-icon", data, true
	}
	sniffed := strings.ToLower(http.DetectContentType(data))
	if mt, ok := allowedIconMediaType(sniffed); ok {
		return mt, data, true
	}
	return "", nil, false
}

func decodeDataImageURL(raw string) ([]byte, string, bool) {
	if !strings.HasPrefix(strings.ToLower(raw), "data:") {
		return nil, "", false
	}
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return nil, "", false
	}
	meta := raw[5:comma]
	payload := raw[comma+1:]
	isBase64 := false
	mimeType := ""
	for i, part := range strings.Split(meta, ";") {
		p := strings.ToLower(strings.TrimSpace(part))
		if i == 0 {
			mimeType = p
		} else if p == "base64" {
			isBase64 = true
		}
	}
	var data []byte
	var err error
	if isBase64 {
		data, err = base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(payload))
		}
	} else {
		var unescaped string
		unescaped, err = url.PathUnescape(payload)
		if err != nil {
			unescaped, err = url.QueryUnescape(payload)
		}
		data = []byte(unescaped)
	}
	if err != nil || len(data) == 0 || len(data) > 512<<10 {
		return nil, "", false
	}
	mt, clean, ok := detectSiteIconMediaType(mimeType, data)
	if !ok {
		return nil, "", false
	}
	return clean, mt, true
}

func (s *server) siteClient() *http.Client {
	if s.siteIconClient != nil {
		return s.siteIconClient
	}
	return s.iconClient
}

func (s *server) fetchSiteIconCandidate(ctx context.Context, target *url.URL) ([]byte, string, error) {
	if !safeIconURLCtxWithLAN(ctx, target, s.allowLANIcons) {
		return nil, "", errors.New("unsafe icon url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Silnav/1.0)")
	req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8")
	resp, err := s.siteClient().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("http %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10+1))
	if err != nil || len(data) == 0 || len(data) > 512<<10 {
		return nil, "", errors.New("invalid icon payload")
	}
	mt, clean, ok := detectSiteIconMediaType(resp.Header.Get("Content-Type"), data)
	if !ok {
		return nil, "", errors.New("not an image")
	}
	return clean, mt, nil
}

func (s *server) discoverSiteIcon(ctx context.Context, siteURL *url.URL) ([]byte, string, error) {
	baseURL := siteURL
	var candidates []string

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, siteURL.String(), nil)
	if err == nil {
		req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Silnav/1.0)")
		req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")
		if resp, doErr := s.siteClient().Do(req); doErr == nil {
			if resp.Request != nil && resp.Request.URL != nil {
				baseURL = resp.Request.URL
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
				pageStr := string(body)
				if isAuthGatePage(baseURL, pageStr) {
					resp.Body.Close()
					return nil, "", errIconAuthGate
				}
				candidates = extractIconCandidates(pageStr)
			} else if isAuthGatePage(baseURL, "") {
				resp.Body.Close()
				return nil, "", errIconAuthGate
			}
			resp.Body.Close()
		}
	}

	origin := &url.URL{Scheme: baseURL.Scheme, Host: baseURL.Host}
	for _, fb := range []string{"/favicon.png", "/apple-touch-icon.png", "/favicon.svg", "/favicon.ico"} {
		candidates = append(candidates, origin.String()+fb)
	}

	tried := make(map[string]struct{})
	attempts := 0
	for _, raw := range candidates {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if strings.HasPrefix(strings.ToLower(raw), "data:") {
			if data, mt, ok := decodeDataImageURL(raw); ok {
				return data, mt, nil
			}
			continue
		}
		resolved, parseErr := baseURL.Parse(raw)
		if parseErr != nil {
			continue
		}
		key := resolved.String()
		if _, dup := tried[key]; dup {
			continue
		}
		tried[key] = struct{}{}
		attempts++
		if attempts > 8 {
			break
		}
		if data, mt, fetchErr := s.fetchSiteIconCandidate(ctx, resolved); fetchErr == nil {
			return data, mt, nil
		}
	}
	return nil, "", errors.New("no icon found")
}

func (s *server) handleIcon(w http.ResponseWriter, r *http.Request) {
	authReq := fmt.Sprintf("%t", s.token != "")
	w.Header().Set("X-Silnav-Auth-Required", authReq)
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeIconError(w, http.StatusMethodNotAllowed, "不支持此请求方法")
		return
	}
	if !s.authorized(r) {
		writeIconError(w, http.StatusUnauthorized, "管理令牌不正确")
		return
	}
	if !isSameOriginIconRequest(r) {
		writeIconError(w, http.StatusForbidden, "仅允许本站同源请求图标")
		return
	}
	reqCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	if siteRaw := strings.TrimSpace(r.URL.Query().Get("site")); siteRaw != "" {
		siteURL, err := url.Parse(siteRaw)
		if err != nil || !safeIconURLCtxWithLAN(reqCtx, siteURL, s.allowLANIcons) {
			writeIconError(w, http.StatusBadRequest, "图标来源不受支持")
			return
		}
		select {
		case s.iconSem <- struct{}{}:
			defer func() { <-s.iconSem }()
		default:
			writeIconError(w, http.StatusTooManyRequests, "图标请求过于频繁，请稍后重试")
			return
		}
		data, mediaType, err := s.discoverSiteIcon(reqCtx, siteURL)
		if err != nil {
			if errors.Is(err, errIconAuthGate) {
				writeIconError(w, http.StatusUnprocessableEntity, "该网址受 Cloudflare 登录验证保护，请手动上传图标或使用文字图标")
				return
			}
			writeIconError(w, http.StatusBadGateway, "图标获取失败")
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if s.token != "" {
			w.Header().Set("Cache-Control", "private, max-age=86400")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		}
		if mediaType == "image/svg+xml" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			writeJSON(w, http.StatusOK, map[string]string{
				"type": "image/svg+xml",
				"data": "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(data),
			})
			return
		}
		w.Header().Set("Content-Type", mediaType)
		_, _ = w.Write(data)
		return
	}

	target, err := url.Parse(r.URL.Query().Get("url"))
	if err != nil || !isAllowedIconTarget(reqCtx, target) {
		writeIconError(w, http.StatusBadRequest, "图标来源不受支持")
		return
	}
	select {
	case s.iconSem <- struct{}{}:
		defer func() { <-s.iconSem }()
	default:
		msg := "图标请求过于频繁，请稍后重试"
		writeIconError(w, http.StatusTooManyRequests, msg)
		return
	}
	upstreamReq, err := http.NewRequestWithContext(
		reqCtx, http.MethodGet, target.String(), nil,
	)
	if err != nil {
		writeIconError(w, http.StatusBadRequest, "图标来源不受支持")
		return
	}
	resp, err := s.iconClient.Do(upstreamReq)
	if err != nil {
		writeIconError(w, http.StatusBadGateway, "图标获取失败")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeIconError(w, http.StatusBadGateway, "图标获取失败")
		return
	}
	mediaType, ok := allowedIconMediaType(
		resp.Header.Get("Content-Type"),
	)
	if !ok {
		writeIconError(w, http.StatusBadGateway, "不支持的图标格式")
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10+1))
	if err != nil || len(data) == 0 || len(data) > 512<<10 {
		writeIconError(w, http.StatusBadGateway, "图标数据无效或过大")
		return
	}
	if looksLikeMarkupOrSVG(data) {
		writeIconError(w, http.StatusBadGateway, "不支持的图标格式")
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set(
		"Content-Security-Policy", "default-src 'none'; sandbox",
	)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if s.token != "" {
		w.Header().Set("Cache-Control", "private, max-age=86400")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	}
	_, _ = w.Write(data)
}

func (s *server) handleState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Silnav-Auth-Required", fmt.Sprintf("%t", s.token != ""))
	switch r.Method {
	case http.MethodGet:
		data, err := os.ReadFile(s.stateFile)
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusOK, stateData{Version: 1, Revision: 0, UserLinks: []map[string]any{}, Overrides: map[string]map[string]any{}, Hidden: []string{}})
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "无法读取网址数据")
			return
		}
		var state stateData
		if err := json.Unmarshal(data, &state); err != nil || !validState(state) {
			writeError(w, http.StatusInternalServerError, "网址数据格式错误")
			return
		}
		_, _ = w.Write(data)
	case http.MethodPut:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "管理令牌不正确")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		if err != nil {
			writeError(w, http.StatusBadRequest, "网址数据过大")
			return
		}
		var state stateData
		if err := json.Unmarshal(body, &state); err != nil || !validState(state) {
			writeError(w, http.StatusBadRequest, "网址数据格式错误")
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		current, err := s.currentState()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "无法读取当前网址数据")
			return
		}
		if state.Revision != current.Revision {
			writeError(w, http.StatusConflict, "数据已被其他设备更新，请重试")
			return
		}
		if err := s.backupState(); err != nil {
			writeError(w, http.StatusInternalServerError, "无法创建保存前备份")
			return
		}
		state.Revision++
		if err := writeAtomic(s.stateFile, state); err != nil {
			writeError(w, http.StatusInternalServerError, "无法保存网址数据")
			return
		}
		writeJSON(w, http.StatusOK, state)
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeError(w, http.StatusMethodNotAllowed, "不支持此请求方法")
	}
}

const (
	maxURLFieldLen   = 2048
	maxOtherFieldLen = 256 << 10
)

func isURLField(key string) bool {
	switch key {
	case "url", "internal", "external":
		return true
	}
	return false
}

func validLinkURL(value string) bool {
	if value == "" {
		return true
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

func validLinkFields(fields map[string]any) bool {
	for key, value := range fields {
		if key == "" || len(key) > 64 {
			return false
		}
		text, ok := value.(string)
		if !ok {
			continue
		}
		if isURLField(key) {
			if len(text) > maxURLFieldLen || !validLinkURL(text) {
				return false
			}
			continue
		}
		if len(text) > maxOtherFieldLen {
			return false
		}
	}
	return true
}

func validState(state stateData) bool {
	if state.Version != 1 || state.Revision < 0 || state.UserLinks == nil || state.Overrides == nil || state.Hidden == nil {
		return false
	}
	if len(state.UserLinks) > 5000 || len(state.Overrides) > 5000 || len(state.Hidden) > 5000 {
		return false
	}
	for _, link := range state.UserLinks {
		if len(link) > 12 || !validLinkFields(link) {
			return false
		}
	}
	for id, override := range state.Overrides {
		if id == "" || len(id) > 1000 || len(override) > 12 || !validLinkFields(override) {
			return false
		}
	}
	for _, id := range state.Hidden {
		if id == "" || len(id) > 1000 {
			return false
		}
	}
	return true
}

func (s *server) handleOrder(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Silnav-Auth-Required", fmt.Sprintf("%t", s.token != ""))
	switch r.Method {
	case http.MethodGet:
		data, err := os.ReadFile(s.dataFile)
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusOK, orderData{Version: 1, Modes: map[string]map[string][]string{}})
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "无法读取排序配置")
			return
		}
		var order orderData
		if err := json.Unmarshal(data, &order); err != nil || !validOrder(order) {
			writeError(w, http.StatusInternalServerError, "排序配置格式错误")
			return
		}
		w.Write(data)
	case http.MethodPut:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "管理令牌不正确")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
		if err != nil {
			writeError(w, http.StatusBadRequest, "排序数据过大")
			return
		}
		var order orderData
		if err := json.Unmarshal(body, &order); err != nil || !validOrder(order) {
			writeError(w, http.StatusBadRequest, "排序数据格式错误")
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := writeAtomic(s.dataFile, order); err != nil {
			writeError(w, http.StatusInternalServerError, "无法保存排序配置")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		w.Header().Set("Allow", "GET, PUT")
		writeError(w, http.StatusMethodNotAllowed, "不支持此请求方法")
	}
}

func validOrder(order orderData) bool {
	if order.Version != 1 || order.Modes == nil || len(order.Modes) > 4 {
		return false
	}
	for mode, categories := range order.Modes {
		if mode != "internal" && mode != "external" || len(categories) > 200 {
			return false
		}
		for category, keys := range categories {
			if category == "" || len(category) > 200 || len(keys) > 2000 {
				return false
			}
			for _, key := range keys {
				if key == "" || len(key) > 1000 {
					return false
				}
			}
		}
	}
	return true
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

const (
	minSpeedBytes     = 64 << 10
	defaultSpeedBytes = 4 << 20
	maxSpeedBytes     = 8 << 20
	speedChunkSize    = 64 << 10
)

type rateBucket struct {
	count int
	reset time.Time
}

type rateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	buckets map[string]*rateBucket
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		limit:   limit,
		window:  window,
		buckets: make(map[string]*rateBucket),
	}
}

func (rl *rateLimiter) allow(key string, now time.Time) bool {
	if rl == nil || rl.limit <= 0 {
		return true
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if len(rl.buckets) > 512 {
		for k, b := range rl.buckets {
			if now.After(b.reset) {
				delete(rl.buckets, k)
			}
		}
	}
	b, ok := rl.buckets[key]
	if !ok || now.After(b.reset) {
		rl.buckets[key] = &rateBucket{count: 1, reset: now.Add(rl.window)}
		return true
	}
	if b.count >= rl.limit {
		return false
	}
	b.count++
	return true
}

func clientRateKey(r *http.Request) string {
	if cfIP := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cfIP != "" {
		return cfIP
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			xff = strings.TrimSpace(first)
		}
		if xff != "" {
			return xff
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func newSpeedBuffer(size int) []byte {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		for i := range buf {
			buf[i] = byte((i*31 + 17) & 0xff)
		}
	}
	return buf
}

func extractCFPop(cfRay string) string {
	cfRay = strings.TrimSpace(cfRay)
	if cfRay == "" {
		return ""
	}
	idx := strings.LastIndexByte(cfRay, '-')
	if idx < 0 || idx+1 >= len(cfRay) {
		return ""
	}
	pop := strings.ToUpper(strings.TrimSpace(cfRay[idx+1:]))
	if len(pop) < 2 || len(pop) > 8 {
		return ""
	}
	for i := 0; i < len(pop); i++ {
		c := pop[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return ""
		}
	}
	return pop
}

func setNoCacheSpeedHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
}

func (s *server) handleSpeedPing(w http.ResponseWriter, r *http.Request) {
	setNoCacheSpeedHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "不支持此请求方法")
		return
	}
	cfRay := strings.TrimSpace(r.Header.Get("CF-Ray"))
	viaCf := cfRay != "" || r.Header.Get("CF-Connecting-IP") != ""
	pop := extractCFPop(cfRay)
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"viaCf": viaCf,
		"cfPop": pop,
	})
}

func (s *server) handleSpeedDownload(w http.ResponseWriter, r *http.Request) {
	setNoCacheSpeedHeaders(w)
	if r.Method != http.MethodGet {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Allow", "GET")
		writeError(w, http.StatusMethodNotAllowed, "不支持此请求方法")
		return
	}
	total := int64(defaultSpeedBytes)
	if raw := strings.TrimSpace(r.URL.Query().Get("bytes")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil {
			total = parsed
		}
	}
	if total < minSpeedBytes {
		total = minSpeedBytes
	}
	if total > maxSpeedBytes {
		total = maxSpeedBytes
	}

	if !s.speedLimiter.allow(clientRateKey(r), time.Now()) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		writeError(w, http.StatusTooManyRequests, "测速过于频繁，请稍后再试")
		return
	}

	select {
	case s.speedSem <- struct{}{}:
		defer func() { <-s.speedSem }()
	default:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		writeError(w, http.StatusTooManyRequests, "测速连接数过多，请稍后重试")
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	w.Header().Set("X-Silnav-Speedtest", "1")
	w.WriteHeader(http.StatusOK)

	buf := s.speedBuf
	if len(buf) == 0 {
		buf = newSpeedBuffer(speedChunkSize)
	}
	offset := int(time.Now().UnixNano()&0x7fffffff) % len(buf)
	remaining := total
	ctx := r.Context()
	for remaining > 0 {
		if ctx.Err() != nil {
			return
		}
		n := int64(speedChunkSize)
		if remaining < n {
			n = remaining
		}
		if offset+int(n) > len(buf) {
			n = int64(len(buf) - offset)
		}
		if _, err := w.Write(buf[offset : offset+int(n)]); err != nil {
			return
		}
		remaining -= n
		offset = (offset + int(n)) % len(buf)
	}
}
