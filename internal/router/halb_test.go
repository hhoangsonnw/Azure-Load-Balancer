package router

import (
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

var testHALBConfig = HALBConfig{
	ReferenceLatencyMS: ClassValues[float64]{10, 20, 40},
	CapacityUnits:      4,
	CostUnits:          ClassValues[int]{1, 4, 2},
	ErrorAwareness:     true,
}

func halbFixture(config HALBConfig) (*HALB, []*Backend) {
	backends := []*Backend{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	return NewHALB(NewRegistry(backends), 42, config), backends
}

func checkHALBValue(t *testing.T, name string, got, want float64) {
	t.Helper()
	if !(math.Abs(got-want) < 1e-12) {
		t.Errorf("%s = %.17g, want %.17g", name, got, want)
	}
}

func TestHALBScore(t *testing.T) {
	for _, tc := range []struct {
		class Class
		want  halbWeights
	}{
		{ClassLight, halbWeights{.20, .40, .25, .15}},
		{ClassCPU, halbWeights{.55, .15, .20, .10}},
		{ClassIO, halbWeights{.10, .45, .30, .15}},
	} {
		t.Run("weights "+string(tc.class), func(t *testing.T) {
			p, backends := halbFixture(testHALBConfig)
			a, b := backends[0], backends[1]
			w := p.weights(tc.class)
			if w != tc.want {
				t.Fatalf("weights = %+v, want %+v", w, tc.want)
			}
			checkHALBValue(t, "weight sum", w.cpu+w.latency+w.active+w.error, 1)
			p.registry.SetCPU(a.Name, .25, time.Now())
			p.registry.SetCPU(b.Name, 0, time.Now())
			defer p.registry.ReserveUnits(a.Name, 2)()
			p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
			p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})
			for class, latency := range map[Class]time.Duration{
				ClassLight: 20 * time.Millisecond,
				ClassCPU:   40 * time.Millisecond,
				ClassIO:    80 * time.Millisecond,
			} {
				p.Observe(class, a, latency)
			}
			score, _ := p.scorePair(tc.class, a, b)
			checkHALBValue(t, "weighted score", score, .25*w.cpu+(2.0/3)*w.latency+(1.0/3)*w.active+(20.0/21)*w.error)
		})
	}

	for _, tc := range []struct {
		name   string
		update func(*HALB, *Backend, *Backend)
		first  float64
		second float64
	}{
		{"no latency sample", func(*HALB, *Backend, *Backend) {}, .4 * .5, .4 * .5},
		{"latency EWMA per class and backend", func(p *HALB, a, b *Backend) {
			p.Observe(ClassCPU, a, time.Millisecond)
			p.Observe(ClassLight, a, 10*time.Millisecond)
			p.Observe(ClassLight, a, 60*time.Millisecond)
		}, .4 * (2.0 / 3), .4 * .5},
		{"missing CPU omits both", func(p *HALB, a, b *Backend) {
			p.registry.SetCPU(b.Name, .75, time.Now())
		}, .4 * .5, .4 * .5},
		{"CPU used at any age and capped", func(p *HALB, a, b *Backend) {
			p.registry.SetCPU(a.Name, .75, time.Now().Add(-time.Hour))
			p.registry.SetCPU(b.Name, 1.5, time.Now())
		}, .4*.5 + .2*.75, .4*.5 + .2*math.Nextafter(1, 0)},
		{"error EWMA normalized", func(p *HALB, a, b *Backend) {
			p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
			p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
			p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeBackendFailure})
		}, .4*.5 + .15*(4.0/5), .4*.5 + .15*(20.0/21)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backends := halbFixture(testHALBConfig)
			a, b := backends[0], backends[1]
			tc.update(p, a, b)
			first, second := p.scorePair(ClassLight, a, b)
			checkHALBValue(t, "first", first, tc.first)
			checkHALBValue(t, "second", second, tc.second)
		})
	}

	t.Run("extreme terms stay finite and below one", func(t *testing.T) {
		cap := math.Nextafter(1, 0)
		for _, tc := range []struct {
			name string
			in   float64
			want float64
		}{
			{"largest finite", math.MaxFloat64, cap},
			{"positive infinity", math.Inf(1), cap},
			{"negative infinity", math.Inf(-1), 0},
			{"NaN", math.NaN(), 0},
			{"negative", -2, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for name, got := range map[string]float64{"direct": halbCap(tc.in), "fraction": halbFraction(tc.in)} {
					if got != tc.want {
						t.Errorf("%s term = %g, want %g", name, got, tc.want)
					}
				}
			})
		}
		cfg := testHALBConfig
		cfg.ReferenceLatencyMS.Light = math.SmallestNonzeroFloat64
		p, backends := halbFixture(cfg)
		a := backends[0]
		p.Observe(ClassLight, a, time.Duration(math.MaxInt64))
		p.mu.Lock()
		latency := p.score(ClassLight, a, halbWeights{latency: 1}, 0, 0)
		p.mu.Unlock()
		if latency != cap {
			t.Errorf("latency term with overflowing ratio = %g, want %g", latency, cap)
		}
	})

	t.Run("zero one distinct tie and seeded choices", func(t *testing.T) {
		p, backends := halbFixture(testHALBConfig)
		if got, err := p.Pick(ClassLight, nil); got != nil || err != ErrNoEligible {
			t.Fatalf("empty pick = %v, %v", got, err)
		}
		if got, err := p.Pick(ClassLight, backends[:1]); got != backends[0] || err != nil {
			t.Fatalf("lone pick = %v, %v", got, err)
		}
		repeat := NewHALB(p.registry, 42, testHALBConfig)
		sampler := newTwoChoiceSampler(42)
		firsts := make(map[*Backend]bool)
		for range 24 {
			first, second := sampler.draw(backends)
			if first == second {
				t.Fatalf("sampled %s twice", first.Name)
			}
			firsts[first] = true
			got, err := p.Pick(ClassLight, backends)
			same, _ := repeat.Pick(ClassLight, backends)
			if err != nil || got != first || got != same {
				t.Fatalf("tied choice = %v, repeat = %v, error = %v, want %v", got, same, err, first)
			}
		}
		if len(firsts) != len(backends) {
			t.Errorf("first draw reached %d backends, want %d", len(firsts), len(backends))
		}

		// With equal CPU, latency and errors, the empty backend beats either loaded candidate.
		defer p.registry.ReserveUnits(backends[0].Name, 4)()
		defer p.registry.ReserveUnits(backends[1].Name, 4)()
		for range 24 {
			first, second := sampler.draw(backends)
			want := first
			if second == backends[2] {
				want = second
			}
			got, err := p.Pick(ClassLight, backends)
			if err != nil || got != want {
				t.Fatalf("pick = %v, %v, want %v", got, err, want)
			}
		}
	})
}

