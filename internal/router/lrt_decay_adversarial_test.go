package router

import (
	"context"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestLRTVariantAdversarialEligibility(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2", "http://worker3")
	a, b := cfg.Backends[0], cfg.Backends[1] // Worker3 stays unmeasured and ineligible.
	p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, lrtDecayInterval)
	start := time.Unix(0, 0)
	now := start
	p.now = func() time.Time { return now }
	p.Observe(ClassLight, b, lrtSimulationBSlow)
	now = now.Add(2 * lrtDecayInterval)
	p.Observe(ClassLight, a, lrtSimulationALatency)

	if pick, err := p.Pick(ClassLight, nil); pick != nil || err != ErrNoEligible {
		t.Fatalf("empty pick = %v, %v, want nil, ErrNoEligible", pick, err)
	}
	for range 3 {
		requireLRTPick(t, p, []*Backend{a}, a)
	}
	key := latencyKey{ClassLight, b}
	if avg, ok := p.plain.averages[key]; !ok || avg != float64(lrtSimulationBSlow) || !p.lastSamples[key].Equal(start) {
		t.Fatalf("excluded B sample = %v at %v (present=%t), want %v at %v", avg, p.lastSamples[key], ok, lrtSimulationBSlow, start)
	}
	requireLRTPick(t, p, []*Backend{b, a}, b)
	_, hasAverage := p.plain.averages[key]
	_, hasTime := p.lastSamples[key]
	if hasAverage || hasTime {
		t.Fatalf("B returned as unmeasured but retained average=%t or time=%t", hasAverage, hasTime)
	}
}

func TestLRTVariantAdversarialDifferential(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2", "http://worker3")
	reg := NewRegistry(cfg.Backends)
	decay := NewLRTDecay(reg, cfg.LRTEWMAAlpha, 24*time.Hour)
	plain := NewLeastResponseTime(reg, cfg.LRTEWMAAlpha)
	now := time.Unix(0, 0)
	decay.now = func() time.Time { return now }
	rng := rand.New(rand.NewPCG(51, 2))
	classes := []Class{ClassLight, ClassCPU}
	tiedPicks := len(classes) * len(cfg.Backends)
	for step := range 5000 {
		now = now.Add(time.Duration(1+rng.IntN(50)) * time.Millisecond)
		class := classes[rng.IntN(len(classes))]
		var eligible []*Backend
		var release []func()
		if step < tiedPicks {
			// Give each class a full rotation while all backends are tied.
			class = classes[step%len(classes)]
			eligible = cfg.Backends
		} else {
			for _, i := range rng.Perm(len(cfg.Backends)) {
				backend := cfg.Backends[i]
				for range rng.IntN(3) {
					release = append(release, reg.Reserve(backend.Name))
				}
				if rng.IntN(2) == 0 {
					eligible = append(eligible, backend)
				}
			}
		}
		got, gotErr := decay.Pick(class, eligible)
		want, wantErr := plain.Pick(class, eligible)
		for _, done := range release {
			done()
		}
		if got != want || gotErr != wantErr {
			t.Fatalf("PCG(51, 2) step %d class %v eligible %v: decay picked %v, %v; plain picked %v, %v",
				step, class, eligible, got, gotErr, want, wantErr)
		}
		if step >= tiedPicks && got != nil && rng.IntN(3) != 0 {
			// Repeated integral samples create ties as well as differing EWMAs.
			sample := time.Duration(1+rng.IntN(3)) * time.Millisecond
			decay.Observe(class, got, sample)
			plain.Observe(class, got, sample)
			key := latencyKey{class, got}
			if got, want := decay.plain.averages[key], plain.averages[key]; got != want {
				t.Fatalf("PCG(51, 2) step %d key %v: decay average = %v, plain average = %v", step, key, got, want)
			}
		}
	}
}

