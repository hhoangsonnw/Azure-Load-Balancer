package router

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLRTVariantDecayStarvation(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	newPolicy := func(base lrtPrototype) lrtPrototypePolicy {
		p := NewLRTDecay(base.plain.registry, cfg.LRTEWMAAlpha, lrtDecayInterval)
		p.now = base.now
		return p
	}
	slow := simulateLRTVariant(t, cfg.Backends, newPolicy, lrtSimulationBSlow)
	improved := simulateLRTVariant(t, cfg.Backends, newPolicy, lrtSimulationBFast)
	t.Logf("slow-run B requests = %d, first improved B pick delay = %v, final B share = %.3f",
		slow.bRequests, improved.firstBAfterChange, improved.finalBShare)
	if improved.firstBAfterChange < 0 || improved.firstBAfterChange > lrtSimulationRecoverBy {
		t.Errorf("first improved B pick delay = %v, want 0 to %v", improved.firstBAfterChange, lrtSimulationRecoverBy)
	}
	if improved.finalBShare <= 0.5 {
		t.Errorf("final B share = %.3f, want above 0.5", improved.finalBShare)
	}
	if maxSlow := int(lrtSimulationDuration/lrtDecayInterval) + 1; slow.bRequests < 1 || slow.bRequests > maxSlow {
		t.Errorf("slow-run B picks = %d, want 1 to %d", slow.bRequests, maxSlow)
	}
}

func TestLRTVariantDecayEligibleOnly(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, lrtDecayInterval)
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }

	p.Observe(ClassLight, b, lrtSimulationBSlow)
	requireLRTPick(t, p, cfg.Backends, a)
	now = now.Add(lrtDecayInterval + time.Nanosecond)
	p.Observe(ClassLight, a, lrtSimulationALatency)

	if picked, err := p.Pick(ClassLight, nil); picked != nil || err != ErrNoEligible {
		t.Fatalf("empty pick = %v, %v, want ErrNoEligible", picked, err)
	}
	requireLRTPick(t, p, cfg.Backends[:1], a)
	key := latencyKey{ClassLight, b}
	if _, sampled := p.plain.averages[key]; !sampled || !p.lastSamples[key].Equal(time.Unix(0, 0)) {
		t.Fatal("pick expired an ineligible backend")
	}
	requireLRTPick(t, p, cfg.Backends, b)
	p.Observe(ClassLight, b, lrtSimulationBFast)
	requireLRTPick(t, p, cfg.Backends, b)
}

func TestLRTVariantDecayIdleBoundary(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, lrtDecayInterval)
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }
	p.Observe(ClassLight, b, lrtSimulationBSlow)

	now = now.Add(lrtDecayInterval)
	p.Observe(ClassLight, a, lrtSimulationALatency)
	requireLRTPick(t, p, cfg.Backends, a)
	now = now.Add(time.Nanosecond)
	requireLRTPick(t, p, cfg.Backends, b)
}

// The herd on expiry is an accepted limit, measured in the pilot (EV-171).
func TestLRTVariantHerdOnExpiry(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, lrtDecayInterval)
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }
	p.Observe(ClassLight, b, lrtSimulationBSlow)
	now = now.Add(lrtDecayInterval)
	p.Observe(ClassLight, a, lrtSimulationALatency)
	requireLRTPick(t, p, cfg.Backends, a)

	now = now.Add(time.Nanosecond)
	for range 50 {
		requireLRTPick(t, p, cfg.Backends, b)
	}
	p.Observe(ClassLight, b, lrtSimulationBSlow)
	requireLRTPick(t, p, cfg.Backends, a)
}

func TestLRTVariantDecayObserve(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1")
	backend := cfg.Backends[0]
	key := latencyKey{ClassLight, backend}
	for _, tc := range []struct {
		name string
		age  time.Duration
		want time.Duration
	}{
		{"exactly idle blends", lrtDecayInterval, 18 * time.Millisecond},
		{"past idle resets", lrtDecayInterval + time.Nanosecond, lrtSimulationALatency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewLRTDecay(NewRegistry(cfg.Backends), lrtPrototypeAlpha, lrtDecayInterval)
			now := time.Unix(0, 0)
			p.now = func() time.Time { return now }
			p.Observe(ClassLight, backend, lrtSimulationBSlow)
			now = now.Add(tc.age)
			p.Observe(ClassLight, backend, lrtSimulationALatency)
			if got := p.plain.averages[key]; got != float64(tc.want) {
				t.Errorf("average = %v, want %v", time.Duration(got), tc.want)
			}
			if got := p.lastSamples[key]; !got.Equal(now) {
				t.Errorf("last sample time = %v, want %v", got, now)
			}
		})
	}
}

