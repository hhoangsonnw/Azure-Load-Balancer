package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/metrics"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

const fallbackMetric = "proxy_halb_fallback_total"

func TestHALBAdversarialMetricPolicyIsolation(t *testing.T) {
	path := writeHALBConfig(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, policy := range []string{"rr", "wrr", "lr", "lrt", "p2c"} {
		t.Run(policy, func(t *testing.T) {
			cfg, err := parseConfig([]string{"-config", path, "-policy", policy})
			if err != nil {
				t.Fatal(err)
			}
			reg := router.NewRegistry(cfg.Backends)
			checker := health.NewChecker(cfg.Backends, reg, nil)
			for _, b := range cfg.Backends {
				b.URL = target
				if err := reg.SetEligible(b.Name, true); err != nil {
					t.Fatal(err)
				}
				reg.SetCPU(b.Name, 1, time.Now().Add(-time.Hour))
			}
			h := newProxyHandler(cfg, reg, checker, nil)
			res := httptest.NewRecorder()
			h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/cpu", nil))
			if res.Code != http.StatusOK || res.Body.String() != "ok" {
				t.Fatalf("legacy request = %d %q", res.Code, res.Body)
			}
			body := scrapeHALBFallback(t, h)
			if strings.Contains(body, fallbackMetric) {
				t.Errorf("%s exports %s", policy, fallbackMetric)
			}
			for _, want := range []string{
				"# TYPE proxy_requests_total counter\n",
				"# TYPE proxy_request_duration_seconds histogram\n",
				"# TYPE proxy_routing_decisions_total counter\n",
				"# TYPE proxy_backend_state gauge\n",
				fmt.Sprintf(`class="cpu",policy="%s"} 1`, policy),
			} {
				if !strings.Contains(body, want) {
					t.Errorf("%s scrape missing %q", policy, want)
				}
			}
		})
	}
}

func TestHALBAdversarialProxyFallbackLifecycle(t *testing.T) {
	cfg, err := parseConfig([]string{"-config", writeHALBConfig(t), "-policy", "halb"})
	if err != nil {
		t.Fatal(err)
	}
	cfg.HALB.CostUnits.CPU = 11
	cfg.PassiveHealth = &router.PassiveHealthConfig{ConsecutiveFailures: 1, CooldownMS: time.Minute.Milliseconds(), MaxEjected: 1}
	cfg.Server.MaxRequestBytes = 4
	cfg.Transport.ResponseHeaderTimeoutMS = 250
	reg := router.NewRegistry(cfg.Backends)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend, route, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if route == "readyz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if active, units := reg.Active(backend), reg.ActiveUnits(backend); active != 1 || units != 11 {
			t.Errorf("upstream %s has %d requests and %g units, want 1 and 11", backend, active, units)
		}
		w.Header().Set("X-Backend", backend)
		switch r.URL.RawQuery {
		case "failure":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "short":
			w.Header().Set("Content-Length", "2")
			io.WriteString(w, "x")
		case "timeout":
			<-r.Context().Done()
		default:
			io.WriteString(w, backend)
		}
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range cfg.Backends {
		backendURL := *target
		backendURL.Path = "/" + b.Name
		b.URL = &backendURL
	}
	checker := health.NewChecker(cfg.Backends, reg, nil)
	readyCtx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	probesDone := make(chan struct{})
	go func() {
		defer close(probesDone)
		checker.Run(readyCtx)
	}()
	defer func() {
		stop()
		<-probesDone
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for len(reg.Eligible()) != len(cfg.Backends) {
		select {
		case <-readyCtx.Done():
			t.Fatal("real readiness probes did not make every backend eligible")
		case <-tick.C:
		}
	}
	stop()
	<-probesDone
	var policy *router.HALB
	build := cfg.newPolicy
	cfg.newPolicy = func(reg *router.Registry) router.Policy {
		policy = build(reg).(*router.HALB)
		return policy
	}
	h := newProxyHandler(cfg, reg, checker, nil)

	var fallbacks uint64
	var ejected string
	checkCount := func() string {
		t.Helper()
		body := scrapeHALBFallback(t, h)
		if got := policy.Fallbacks(); got != fallbacks {
			t.Errorf("Fallbacks() = %d, want %d", got, fallbacks)
		}
		for _, line := range []string{
			"\n# TYPE " + fallbackMetric + " counter\n",
			fmt.Sprintf("\n%s %d\n", fallbackMetric, policy.Fallbacks()),
		} {
			if n := strings.Count(body, line); n != 1 {
				t.Errorf("scrape has %d copies of %q, want exactly 1", n, strings.TrimSpace(line))
			}
		}
		if n := strings.Count(body, fallbackMetric); n != 3 || !strings.Contains(body, "Least Requests because CPU data was old or missing") {
			t.Errorf("scrape has %d references to %s or lacks the fallback HELP text", n, fallbackMetric)
		}
		return body
	}
	checkCount()

	for _, tc := range []struct {
		name, method, path string
		status             int
		fallback, abort    bool
	}{
		{"fresh success", "GET", "/cpu", 200, false, false},
		{"stale success", "GET", "/cpu", 200, true, false},
		{"backend failure", "GET", "/cpu?failure", 503, true, false},
		{"first request after ejection", "GET", "/cpu", 200, true, false},
		{"second request after ejection", "GET", "/cpu", 200, true, false},
		{"third request after ejection", "GET", "/cpu", 200, true, false},
		{"truncated backend reply", "GET", "/cpu?short", 200, true, true},
		{"response header timeout", "GET", "/cpu?timeout", 502, true, false},
		{"cancelled client", "GET", "/cpu", 502, true, false},
		{"oversized upload", "POST", "/cpu", 413, false, false},
		{"unknown route", "GET", "/unmapped", 404, false, false},
		{"one eligible", "GET", "/cpu", 200, false, false},
		{"no eligible", "GET", "/cpu", 503, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			ctx := context.WithValue(t.Context(), http.ServerContextKey, &http.Server{})
			switch tc.name {
			case "fresh success", "stale success":
				stamp := time.Now()
				if tc.fallback {
					stamp = stamp.Add(-6*time.Second - time.Nanosecond)
				}
				for _, b := range cfg.Backends {
					reg.SetCPU(b.Name, 0, stamp)
				}
			case "cancelled client":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			case "oversized upload":
				body = strings.NewReader("over the limit")
			case "one eligible", "no eligible":
				keepOne := tc.name == "one eligible"
				for _, b := range cfg.Backends {
					keep := keepOne && b.Name != ejected
					if err := reg.SetEligible(b.Name, keep); err != nil {
						t.Fatal(err)
					}
					keepOne = keepOne && !keep
				}
			}
			res := httptest.NewRecorder()
			panicValue := func() (value any) {
				defer func() { value = recover() }()
				h.ServeHTTP(res, httptest.NewRequestWithContext(ctx, tc.method, tc.path, body))
				return nil
			}()
			var wantPanic any
			if tc.abort {
				wantPanic = http.ErrAbortHandler
			}
			if res.Code != tc.status || panicValue != wantPanic {
				t.Errorf("status = %d, panic = %v, want %d and %v", res.Code, panicValue, tc.status, wantPanic)
			}
			backend := res.Header().Get("X-Backend")
			if tc.status == http.StatusOK && !tc.abort && (backend == "" || res.Body.String() != backend) {
				t.Errorf("successful request returned backend %q and body %q", backend, res.Body)
			}
			if tc.name == "backend failure" {
				ejected = backend
				if ejected == "" {
					t.Error("503 lacks the real backend's identity")
				}
			}
			if tc.name != "backend failure" && ejected != "" && backend == ejected {
				t.Errorf("passive health routed a fallback to ejected backend %q", backend)
			}
			for _, b := range cfg.Backends {
				if active, units := reg.Active(b.Name), reg.ActiveUnits(b.Name); active != 0 || units != 0 {
					t.Errorf("%s after handler exit has %d requests and %g units", b.Name, active, units)
				}
				if state, _, ok := checker.Status(b.Name); !ok || state != health.Recovering {
					t.Errorf("%s readiness = %s, %v, want recovering", b.Name, state, ok)
				}
			}
			if tc.fallback {
				fallbacks++
			}
			checkCount()
		})
	}
	body := checkCount()
	for _, want := range []string{
		`proxy_requests_total{backend="none",class="cpu",code="413"} 1`,
		`proxy_requests_total{backend="none",class="none",code="404"} 1`,
		`class="cpu",code="aborted"} 1`,
		`# TYPE proxy_request_duration_seconds histogram`,
		`# TYPE proxy_routing_decisions_total counter`,
		fmt.Sprintf(`proxy_backend_state{backend="%s"} 1`, ejected),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scrape missing existing metric %q", want)
		}
	}
}

func scrapeHALBFallback(t *testing.T, h http.Handler) string {
	t.Helper()
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, metrics.Path, nil))
	if res.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d %s", res.Code, res.Body)
	}
	return res.Body.String()
}
