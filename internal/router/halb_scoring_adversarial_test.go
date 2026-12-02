package router

import (
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestHALBAdversarialFiniteScoresAndConcurrentAccounting(t *testing.T) {
	maxInt := strconv.Itoa(math.MaxInt)
	half := `{"reference_latency_ms":{"light":5e-324,"cpu":5e-324,"io":5e-324},` +
		`"capacity_units":` + maxInt + `,"cost_units":{"light":1,"cpu":` + maxInt + `,"io":` + maxInt + `}}`
	cfg, err := LoadConfig(strings.NewReader(strings.Replace(routerConfig, "{", `{"halb":`+half+",", 1)))
	if err != nil {
		t.Fatal(err)
	}
	p, backends := halbFixture(*cfg.HALB)
	a, b := backends[0], backends[1]
	reg := p.registry
	reg.SetCPU(a.Name, math.MaxFloat64, time.Now())
	reg.SetCPU(b.Name, 0, time.Now())
	reg.SetCPU(backends[2].Name, 0, time.Now())
	p.Observe(ClassLight, a, time.Duration(math.MaxInt64))
	p.Observe(ClassLight, b, 0)
	p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
	p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})

	const concurrent = 64
	small := reg.ReserveUnits(a.Name, 1)
	held, release := make(chan struct{}, concurrent), make(chan struct{})
	var workers sync.WaitGroup
	finish := sync.OnceFunc(func() {
		close(release)
		workers.Wait()
	})
	defer finish()
	for range concurrent {
		workers.Go(func() {
			defer reg.ReserveUnits(a.Name, cfg.HALB.CostUnits.CPU)()
			held <- struct{}{}
			<-release
			for i := range 64 {
				// Readers and all writers contend on the same registry and policy.
				reg.SetCPU(a.Name, float64(i), time.Now())
				p.Observe(ClassCPU, a, time.Duration(i))
				p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
				if picked, err := p.Pick(ClassCPU, backends); err != nil || !slices.Contains(backends, picked) {
					t.Errorf("concurrent pick = %v, %v", picked, err)
				}
				if units, active := reg.ActiveUnits(a.Name), reg.Active(a.Name); units < 1 || active < 1 {
					t.Errorf("in-flight cost = %g, requests = %d with one permanent reservation", units, active)
				}
			}
		})
	}
	for range concurrent {
		<-held
	}
	checkActiveWork(t, reg, a.Name, concurrent+1)
	if got, want := reg.ActiveUnits(a.Name), concurrent*float64(math.MaxInt); got != want {
		t.Errorf("overlapping units = %g, want %g", got, want)
	}

	p.mu.Lock()
	for _, term := range []struct {
		name    string
		weights halbWeights
		want    float64
	}{
		{"CPU", halbWeights{cpu: 1}, math.Nextafter(1, 0)},
		{"latency", halbWeights{latency: 1}, math.Nextafter(1, 0)},
		{"active units", halbWeights{active: 1}, 64.0 / 65},
		{"error", halbWeights{error: 1}, 20.0 / 21},
	} {
		got := p.score(ClassLight, a, term.weights, math.MaxFloat64, 1, time.Now())
		if !(got >= 0 && got < 1) {
			t.Errorf("%s term = %g outside [0,1)", term.name, got)
		}
		checkHALBValue(t, term.name, got, term.want)
		if got := p.score(ClassLight, b, term.weights, 0, 0, time.Now()); got != 0 {
			t.Errorf("zero %s term = %g, want 0", term.name, got)
		}
	}
	p.mu.Unlock()
	high, zero := p.scorePair(ClassLight, a, b)
	if !(high > 0 && high < 1) || zero != 0 {
		t.Errorf("extreme scores = %g, %g, want finite positive and zero", high, zero)
	}
	reg.SetCPU(a.Name, math.Inf(1), time.Now())
	reg.SetCPU(b.Name, math.NaN(), time.Now())
	infiniteCPU, nanCPU := p.scorePair(ClassLight, a, b)
	if infiniteCPU != high || nanCPU != zero {
		t.Errorf("nonfinite CPU readings changed bounded scores to %g, %g", infiniteCPU, nanCPU)
	}

	finish()
	checkHALBValue(t, "small reservation after huge reservations drain", reg.ActiveUnits(a.Name), 1)
	checkActiveWork(t, reg, a.Name, 1)
	small()
	checkHALBValue(t, "drained units", reg.ActiveUnits(a.Name), 0)
	checkActiveWork(t, reg, a.Name, 0)
}

