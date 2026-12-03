package router

import (
	"strings"
	"testing"
	"time"
)

func halbWithClock(config HALBConfig) (*HALB, []*Backend, *time.Time) {
	p, backends := halbFixture(config)
	now := p.intervalEnd.Add(-halbErrorInterval)
	p.now = func() time.Time { return now }
	return p, backends, &now
}

func TestHALBDegradedModeIntervals(t *testing.T) {
	type interval struct {
		outcomes string
		wantOn   bool
	}
	trace := []interval{
		{"F", false}, {"F", true},
		{strings.Repeat("S", 18), true}, {"S", true},
		{"F" + strings.Repeat("S", 8), true}, // Between 2% and 5%.
		{"SSSS", true}, {"S", true}, {"S", false},
	}
	for _, tc := range []struct {
		name  string
		aware bool
		steps []interval
	}{
		{"enters and leaves with low streak reset", true, trace},
		{"high streak resets", true, []interval{{"F", false}, {strings.Repeat("S", 14), false}, {"F", false}, {"F", true}}},
		{"empty intervals preserve both streaks", true, []interval{
			{"F", false}, {"", false}, {"F", true},
			{strings.Repeat("S", 18), true}, {"", true}, {"S", true}, {"", true}, {"S", false},
		}},
		{"disabled", false, []interval{{"F", false}, {"F", false}, {"F", false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := testHALBConfig
			config.ErrorAwareness = tc.aware
			p, backends, now := halbWithClock(config)
			for i, step := range tc.steps {
				wasOn := p.degradedMode()
				for _, outcome := range step.outcomes {
					kind := OutcomeSuccess
					if outcome == 'F' {
						kind = OutcomeBackendFailure
					}
					p.ObserveOutcome(Outcome{Backend: backends[0], Kind: kind})
				}
				if p.degradedMode() != wasOn {
					t.Fatalf("interval %d changed mode before completion", i)
				}
				*now = now.Add(halbErrorInterval)
				if step.outcomes == "" {
					*now = now.Add(time.Hour)
				}
				p.Pick(ClassLight, backends[:1])
				if got := p.degradedMode(); got != step.wantOn {
					t.Fatalf("after interval %d with pool error %.5f, degraded = %t, want %t", i, p.poolError, got, step.wantOn)
				}
			}
		})
	}
}

func TestHALBDegradedModeThresholds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		on       bool
		streak   int
		estimate float64
	}{
		{"exactly 5 percent is not above", false, 1, 0.05},
		{"exactly 2 percent is not below", true, 2, 0.02},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backends, now := halbWithClock(testHALBConfig)
			p.degraded, p.degradedStreak = tc.on, tc.streak
			p.ObserveOutcome(Outcome{Backend: backends[0], Kind: OutcomeSuccess})
			p.poolError = tc.estimate // Use the exact threshold, without EWMA rounding.
			*now = now.Add(halbErrorInterval)
			p.ObserveOutcome(Outcome{Kind: OutcomeClient})
			if p.degradedMode() != tc.on || p.degradedStreak != 0 {
				t.Fatalf("mode = %t, streak = %d, want %t and reset", p.degradedMode(), p.degradedStreak, tc.on)
			}
		})
	}
}

func TestHALBDegradedModePoolEWMA(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	p.Observe(ClassLight, backends[0], time.Millisecond)
	p.ObserveOutcome(Outcome{Backend: backends[0], Kind: OutcomeClient})
	if p.hasPoolError || p.intervalSampled {
		t.Fatal("latency and client outcomes must not sample pool errors")
	}
	p.ObserveOutcome(Outcome{Backend: backends[0], Kind: OutcomeBackendFailure})
	checkHALBValue(t, "first failure sets pool", p.poolError, 1)
	anchor := p.intervalEnd
	*now = now.Add(time.Hour + time.Second)
	p.ObserveOutcome(Outcome{Backend: backends[0], Kind: OutcomeSuccess})
	checkHALBValue(t, "success after idle updates pool", p.poolError, .8)
	checkHALBEstimate(t, p, backends[0], 0, true)
	if want := anchor.Add(time.Hour); !p.intervalEnd.Equal(want) || p.degradedStreak != 1 {
		t.Fatalf("next boundary = %v, streak = %d, want %v and 1", p.intervalEnd, p.degradedStreak, want)
	}
	*now = p.intervalEnd
	p.ObserveOutcome(Outcome{Backend: backends[1], Kind: OutcomeBackendFailure})
	if !p.degradedMode() {
		t.Fatal("ObserveOutcome did not roll the completed interval")
	}
	checkHALBValue(t, "failure on another backend", p.poolError, .84)

	p, backends, _ = halbWithClock(testHALBConfig)
	p.ObserveOutcome(Outcome{Backend: backends[0], Kind: OutcomeSuccess})
	p.ObserveOutcome(Outcome{Backend: backends[1], Kind: OutcomeBackendFailure})
	checkHALBValue(t, "pool starts at first success", p.poolError, .2)
}

func TestHALBDegradedModeScoring(t *testing.T) {
	p, backends, now := halbWithClock(testHALBConfig)
	a, b := backends[0], backends[1]
	const cpuA, cpuB = .10, .25
	p.registry.SetCPU(a.Name, cpuA, time.Now())
	p.registry.SetCPU(b.Name, cpuB, time.Now())
	p.errors[a] = halbErrorSample{.025, *now}
	p.errors[b] = halbErrorSample{0, *now}
	scoreForPick := func() (float64, float64) {
		return p.scoreCandidates(ClassCPU, a, b, halbClassWeights(ClassCPU), cpuA, cpuB, true)
	}
	offA, offB := p.scorePair(ClassCPU, a, b)
	if got, err := p.Pick(ClassCPU, backends[:2]); err != nil || got != a {
		t.Fatalf("degraded off picked %v, %v, want %v", got, err, a)
	}

	p.degraded = true
	onA, onB := scoreForPick()
	checkHALBValue(t, "degraded A score", onA, offA*(1+2.0/3))
	checkHALBValue(t, "degraded B score", onB, offB)
	if got, err := p.Pick(ClassCPU, backends[:2]); err != nil || got != b {
		t.Fatalf("degraded on picked %v, %v, want %v", got, err, b)
	}

	delete(p.errors, b)
	missingA, missingB := scoreForPick()
	checkHALBValue(t, "missing estimate A score", missingA, offA-.10/3)
	checkHALBValue(t, "missing estimate B score", missingB, offB)
}
