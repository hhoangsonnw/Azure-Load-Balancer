package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkloadEndpoints(t *testing.T) {
	cfg := defaultConfig()
	handler := newMux(cfg)
	for _, tc := range []struct {
		path string
		size int
	}{
		{"/light", cfg.LightBytes},
		{"/cpu", cfg.CPUBytes},
		{"/io", cfg.IOBytes},
	} {
		t.Run(tc.path[1:], func(t *testing.T) {
			start := time.Now()
			res := request(handler, http.MethodGet, tc.path, "", false)
			if res.Code != http.StatusOK || res.Body.Len() != tc.size {
				t.Fatalf("status %d, body length %d; want 200, %d", res.Code, res.Body.Len(), tc.size)
			}
			if res.Header().Get("Content-Length") != strconv.Itoa(tc.size) || res.Header().Get("X-Request-ID") == "" {
				t.Fatalf("unexpected response headers: %v", res.Header())
			}
			if tc.path == "/cpu" {
				again := request(handler, http.MethodGet, tc.path, "", false)
				if !bytes.Equal(res.Body.Bytes(), again.Body.Bytes()) {
					t.Fatal("CPU body changed between calls")
				}
			}
			if tc.path == "/io" && time.Since(start) < time.Duration(cfg.IOWaitMS)*time.Millisecond {
				t.Fatal("I/O handler returned before the configured delay")
			}
		})
	}
}

func TestRequestID(t *testing.T) {
	handler := newMux(defaultConfig())
	generated := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, tc := range []struct {
		name, id string
		echo     bool
	}{
		{"valid", "Aa0_-", true},
		{"maximum", strings.Repeat("A", 64), true},
		{"missing", "", false},
		{"invalid character", "unsafe/value", false},
		{"overlong", strings.Repeat("A", 65), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := request(handler, http.MethodGet, "/light", tc.id, false).Header().Get("X-Request-ID")
			if tc.echo && got != tc.id || !tc.echo && !generated.MatchString(got) {
				t.Fatalf("unexpected request ID %q for %q", got, tc.id)
			}
		})
	}
}

func TestWorkloadMethods(t *testing.T) {
	handler := newMux(defaultConfig())
	for _, path := range []string{"/light", "/cpu", "/io"} {
		for _, method := range []string{http.MethodPost, http.MethodHead} {
			res := request(handler, method, path, "valid-id", false)
			if res.Code != http.StatusMethodNotAllowed || res.Header().Get("Allow") != "GET" || res.Header().Get("X-Request-ID") != "valid-id" || res.Header().Get("Content-Length") != "0" || res.Body.Len() != 0 {
				t.Errorf("%s %s: status %d, headers %v, body length %d", method, path, res.Code, res.Header(), res.Body.Len())
			}
		}
	}
	res := request(handler, http.MethodGet, "/missing", "valid-id", false)
	if res.Code != http.StatusNotFound || res.Header().Get("X-Request-ID") != "valid-id" || res.Header().Get("Content-Length") != "0" {
		t.Errorf("unknown route: status %d, headers %v", res.Code, res.Header())
	}
}

func TestWorkloadIgnoresRequestControls(t *testing.T) {
	cfg := defaultConfig()
	cfg.CPURounds = 2
	cfg.CPUBytes = sha256.Size + 1
	handler := newMux(cfg)
	light := request(handler, http.MethodGet, "/light?rounds=1&bytes=1", "", true)
	if light.Body.Len() != cfg.LightBytes {
		t.Fatalf("light body length %d, want %d", light.Body.Len(), cfg.LightBytes)
	}
	first := sha256.Sum256([]byte(cpuSeed))
	second := sha256.Sum256(first[:])
	want := append(second[:], second[0])
	for _, path := range []string{"/cpu", "/cpu?rounds=1&bytes=1"} {
		res := request(handler, http.MethodGet, path, "", true)
		if !bytes.Equal(res.Body.Bytes(), want) {
			t.Errorf("%s: got %x, want %x", path, res.Body.Bytes(), want)
		}
	}
}

func TestIOCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/io", nil)
		res := httptest.NewRecorder()
		handler := newMux(defaultConfig())
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(res, req)
		}()
		synctest.Wait()
		cancelledAt := time.Now()
		cancel()
		<-done
		if time.Since(cancelledAt) != 0 || res.Body.Len() != 0 || res.Header().Get("Content-Length") != "0" {
			t.Fatalf("cancelled handler took %v, body length %d, headers %v", time.Since(cancelledAt), res.Body.Len(), res.Header())
		}
	})
}

func request(handler http.Handler, method, path, id string, controls bool) *httptest.ResponseRecorder {
	var body string
	if controls {
		body = `{"rounds":1,"bytes":1}`
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if controls {
		req.Header.Set("X-CPU-Rounds", "1")
		req.Header.Set("X-Bytes", "1")
	}
	if id != "" {
		req.Header.Set("X-Request-ID", id)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}
