package router

import (
	"math"
	"testing"
	"testing/synctest"
	"time"
)

func TestHALBAdversarialDecayEdges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, pool := halbFixture(testHALBConfig)
		const interval = 10 * time.Second
		start := time.Now()
		for _, sample := range []struct {
			backend *Backend
			ms      int
		}{{pool[0], 42}, {pool[1], 2}} {
			p.Observe(ClassLight, sample.backend, time.Duration(sample.ms)*time.Millisecond)
			key := latencyKey{ClassLight, sample.backend}
			p.mu.Lock()
			stored := p.latencies[key]
			check := func(idle time.Duration, want float64) {
				t.Helper()
				now := start.Add(idle)
				if got, ok := p.latencyEstimate(key, now); !ok || got != want {
					t.Fatalf("%s idle %s: estimate = %g, %v, want %g", sample.backend.Name, idle, got, ok, want)
				}
				ratio := want / 10
				if got := p.score(ClassLight, sample.backend, halbWeights{latency: 1}, 0, 0, now); got != ratio/(1+ratio) {
					t.Fatalf("%s idle %s: score = %g, want %g", sample.backend.Name, idle, got, ratio/(1+ratio))
				}
				if got := p.latencies[key]; got != stored || stored.observed != start {
					t.Fatalf("%s idle %s: stored sample = %+v, want %+v at %v", sample.backend.Name, idle, got, stored, start)
				}
			}
			delta := float64(sample.ms - 10)
			// Walk past floating-point convergence, using repeated division as the oracle.
			for step := 1; step <= 1100; step++ {
				edge := time.Duration(step) * interval
				check(edge-time.Nanosecond, 10+delta)
				delta /= 2
				check(edge, 10+delta)
				check(edge+time.Nanosecond, 10+delta)
			}
			const lastEdge = time.Duration(math.MaxInt64) / interval * interval
			for _, idle := range []time.Duration{
				time.Hour, 7 * 24 * time.Hour, lastEdge - time.Nanosecond, lastEdge, lastEdge + time.Nanosecond, math.MaxInt64,
			} {
				check(idle, 10)
				if got := p.score(ClassLight, pool[2], halbWeights{latency: 1}, 0, 0, start.Add(idle)); got != .5 {
					t.Errorf("unsampled latency score at %s = %g, want 0.5", idle, got)
				}
			}
			p.mu.Unlock()
		}
	})
}

func TestHALBAdversarialDecayResampleIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, pool := halbFixture(testHALBConfig)
		a, b := pool[0], pool[1]
		p.Observe(ClassLight, a, 2*time.Millisecond)
		p.Observe(ClassCPU, a, 60*time.Millisecond)
		p.Observe(ClassLight, b, 50*time.Millisecond)
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
		time.Sleep(9 * time.Second)
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
		time.Sleep(10*time.Second - time.Nanosecond)
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeClient})
		checkHALBEstimate(t, p, a, .8, true)
		time.Sleep(time.Nanosecond)
		checkHALBEstimate(t, p, a, 0, false)
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
		checkHALBEstimate(t, p, a, 0, true)

		lightA, cpuA, lightB := latencyKey{ClassLight, a}, latencyKey{ClassCPU, a}, latencyKey{ClassLight, b}
		previousCPU, previousB := p.latencies[cpuA], p.latencies[lightB]
		p.Observe(ClassLight, a, 16*time.Millisecond) // 0.2*16 + 0.8*6 = 8.
		if got := p.latencies[lightA]; got.average != 8 || got.observed != time.Now() {
			t.Fatalf("resampled EWMA = %+v, want 8 at %v", got, time.Now())
		}
		if p.latencies[cpuA] != previousCPU || p.latencies[lightB] != previousB {
			t.Fatal("resampling changed another class or backend's latency state")
		}
		for _, step := range []struct {
			advance time.Duration
			want    float64
		}{{10*time.Second - time.Nanosecond, 8}, {time.Nanosecond, 9}} {
			time.Sleep(step.advance)
			p.mu.Lock()
			got, ok := p.latencyEstimate(lightA, time.Now())
			p.mu.Unlock()
			if !ok || got != step.want {
				t.Errorf("resampled latency at %v = %g, %v, want %g", time.Now(), got, ok, step.want)
			}
		}
	})
}

func TestHALBAdversarialDecayClocks(t *testing.T) {
	check := func(t *testing.T, realClock bool) {
		t.Helper()
		p, pool := halbFixture(testHALBConfig)
		before := time.Now()
		p.Observe(ClassLight, pool[0], 42*time.Millisecond)
		after := time.Now()
		key := latencyKey{ClassLight, pool[0]}
		stored := p.latencies[key]
		if stored.observed.Before(before) || stored.observed.After(after) {
			t.Fatalf("sample time %v is outside Observe call [%v, %v]", stored.observed, before, after)
		}
		if realClock && stored.observed == stored.observed.Round(0) {
			t.Fatal("real-clock sample lost its monotonic reading")
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, tc := range []struct {
			idle time.Duration
			want float64
		}{
			{math.MinInt64, 42}, {-25 * time.Second, 42}, {-time.Nanosecond, 42},
			{10*time.Second - time.Nanosecond, 42}, {10 * time.Second, 26}, {10*time.Second + time.Nanosecond, 26},
			{20 * time.Second, 18},
		} {
			got, ok := p.latencyEstimate(key, stored.observed.Add(tc.idle))
			if !ok || got != tc.want {
				t.Errorf("idle %s: latency = %g, %v, want %g", tc.idle, got, ok, tc.want)
			}
		}
	}
	t.Run("real monotonic", func(t *testing.T) { check(t, true) })
	t.Run("synctest", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { check(t, false) })
	})
}
