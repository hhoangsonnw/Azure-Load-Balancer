package router

import (
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestAdversarialSlowStartAbsentAndExpiredRamp(t *testing.T) {
	p, pool, now := halbWithClock(testHALBConfig)
	a, b, c := pool[0], pool[1], pool[2]
	start := *now
	window := time.Duration(defaultHALBSlowStartMS) * time.Millisecond
	p.StartSlowStart(c)
	for _, backend := range pool {
		if err := p.registry.SetEligible(backend.Name, backend != c); err != nil {
			t.Fatal(err)
		}
	}
	control := newTwoChoiceSampler(42)
	compareDraw := func() {
		t.Helper()
		eligible := p.registry.Eligible()
		got := p.admit(eligible)
		if len(got) != len(eligible) {
			t.Fatalf("admitted %v, want all eligible %v", got, eligible)
		}
		first, second := p.sampler.draw(got)
		wantFirst, wantSecond := control.draw(eligible)
		if first != wantFirst || second != wantSecond {
			t.Fatalf("inactive ramp changed sampler: got %v, %v, want %v, %v", first, second, wantFirst, wantSecond)
		}
	}
	*now = start.Add(window / 2)
	for range 12 {
		compareDraw()
	}
	*now = start.Add(window)
	if err := p.registry.SetEligible(c.Name, true); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		compareDraw()
	}
	if _, exists := p.ramps[c]; exists {
		t.Fatal("expired ramp remained after the backend was eligible again")
	}
	p.StartSlowStart(c)
	admitted := p.admit(p.registry.Eligible())
	if len(admitted) != 2 || admitted[0] != a || admitted[1] != b {
		t.Fatalf("fresh recovery admitted %v, want the two continuously eligible workers", admitted)
	}
}

func TestAdversarialSlowStartZeroAdmissionsNeverRefuse(t *testing.T) {
	p, pool, _ := halbWithClock(testHALBConfig)
	for _, backend := range pool[:2] {
		p.StartSlowStart(backend)
		p.registry.SetCPU(backend.Name, 0, time.Now())
	}
	if got, err := p.Pick(ClassLight, pool[:1]); got != pool[0] || err != nil {
		t.Fatalf("zero-ramp singleton pick = %v, %v, want a", got, err)
	}
	seen := make(map[*Backend]bool)
	for range 32 {
		got, err := p.Pick(ClassLight, pool[:2])
		if err != nil || (got != pool[0] && got != pool[1]) {
			t.Fatalf("zero admissions picked %v, %v, want one of two eligible workers", got, err)
		}
		seen[got] = true
	}
	if len(seen) != 2 || p.Fallbacks() != 0 {
		t.Fatalf("zero admissions chose %d distinct workers with %d fallbacks, want 2 and 0", len(seen), p.Fallbacks())
	}
}

func TestAdversarialSlowStartWindowBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ms      int
		elapsed time.Duration
		want    float64
	}{
		{"one millisecond at one nanosecond", 1, time.Nanosecond, 0.000001},
		{"one nanosecond before the edge", 1, time.Millisecond - time.Nanosecond, 0.999999},
		{"exact one millisecond edge", 1, time.Millisecond, 1},
		{"maximum config integer", math.MaxInt, 30 * time.Second, 30000 / float64(math.MaxInt)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := testHALBConfig
			config.SlowStartMS = tc.ms
			p, pool, now := halbWithClock(config)
			p.StartSlowStart(pool[0])
			*now = now.Add(tc.elapsed)
			got := p.rampFraction(pool[0], *now)
			if !(math.Abs(got-tc.want) <= tc.want*1e-12) {
				t.Errorf("fraction = %.17g, want %.17g", got, tc.want)
			}
			if _, active := p.ramps[pool[0]]; active != (tc.want < 1) {
				t.Errorf("ramp active = %t, want %t", active, tc.want < 1)
			}
		})
	}
}

func TestAdversarialHALBSeededLegacyTrace(t *testing.T) {
	for _, name := range []string{"fresh", "expired ramp"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, pool := halbFixture(testHALBConfig)
				if name == "expired ramp" {
					p.StartSlowStart(pool[0])
					synctest.Sleep(time.Duration(defaultHALBSlowStartMS) * time.Millisecond)
				}
				// Recorded from 89405c4 using the same seed, inputs, and clock schedule.
				const want = "-cbaab-cbacb-caabb-cbccb-cbaab-cbaab-caacb-caaab-cbaab-cbabb-cbcab-caaab"
				if got := halbLegacyTrace(t, p, pool); got != want {
					t.Fatalf("seeded picks = %q, want %q", got, want)
				}
				if p.degradedMode() {
					t.Fatal("degraded mode activated during the compatibility trace")
				}
			})
		})
	}
}

func halbLegacyTrace(t *testing.T, p *HALB, pool []*Backend) string {
	t.Helper()
	a, b, c := pool[0], pool[1], pool[2]
	p.registry.SetCPU(a.Name, .35, time.Now())
	p.registry.SetCPU(b.Name, .25, time.Now())
	p.Observe(ClassLight, a, 4*time.Millisecond)
	p.Observe(ClassCPU, b, 28*time.Millisecond)
	p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
	p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})
	var trace strings.Builder
	subsets := [][]*Backend{nil, {c}, {a, b, c}, {c, a}, {b, c, a}, {a, b}}
	classes := []Class{ClassLight, ClassCPU, ClassIO}
	for i := range 72 {
		cpuTime := time.Now()
		if i%7 == 0 {
			cpuTime = cpuTime.Add(-7 * time.Second)
		}
		p.registry.SetCPU(c.Name, .65, cpuTime)
		release := p.registry.ReserveUnits(pool[i%3].Name, 1+i%4)
		eligible := subsets[i%len(subsets)]
		got, err := p.Pick(classes[(i/2)%len(classes)], eligible)
		release()
		if len(eligible) == 0 && got == nil && err == ErrNoEligible {
			trace.WriteByte('-')
			continue
		}
		if err != nil || got == nil {
			t.Fatalf("choice %d = %v, %v", i, got, err)
		}
		trace.WriteString(got.Name)
	}
	return trace.String()
}
