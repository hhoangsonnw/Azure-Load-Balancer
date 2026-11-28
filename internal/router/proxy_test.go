package router

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func proxyTestConfig(t *testing.T, targets ...string) Config {
	t.Helper()
	cfg, err := LoadConfig(strings.NewReader(routerConfig))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backends = cfg.Backends[:len(targets)]
	for i, target := range targets {
		cfg.Backends[i].URL, err = url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func setEligible(t *testing.T, registry *Registry, backend *Backend, eligible bool) {
	t.Helper()
	if err := registry.SetEligible(backend.Name, eligible); err != nil {
		t.Fatal(err)
	}
}

func serve(t *testing.T, h http.Handler, req *http.Request, status int, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != status || rec.Body.String() != body {
		t.Errorf("%s %s = %d %q, want %d %q", req.Method, req.URL.Path, rec.Code, rec.Body, status, body)
	}
	return rec
}

func TestRoundRobin(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2", "http://worker3")
	registry := NewRegistry(cfg.Backends)
	policy := new(RoundRobin)
	if backend, err := policy.Pick(ClassLight, nil); backend != nil || err != ErrNoEligible {
		t.Fatalf("empty pick = %v, %v, want ErrNoEligible", backend, err)
	}
	first, second, third := cfg.Backends[0], cfg.Backends[1], cfg.Backends[2]
	setEligible(t, registry, first, true)
	setEligible(t, registry, third, true)
	check := func(want ...*Backend) {
		t.Helper()
		for i, backend := range want {
			path := []string{"/light", "/cpu", "/io"}[i%3]
			if got, _, err := Choose(registry, cfg.Routes, policy, path); err != nil || got != backend {
				t.Fatalf("pick %d = %v, %v, want %s", i, got, err, backend.Name)
			}
		}
	}
	check(first, third, first, third)
	setEligible(t, registry, first, false)
	setEligible(t, registry, second, true)
	check(second, third, second, third)

	setEligible(t, registry, first, true)
	check(third, first, second, third, first, second)
	const picks = 100
	counts := make([]atomic.Int32, len(cfg.Backends))
	var workers sync.WaitGroup
	for range cfg.Backends {
		workers.Go(func() {
			for range picks {
				got, _, err := Choose(registry, cfg.Routes, policy, "/light")
				i := slices.Index(cfg.Backends, got)
				if err != nil || i == -1 {
					t.Errorf("unexpected concurrent pick = %v, %v", got, err)
					return
				}
				counts[i].Add(1)
			}
		})
	}
	workers.Wait()
	for i := range counts {
		if got := counts[i].Load(); got != picks {
			t.Errorf("%s picked %d times, want %d", cfg.Backends[i].Name, got, picks)
		}
	}
}

type readerFunc func([]byte) (int, error)

func (read readerFunc) Read(p []byte) (int, error) { return read(p) }

func TestRoundRobinRejectsBeforePick(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "first")
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "second")
	}))
	defer second.Close()
	cfg := proxyTestConfig(t, first.URL, second.URL)
	const oversized = "too large"
	cfg.Server.MaxRequestBytes = int64(len(oversized) - 1)
	for _, test := range []struct {
		name   string
		body   io.Reader
		status int
	}{
		{"declared oversize", strings.NewReader(oversized), http.StatusRequestEntityTooLarge},
		{"chunked oversize", io.NopCloser(strings.NewReader(oversized)), http.StatusRequestEntityTooLarge},
		{"chunked read error", readerFunc(func([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }), http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := NewRegistry(cfg.Backends)
			for _, backend := range cfg.Backends {
				setEligible(t, registry, backend, true)
			}
			proxy := NewProxy(cfg, registry, new(RoundRobin))
			req := httptest.NewRequest(http.MethodPost, "/light", test.body)
			if req.ContentLength < 0 {
				req.TransferEncoding = []string{"chunked"}
			}
			serve(t, proxy, req, test.status, "")
			serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusOK, "first")
		})
	}
}

