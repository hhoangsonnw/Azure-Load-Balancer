package router

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testHALBProxyProbe(t *testing.T) {
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cpu" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "probe")
	}))
	for _, passive := range []bool{false, true} {
		name := "automatic outcome observation without passive health"
		if passive {
			name = "successful probe updates the previous estimate"
		}
		t.Run(name, func(t *testing.T) {
			cfg := proxyTestConfig(t, upstream.URL)
			cfg.HALB = &testHALBConfig
			if passive {
				cfg.PassiveHealth = &PassiveHealthConfig{ConsecutiveFailures: 1, CooldownMS: 1, MaxEjected: 1}
			}
			reg := NewRegistry(cfg.Backends)
			backend := cfg.Backends[0]
			setEligible(t, reg, backend, true)
			p := NewHALB(reg, 42, *cfg.HALB)
			var events []PassiveEvent
			proxy := NewProxy(cfg, reg, p, WithPassiveEvents(func(event PassiveEvent) {
				events = append(events, event)
			}))
			serve(t, proxy, httptest.NewRequest(http.MethodGet, "/cpu", nil), http.StatusServiceUnavailable, "")
			checkHALBEstimate(t, p, backend, 1, true)
			if len(reg.Eligible()) != 1 {
				t.Fatal("backend lost readiness after failure")
			}
			if passive {
				time.Sleep(time.Duration(cfg.PassiveHealth.CooldownMS) * time.Millisecond)
			}
			serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusOK, "probe")
			checkHALBEstimate(t, p, backend, .8, true)
			if _, ok := p.latencies[latencyKey{ClassLight, backend}]; !ok {
				t.Error("complete response did not reach the latency observer")
			}
			if !passive {
				if len(events) != 0 {
					t.Errorf("passive events = %+v with passive health disabled", events)
				}
				return
			}
			if len(events) != 5 || events[0].Kind != PassiveEjected || events[1].Kind != PassiveHalfOpen ||
				events[2].Kind != PassiveProbeStarted || events[3].Kind != PassiveProbeResult ||
				events[3].Outcome.Kind != OutcomeSuccess || events[4].Kind != PassiveClosed {
				t.Errorf("passive events = %+v, want ejection and successful probe recovery", events)
			}
		})
	}
}

func testHALBProxyFailOpenAndStale(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	started, finish := make(chan struct{}), make(chan struct{})
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/io":
			close(started)
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
		case "/cpu":
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "success")
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	cfg.HALB = &testHALBConfig
	cfg.PassiveHealth = &PassiveHealthConfig{
		ConsecutiveFailures: 1, CooldownMS: activeWorkTimeout.Milliseconds(), MaxEjected: 1,
	}
	reg := NewRegistry(cfg.Backends)
	backend := cfg.Backends[0]
	setEligible(t, reg, backend, true)
	p := NewHALB(reg, 42, *cfg.HALB)
	ignored := make(chan Outcome, 2)
	proxy := NewProxy(cfg, reg, p, WithPassiveEvents(func(event PassiveEvent) {
		if event.Kind == PassiveIgnored {
			ignored <- event.Outcome
		}
	}))
	request := func(path string) *http.Request {
		return httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	}
	stale := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, request("/io"))
		stale <- rec
	}()
	awaitActiveWorkSignal(t, ctx, started, "request assigned before ejection")
	serve(t, proxy, request("/cpu"), http.StatusServiceUnavailable, "")
	checkHALBEstimate(t, p, backend, 1, true)
	serve(t, proxy, request("/light"), http.StatusOK, "success")
	if got := awaitAdversarial(t, ctx, ignored, "ignored fail-open outcome"); got.Kind != OutcomeSuccess || got.Class != ClassLight {
		t.Errorf("fail-open outcome = %+v", got)
	}
	checkHALBEstimate(t, p, backend, .8, true)
	close(finish)
	if got := awaitAdversarial(t, ctx, stale, "stale request completion"); got.Code != http.StatusOK || got.Body.String() != "success" {
		t.Errorf("stale reply = %d %q", got.Code, got.Body.String())
	}
	if got := awaitAdversarial(t, ctx, ignored, "ignored stale outcome"); got.Kind != OutcomeSuccess || got.Class != ClassIO {
		t.Errorf("stale outcome = %+v", got)
	}
	checkHALBEstimate(t, p, backend, .64, true)
}