func TestHALBAdversarialAwarenessInvariant(t *testing.T) {
	for _, tc := range []struct {
		class   Class
		weights halbWeights
		cpu     [2]float64
		latency [2]time.Duration
		cost    [2]int
	}{
		{ClassLight, halbWeights{.20, .40, .25, .15}, [2]float64{0, .10}, [2]time.Duration{0, 1}, [2]int{6, 1}},
		{ClassCPU, halbWeights{.55, .15, .20, .10}, [2]float64{0, 0}, [2]time.Duration{1, 6}, [2]int{4, 1}},
		{ClassIO, halbWeights{.10, .45, .30, .15}, [2]float64{.10, .25}, [2]time.Duration{4, 6}, [2]int{1, 0}},
	} {
		t.Run(string(tc.class), func(t *testing.T) {
			cfg := testHALBConfig
			cfg.ReferenceLatencyMS = ClassValues[float64]{4, 4, 4}
			on, backends := halbFixture(cfg)
			cfg.ErrorAwareness = false
			off := NewHALB(on.registry, 42, cfg)
			pair := backends[:2]
			for i, b := range pair {
				on.registry.SetCPU(b.Name, tc.cpu[i], time.Now())
				on.Observe(tc.class, b, tc.latency[i]*time.Millisecond)
				off.Observe(tc.class, b, tc.latency[i]*time.Millisecond)
				if tc.cost[i] > 0 {
					defer on.registry.ReserveUnits(b.Name, tc.cost[i])()
				}
				checkHALBEstimate(t, on, b, 0, false)
				checkHALBEstimate(t, off, b, 0, false)
			}
			w := on.weights(tc.class)
			if w != tc.weights {
				t.Errorf("weights = %+v, want %+v", w, tc.weights)
			}
			checkHALBValue(t, "enabled weight sum", w.cpu+w.latency+w.active+w.error, 1)
			q := off.weights(tc.class)
			checkHALBValue(t, "disabled weight sum", q.cpu+q.latency+q.active+q.error, 1)
			checkHALBValue(t, "disabled CPU weight", q.cpu, tc.weights.cpu/(1-tc.weights.error))
			checkHALBValue(t, "disabled latency weight", q.latency, tc.weights.latency/(1-tc.weights.error))
			checkHALBValue(t, "disabled active weight", q.active, tc.weights.active/(1-tc.weights.error))
			checkHALBValue(t, "disabled error weight", q.error, 0)
			// These candidates have equal exact scores; also exercise both draw orders.
			for range 32 {
				a, errOn := on.Pick(tc.class, pair)
				b, errOff := off.Pick(tc.class, pair)
				if errOn != nil || errOff != nil || a == nil || b == nil {
					t.Fatalf("picks = %v, %v with errors %v, %v", a, b, errOn, errOff)
				}
				if a != b {
					s1, s2 := on.scorePair(tc.class, pair[0], pair[1])
					t1, t2 := off.scorePair(tc.class, pair[0], pair[1])
					t.Fatalf("awareness changed pick with no estimates: enabled %s (%.17g, %.17g), disabled %s (%.17g, %.17g)", a.Name, s1, s2, b.Name, t1, t2)
				}
			}
		})
	}
}