func TestLRTVariantAdversarialConcurrency(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2", "http://worker3")
	p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, 3*time.Nanosecond)
	now := time.Unix(0, 0)
	var clock sync.Mutex
	p.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		return now
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	classes := []Class{ClassLight, ClassCPU}
	for i := range 24 {
		workers.Go(func() {
			<-start
			class := classes[i%len(classes)]
			for step := range 200 {
				clock.Lock()
				now = now.Add(time.Nanosecond)
				clock.Unlock()
				eligible := cfg.Backends[(i+step)%2:][:2]
				got, err := p.Pick(class, eligible)
				if err != nil || !slices.Contains(eligible, got) {
					t.Errorf("worker %d step %d: pick = %v, %v, want member of %v", i, step, got, err, eligible)
					return
				}
				p.Observe(class, got, time.Millisecond)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	close(start)
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	select {
	case <-done:
	case <-timeout.C:
		t.Fatal("concurrent Pick and Observe did not finish within 5 s")
	}
	if len(p.plain.averages) == 0 || len(p.plain.averages) != len(p.lastSamples) {
		t.Fatalf("after concurrency, averages=%v and sample times=%v, want the same nonempty keys", p.plain.averages, p.lastSamples)
	}
	for key := range p.plain.averages {
		if _, ok := p.lastSamples[key]; !ok {
			t.Errorf("average for %v has no sample time", key)
		}
	}
}

func TestLRTVariantAdversarialClockEdges(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	key := latencyKey{ClassLight, b}
	for _, tc := range []struct {
		name string
		idle time.Duration
		ages []time.Duration
	}{
		{"backwards", lrtDecayInterval, []time.Duration{-time.Hour}},
		{"one nanosecond", time.Nanosecond, []time.Duration{time.Nanosecond, 2 * time.Nanosecond}},
		{"strict boundary", lrtDecayInterval, []time.Duration{lrtDecayInterval, lrtDecayInterval + time.Nanosecond}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, tc.idle)
			start := time.Unix(0, 0)
			now := start
			p.now = func() time.Time { return now }
			p.Observe(ClassLight, b, lrtSimulationBSlow)
			for _, age := range tc.ages {
				now = start.Add(age)
				p.Observe(ClassLight, a, lrtSimulationALatency)
				want := a
				if age > tc.idle {
					want = b
				}
				requireLRTPick(t, p, cfg.Backends, want)
				if _, present := p.lastSamples[key]; present != (age <= tc.idle) {
					t.Errorf("at age %v with idle %v, B sample time present=%t", age, tc.idle, present)
				}
			}
		})
	}

	t.Run("saturated duration", func(t *testing.T) {
		idle := (LRTDecayConfig{IdleMS: math.MaxInt64}).IdleDuration()
		if idle != time.Duration(math.MaxInt64) {
			t.Fatalf("IdleDuration(MaxInt64) = %v, want MaxInt64 ns", idle)
		}
		p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, idle)
		start := time.Unix(0, 0).UTC()
		now := start
		p.now = func() time.Time { return now }
		p.Observe(ClassLight, b, lrtSimulationBSlow)
		now = start.AddDate(400, 0, 0)
		p.Observe(ClassLight, a, lrtSimulationALatency)
		requireLRTPick(t, p, cfg.Backends, a)
		if !p.lastSamples[key].Equal(start) {
			t.Fatalf("saturated idle expired B at %v", now)
		}
	})

	t.Run("real clock", func(t *testing.T) {
		p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, time.Millisecond)
		requireLRTPick(t, p, cfg.Backends[1:], b)
		before := time.Now()
		p.Observe(ClassLight, b, lrtSimulationBSlow)
		sampled := p.lastSamples[key]
		if sampled.Before(before) || sampled.After(time.Now()) || p.plain.averages[key] != float64(lrtSimulationBSlow) {
			t.Fatalf("real-clock observation = %v at %v, want %v sampled since %v", p.plain.averages[key], sampled, lrtSimulationBSlow, before)
		}
	})
}

func TestLRTVariantAdversarialIsolation(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	for _, expireByPick := range []bool{true, false} {
		name := "expire on observe"
		if expireByPick {
			name = "expire on pick"
		}
		t.Run(name, func(t *testing.T) {
			p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, lrtDecayInterval)
			now := time.Unix(0, 0)
			p.now = func() time.Time { return now }
			p.Observe(ClassLight, b, lrtSimulationBSlow)
			now = now.Add(lrtDecayInterval)
			fresh := now
			p.Observe(ClassLight, a, lrtSimulationALatency)
			p.Observe(ClassCPU, b, lrtSimulationALatency)
			now = now.Add(time.Nanosecond)
			if expireByPick {
				requireLRTPick(t, p, cfg.Backends, b)
			}
			p.Observe(ClassLight, b, lrtSimulationBFast)
			key := latencyKey{ClassLight, b}
			if got := p.plain.averages[key]; got != float64(lrtSimulationBFast) || !p.lastSamples[key].Equal(now) {
				t.Errorf("stale light/B reset = %v at %v, want %v at %v", got, p.lastSamples[key], lrtSimulationBFast, now)
			}
			for _, key := range []latencyKey{{ClassCPU, b}, {ClassLight, a}} {
				if got := p.plain.averages[key]; got != float64(lrtSimulationALatency) || !p.lastSamples[key].Equal(fresh) {
					t.Errorf("fresh key (%v, %s) = %v at %v, want %v at %v", key.class, key.backend.Name, got, p.lastSamples[key], lrtSimulationALatency, fresh)
				}
			}
		})
	}
}

