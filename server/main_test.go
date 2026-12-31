package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestExtractCFPop(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"8f1234567890abcd-SJC", "SJC"},
		{"8f1234567890abcd-hkg", "HKG"},
		{"invalid", ""},
		{"1234-!@#", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := extractCFPop(tc.in); got != tc.want {
			t.Errorf("extractCFPop(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHandleSpeedPing(t *testing.T) {
	s := &server{
		speedBuf: newSpeedBuffer(128 << 10),
		speedSem: make(chan struct{}, 4),
	}

	req := httptest.NewRequest(http.MethodGet, "/api/speedtest/ping", nil)
	req.Header.Set("CF-Ray", "8abc1234567890ef-HKG")
	rec := httptest.NewRecorder()
	s.handleSpeedPing(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got == "" {
		t.Fatalf("missing Cache-Control header")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body["ok"] != true || body["viaCf"] != true || body["cfPop"] != "HKG" {
		t.Fatalf("unexpected ping payload: %+v", body)
	}
}

func TestHandleSpeedDownloadClamp(t *testing.T) {
	s := &server{
		speedBuf:     newSpeedBuffer(256 << 10),
		speedSem:     make(chan struct{}, 4),
		speedLimiter: newRateLimiter(10, time.Minute),
	}

	req := httptest.NewRequest(http.MethodGet, "/api/speedtest/down?bytes=1024", nil)
	rec := httptest.NewRecorder()
	s.handleSpeedDownload(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.Len() != minSpeedBytes {
		t.Fatalf("body len = %d, want clamped min %d", rec.Body.Len(), minSpeedBytes)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("Content-Type = %q, want application/octet-stream", ct)
	}
}

func TestSpeedRateLimiter(t *testing.T) {
	rl := newRateLimiter(2, time.Minute)
	s := &server{
		speedBuf:     newSpeedBuffer(128 << 10),
		speedSem:     make(chan struct{}, 4),
		speedLimiter: rl,
	}

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/speedtest/down?bytes=65536", nil)
		req.Header.Set("CF-Connecting-IP", "203.0.113.10")
		rec := httptest.NewRecorder()
		s.handleSpeedDownload(rec, req)
		want := http.StatusOK
		if i == 2 {
			want = http.StatusTooManyRequests
		}
		if rec.Code != want {
			t.Fatalf("attempt %d: status = %d, want %d", i+1, rec.Code, want)
		}
	}

	// Different IP should still be allowed
	req := httptest.NewRequest(http.MethodGet, "/api/speedtest/down?bytes=65536", nil)
	req.Header.Set("CF-Connecting-IP", "203.0.113.20")
	rec := httptest.NewRecorder()
	s.handleSpeedDownload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("other IP status = %d, want 200", rec.Code)
	}
}

func TestHandleOrderConcurrent(t *testing.T) {
	dir := t.TempDir()
	s := &server{
		dataFile: filepath.Join(dir, "order.json"),
	}
	payload := []byte(`{"version":1,"modes":{"internal":{"NAS":["a","b"]},"external":{"NAS":["a","b"]}}}`)

	var wg sync.WaitGroup
	errs := make(chan int, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPut, "/api/order", bytes.NewReader(payload))
			rec := httptest.NewRecorder()
			s.handleOrder(rec, req)
			if rec.Code != http.StatusOK {
				errs <- rec.Code
			}
		}()
	}
	wg.Wait()
	close(errs)
	for code := range errs {
		t.Fatalf("concurrent PUT /api/order failed with status %d", code)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(
	req *http.Request,
) (*http.Response, error) {
	return f(req)
}

func mockIconResp(ct string, body []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{ct}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func TestHandleIconSecurityAndAuth(t *testing.T) {
	iconURL := "/api/icon?url=https://favicon.im/example.com"
	pngBytes := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0,
	}

	t.Run("rejects svg content-type", func(t *testing.T) {
		svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
		s := &server{
			iconSem: make(chan struct{}, 4),
			iconClient: &http.Client{
				Transport: roundTripFunc(func(
					req *http.Request,
				) (*http.Response, error) {
					return mockIconResp("image/svg+xml", svg), nil
				}),
			},
		}
		req := httptest.NewRequest(http.MethodGet, iconURL, nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		s.handleIcon(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", rec.Code)
		}
	})

	t.Run("rejects svg disguised as png", func(t *testing.T) {
		fake := []byte(` <svg onload="alert(1)"></svg>`)
		s := &server{
			iconSem: make(chan struct{}, 4),
			iconClient: &http.Client{
				Transport: roundTripFunc(func(
					req *http.Request,
				) (*http.Response, error) {
					return mockIconResp("image/png", fake), nil
				}),
			},
		}
		req := httptest.NewRequest(http.MethodGet, iconURL, nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		s.handleIcon(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", rec.Code)
		}
	})

	t.Run("requires token and sets headers", func(t *testing.T) {
		var hasDeadline bool
		s := &server{
			token:   "secret-token",
			iconSem: make(chan struct{}, 4),
			iconClient: &http.Client{
				Transport: roundTripFunc(func(
					req *http.Request,
				) (*http.Response, error) {
					_, hasDeadline = req.Context().Deadline()
					return mockIconResp("image/png", pngBytes), nil
				}),
			},
		}

		reqNoAuth := httptest.NewRequest(http.MethodGet, iconURL, nil)
		reqNoAuth.Header.Set("Sec-Fetch-Site", "same-origin")
		recNoAuth := httptest.NewRecorder()
		s.handleIcon(recNoAuth, reqNoAuth)
		if recNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("no token: %d, want 401", recNoAuth.Code)
		}

		reqBad := httptest.NewRequest(http.MethodGet, iconURL, nil)
		reqBad.Header.Set("Authorization", "Bearer wrong-token")
		reqBad.Header.Set("Sec-Fetch-Site", "same-origin")
		recBad := httptest.NewRecorder()
		s.handleIcon(recBad, reqBad)
		if recBad.Code != http.StatusUnauthorized {
			t.Fatalf("bad token: %d, want 401", recBad.Code)
		}

		reqOK := httptest.NewRequest(http.MethodGet, iconURL, nil)
		reqOK.Header.Set("Authorization", "Bearer secret-token")
		reqOK.Header.Set("Sec-Fetch-Site", "same-origin")
		recOK := httptest.NewRecorder()
		s.handleIcon(recOK, reqOK)
		if recOK.Code != http.StatusOK {
			t.Fatalf("valid token: %d, want 200", recOK.Code)
		}
		if !hasDeadline {
			t.Fatalf("upstream request missing context deadline")
		}
		csp := recOK.Header().Get("Content-Security-Policy")
		if csp != "default-src 'none'; sandbox" {
			t.Fatalf("CSP = %q", csp)
		}
		nosniff := recOK.Header().Get("X-Content-Type-Options")
		if nosniff != "nosniff" {
			t.Fatalf("nosniff = %q", nosniff)
		}
		cc := recOK.Header().Get("Cache-Control")
		if cc != "private, max-age=86400" {
			t.Fatalf("Cache-Control = %q", cc)
		}
	})

	t.Run("rejects cross-site and open proxy", func(t *testing.T) {
		s := &server{
			iconSem: make(chan struct{}, 4),
			iconClient: &http.Client{
				Transport: roundTripFunc(func(
					req *http.Request,
				) (*http.Response, error) {
					t.Fatalf("unexpected upstream call: %s", req.URL)
					return nil, nil
				}),
			},
		}

		reqCross := httptest.NewRequest(http.MethodGet, iconURL, nil)
		reqCross.Header.Set("Sec-Fetch-Site", "cross-site")
		recCross := httptest.NewRecorder()
		s.handleIcon(recCross, reqCross)
		if recCross.Code != http.StatusForbidden {
			t.Fatalf("cross-site: %d, want 403", recCross.Code)
		}

		loopURL := "/api/icon?url=http://127.0.0.1/favicon.ico"
		reqLoop := httptest.NewRequest(http.MethodGet, loopURL, nil)
		reqLoop.Header.Set("Sec-Fetch-Site", "same-origin")
		recLoop := httptest.NewRecorder()
		s.handleIcon(recLoop, reqLoop)
		if recLoop.Code != http.StatusBadRequest {
			t.Fatalf("loopback: %d, want 400", recLoop.Code)
		}

		anyURL := "/api/icon?url=https://example.com/photo.png"
		reqAny := httptest.NewRequest(http.MethodGet, anyURL, nil)
		reqAny.Header.Set("Sec-Fetch-Site", "same-origin")
		recAny := httptest.NewRecorder()
		s.handleIcon(recAny, reqAny)
		if recAny.Code != http.StatusBadRequest {
			t.Fatalf("arbitrary path: %d, want 400", recAny.Code)
		}
	})

	t.Run("propagates context cancellation", func(t *testing.T) {
		var seenErr error
		s := &server{
			iconSem: make(chan struct{}, 4),
			iconClient: &http.Client{
				Transport: roundTripFunc(func(
					req *http.Request,
				) (*http.Response, error) {
					seenErr = req.Context().Err()
					return nil, seenErr
				}),
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodGet, iconURL, nil)
		req = req.WithContext(ctx)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		s.handleIcon(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("cancelled: %d, want 502", rec.Code)
		}
		if seenErr != context.Canceled {
			t.Fatalf("ctx err = %v, want Canceled", seenErr)
		}
	})
}

func TestHandleBackupsAuth(t *testing.T) {
	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sample := []byte(`{"version":1,"revision":1,"userLinks":[],` +
		`"overrides":{},"hidden":[]}`)
	f1 := filepath.Join(backupDir, "state-20260101-000001.000.json")
	f2 := filepath.Join(backupDir, "state-20260101-000002.000.json")
	if err := os.WriteFile(f1, sample, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, sample, 0o600); err != nil {
		t.Fatal(err)
	}

	s := &server{backupDir: backupDir, token: "secret-token"}

	reqNoAuth := httptest.NewRequest(http.MethodGet, "/api/backups", nil)
	recNoAuth := httptest.NewRecorder()
	s.handleBackups(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d, want 401", recNoAuth.Code)
	}
	authHdr := recNoAuth.Header().Get("X-Silnav-Auth-Required")
	if authHdr != "true" {
		t.Fatalf("auth header = %q, want true", authHdr)
	}

	reqBad := httptest.NewRequest(http.MethodGet, "/api/backups", nil)
	reqBad.Header.Set("Authorization", "Bearer wrong-token")
	recBad := httptest.NewRecorder()
	s.handleBackups(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d, want 401", recBad.Code)
	}

	reqOK := httptest.NewRequest(http.MethodGet, "/api/backups", nil)
	reqOK.Header.Set("Authorization", "Bearer secret-token")
	recOK := httptest.NewRecorder()
	s.handleBackups(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("valid token: %d, want 200", recOK.Code)
	}
	var body struct {
		Backups []struct {
			Name string `json:"name"`
		} `json:"backups"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	wantFirst := "state-20260101-000002.000.json"
	if len(body.Backups) != 2 || body.Backups[0].Name != wantFirst {
		t.Fatalf("unexpected backups: %+v", body.Backups)
	}

	sOpen := &server{backupDir: backupDir}
	reqOpen := httptest.NewRequest(http.MethodGet, "/api/backups", nil)
	recOpen := httptest.NewRecorder()
	sOpen.handleBackups(recOpen, reqOpen)
	if recOpen.Code != http.StatusOK {
		t.Fatalf("open backups: %d, want 200", recOpen.Code)
	}
}

func TestHandleStateRevisionConflictAndAuth(t *testing.T) {
	dir := t.TempDir()
	s := &server{
		stateFile: filepath.Join(dir, "state.json"),
		backupDir: filepath.Join(dir, "backups"),
		token:     "secret-token",
	}

	reqGet := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	recGet := httptest.NewRecorder()
	s.handleState(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET state: %d, want 200", recGet.Code)
	}

	rev0 := []byte(`{"version":1,"revision":0,"userLinks":[` +
		`{"id":1,"name":"Ex","url":"https://example.com"}],` +
		`"overrides":{},"hidden":[]}`)

	reqNoAuth := httptest.NewRequest(
		http.MethodPut, "/api/state", bytes.NewReader(rev0),
	)
	recNoAuth := httptest.NewRecorder()
	s.handleState(recNoAuth, reqNoAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("PUT no token: %d, want 401", recNoAuth.Code)
	}

	reqPut1 := httptest.NewRequest(
		http.MethodPut, "/api/state", bytes.NewReader(rev0),
	)
	reqPut1.Header.Set("Authorization", "Bearer secret-token")
	recPut1 := httptest.NewRecorder()
	s.handleState(recPut1, reqPut1)
	if recPut1.Code != http.StatusOK {
		t.Fatalf("first PUT: %d, want 200", recPut1.Code)
	}
	var saved1 stateData
	if err := json.Unmarshal(recPut1.Body.Bytes(), &saved1); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if saved1.Revision != 1 {
		t.Fatalf("revision = %d, want 1", saved1.Revision)
	}

	reqStale := httptest.NewRequest(
		http.MethodPut, "/api/state", bytes.NewReader(rev0),
	)
	reqStale.Header.Set("Authorization", "Bearer secret-token")
	recStale := httptest.NewRecorder()
	s.handleState(recStale, reqStale)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("stale PUT: %d, want 409", recStale.Code)
	}

	rev1 := []byte(`{"version":1,"revision":1,"userLinks":[` +
		`{"id":1,"name":"Up","url":"https://example.com"}],` +
		`"overrides":{},"hidden":[]}`)
	reqPut2 := httptest.NewRequest(
		http.MethodPut, "/api/state", bytes.NewReader(rev1),
	)
	reqPut2.Header.Set("Authorization", "Bearer secret-token")
	recPut2 := httptest.NewRecorder()
	s.handleState(recPut2, reqPut2)
	if recPut2.Code != http.StatusOK {
		t.Fatalf("second PUT: %d, want 200", recPut2.Code)
	}
	var saved2 stateData
	if err := json.Unmarshal(recPut2.Body.Bytes(), &saved2); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if saved2.Revision != 2 {
		t.Fatalf("revision = %d, want 2", saved2.Revision)
	}
	entries, err := os.ReadDir(s.backupDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("backups = %d, err = %v", len(entries), err)
	}
}

func TestExtractIconCandidatesAndSanitizeSVG(t *testing.T) {
	page := `<!doctype html><html><head>
		<link rel="stylesheet" href="/app.css">
		<link rel="shortcut icon" href="/favicon.ico">
		<link href="/assets/logo.svg" rel="icon" type="image/svg+xml">
		<link rel="apple-touch-icon" sizes="180x180" href="/apple-touch-icon.png">
	</head></html>`
	cands := extractIconCandidates(page)
	if len(cands) != 3 {
		t.Fatalf("got %d candidates (%v), want 3", len(cands), cands)
	}
	if cands[0] != "/apple-touch-icon.png" {
		t.Fatalf("top candidate = %q, want /apple-touch-icon.png", cands[0])
	}

	inline := `data:image/svg+xml,%3Csvg%20xmlns%3D%22http%3A%2F%2Fwww.w3.org%2F2000%2Fsvg%22%20onload%3D%22alert(1)%22%20viewBox%3D%220%200%2024%2024%22%3E%3Cscript%3Ealert(2)%3C%2Fscript%3E%3Ccircle%20cx%3D%2212%22%20cy%3D%2212%22%20r%3D%2210%22%2F%3E%3C%2Fsvg%3E`
	data, ct, ok := decodeDataImageURL(inline)
	if !ok || ct != "image/svg+xml" {
		t.Fatalf("decodeDataImageURL failed: ok=%v ct=%q", ok, ct)
	}
	if bytes.Contains(bytes.ToLower(data), []byte("<script")) || bytes.Contains(bytes.ToLower(data), []byte("onload")) {
		t.Fatalf("SVG sanitization missed script/event handler: %s", string(data))
	}

	if _, _, ok := detectSiteIconMediaType("image/x-icon", []byte("<!DOCTYPE html><html><body>404</body></html>")); ok {
		t.Fatalf("HTML fallback page should be rejected")
	}

	if !isAuthGatePage(nil, `<html><head><title>Sign in ・ Cloudflare Access</title></head></html>`) {
		t.Fatalf("Cloudflare Access login page should be detected as auth gate")
	}
	if isAuthGatePage(nil, `<html><head><title>拾光 Loom</title></head></html>`) {
		t.Fatalf("normal app page should not be flagged as auth gate")
	}

	// LAN IP policy: RFC1918 allowed only when allowLAN=true; loopback and link-local always blocked.
	if isBlockedIconIP(net.ParseIP("192.168.1.10"), true) {
		t.Fatalf("RFC1918 LAN IP should be allowed when allowLAN=true")
	}
	if !isBlockedIconIP(net.ParseIP("192.168.1.10"), false) {
		t.Fatalf("RFC1918 LAN IP should be blocked when allowLAN=false")
	}
	if !isBlockedIconIP(net.ParseIP("127.0.0.1"), true) {
		t.Fatalf("loopback must remain blocked even when allowLAN=true")
	}
	if !isBlockedIconIP(net.ParseIP("169.254.169.254"), true) {
		t.Fatalf("link-local metadata IP must remain blocked even when allowLAN=true")
	}
}