func TestHALBActiveUnitsRelease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    string
		units   float64
		status  int
		outcome OutcomeKind
		aborts  bool
	}{
		{"success", "/light", 3, http.StatusOK, OutcomeSuccess, false},
		{"backend error", "/cpu", 7, http.StatusServiceUnavailable, OutcomeBackendFailure, false},
		{"client cancel", "/io", 11, http.StatusBadGateway, OutcomeClient, false},
		{"forwarding deadline", "/cpu", 7, http.StatusOK, OutcomeBackendFailure, true},
		{"aborted reply", "/io", 11, http.StatusOK, OutcomeClient, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, timeout := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer timeout()
			client, cancel := context.WithCancel(ctx)
			defer cancel()

			ready := make(chan struct{})
			upstreamSeen := make(chan struct{}, 1)
			var reg *Registry
			var backend string
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-ready
				checkActiveWork(t, reg, backend, 2)
				checkHALBValue(t, "forwarding cost", reg.ActiveUnits(backend), tc.units)
				upstreamSeen <- struct{}{}
				switch tc.name {
				case "client cancel":
					cancel()
					<-r.Context().Done()
				case "forwarding deadline":
					w.Header().Set("Content-Length", "2")
					io.WriteString(w, "a")
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
					<-r.Context().Done()
				case "backend error":
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					io.WriteString(w, "success")
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			halb := testHALBConfig
			halb.CostUnits = ClassValues[int]{3, 7, 11}
			cfg.HALB = &halb
			if tc.name == "forwarding deadline" {
				cfg.Transport.ResponseHeaderTimeoutMS = 180
				cfg.Transport.ForwardDeadlineMS = 500
			}
			reg = NewRegistry(cfg.Backends)
			backend = cfg.Backends[0].Name
			setEligible(t, reg, cfg.Backends[0], true)
			countOnly := reg.Reserve(backend)
			close(ready)
			checkHALBValue(t, "count-only cost", reg.ActiveUnits(backend), 0)

			var outcome Outcome
			proxy := NewProxy(cfg, reg, NewHALB(reg, 42, halb), WithOutcomeConsumer(func(o Outcome) { outcome = o }))
			req := httptest.NewRequestWithContext(context.WithValue(client, http.ServerContextKey, &http.Server{}), http.MethodGet, tc.path, nil)
			rec := httptest.NewRecorder()
			var writer http.ResponseWriter = rec
			if tc.name == "aborted reply" {
				writer = &adversarialWriter{ResponseWriter: rec, write: func([]byte) (int, error) {
					return 0, io.ErrClosedPipe
				}}
			}
			aborted := func() (aborted any) {
				defer func() { aborted = recover() }()
				proxy.ServeHTTP(writer, req)
				return nil
			}()
			if tc.aborts && aborted != http.ErrAbortHandler || !tc.aborts && aborted != nil {
				t.Errorf("handler panic = %v, want abort = %v", aborted, tc.aborts)
			}
			awaitActiveWorkSignal(t, ctx, upstreamSeen, "upstream accounting check")
			if rec.Code != tc.status || outcome.Kind != tc.outcome {
				t.Errorf("status = %d, outcome = %v, want %d and %v", rec.Code, outcome.Kind, tc.status, tc.outcome)
			}
			checkHALBValue(t, "released forwarding cost", reg.ActiveUnits(backend), 0)
			checkActiveWork(t, reg, backend, 1)
			countOnly()
			checkActiveWork(t, reg, backend, 0)
		})
	}
}

func TestHALBActiveUnitsLargeReservations(t *testing.T) {
	p, backends := halbFixture(testHALBConfig)
	reg, name := p.registry, backends[0].Name
	small := reg.ReserveUnits(name, 1)
	a := reg.ReserveUnits(name, math.MaxInt)
	b := reg.ReserveUnits(name, math.MaxInt)
	c := reg.ReserveUnits(name, math.MaxInt)
	if got := reg.ActiveUnits(name); got != 3*float64(math.MaxInt) {
		t.Errorf("cost above integer range = %g, want %g", got, 3*float64(math.MaxInt))
	}
	b()
	c()
	a()
	checkHALBValue(t, "remaining small cost", reg.ActiveUnits(name), 1)
	checkActiveWork(t, reg, name, 1)
	small()
	checkHALBValue(t, "released cost", reg.ActiveUnits(name), 0)
	checkActiveWork(t, reg, name, 0)
	checkHALBValue(t, "unknown backend cost", reg.ActiveUnits("unknown"), 0)
}