// Plain LRT keeps the slower sample, so it keeps picking the faster backend.
// LRT decay forgets the slower sample after idle. Failed requests produce no
// Observe, so with passive health off as in the lab, the unmeasured backend
// takes every pick. Passive health handles this limit. PB-52 failure scenarios
// (PF1, PF2, PF5) must enable it with lrt-decay or report the effect.
func TestLRTVariantAdversarialFailingBackendLimit(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer good.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer broken.Close()
	cfg := proxyTestConfig(t, good.URL, broken.URL)
	reg := NewRegistry(cfg.Backends)
	a, b := cfg.Backends[0], cfg.Backends[1]
	setEligible(t, reg, a, true)
	setEligible(t, reg, b, true)
	p := NewLRTDecay(reg, cfg.LRTEWMAAlpha, lrtDecayInterval)
	start := time.Unix(0, 0)
	now := start
	p.now = func() time.Time { return now }
	p.Observe(ClassLight, b, lrtSimulationBSlow) // A historical success before B began failing.
	proxy := NewProxy(cfg, reg, p)
	now = now.Add(lrtDecayInterval + time.Nanosecond)
	p.Observe(ClassLight, a, lrtSimulationALatency)

	baseline := NewLeastResponseTime(reg, cfg.LRTEWMAAlpha)
	baseline.Observe(ClassLight, a, lrtSimulationALatency)
	requireLRTPick(t, baseline, cfg.Backends, b)
	baseline.Observe(ClassLight, b, lrtSimulationBSlow)
	key := latencyKey{ClassLight, b}
	for range 8 {
		requireLRTPick(t, baseline, cfg.Backends, a)
		serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusInternalServerError, "")
		_, hasAverage := p.plain.averages[key]
		_, hasTime := p.lastSamples[key]
		if hasAverage || hasTime {
			t.Fatalf("failed reply recorded B's average=%t or time=%t after expiry", hasAverage, hasTime)
		}
	}
}