func TestHALBAdversarialSeededChangingPool(t *testing.T) {
	cfg := testHALBConfig
	p, pool := halbFixture(cfg)
	for _, backend := range pool {
		p.registry.SetCPU(backend.Name, 0, time.Now())
	}
	replay := NewHALB(p.registry, 42, cfg)
	oracle := rand.New(rand.NewPCG(42, 42))
	for i := range 192 {
		eligible := [][]*Backend{nil, {pool[2]}, {pool[1], pool[0]}, {pool[2], pool[0], pool[1]}, {pool[0], pool[2]}}[i%5]
		var want *Backend
		var wantErr error
		var release func()
		switch len(eligible) {
		case 0:
			wantErr = ErrNoEligible
		case 1:
			want = eligible[0]
		default:
			first := oracle.IntN(len(eligible))
			remaining := slices.Delete(slices.Clone(eligible), first, first+1)
			second := remaining[oracle.IntN(len(remaining))]
			want = eligible[first]
			// Move a cost onto the first drawn backend to prove the second draw
			// is distinct and actually used, while retaining exact ties on other picks.
			if i%2 == 0 {
				release = p.registry.ReserveUnits(want.Name, 1)
				want = second
			}
		}
		for _, policy := range []*HALB{p, replay} {
			if got, err := policy.Pick(ClassIO, eligible); got != want || err != wantErr {
				t.Fatalf("draw %d with %d eligible = %v, %v, want %v, %v", i, len(eligible), got, err, want, wantErr)
			}
		}
		if release != nil {
			release()
		}
	}
}

func TestHALBAdversarialOmissionAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, backends := halbFixture(testHALBConfig)
		a, b, c := backends[0], backends[1], backends[2]
		check := func(a, b *Backend, wantA, wantB float64) {
			t.Helper()
			gotA, gotB := p.scorePair(ClassLight, a, b)
			checkHALBValue(t, a.Name+" score", gotA, wantA)
			checkHALBValue(t, b.Name+" score", gotB, wantB)
		}
		p.registry.SetCPU(a.Name, 1.4, time.Now())
		p.registry.SetCPU(c.Name, 0, time.Now())
		p.Observe(ClassCPU, a, 75*time.Millisecond)
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
		const neutral = .4 * .5
		const cpu = .2 * (1 - 1.0/(1<<53))
		p.ObserveOutcome(Outcome{Backend: c, Kind: OutcomeSuccess})
		check(c, a, neutral, neutral+cpu+.15*(16.0/17))
		// OQ-93 (EV-128) replaces symmetric CPU omission with Least Requests fallback.
		lr := NewLeastRequests(p.registry)
		for _, pair := range [][]*Backend{{a, b}, {b, a}} {
			want, _ := lr.Pick(ClassLight, pair)
			if got, err := p.Pick(ClassLight, pair); got != want || err != nil {
				t.Fatalf("fallback = %v, %v, want %v", got, err, want)
			}
		}
		if got := p.Fallbacks(); got != 2 {
			t.Errorf("fallbacks = %d, want 2", got)
		}
		time.Sleep(10*time.Second - time.Nanosecond)
		for _, kind := range []OutcomeKind{OutcomeClient, OutcomeAmbiguous, OutcomeNone, OutcomeKind(255)} {
			p.ObserveOutcome(Outcome{Backend: a, Kind: kind})
			checkHALBEstimate(t, p, a, .8, true)
		}
		p.ObserveOutcome(Outcome{Backend: c, Kind: OutcomeBackendFailure})
		time.Sleep(time.Nanosecond)
		p.registry.SetCPU(a.Name, 1.4, time.Now())
		p.registry.SetCPU(c.Name, 0, time.Now())
		checkHALBEstimate(t, p, a, 0, false)
		check(a, c, neutral+cpu, neutral)
		time.Sleep(time.Nanosecond)
		checkHALBEstimate(t, p, a, 0, false)
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
		checkHALBEstimate(t, p, a, 0, true)
		check(c, a, neutral+.15*(4.0/5), neutral+cpu)
	})
}