func checkHALBEstimate(t *testing.T, p *HALB, b *Backend, want float64, present bool) {
	t.Helper()
	p.mu.Lock()
	got, ok := p.errorEstimate(b, time.Now())
	p.mu.Unlock()
	if ok != present {
		t.Fatalf("error estimate = %g, present = %v, want present = %v", got, ok, present)
	}
	checkHALBValue(t, "error estimate", got, want)
}

func TestHALBErrorObservations(t *testing.T) {
	t.Run("only classified samples and exact expiry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, backends := halbFixture(testHALBConfig)
			a, b := backends[0], backends[1]
			checkHALBEstimate(t, p, a, 0, false)
			for _, kind := range []OutcomeKind{OutcomeNone, OutcomeClient, OutcomeAmbiguous} {
				p.ObserveOutcome(Outcome{Backend: a, Kind: kind})
				checkHALBEstimate(t, p, a, 0, false)
			}
			p.ObserveOutcome(Outcome{Class: ClassCPU, Backend: a, Kind: OutcomeBackendFailure})
			checkHALBEstimate(t, p, a, 1, true)
			p.ObserveOutcome(Outcome{Class: ClassIO, Backend: a, Kind: OutcomeSuccess})
			checkHALBEstimate(t, p, a, .8, true)
			p.ObserveOutcome(Outcome{Class: ClassLight, Backend: a, Kind: OutcomeBackendFailure})
			checkHALBEstimate(t, p, a, .84, true)
			time.Sleep(10*time.Second - time.Nanosecond)
			for _, kind := range []OutcomeKind{OutcomeNone, OutcomeClient, OutcomeAmbiguous} {
				p.ObserveOutcome(Outcome{Backend: a, Kind: kind})
				checkHALBEstimate(t, p, a, .84, true)
			}
			p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeBackendFailure})
			time.Sleep(time.Nanosecond)
			checkHALBEstimate(t, p, a, 0, false)
			first, second := p.scorePair(ClassLight, a, b)
			checkHALBValue(t, "expired candidate", first, .4*.5)
			checkHALBValue(t, "fresh candidate", second, first)
			p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
			checkHALBEstimate(t, p, a, 0, true)
			first, second = p.scorePair(ClassLight, a, b)
			checkHALBValue(t, "first fresh success", first, .4*.5)
			checkHALBValue(t, "both estimates now present", second, first+.15*(20.0/21))
		})
	})
	t.Run("omission is symmetric without a first sample", func(t *testing.T) {
		p, backends := halbFixture(testHALBConfig)
		a, b := backends[0], backends[1]
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
		for _, ordered := range [][2]*Backend{{a, b}, {b, a}} {
			first, second := p.scorePair(ClassLight, ordered[0], ordered[1])
			checkHALBValue(t, "first", first, .4*.5)
			checkHALBValue(t, "second", second, first)
		}
	})
	t.Run("awareness off rescales every class", func(t *testing.T) {
		cfg := testHALBConfig
		cfg.ErrorAwareness = false
		p, backends := halbFixture(cfg)
		enabled := NewHALB(p.registry, 42, testHALBConfig)
		a, b := backends[0], backends[1]
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
		p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeBackendFailure})
		for _, class := range []Class{ClassLight, ClassCPU, ClassIO} {
			t.Run(string(class), func(t *testing.T) {
				original, scaled := enabled.weights(class), p.weights(class)
				checkHALBValue(t, "CPU weight", scaled.cpu, original.cpu/(1-original.error))
				checkHALBValue(t, "latency weight", scaled.latency, original.latency/(1-original.error))
				checkHALBValue(t, "active weight", scaled.active, original.active/(1-original.error))
				checkHALBValue(t, "error weight", scaled.error, 0)
				checkHALBValue(t, "weight sum", scaled.cpu+scaled.latency+scaled.active, 1)
				first, second := p.scorePair(class, a, b)
				checkHALBValue(t, "first", first, scaled.latency*.5)
				checkHALBValue(t, "second", second, first)
			})
		}
	})
	t.Run("Pick honors error awareness", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			awareness bool
			winner    int
		}{
			{"off", false, 0},
			{"on", true, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := testHALBConfig
				cfg.ErrorAwareness = tc.awareness
				p, backends := halbFixture(cfg)
				eligible := backends[:2]
				a, b := eligible[0], eligible[1]
				p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
				p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})
				// One light request adds less to b's score than the failure adds to a's.
				defer p.registry.ReserveUnits(b.Name, cfg.CostUnits.Light)()

				want := eligible[tc.winner]
				for range 24 {
					got, err := p.Pick(ClassLight, eligible)
					if err != nil || got != want {
						t.Fatalf("Pick = %v, error = %v, want backend %s", got, err, want.Name)
					}
				}
			})
		}
	})
	t.Run("concurrent choices and observations", func(t *testing.T) {
		p, backends := halbFixture(testHALBConfig)
		var group sync.WaitGroup
		for _, b := range backends {
			for range 4 {
				group.Go(func() {
					for range 16 {
						release := p.registry.ReserveUnits(b.Name, 4)
						p.Observe(ClassCPU, b, time.Millisecond)
						p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})
						if got, err := p.Pick(ClassCPU, backends); got == nil || err != nil {
							t.Errorf("pick = %v, error = %v", got, err)
						}
						release()
					}
				})
			}
		}
		group.Wait()
		for _, b := range backends {
			checkHALBEstimate(t, p, b, 0, true)
			checkHALBValue(t, "released cost", p.registry.ActiveUnits(b.Name), 0)
			checkActiveWork(t, p.registry, b.Name, 0)
		}
	})
	t.Run("proxy including passive probe", testHALBProxyProbe)
	t.Run("proxy fail-open and stale requests", testHALBProxyFailOpenAndStale)
}