func TestLRTVariantAdversarialProxyProbation(t *testing.T) {
	var broken atomic.Bool
	var hits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		hits.Add(1)
		if broken.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("A"))
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		w.Write([]byte("B"))
	}))
	defer second.Close()

	synctest.Test(t, func(t *testing.T) {
		cfg := proxyTestConfig(t, first.URL, second.URL)
		cfg.PassiveHealth = &PassiveHealthConfig{ConsecutiveFailures: 2, CooldownMS: time.Second.Milliseconds(), MaxEjected: 1}
		reg := NewRegistry(cfg.Backends)
		a, b := cfg.Backends[0], cfg.Backends[1]
		setEligible(t, reg, a, true)
		setEligible(t, reg, b, true)
		const idle = time.Millisecond
		p := NewLRTDecay(reg, cfg.LRTEWMAAlpha, idle)
		now := time.Unix(0, 0)
		p.now = func() time.Time { return now }
		p.Observe(ClassLight, a, lrtSimulationALatency)
		p.Observe(ClassLight, b, lrtSimulationBSlow)
		var events []PassiveEventKind
		proxy := NewProxy(cfg, reg, p, WithPassiveEvents(func(event PassiveEvent) {
			if event.Outcome.Backend == a {
				events = append(events, event.Kind)
			}
		}))
		key := latencyKey{ClassLight, a}
		start := now
		now = now.Add(time.Nanosecond)
		broken.Store(true)
		for range cfg.PassiveHealth.ConsecutiveFailures {
			serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusServiceUnavailable, "")
		}
		if !p.lastSamples[key].Equal(start) || !slices.Equal(events, []PassiveEventKind{PassiveEjected}) {
			t.Fatalf("after failure: A sampled at %v, events %v, want the original sample at %v and ejection", p.lastSamples[key], events, start)
		}

		now = start.Add(idle + time.Nanosecond)
		p.Observe(ClassLight, b, lrtSimulationBSlow)
		for range 3 {
			serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusOK, "B")
		}
		if got := hits.Load(); got != 2 || !p.lastSamples[key].Equal(start) {
			t.Fatalf("during ejection: A received %d requests in total, sample time %v, want 2 requests and original time %v", got, p.lastSamples[key], start)
		}

		broken.Store(false)
		synctest.Sleep(time.Duration(cfg.PassiveHealth.CooldownMS) * time.Millisecond)
		serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusOK, "A")
		wantEvents := []PassiveEventKind{PassiveEjected, PassiveHalfOpen, PassiveProbeStarted, PassiveProbeResult, PassiveClosed}
		if !slices.Equal(events, wantEvents) || !p.lastSamples[key].Equal(now) {
			t.Fatalf("after probation: events %v, A sampled at %v, want %v and sample time %v", events, p.lastSamples[key], wantEvents, now)
		}
		setEligible(t, reg, b, false)
		serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusOK, "A")
		if hits.Load() != 4 || !slices.Equal(events, wantEvents) {
			t.Fatalf("after ordinary routing resumes: A hits %d, events %v, want 4 hits and %v", hits.Load(), events, wantEvents)
		}

		now = now.Add(time.Nanosecond)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/light", nil))
		if got := p.lastSamples[key]; !got.Equal(now.Add(-time.Nanosecond)) {
			t.Fatalf("cancelled request changed A's sample time to %v", got)
		}
	})
}

func TestLRTVariantAdversarialConfig(t *testing.T) {
	const passive = `"passive_health":{"consecutive_failures":2,"cooldown_ms":10,"max_ejected":1}`
	const halb = `"halb":{"reference_latency_ms":{"light":1,"cpu":2,"io":3},"capacity_units":5}`
	for _, tc := range []struct {
		name   string
		fields string
		wantMS int64
	}{
		{"fractional", `"lrt_decay":{"idle_ms":1.5}`, 0},
		{"string", `"lrt_decay":{"idle_ms":"1"}`, 0},
		{"null idle", `"lrt_decay":{"idle_ms":null}`, 0},
		{"negative", `"lrt_decay":{"idle_ms":-1}`, 0},
		{"zero", `"lrt_decay":{"idle_ms":0}`, 0},
		{"missing idle", `"lrt_decay":{}`, 0},
		{"maximum int64", `"lrt_decay":{"idle_ms":9223372036854775807}`, math.MaxInt64},
		{"int64 overflow", `"lrt_decay":{"idle_ms":9223372036854775808}`, 0},
		{"duplicate idle key", `"lrt_decay":{"idle_ms":1,"idle_ms":2}`, 0},
		{"duplicate block", `"lrt_decay":{"idle_ms":1},"lrt_decay":{"idle_ms":2}`, 0},
		{"extra field", `"lrt_decay":{"idle_ms":1,"unexpected":2}`, 0},
		{"null block", `"lrt_decay":null`, 0},
		{"array block", `"lrt_decay":[{"idle_ms":1}]`, 0},
		{"passive health and halb", `"lrt_decay":{"idle_ms":17}`, 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(strings.NewReader("{" + passive + "," + halb + "," + tc.fields + "," + routerConfig[1:]))
			if tc.wantMS == 0 {
				wantKey := "lrt_decay"
				if tc.name == "duplicate idle key" {
					// jsonkeys.Check runs before block parsing and reports only the duplicate leaf key.
					wantKey = "idle_ms"
				}
				if err == nil || !strings.Contains(err.Error(), wantKey) {
					t.Fatalf("LoadConfig error = %v, want an error naming %s", err, wantKey)
				}
				return
			}
			if err != nil || cfg.LRTDecay == nil || cfg.LRTDecay.IdleMS != tc.wantMS {
				t.Fatalf("LoadConfig = %+v, %v, want lrt_decay.idle_ms = %d", cfg.LRTDecay, err, tc.wantMS)
			}
			if cfg.PassiveHealth == nil || cfg.HALB == nil {
				t.Fatalf("combined config lost passive_health or halb: %+v", cfg)
			}
		})
	}
}
