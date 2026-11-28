package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// AC-11 / NFR-14
func TestActiveWorkRelease(t *testing.T) {
	for _, outcome := range []string{"success", "upstream_drop_mid_body", "cancel_before_headers", "cancel_mid_body"} {
		t.Run(outcome, func(t *testing.T) { testActiveWorkStream(t, outcome) })
	}
	t.Run("connection_refused", func(t *testing.T) {
		upstream := httptest.NewServer(http.NotFoundHandler())
		upstream.Close()
		testActiveWorkBadGateway(t, proxyTestConfig(t, upstream.URL))
	})
	t.Run("response_header_timeout", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		upstream := startActiveWorkServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case entered <- struct{}{}:
			case <-r.Context().Done():
				return
			}
			<-r.Context().Done()
		}))
		cfg := proxyTestConfig(t, upstream.URL)
		cfg.Transport.ResponseHeaderTimeoutMS = 106 // Same timeout as TestLimits.
		testActiveWorkBadGateway(t, cfg)
		select {
		case <-entered:
		default:
			t.Fatal("header timeout request never reached upstream")
		}
	})
	t.Run("concurrent_mixed_requests", testActiveWorkConcurrent)
	t.Run("rejected_requests", testActiveWorkRejected)
}

func testActiveWorkStream(t *testing.T, outcome string) {
	const first, rest = "first-half|", "second-half"
	ctx, stop := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer stop()
	entered, sendHeaders, finishBody := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-sendHeaders:
		}
		io.WriteString(w, first)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-finishBody:
		}
		if outcome == "upstream_drop_mid_body" {
			panic(http.ErrAbortHandler) // Close the connection without the final chunk.
		}
		io.WriteString(w, rest)
	}))

	cfg := proxyTestConfig(t, upstream.URL, upstream.URL)
	reg := NewRegistry(cfg.Backends)
	target, other := cfg.Backends[0], cfg.Backends[1]
	setEligible(t, reg, target, true)
	start, otherStart := 0, 0
	if outcome == "success" {
		defer reg.Reserve(target.Name)()
		defer reg.Reserve(other.Name)()
		start, otherStart = 1, 1
	}
	checkActiveWork(t, reg, target.Name, start)
	checkActiveWork(t, reg, other.Name, otherStart)
	proxy := startActiveWorkServer(t, NewProxy(cfg, reg, new(RoundRobin)))
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		response *http.Response
		err      error
	}
	response := make(chan result, 1)
	go func() {
		res, err := getActiveWorkResponse(requestCtx, proxy, "/light")
		response <- result{res, err}
	}()

	awaitActiveWorkSignal(t, ctx, entered, "upstream request before headers")
	checkActiveWork(t, reg, target.Name, start+1)
	checkActiveWork(t, reg, other.Name, otherStart)
	if outcome == "cancel_before_headers" {
		cancel()
		got := <-response
		if got.response != nil {
			got.response.Body.Close()
		}
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("request error = %v, want canceled", got.err)
		}
	} else {
		close(sendHeaders)
		got := <-response
		if got.err != nil {
			t.Fatal(got.err)
		}
		defer got.response.Body.Close()
		prefix := make([]byte, len(first))
		if _, err := io.ReadFull(got.response.Body, prefix); err != nil || string(prefix) != first || got.response.StatusCode != http.StatusOK {
			t.Fatalf("response = %d %q, read error %v", got.response.StatusCode, prefix, err)
		}
		if outcome == "success" {
			setEligible(t, reg, target, false)
		}
		checkActiveWork(t, reg, target.Name, start+1)
		checkActiveWork(t, reg, other.Name, otherStart)

		var wantBody string
		var wantErr error
		switch outcome {
		case "success":
			wantBody = rest
			close(finishBody)
		case "upstream_drop_mid_body":
			wantErr = io.ErrUnexpectedEOF
			close(finishBody)
		case "cancel_mid_body":
			wantErr = context.Canceled
			cancel()
		}
		body, err := io.ReadAll(got.response.Body)
		if string(body) != wantBody || !errors.Is(err, wantErr) {
			t.Errorf("remaining body = %q, error %v, want %q, %v", body, err, wantBody, wantErr)
		}
	}
	waitForActiveWork(t, ctx, reg, target.Name, start)
	checkActiveWork(t, reg, other.Name, otherStart)
}

func testActiveWorkBadGateway(t *testing.T, cfg Config) {
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	reg := NewRegistry(cfg.Backends)
	backend := cfg.Backends[0]
	setEligible(t, reg, backend, true)
	checkActiveWork(t, reg, backend.Name, 0)
	handler := NewProxy(cfg, reg, new(RoundRobin))
	proxy := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The TCP failure may occur before the test goroutine can sample it.
		// Observe the reservation while ReverseProxy writes the error response.
		handler.ServeHTTP(&activeWorkStatusWriter{ResponseWriter: w, observe: func() {
			if count := reg.Active(backend.Name); count != 1 {
				t.Errorf("active while writing 502 = %d, want 1", count)
			}
		}}, r)
	}))
	res, err := getActiveWorkResponse(ctx, proxy, "/light")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", res.StatusCode)
	}
	waitForActiveWork(t, ctx, reg, backend.Name, 0)
}