func TestLRTVariantDecayPerClass(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, lrtDecayInterval)
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }
	p.Observe(ClassLight, b, lrtSimulationBSlow)

	now = now.Add(lrtDecayInterval + time.Nanosecond)
	p.Observe(ClassLight, a, lrtSimulationALatency)
	p.Observe(ClassCPU, a, lrtSimulationALatency)
	p.Observe(ClassCPU, b, lrtSimulationBSlow)
	requireLRTPick(t, p, cfg.Backends, b)
	if picked, err := p.Pick(ClassCPU, cfg.Backends); picked != a || err != nil {
		t.Fatalf("CPU pick = %v, %v, want %v", picked, err, a)
	}
}

func TestLRTVariantDecayTieBreaks(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	reg := NewRegistry(cfg.Backends)
	p := NewLRTDecay(reg, cfg.LRTEWMAAlpha, lrtDecayInterval)
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }
	p.Observe(ClassLight, a, lrtSimulationALatency)
	p.Observe(ClassLight, b, lrtSimulationBSlow)
	now = now.Add(lrtDecayInterval + time.Nanosecond)

	release := reg.Reserve(a.Name)
	requireLRTPick(t, p, cfg.Backends, b)
	requireLRTPick(t, p, cfg.Backends, b)
	release()
	requireLRTPick(t, p, cfg.Backends, a)
	requireLRTPick(t, p, cfg.Backends, b)
}

func TestLRTVariantDecayConcurrent(t *testing.T) {
	cfg := proxyTestConfig(t, "http://worker1", "http://worker2")
	a, b := cfg.Backends[0], cfg.Backends[1]
	p := NewLRTDecay(NewRegistry(cfg.Backends), cfg.LRTEWMAAlpha, lrtDecayInterval)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for _, backend := range cfg.Backends {
		workers.Go(func() {
			<-start
			for range 100 {
				p.Observe(ClassLight, backend, lrtSimulationALatency)
				picked, err := p.Pick(ClassLight, cfg.Backends)
				if err != nil || (picked != a && picked != b) {
					t.Errorf("concurrent pick = %v, %v, want either backend", picked, err)
					return
				}
			}
		})
	}
	close(start)
	workers.Wait()
}

func TestLRTVariantDecayConfig(t *testing.T) {
	for _, tc := range []struct {
		name, block, wantError string
		wantMS                 int64
		wantIdle               time.Duration
	}{
		{name: "absent"},
		{name: "valid", block: `{"idle_ms":10000}`, wantMS: 10000, wantIdle: lrtDecayInterval},
		{name: "large interval", block: `{"idle_ms":9223372036854775807}`, wantMS: math.MaxInt64, wantIdle: math.MaxInt64},
		{name: "null block", block: "null", wantError: "must be an object"},
		{name: "missing", block: "{}", wantError: "idle_ms"},
		{name: "zero", block: `{"idle_ms":0}`, wantError: "idle_ms"},
		{name: "negative", block: `{"idle_ms":-1}`, wantError: "idle_ms"},
		{name: "fractional", block: `{"idle_ms":1.5}`, wantError: "idle_ms"},
		{name: "unknown field", block: `{"idle_ms":10000,"other":1}`, wantError: "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := routerConfig
			if tc.block != "" {
				body = strings.Replace(body, "{", `{"lrt_decay":`+tc.block+",", 1)
			}
			cfg, err := LoadConfig(strings.NewReader(body))
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), "lrt_decay") || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("load error = %v, want lrt_decay error containing %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.block == "" {
				if cfg.LRTDecay != nil {
					t.Fatalf("config = %+v, want absent", cfg.LRTDecay)
				}
				return
			}
			if cfg.LRTDecay == nil || cfg.LRTDecay.IdleMS != tc.wantMS || cfg.LRTDecay.IdleDuration() != tc.wantIdle {
				t.Fatalf("config = %+v, want %d ms (duration %v)", cfg.LRTDecay, tc.wantMS, tc.wantIdle)
			}
		})
	}
}

func TestLRTVariantDecayProxy(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "A")
	}))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "B")
	}))
	t.Cleanup(second.Close)
	cfg := proxyTestConfig(t, first.URL, second.URL)
	reg := NewRegistry(cfg.Backends)
	a, b := cfg.Backends[0], cfg.Backends[1]
	setEligible(t, reg, a, true)
	setEligible(t, reg, b, true)
	p := NewLRTDecay(reg, cfg.LRTEWMAAlpha, lrtDecayInterval)
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }
	p.Observe(ClassLight, a, lrtSimulationALatency)
	p.Observe(ClassLight, b, lrtSimulationBSlow)
	proxy := NewProxy(cfg, reg, p)

	now = now.Add(lrtDecayInterval)
	serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusOK, "A")
	now = now.Add(time.Nanosecond)
	serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), http.StatusOK, "B")
	if got := p.lastSamples[latencyKey{ClassLight, b}]; !got.Equal(now) {
		t.Errorf("proxy last recorded a B sample at %v, want %v", got, now)
	}
}
