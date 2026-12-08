package router

import (
	"math"
	"os"
	"path/filepath"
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

func (p *HALB) scorePair(class Class, a, b *Backend) (float64, float64) {
	cpuA, _, _ := p.registry.CPU(a.Name)
	cpuB, _, _ := p.registry.CPU(b.Name)
	return p.scorePairWith(class, a, b, p.weights(class), cpuA, cpuB)
}

func TestFrozenHALBCapacity(t *testing.T) {
	for _, tc := range []struct {
		file     string
		capacity int
		requests []Class
		units    []int
	}{
		{"proxy.json", 29, []Class{ClassCPU, ClassCPU, ClassIO, ClassLight}, []int{28, 29, 30}},
		{"proxy-halb-ignore-class.json", 80,
			[]Class{ClassCPU, ClassLight, ClassIO, ClassCPU, ClassLight, ClassIO, ClassCPU, ClassLight, ClassIO},
			[]int{70, 80, 90}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			file, err := os.Open(filepath.Join("../../config/frozen", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			cfg, err := LoadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			p, backends, now := halbWithClock(*cfg.HALB)
			a, b := backends[0], backends[1]
			firstCheckpoint := len(tc.requests) - len(tc.units)
			for i, class := range tc.requests {
				defer p.registry.ReserveUnits(a.Name, cfg.HALB.CostUnits.forClass(class))()
				if i < firstCheckpoint {
					continue
				}
				units := tc.units[i-firstCheckpoint]
				checkHALBValue(t, "active units", p.registry.ActiveUnits(a.Name), float64(units))
				// At capacity the term is 0.5. It keeps rising past capacity.
				got := p.score(ClassLight, a, halbWeights{active: 1}, 0, 0, *now)
				checkHALBValue(t, "active score", got, float64(units)/float64(tc.capacity+units))
			}
			// The overloaded worker stays admissible once its time-based ramp ends.
			p.StartSlowStart(a)
			if got, err := p.Pick(ClassLight, backends[:2]); got != b || err != nil {
				t.Fatalf("at ramp start picked %v, %v, want %v", got, err, b)
			}
			*now = now.Add(time.Duration(cfg.HALB.SlowStartMS) * time.Millisecond)
			p.registry.SetCPU(a.Name, 0, time.Now())
			p.registry.SetCPU(b.Name, 1, time.Now())
			if got, err := p.Pick(ClassLight, backends[:2]); got != a || err != nil {
				t.Fatalf("at ramp end picked %v, %v, want %v", got, err, a)
			}
			if got := p.Fallbacks(); got != 0 {
				t.Fatalf("fallbacks = %d, want 0 with fresh CPU", got)
			}
		})
	}
}

func TestHALBIdleDecay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, backends := halbFixture(testHALBConfig)
		a, b, c := backends[0], backends[1], backends[2]
		p.Observe(ClassLight, a, 42*time.Millisecond)
		p.Observe(ClassLight, b, 2*time.Millisecond)
		keyA, keyB := latencyKey{ClassLight, a}, latencyKey{ClassLight, b}
		storedA, storedB := p.latencies[keyA], p.latencies[keyB]
		start := time.Now()
		time.Sleep(5 * time.Second)
		p.Observe(ClassCPU, a, 52*time.Millisecond)
		check := func(class Class, a, b *Backend, msA, msB float64) {
			t.Helper()
			first, second := p.scorePair(class, a, b)
			ref := testHALBConfig.ReferenceLatencyMS.forClass(class)
			weight := halbClassWeights(class).latency
			label := " " + string(class) + " at " + time.Since(start).String()
			checkHALBValue(t, a.Name+label, first, weight*msA/(ref+msA))
			checkHALBValue(t, b.Name+label, second, weight*msB/(ref+msB))
		}
		for _, tc := range []struct {
			idle     time.Duration
			above    float64
			below    float64
			otherCPU float64
		}{
			{10*time.Second - time.Nanosecond, 42, 2, 52},
			{10 * time.Second, 26, 6, 52},
			{10*time.Second + time.Nanosecond, 26, 6, 52},
			{20*time.Second - time.Nanosecond, 26, 6, 36},
			{20 * time.Second, 18, 8, 36},
			{20*time.Second + time.Nanosecond, 18, 8, 36},
			{35*time.Second - time.Nanosecond, 14, 9, 28},
			{35 * time.Second, 14, 9, 24},
			{35*time.Second + time.Nanosecond, 14, 9, 24},
		} {
			time.Sleep(tc.idle - time.Since(start))
			check(ClassLight, a, b, tc.above, tc.below)
			check(ClassLight, a, c, tc.above, 10) // No sample scores 0.5.
			check(ClassCPU, a, b, tc.otherCPU, 20)
			if p.latencies[keyA] != storedA || p.latencies[keyB] != storedB {
				t.Fatalf("scoring at %s changed the stored latency samples", tc.idle)
			}
		}

		p.Observe(ClassLight, a, 24*time.Millisecond) // 0.2*24 + 0.8*14 = 16.
		check(ClassLight, a, b, 16, 9)
		time.Sleep(10*time.Second - time.Nanosecond)
		check(ClassLight, a, b, 16, 9.5)
		check(ClassCPU, a, b, 22, 20)
		time.Sleep(time.Nanosecond)
		check(ClassLight, a, b, 13, 9.5)
	})
}

func TestHALBStaleFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		age       time.Duration
		candidate int
		missing   bool
		fallback  bool
	}{
		{"just below six seconds", 6*time.Second - time.Nanosecond, 0, false, false},
		{"exactly six seconds", 6 * time.Second, 1, false, false},
		{"first candidate just above six seconds", 6*time.Second + time.Nanosecond, 0, false, true},
		{"second candidate just above six seconds", 6*time.Second + time.Nanosecond, 1, false, true},
		{"first candidate missing", 0, 0, true, true},
		{"second candidate missing", 0, 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, eligible := halbFixture(testHALBConfig)
				sampler := newTwoChoiceSampler(42)
				first, second := sampler.draw(eligible)
				candidates := [2]*Backend{first, second}
				defer p.registry.Reserve(first.Name)()
				defer p.registry.Reserve(second.Name)()
				cpu := [2]float64{.75, 0}
				if !tc.missing {
					p.registry.SetCPU(candidates[tc.candidate].Name, cpu[tc.candidate], time.Now())
				}
				time.Sleep(tc.age)
				other := 1 - tc.candidate
				p.registry.SetCPU(candidates[other].Name, cpu[other], time.Now())

				want, count := second, uint64(0)
				if tc.fallback {
					want, _ = NewLeastRequests(p.registry).Pick(ClassCPU, eligible)
					count = 1
				}
				if got, err := p.Pick(ClassCPU, eligible); got != want || err != nil {
					t.Fatalf("pick = %v, %v, want %v", got, err, want)
				}
				if got := p.Fallbacks(); got != count {
					t.Errorf("fallbacks = %d, want %d", got, count)
				}
			})
		})
	}

	t.Run("fallback consumes the regular draws and rotates ties", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, eligible := halbFixture(testHALBConfig)
			seeded := NewPowerOfTwoChoices(p.registry, 42)
			lr := NewLeastRequests(p.registry)
			if got, err := p.Pick(ClassLight, nil); got != nil || err != ErrNoEligible {
				t.Fatalf("empty pick = %v, %v", got, err)
			}
			if got, err := p.Pick(ClassLight, eligible[:1]); got != eligible[0] || err != nil {
				t.Fatalf("lone pick = %v, %v", got, err)
			}
			if got := p.Fallbacks(); got != 0 {
				t.Fatalf("fallbacks with fewer than two eligible = %d, want 0", got)
			}
			const rounds = 24
			for i := range rounds {
				for _, b := range eligible {
					p.registry.SetCPU(b.Name, 0, time.Now())
				}
				want, _ := seeded.Pick(ClassLight, eligible)
				if got, err := p.Pick(ClassLight, eligible); got != want || err != nil {
					t.Fatalf("fresh pick %d = %v, %v, want seeded choice %v", i, got, err, want)
				}
				time.Sleep(6*time.Second + time.Nanosecond)
				_, _ = seeded.Pick(ClassLight, eligible)
				want, _ = lr.Pick(ClassLight, eligible)
				if got, err := p.Pick(ClassLight, eligible); got != want || err != nil {
					t.Fatalf("stale pick %d = %v, %v, want Least Requests choice %v", i, got, err, want)
				}
			}
			if got := p.Fallbacks(); got != rounds {
				t.Errorf("fallbacks = %d, want %d", got, rounds)
			}
		})
	})

	t.Run("concurrent picks and counter reads", func(t *testing.T) {
		p, eligible := halbFixture(testHALBConfig)
		const workers, choices = 16, 32
		var group sync.WaitGroup
		for range workers {
			group.Go(func() {
				var previous uint64
				for range choices {
					if got, err := p.Pick(ClassIO, eligible); got == nil || err != nil {
						t.Errorf("pick = %v, %v", got, err)
					}
					count := p.Fallbacks()
					if count <= previous {
						t.Errorf("fallback count = %d after a pick, previous count was %d", count, previous)
					}
					previous = count
				}
			})
		}
		group.Wait()
		if got := p.Fallbacks(); got != workers*choices {
			t.Errorf("fallbacks = %d, want %d", got, workers*choices)
		}
	})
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
		{"fresh CPU used and capped", func(p *HALB, a, b *Backend) {
			p.registry.SetCPU(a.Name, .75, time.Now())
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
			p.registry.SetCPU(a.Name, 0, time.Now())
			p.registry.SetCPU(b.Name, 0, time.Now())
			tc.update(p, a, b)
			first, second := p.scorePair(ClassLight, a, b)
			checkHALBValue(t, "first", first, tc.first)
			checkHALBValue(t, "second", second, tc.second)
		})
	}

	// OQ-93 (EV-128) replaces CPU omission and scoring at any age with fallback.
	t.Run("missing CPU delegates with rotating ties", func(t *testing.T) {
		p, backends := halbFixture(testHALBConfig)
		pair := backends[:2]
		p.registry.SetCPU(pair[1].Name, .75, time.Now())
		for _, want := range pair {
			if got, err := p.Pick(ClassLight, pair); got != want || err != nil {
				t.Fatalf("fallback = %v, %v, want %v", got, err, want)
			}
		}
		if got := p.Fallbacks(); got != 2 {
			t.Errorf("fallbacks = %d, want 2", got)
		}
	})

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
		latency := p.score(ClassLight, a, halbWeights{latency: 1}, 0, 0, time.Now())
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
		for _, b := range backends {
			p.registry.SetCPU(b.Name, 0, time.Now())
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
				p.registry.SetCPU(a.Name, 0, time.Now())
				p.registry.SetCPU(b.Name, 0, time.Now())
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
			p.registry.SetCPU(b.Name, 0, time.Now())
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
