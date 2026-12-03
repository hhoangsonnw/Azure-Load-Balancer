package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

const readinessProbeInterval = 2 * time.Second

type adversarialProbeResponse struct {
	*httptest.ResponseRecorder
	beforeWrite func()
}

func (w adversarialProbeResponse) Write(p []byte) (int, error) {
	w.beforeWrite()
	return w.ResponseRecorder.Write(p)
}

type adversarialRampRecorder struct {
	*router.HALB
	starts chan time.Time
}

func (p adversarialRampRecorder) StartSlowStart(backend *router.Backend) {
	p.HALB.StartSlowStart(backend)
	p.starts <- time.Now()
}

func TestAdversarialPassiveCloseWhileReadinessExcluded(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		if r.URL.RawQuery == "fail" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, strings.Split(r.URL.Path, "/")[1])
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	target.Path = "/"
	path := writeHALBConfig(t)
	for _, order := range []string{"passive then readiness", "readiness then passive"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, err := parseConfig([]string{"-config", path, "-policy", "halb"})
				if err != nil {
					t.Fatal(err)
				}
				cfg.Backends = cfg.Backends[:2]
				a, b := cfg.Backends[0], cfg.Backends[1]
				a.URL, b.URL = target.JoinPath(a.Name), target.JoinPath(b.Name)
				cfg.PassiveHealth = &router.PassiveHealthConfig{ConsecutiveFailures: 1, CooldownMS: 1000, MaxEjected: 1}
				window := time.Duration(cfg.HALB.SlowStartMS) * time.Millisecond
				cfg.Transport.ForwardDeadlineMS = window.Milliseconds()
				reg := router.NewRegistry(cfg.Backends)
				defer reg.Reserve(b.Name)()
				policy := adversarialRampRecorder{cfg.newPolicy(reg).(*router.HALB), make(chan time.Time, 2)}
				cfg.newPolicy = func(*router.Registry) router.Policy { return policy }
				var ready atomic.Bool
				ready.Store(true)
				checker := health.NewChecker(cfg.Backends, reg, slowStartProbeTransport(func(req *http.Request) (*http.Response, error) {
					code := http.StatusOK
					if req.URL.Path == a.URL.JoinPath("readyz").Path && !ready.Load() {
						code = http.StatusServiceUnavailable
					}
					return &http.Response{StatusCode: code, Body: http.NoBody}, nil
				}))
				handler := newProxyHandler(cfg, reg, checker, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go checker.Run(ctx)
				synctest.Wait()
				synctest.Sleep(readinessProbeInterval)
				roundTrip := func(path string, code int, beforeWrite func()) string {
					t.Helper()
					rec := httptest.NewRecorder()
					var w http.ResponseWriter = rec
					if beforeWrite != nil {
						w = adversarialProbeResponse{rec, beforeWrite}
					}
					handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
					if rec.Code != code {
						t.Fatalf("GET %s returned %d, want %d. Body: %q", path, rec.Code, code, rec.Body.String())
					}
					return rec.Body.String()
				}
				assertReady := func(want health.State) {
					t.Helper()
					if got, _, _ := checker.Status(a.Name); got != want {
						t.Fatalf("readiness = %s, want %s", got, want)
					}
				}
				roundTrip("/light?fail", http.StatusInternalServerError, nil)
				ready.Store(false)
				synctest.Sleep(readinessProbeInterval) // First readiness failure. A is still eligible.
				assertReady(health.Recovering)

				if got := roundTrip("/light", http.StatusOK, func() {
					// Keep the successful half-open response in flight until the checker excludes A.
					synctest.Sleep(readinessProbeInterval)
					assertReady(health.Unhealthy)
					if order == "readiness then passive" {
						ready.Store(true)
						synctest.Sleep(2 * readinessProbeInterval)
						assertReady(health.Recovering)
						synctest.Sleep(readinessProbeInterval)
					}
				}); got != a.Name {
					t.Fatalf("half-open probe picked %q, want %s", got, a.Name)
				}

				if order == "passive then readiness" {
					assertReady(health.Unhealthy)
					if got := roundTrip("/light", http.StatusOK, nil); got != b.Name {
						t.Fatalf("passive close sent traffic to readiness-excluded %s", got)
					}
					ready.Store(true)
					synctest.Sleep(2 * readinessProbeInterval)
					assertReady(health.Recovering)
				}
				if got := len(policy.starts); got != 2 {
					t.Fatalf("slow-start invocations = %d, want one per recovery", got)
				}
				earlier, later := <-policy.starts, <-policy.starts
				if !later.After(earlier) || !later.Equal(time.Now()) {
					t.Fatalf("ramp start times = %s, %s, current time %s; want distinct times with later start now", earlier, later, time.Now())
				}
				pick := func() *router.Backend {
					t.Helper()
					got, _, err := router.Choose(reg, cfg.Routes, policy, "/light")
					if err != nil {
						t.Fatal(err)
					}
					return got
				}
				if got := pick(); got != b {
					t.Fatalf("at the later event picked %s, want %s at zero admission", got.Name, b.Name)
				}
				synctest.Sleep(time.Until(earlier.Add(window)))
				rejected := 0
				for range 256 {
					if pick() == b {
						rejected++
					}
				}
				if rejected == 0 {
					t.Fatal("ramp was already at full weight when the earlier window expired")
				}
				synctest.Sleep(time.Until(later.Add(window)))
				for range 256 {
					if got := pick(); got != a {
						t.Fatalf("at the later window edge picked %s, want %s at full weight", got.Name, a.Name)
					}
				}
			})
		})
	}
}

func TestAdversarialOtherPoliciesDoNotReplaceReadinessObserver(t *testing.T) {
	path := writeHALBConfig(t)
	for _, name := range []string{"rr", "wrr", "lr", "lrt", "p2c"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, err := parseConfig([]string{"-config", path, "-policy", name})
				if err != nil {
					t.Fatal(err)
				}
				cfg.Backends = cfg.Backends[:1]
				var probes, notifications atomic.Int32
				reg := router.NewRegistry(cfg.Backends)
				checker := health.NewChecker(cfg.Backends, reg, slowStartProbeTransport(func(*http.Request) (*http.Response, error) {
					code := http.StatusOK
					if n := probes.Add(1); n == 3 || n == 4 {
						code = http.StatusServiceUnavailable
					}
					return &http.Response{StatusCode: code, Body: http.NoBody}, nil
				}))
				checker.OnRecovery(func(*router.Backend) { notifications.Add(1) })
				newProxyHandler(cfg, reg, checker, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go checker.Run(ctx)
				synctest.Sleep(5 * readinessProbeInterval)
				if got := notifications.Load(); got != 1 {
					t.Fatalf("readiness observer saw %d recoveries, want 1", got)
				}
			})
		})
	}
}