func TestEmptyPool503(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer upstream.Close()
	cfg := proxyTestConfig(t, upstream.URL)
	registry := NewRegistry(cfg.Backends)
	proxy := NewProxy(cfg, registry, new(RoundRobin))
	serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusServiceUnavailable, "")
	oversized := httptest.NewRequest(http.MethodPost, "/light", nil)
	oversized.ContentLength = cfg.Server.MaxRequestBytes + 1
	serve(t, proxy, oversized, http.StatusRequestEntityTooLarge, "")
	setEligible(t, registry, cfg.Backends[0], true)
	rec := serve(t, proxy, httptest.NewRequest(http.MethodGet, "/nope", nil), http.StatusNotFound, "")
	if rec.Header().Get("Content-Length") != "0" || hits.Load() != 0 {
		t.Fatalf("404 Content-Length = %q, upstream hits = %d", rec.Header().Get("Content-Length"), hits.Load())
	}
}

func TestEmptyPool503AfterChunkedUploadDemotion(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer upstream.Close()
	cfg := proxyTestConfig(t, upstream.URL)
	registry := NewRegistry(cfg.Backends)
	setEligible(t, registry, cfg.Backends[0], true)
	rest := strings.NewReader("second chunk")
	body := io.MultiReader(strings.NewReader("first chunk"), readerFunc(func(p []byte) (int, error) {
		setEligible(t, registry, cfg.Backends[0], false)
		return rest.Read(p)
	}))
	req := httptest.NewRequest(http.MethodPost, "/light", body)
	req.TransferEncoding = []string{"chunked"}
	serve(t, NewProxy(cfg, registry, new(RoundRobin)), req, http.StatusServiceUnavailable, "")
	if got := hits.Load(); got != 0 {
		t.Errorf("demoted upstream received %d requests, want 0", got)
	}
}

func TestEmptyPool503BodyReadErrorPrecedence(t *testing.T) {
	cfg := proxyTestConfig(t)
	proxy := NewProxy(cfg, NewRegistry(cfg.Backends), new(RoundRobin))
	for _, test := range []struct {
		name          string
		contentLength int64
		status        int
	}{
		{"chunked", -1, http.StatusBadRequest},
		{"declared", 1, http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := readerFunc(func([]byte) (int, error) { return 0, io.ErrUnexpectedEOF })
			req := httptest.NewRequest(http.MethodPost, "/light", body)
			req.ContentLength = test.contentLength
			if req.ContentLength < 0 {
				req.TransferEncoding = []string{"chunked"}
			}
			serve(t, proxy, req, test.status, "")
		})
	}
}

func TestNoRetry(t *testing.T) {
	for _, test := range []struct {
		name, method, body, key string
	}{
		{name: "GET", method: http.MethodGet},
		{name: "HEAD", method: http.MethodHead},
		{name: "empty POST", method: http.MethodPost},
		{name: "non-empty POST", method: http.MethodPost, body: "payload"},
		{name: "PUT", method: http.MethodPut},
		{name: "DELETE", method: http.MethodDelete},
		{name: "GET with Idempotency-Key", method: http.MethodGet, key: "key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var attempts, otherHits atomic.Int32
			warmed := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/cpu" {
					warmed <- r.RemoteAddr
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if attempts.Add(1) != 1 {
					w.WriteHeader(http.StatusOK)
					return
				}
				if warm := <-warmed; warm != r.RemoteAddr {
					t.Errorf("failing attempt connection = %s, warmed connection = %s", r.RemoteAddr, warm)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != test.body || r.Header.Get("Idempotency-Key") != test.key {
					t.Errorf("upstream received body %q (%v), key %q", body, err, r.Header.Get("Idempotency-Key"))
				}
				if test.body == "" {
					wantChunked := test.method == http.MethodPost || test.method == http.MethodPut
					if got := slices.Contains(r.TransferEncoding, "chunked"); got != wantChunked || r.Header.Get("Content-Length") != "" {
						t.Errorf("empty %s sent Transfer-Encoding %v, Content-Length %q", test.method, r.TransferEncoding, r.Header.Get("Content-Length"))
					}
					t.Logf("empty %s wire framing: Transfer-Encoding %v, Content-Length %q, body %q", test.method, r.TransferEncoding, r.Header.Get("Content-Length"), body)
				}
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				conn.Close()
			}))
			defer upstream.Close()
			other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				otherHits.Add(1)
			}))
			defer other.Close()

			cfg := proxyTestConfig(t, upstream.URL, other.URL)
			registry := NewRegistry(cfg.Backends)
			setEligible(t, registry, cfg.Backends[0], true)
			policy := &recordingPolicy{result: cfg.Backends[0]}
			proxy := NewProxy(cfg, registry, policy)
			serve(t, proxy, httptest.NewRequest(http.MethodGet, "/cpu", nil), http.StatusNoContent, "")
			setEligible(t, registry, cfg.Backends[1], true)
			req := httptest.NewRequest(test.method, "/light", strings.NewReader(test.body))
			if test.key != "" {
				req.Header.Set("Idempotency-Key", test.key)
			}
			serve(t, proxy, req, http.StatusBadGateway, "")
			if attempts.Load() != 1 || otherHits.Load() != 0 || policy.calls != 2 {
				t.Errorf("faulting attempts = %d, other hits = %d, picks including warmup = %d", attempts.Load(), otherHits.Load(), policy.calls)
			}
		})
	}
}

