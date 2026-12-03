package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkloadEndpoints(t *testing.T) {
	cfg := defaultConfig()
	handler := newMux(cfg, new(atomic.Bool), 1)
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

func TestConfigRepeatedKeysDecodeConfig(t *testing.T) {
	data := `{"listen":":8080","Listen":":8081","light_bytes":1,"cpu_bytes":1,"cpu_rounds":1,"io_bytes":1,"io_wait_ms":1}`
	var cfg Config
	err := decodeConfig(strings.NewReader(data), &cfg)
	if err == nil || !strings.Contains(err.Error(), "Listen") {
		t.Fatalf("decodeConfig error = %v, want repeated key Listen", err)
	}
}

func TestConfigRepeatedKeysWorkerFiles(t *testing.T) {
	for _, path := range []string{"../../config/worker.json", "../../config/worker.weak-c.json"} {
		t.Run(path, func(t *testing.T) {
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			cfg := defaultConfig()
			if err := decodeConfig(file, &cfg); err != nil {
				t.Fatalf("decodeConfig(%s): %v", path, err)
			}
		})
	}
}

func TestRequestID(t *testing.T) {
	handler := newMux(defaultConfig(), new(atomic.Bool), 1)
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
	handler := newMux(defaultConfig(), new(atomic.Bool), 1)
	check := func(method, path string, status int, allow string) {
		t.Helper()
		res := request(handler, method, path, "valid-id", false)
		headers := res.Result().Header
		if res.Code != status || headers.Get("Allow") != allow || headers.Get("X-Request-ID") != "valid-id" ||
			headers.Get("Content-Length") != "0" || res.Body.Len() != 0 ||
			headers.Get("Content-Type") != "" || headers.Get("X-Content-Type-Options") != "" {
			t.Errorf("%s %s: status %d, headers %v, body length %d", method, path, res.Code, headers, res.Body.Len())
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodHead} {
		for _, path := range []string{"/light", "/cpu", "/io", "/healthz", "/readyz", "/metrics"} {
			check(method, path, http.StatusMethodNotAllowed, "GET")
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodHead} {
		for _, path := range []string{"/missing", "/light/", "/missing/../light"} {
			check(method, path, http.StatusNotFound, "")
		}
	}
}

func TestWorkloadIgnoresRequestControls(t *testing.T) {
	cfg := defaultConfig()
	cfg.CPURounds = 2
	cfg.CPUBytes = sha256.Size + 1
	handler := newMux(cfg, new(atomic.Bool), 1)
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
		handler := newMux(defaultConfig(), new(atomic.Bool), 1)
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

func TestIOCompletesAtConfiguredDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := defaultConfig()
		cfg.IOWaitMS++
		delay := time.Duration(cfg.IOWaitMS) * time.Millisecond
		handler := newMux(cfg, new(atomic.Bool), 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			request(handler, http.MethodGet, "/io", "", false)
		}()
		synctest.Wait()
		time.Sleep(delay - time.Nanosecond)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("/io completed before the configured delay")
		default:
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("/io did not complete at the configured delay")
		}
	})
}

func TestHealthz(t *testing.T) {
	var fault atomic.Bool
	handler := newMux(defaultConfig(), &fault, 1)
	check := func() {
		t.Helper()
		if got := request(handler, http.MethodGet, "/healthz", "", false).Code; got != http.StatusOK {
			t.Errorf("/healthz with fault=%t: status %d, want 200", fault.Load(), got)
		}
	}
	check()

	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	const concurrentRequests = 3
	started := make(chan struct{}, concurrentRequests)
	for range concurrentRequests {
		workers.Go(func() {
			request(handler, http.MethodGet, "/cpu", "", false)
			started <- struct{}{}
			for ctx.Err() == nil {
				request(handler, http.MethodGet, "/cpu", "", false)
			}
		})
	}
	for range concurrentRequests {
		<-started
	}

	check()
	fault.Store(true)
	check()
}

func TestReadyz(t *testing.T) {
	var fault atomic.Bool
	handler := newMux(defaultConfig(), &fault, 1)
	for _, tc := range []struct {
		fault bool
		want  int
	}{
		{false, http.StatusOK},
		{true, http.StatusServiceUnavailable},
		{false, http.StatusOK},
	} {
		fault.Store(tc.fault)
		if got := request(handler, http.MethodGet, "/readyz", "", false).Code; got != tc.want {
			t.Errorf("/readyz with fault=%t: status %d, want %d", tc.fault, got, tc.want)
		}
	}
}

func TestFaultFlagLocalOnly(t *testing.T) {
	var fault atomic.Bool
	handler := newMux(defaultConfig(), &fault, 1)
	checkHTTP := func(want bool) {
		t.Helper()
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
			for _, path := range []string{"/fault", "/readyz", "/healthz"} {
				for _, query := range []string{"", "?fault=1", "?fault=0"} {
					req := httptest.NewRequest(method, path+query, strings.NewReader(`{"fault":true}`))
					req.RemoteAddr = "203.0.113.5:4000"
					req.Header.Set("X-Fault", "1")
					res := httptest.NewRecorder()
					handler.ServeHTTP(res, req)
					if path == "/fault" && res.Code != http.StatusNotFound {
						t.Errorf("%s %s: status %d, want 404", method, req.URL, res.Code)
					}
					if got := fault.Load(); got != want {
						t.Fatalf("%s %s changed the fault flag to %t", method, req.URL, got)
					}
				}
			}
		}
	}
	sendSignal := func(sig syscall.Signal, want bool) {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		deadline := time.NewTimer(time.Second)
		defer deadline.Stop()
		poll := time.NewTicker(time.Millisecond)
		defer poll.Stop()
		for fault.Load() != want {
			select {
			case <-deadline.C:
				t.Fatalf("%v did not set the fault flag to %t", sig, want)
			case <-poll.C:
			}
		}
	}

	checkHTTP(false)
	t.Cleanup(watchFaultSignals(&fault))
	sendSignal(syscall.SIGUSR1, true)
	checkHTTP(true)
	sendSignal(syscall.SIGUSR2, false)
}

func TestMetrics(t *testing.T) {
	handler := newMux(defaultConfig(), new(atomic.Bool), 1)
	request(handler, http.MethodGet, "/light", "", false)
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		request(handler, http.MethodGet, path, "", false)
	}
	res := request(handler, http.MethodGet, "/metrics", "", false)
	if res.Code != http.StatusOK {
		t.Fatalf("/metrics: status %d, want 200", res.Code)
	}
	body := res.Body.String()
	for _, sample := range []string{
		`worker_http_requests_total{code="200",path="/light"} 1`,
		`worker_http_request_duration_seconds_count{path="/light"} 1`,
		"process_cpu_seconds_total ",
		"go_goroutines ",
	} {
		if !strings.Contains(body, "\n"+sample) {
			t.Errorf("/metrics is missing %q", sample)
		}
	}
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		if strings.Contains(body, `path="`+path+`"`) {
			t.Errorf("/metrics contains workload metrics for %s", path)
		}
	}
	isolated := newMux(defaultConfig(), new(atomic.Bool), 1)
	if body := request(isolated, http.MethodGet, "/metrics", "", false).Body.String(); strings.Contains(body, `path="/light"`) {
		t.Error("/metrics contains /light samples from another mux")
	}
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
