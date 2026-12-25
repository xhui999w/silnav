package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
