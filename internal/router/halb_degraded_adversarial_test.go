package router

import (
	"math"
	"testing"
	"time"
)

func TestAdversarialDegradedBoundaryBurstAfterIdle(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	firstBoundary := p.intervalEnd
	failure := Outcome{Backend: backends[0], Kind: OutcomeBackendFailure}
	success := Outcome{Backend: backends[1], Kind: OutcomeSuccess}
	check := func(streak int, on bool, next time.Time) {
		t.Helper()
		if p.degradedStreak != streak || p.degradedMode() != on || !p.intervalEnd.Equal(next) {
			t.Fatalf("streak, on, next = %d, %t, %v; want %d, %t, %v", p.degradedStreak, p.degradedMode(), p.intervalEnd, streak, on, next)
		}
	}
	*now = firstBoundary
	p.ObserveOutcome(failure) // Exactly on the boundary belongs to the new interval.
	check(0, false, firstBoundary.Add(halbErrorInterval))
	checkHALBValue(t, "first sample", p.poolError, 1)

	*now = firstBoundary.Add(4*time.Hour + time.Nanosecond)
	p.ObserveOutcome(Outcome{Kind: OutcomeClient})
	next := firstBoundary.Add(4*time.Hour + halbErrorInterval)
	check(1, false, next)
	checkHALBValue(t, "untouched estimate after four hours", p.poolError, 1)

	*now = next.Add(-time.Nanosecond)
	for range 14 {
		p.ObserveOutcome(success) // Takes the estimate below 5% before this interval ends.
	}
	*now = next
	p.ObserveOutcome(failure) // This new failure must not change the previous decision.
	p.ObserveOutcome(success)
	check(0, false, next.Add(halbErrorInterval))
	checkHALBValue(t, "post-boundary estimate", p.poolError, .8*(.2+.8*math.Pow(.8, 14)))
	*now = next.Add(halbErrorInterval)
	p.ObserveOutcome(failure)
	check(1, false, next.Add(2*halbErrorInterval))
	*now = next.Add(2 * halbErrorInterval)
	p.ObserveOutcome(Outcome{Kind: OutcomeClient})
	check(0, true, next.Add(3*halbErrorInterval))
}

func TestAdversarialDegradedClockRollbackCountsEmptyInterval(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	boundary := p.intervalEnd
	failure := Outcome{Backend: backends[0], Kind: OutcomeBackendFailure}
	*now = boundary.Add(-time.Nanosecond)
	p.ObserveOutcome(failure)
	*now = boundary
	p.ObserveOutcome(Outcome{Kind: OutcomeClient})
	if p.degradedStreak != 1 || p.degradedMode() {
		t.Fatal("first sampled interval did not close with exactly one high streak")
	}

	*now = boundary.Add(-time.Nanosecond)
	p.ObserveOutcome(failure) // Both failures have timestamps in the first interval.
	*now = boundary.Add(halbErrorInterval)
	p.ObserveOutcome(Outcome{Kind: OutcomeClient})
	if p.degradedMode() {
		t.Fatal("backdated failure counted in the next interval even though it had no samples")
	}
}

func TestAdversarialDegradedMultiplierExtremeEstimates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		aware    bool
		estimate float64
		fresh    bool
		term     float64
	}{
		{"finite at cap", true, math.MaxFloat64, true, math.Nextafter(1, 0)},
		{"positive infinity", true, math.Inf(1), true, math.Nextafter(1, 0)},
		{"NaN", true, math.NaN(), true, 0},
		{"other estimate expires exactly now", true, 1, false, 0},
		{"awareness disabled with mode forced on", false, 1, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := testHALBConfig
			config.ErrorAwareness = tc.aware
			p, backends, now := halbWithClock(config)
			a, b := backends[0], backends[1]
			p.degraded = true
			p.errors[a] = halbErrorSample{tc.estimate, *now}
			p.errors[b] = halbErrorSample{0, *now}
			if !tc.fresh {
				p.errors[b] = halbErrorSample{0, now.Add(-halbErrorExpiry)}
			}
			w := halbClassWeights(ClassCPU)
			const cpuA, cpuB = 0, .5
			gotA, gotB := p.scoreCandidates(ClassCPU, a, b, w, cpuA, cpuB, true)
			checkHALBValue(t, "penalized score", gotA, (w.latency*.5+w.error*tc.term)*(1+2*tc.term))
			checkHALBValue(t, "unpenalized score", gotB, w.latency*.5+w.cpu*cpuB)
			p.registry.SetCPU(a.Name, cpuA, time.Now())
			p.registry.SetCPU(b.Name, cpuB, time.Now())
			want := a
			if tc.term > 0 {
				want = b
			}
			if got, err := p.Pick(ClassCPU, backends[:2]); err != nil || got != want {
				t.Fatalf("Pick = %v, %v; want %s", got, err, want.Name)
			}
		})
	}
}

func TestAdversarialDegradedLeastRequestsSkipsScoring(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	a, b := backends[0], backends[1]
	p.degraded = true
	p.errors[a] = halbErrorSample{1, *now}
	p.errors[b] = halbErrorSample{0, *now}
	defer p.registry.Reserve(b.Name)()
	clockReads := 0
	p.now = func() time.Time {
		clockReads++
		return *now
	}
	got, err := p.Pick(ClassCPU, backends[:2])
	if got != a || err != nil || p.Fallbacks() != 1 || clockReads != 1 {
		t.Fatalf("Pick = %v, %v; fallbacks = %d, clock reads = %d; want a, nil, 1, 1 (interval roll only)", got, err, p.Fallbacks(), clockReads)
	}
}