func TestLimitsRejectsUpgrade(t *testing.T) {
	for _, protocol := range []string{"websocket", ""} {
		t.Run("protocol="+protocol, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if upgrade, connection := r.Header.Get("Upgrade"), r.Header.Get("Connection"); upgrade != "" || connection != "" {
					t.Errorf("upstream received Upgrade %q and Connection %q, want neither header", upgrade, connection)
				}
				if protocol != "" {
					w.Header().Set("Connection", "Upgrade")
					w.Header().Set("Upgrade", protocol)
				}
				w.WriteHeader(http.StatusSwitchingProtocols)
			}))
			defer upstream.Close()
			cfg := proxyTestConfig(t, upstream.URL)
			registry := NewRegistry(cfg.Backends)
			setEligible(t, registry, cfg.Backends[0], true)
			proxy := httptest.NewServer(NewProxy(cfg, registry, new(RoundRobin)))
			defer proxy.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxy.URL+"/light", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			resp, err := proxy.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway {
				t.Errorf("status = %d, want 502", resp.StatusCode)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	var hits, connections atomic.Int32
	payload := "payload"
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/io" {
			<-r.Context().Done()
			return
		}
		if got := r.Header.Get("X-Request-ID"); got != "from-client" {
			t.Errorf("X-Request-ID = %q, want from-client", got)
		}
		if got := r.Header.Get("X-Forwarded-For"); got != "192.0.2.1" {
			t.Errorf("X-Forwarded-For = %q, want 192.0.2.1", got)
		}
		if got := r.Header.Get("Accept-Encoding"); got != "" {
			t.Errorf("proxy added Accept-Encoding %q", got)
		}
		w.Header().Set("X-Request-ID", r.Header.Get("X-Request-ID"))
		if _, err := io.Copy(w, r.Body); err != nil {
			t.Errorf("read upstream request: %v", err)
		}
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	upstream.Start()
	defer upstream.Close()

	cfg := proxyTestConfig(t, upstream.URL)
	cfg.Listen = upstream.Listener.Addr().String()
	cfg.Server = ServerConfig{
		ReadHeaderTimeoutMS: 501,
		ReadTimeoutMS:       602,
		WriteTimeoutMS:      703,
		IdleTimeoutMS:       804,
		MaxRequestBytes:     int64(len(payload)),
	}
	cfg.Transport = TransportConfig{
		DialTimeoutMS:           905,
		ResponseHeaderTimeoutMS: 106,
		IdleConnTimeoutMS:       207,
		MaxIdleConnsPerHost:     13,
	}
	registry := NewRegistry(cfg.Backends)
	setEligible(t, registry, cfg.Backends[0], true)
	proxy := NewProxy(cfg, registry, new(RoundRobin))
	server := NewServer(cfg, proxy)
	if server.Addr != cfg.Listen || server.ReadHeaderTimeout != 501*time.Millisecond ||
		server.ReadTimeout != 602*time.Millisecond || server.WriteTimeout != 703*time.Millisecond || server.IdleTimeout != 804*time.Millisecond {
		t.Errorf("server settings: %+v", server)
	}
	if dialer := newDialer(cfg.Transport); dialer.Timeout != 905*time.Millisecond {
		t.Errorf("dial timeout = %v, want 905ms", dialer.Timeout)
	}
	transport := newTransport(cfg.Transport)
	if transport.Proxy != nil || transport.DialContext == nil || transport.TLSHandshakeTimeout != 905*time.Millisecond ||
		transport.ResponseHeaderTimeout != 106*time.Millisecond || transport.IdleConnTimeout != 207*time.Millisecond ||
		transport.MaxIdleConnsPerHost != 13 || transport.MaxIdleConns != 0 ||
		!transport.DisableCompression || transport.DisableKeepAlives || !transport.Protocols.HTTP1() || transport.Protocols.HTTP2() {
		t.Errorf("transport settings: %+v", transport)
	}

	t.Setenv("HTTP_PROXY", upstream.URL)
	t.Setenv("NO_PROXY", "")
	// Use a non-loopback hostname to exercise HTTP_PROXY without DNS or network access.
	dialed := make(chan string, 1)
	refused := errors.New("test refused dial")
	transport.DialContext = func(_ context.Context, _, address string) (net.Conn, error) {
		dialed <- address
		return nil, refused
	}
	probe, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://worker1.invalid/light", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.RoundTrip(probe); !errors.Is(err, refused) {
		t.Fatalf("RoundTrip error = %v, want %v", err, refused)
	}
	if address := <-dialed; address != "worker1.invalid:80" {
		t.Errorf("dialed %s, want backend directly", address)
	}

	tooLarge := payload + "!"
	serve(t, server.Handler, httptest.NewRequest(http.MethodPost, "/light", strings.NewReader(tooLarge)), http.StatusRequestEntityTooLarge, "")
	if got := hits.Load(); got != 0 {
		t.Errorf("upstream received %d declared oversize requests", got)
	}
	request := func(body io.Reader) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/light", body)
		req.TransferEncoding = []string{"chunked"}
		req.Header.Set("X-Request-ID", "from-client")
		req.Header.Set("X-Forwarded-For", "spoofed")
		return req
	}
	serve(t, server.Handler, request(io.NopCloser(strings.NewReader(tooLarge))), http.StatusRequestEntityTooLarge, "")
	for _, body := range []io.Reader{strings.NewReader(payload), io.NopCloser(strings.NewReader(payload))} {
		req := request(body)
		if req.ContentLength >= 0 {
			req.TransferEncoding = nil
		}
		rec := serve(t, server.Handler, req, http.StatusOK, payload)
		if got := rec.Header().Get("X-Request-ID"); got != "from-client" {
			t.Errorf("response X-Request-ID = %q, want from-client", got)
		}
	}
	if hits.Load() != 2 || connections.Load() != 1 {
		t.Errorf("upstream hits = %d, connections = %d, want 2 and 1", hits.Load(), connections.Load())
	}

	start := time.Now()
	serve(t, server.Handler, httptest.NewRequest(http.MethodGet, "/io", nil), http.StatusBadGateway, "")
	if elapsed := time.Since(start); elapsed < transport.ResponseHeaderTimeout || elapsed >= transport.TLSHandshakeTimeout {
		t.Errorf("response header timeout took %v, want at least %v and under %v", elapsed, transport.ResponseHeaderTimeout, transport.TLSHandshakeTimeout)
	}

	unavailable := httptest.NewServer(http.NotFoundHandler())
	unavailable.Close()
	cfg = proxyTestConfig(t, unavailable.URL)
	registry = NewRegistry(cfg.Backends)
	setEligible(t, registry, cfg.Backends[0], true)
	serve(t, NewProxy(cfg, registry, new(RoundRobin)), httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusBadGateway, "")
}