func testActiveWorkConcurrent(t *testing.T) {
	const requestsPerOutcome = 8
	paths := []string{"/light", "/cpu", "/io"}
	total := requestsPerOutcome * len(paths)
	ctx, stop := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer stop()
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	entered, finish := make(chan struct{}, total), make(chan struct{})
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-finish:
		}
		if r.URL.Path == "/io" {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	reg := NewRegistry(cfg.Backends)
	backend := cfg.Backends[0]
	setEligible(t, reg, backend, true)
	checkActiveWork(t, reg, backend.Name, 0)
	handler := NewProxy(cfg, reg, new(RoundRobin))
	proxy := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if count := reg.Active(backend.Name); count < 0 {
				t.Errorf("active after forwarding = %d, want nonnegative", count)
			}
		}()
		handler.ServeHTTP(w, r)
	}))
	type result struct {
		path   string
		status int
		err    error
	}
	finished := make(chan result, total)
	for _, path := range paths {
		for range requestsPerOutcome {
			go func() {
				requestCtx := ctx
				if path == "/cpu" {
					requestCtx = cancelCtx
				}
				res, err := getActiveWorkResponse(requestCtx, proxy, path)
				got := result{path: path, err: err}
				if res != nil {
					got.status = res.StatusCode
					res.Body.Close()
				}
				finished <- got
			}()
		}
	}
	for range total {
		awaitActiveWorkSignal(t, ctx, entered, "concurrent upstream request")
	}
	checkActiveWork(t, reg, backend.Name, total)
	cancel()
	waitForActiveWork(t, ctx, reg, backend.Name, total-requestsPerOutcome)
	close(finish)
	for range total {
		select {
		case got := <-finished:
			var wantStatus int
			var wantErr error
			switch got.path {
			case "/light":
				wantStatus = http.StatusNoContent
			case "/cpu":
				wantErr = context.Canceled
			case "/io":
				wantStatus = http.StatusBadGateway
			}
			if got.status != wantStatus || !errors.Is(got.err, wantErr) {
				t.Errorf("%s status = %d, error %v, want %d, %v", got.path, got.status, got.err, wantStatus, wantErr)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for concurrent request completion: %v", ctx.Err())
		}
	}
	waitForActiveWork(t, ctx, reg, backend.Name, 0)
}

func testActiveWorkRejected(t *testing.T) {
	const payload = "oversize"
	cfg := proxyTestConfig(t, "http://worker1.invalid", "http://worker2.invalid")
	cfg.Server.MaxRequestBytes = int64(len(payload) - 1)
	reg := NewRegistry(cfg.Backends)
	for _, backend := range cfg.Backends {
		defer reg.Reserve(backend.Name)()
		checkActiveWork(t, reg, backend.Name, 1)
	}
	handler := NewProxy(cfg, reg, new(RoundRobin))
	proxy := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(&activeWorkStatusWriter{ResponseWriter: w, observe: func() {
			for _, backend := range cfg.Backends {
				if count := reg.Active(backend.Name); count != 1 {
					t.Errorf("%s active while rejecting %s = %d, want 1", backend.Name, r.URL.Path, count)
				}
			}
		}}, r)
	}))
	for _, test := range []struct {
		name, path, body string
		status           int
	}{
		{"unmapped_route", "/missing", "", http.StatusNotFound},
		{"oversized_body", "/light", payload, http.StatusRequestEntityTooLarge},
		{"no_eligible_backend", "/light", "", http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			res, err := proxy.Client().Post(proxy.URL+test.path, "text/plain", strings.NewReader(test.body))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != test.status {
				t.Errorf("status = %d, want %d", res.StatusCode, test.status)
			}
			for _, backend := range cfg.Backends {
				checkActiveWork(t, reg, backend.Name, 1)
			}
		})
	}
}

const activeWorkTimeout = 5 * time.Second

type activeWorkStatusWriter struct {
	http.ResponseWriter
	observe func()
}

func (w *activeWorkStatusWriter) WriteHeader(status int) {
	w.observe()
	w.ResponseWriter.WriteHeader(status)
}

func startActiveWorkServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	server.Client().Timeout = activeWorkTimeout
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
	})
	return server
}

func getActiveWorkResponse(ctx context.Context, server *httptest.Server, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
	if err != nil {
		return nil, err
	}
	return server.Client().Do(req)
}

func awaitActiveWorkSignal(t *testing.T, ctx context.Context, signal <-chan struct{}, event string) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", event, ctx.Err())
	}
}

func checkActiveWork(t *testing.T, reg *Registry, name string, want int) {
	t.Helper()
	if got := reg.Active(name); got != want {
		t.Fatalf("%s active = %d, want %d", name, got, want)
	}
}

func waitForActiveWork(t *testing.T, ctx context.Context, reg *Registry, name string, want int) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		got := reg.Active(name)
		if got == want {
			return
		}
		if got < 0 {
			t.Fatalf("%s active = %d, want nonnegative", name, got)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s active = %d, want %d: %v", name, got, want, ctx.Err())
		case <-ticker.C:
		}
	}
}
