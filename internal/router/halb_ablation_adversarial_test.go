package router

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const halbExplicitlyDisabled = `,"fixed_weights":false,"ignore_request_class":false,"score_all_workers":false`

func TestHALBDisabledAblationsPreserveRampAndSampler(t *testing.T) {
	for _, tc := range []struct{ name, fields string }{
		{"absent", ""}, {"explicit false", halbExplicitlyDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(tc.fields)))
				p.StartSlowStart(pool[2])
				var picks strings.Builder
				for i := range 12 {
					eligible := pool
					switch i % 4 {
					case 0:
						eligible = nil
					case 1:
						eligible = pool[2:]
					}
					for j, backend := range pool {
						stamp := time.Now()
						if i%4 == 3 && j == 0 {
							stamp = stamp.Add(-6*time.Second - time.Nanosecond)
						}
						p.registry.SetCPU(backend.Name, 0.25, stamp)
					}
					got, err := p.Pick(halbAblationClasses[i%3], eligible)
					if len(eligible) == 0 {
						if got != nil || err != ErrNoEligible {
							t.Fatalf("step %d, empty pool returned %v, %v", i, got, err)
						}
					} else if err != nil {
						t.Fatalf("step %d: %v", i, err)
					} else {
						picks.WriteString(got.Name)
					}
					time.Sleep(5 * time.Second)
				}
				// Captured by running this workload on ef99050 with the same config.
				const wantPicks = "cbccaccaa"
				const wantFallbacks = 1
				const wantNextDraw uint64 = 0x32607c111ce102ef
				if next := p.sampler.rng.Uint64(); picks.String() != wantPicks || p.Fallbacks() != wantFallbacks || next != wantNextDraw {
					t.Errorf("picks = %q, fallbacks = %d, next sampler draw = %#x, want %q, %d, %#x",
						picks.String(), p.Fallbacks(), next, wantPicks, wantFallbacks, wantNextDraw)
				}
			})
		})
	}
}

func TestHALBIgnoreRequestClassThroughDegradedRampAndFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"ignore_request_class":true`)))
		a, b, c := pool[0], pool[1], pool[2]
		p.Observe(ClassCPU, a, 5*time.Millisecond)
		p.Observe(ClassIO, a, 30*time.Millisecond) // Shared average becomes 10 ms.
		p.Observe(ClassLight, b, 10*time.Millisecond)
		p.Observe(ClassIO, c, time.Millisecond)
		classes := []Class{ClassLight, ClassCPU, ClassIO, Class("unrecognized")}
		checkPicks := func(stage string, cpuB float64) {
			t.Helper()
			p.registry.SetCPU(b.Name, cpuB, time.Now())
			for _, class := range classes {
				if got := pickHALBAblation(t, p, class, pool); got != b {
					t.Errorf("%s, class %q chose %s, want %s", stage, class, got.Name, b.Name)
				}
			}
			wantA, wantB := p.scoreCandidates(ClassLight, a, b, p.pickWeights(ClassLight), 0, cpuB, true)
			for _, class := range classes[1:] {
				scoreA, scoreB := p.scoreCandidates(class, a, b, p.pickWeights(class), 0, cpuB, true)
				if scoreA != wantA || scoreB != wantB {
					t.Errorf("%s, class %q scores = (%g, %g), want (%g, %g)", stage, class, scoreA, scoreB, wantA, wantB)
				}
			}
		}
		recordOutcomes := func() {
			p.ObserveOutcome(Outcome{Class: ClassIO, Backend: b, Kind: OutcomeSuccess})
			p.ObserveOutcome(Outcome{Class: ClassCPU, Backend: c, Kind: OutcomeSuccess})
			p.ObserveOutcome(Outcome{Class: ClassLight, Backend: a, Kind: OutcomeBackendFailure})
		}
		recordOutcomes()
		for _, backend := range pool {
			p.registry.SetCPU(backend.Name, 0, time.Now())
		}
		p.StartSlowStart(c)
		checkPicks("fresh error estimates, best worker still ramping", 0.3)

		time.Sleep(5 * time.Second)
		recordOutcomes()
		time.Sleep(5 * time.Second)
		for _, backend := range pool {
			p.registry.SetCPU(backend.Name, 0, time.Now())
		}
		p.StartSlowStart(c)
		checkPicks("degraded multiplier, best worker still ramping", 0.7)
		if !p.degradedMode() || p.Fallbacks() != 0 {
			t.Fatalf("degraded = %t, fallbacks = %d, want true and zero", p.degradedMode(), p.Fallbacks())
		}
		if got := len(p.latencies); got != len(pool) {
			t.Errorf("stored %d latency series for %d workers", got, len(pool))
		}

		time.Sleep(6*time.Second + time.Nanosecond)
		p.StartSlowStart(c)
		defer p.registry.ReserveUnits(a.Name, 10)()
		defer p.registry.ReserveUnits(b.Name, 1)()
		// Least Requests counts requests, so a and b tie despite their different units.
		for i := range 2 * len(classes) {
			class := classes[(i+i/len(classes))%len(classes)]
			if got, want := pickHALBAblation(t, p, class, pool), pool[i%2]; got != want {
				t.Errorf("fallback %d, class %q chose %s, want %s", i, class, got.Name, want.Name)
			}
		}
		if got := p.Fallbacks(); got != uint64(2*len(classes)) {
			t.Errorf("fallbacks = %d, want %d", got, 2*len(classes))
		}
	})
}

func TestHALBAblationWeightVectorExactly(t *testing.T) {
	for _, key := range halbAblationSwitches[:2] {
		for _, tc := range []struct {
			name, flag string
			error      float64
		}{
			{"awareness on", "true", 0.40 / 3},
			{"awareness off", "false", 0},
		} {
			t.Run(key+"/"+tc.name, func(t *testing.T) {
				p, _ := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"`+key+`":true,"error_awareness":`+tc.flag)))
				want := halbWeights{cpu: 0.85 / 3, latency: 1.0 / 3, active: 0.25, error: tc.error}
				for _, class := range halbAblationClasses {
					if got := p.pickWeights(class); got != want {
						t.Errorf("%s Pick weights = %+v, want %+v", class, got, want)
					}
				}
			})
		}
	}
}

func TestHALBScoreAllCrossesCPUAndErrorExpiryBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"score_all_workers":true`)))
		a, b, c := pool[0], pool[1], pool[2]
		defer p.registry.Reserve(a.Name)()
		defer p.registry.Reserve(b.Name)()
		p.registry.SetCPU(c.Name, 0.75, time.Now())
		p.ObserveOutcome(Outcome{Backend: c, Kind: OutcomeSuccess})
		check := func(stage string, want *Backend, fallbacks uint64) {
			t.Helper()
			if got := pickHALBAblation(t, p, ClassCPU, pool); got != want || p.Fallbacks() != fallbacks {
				t.Errorf("%s chose %s with %d fallbacks, want %s with %d", stage, got.Name, p.Fallbacks(), want.Name, fallbacks)
			}
		}

		time.Sleep(6 * time.Second)
		p.registry.SetCPU(a.Name, 0, time.Now())
		p.registry.SetCPU(b.Name, 0.17, time.Now())
		check("CPU exactly 6 s old", a, 0)
		time.Sleep(time.Nanosecond)
		check("same CPU sample 1 ns later", c, 1)
		p.registry.SetCPU(c.Name, 0.75, time.Now())
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
		p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
		p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})
		check("all CPU fresh, before degraded", a, 1)

		p.degraded = true
		time.Sleep(4*time.Second - 2*time.Nanosecond)
		check("third estimate 1 ns from expiry, degraded", b, 1)
		time.Sleep(time.Nanosecond)
		p.registry.SetCPU(b.Name, 0.10, time.Now())
		check("third estimate expired, omit error term and multiplier", a, 1)
		p.ObserveOutcome(Outcome{Backend: c, Kind: OutcomeSuccess})
		check("third estimate restored, apply error term and multiplier", b, 1)
	})
}

func TestHALBScoreAllEmptySingletonAndRampEscape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"score_all_workers":true`)))
		if got, err := p.Pick(ClassLight, nil); got != nil || err != ErrNoEligible {
			t.Errorf("empty pool returned %v, %v", got, err)
		}
		for _, backend := range pool[1:] {
			p.StartSlowStart(backend)
		}
		for _, eligible := range [][]*Backend{pool[2:], pool} {
			want := pool[0]
			if len(eligible) == 1 {
				want = eligible[0]
			}
			// A single admitted worker needs no CPU reading.
			if got := pickHALBAblation(t, p, ClassLight, eligible); got != want || p.Fallbacks() != 0 {
				t.Errorf("single admitted worker: got %s with %d fallbacks, want %s with zero", got.Name, p.Fallbacks(), want.Name)
			}
		}
		p.StartSlowStart(pool[0])
		for i, backend := range pool {
			p.registry.SetCPU(backend.Name, float64(2-i)/4, time.Now())
		}
		if got := pickHALBAblation(t, p, ClassLight, pool); got != pool[2] || p.Fallbacks() != 0 {
			t.Errorf("all workers ramping: got %s with %d fallbacks, want c with zero", got.Name, p.Fallbacks())
		}
	})
}

func TestHALBScoreAllPolicyLockPrecedesSampler(t *testing.T) {
	for _, stage := range []string{"ramp admission", "score tie"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"score_all_workers":true`)))
			now := time.Now()
			signals := make(chan struct{}, 2)
			p.now = func() time.Time {
				signals <- struct{}{}
				return now
			}
			for _, backend := range pool {
				p.registry.SetCPU(backend.Name, 0, now)
			}
			if stage == "ramp admission" {
				p.ramps[pool[2]] = now
			}

			done := make(chan error, 1)
			func() {
				p.sampler.mu.Lock()
				defer p.sampler.mu.Unlock()
				go func() {
					_, err := p.Pick(ClassLight, pool)
					done <- err
				}()
				awaitAdversarial(t, ctx, signals, "admission clock with sampler held")
				if stage == "score tie" {
					awaitAdversarial(t, ctx, signals, "score clock with sampler held")
				}
				if p.mu.TryLock() {
					p.mu.Unlock()
					t.Error("reached the sampler before acquiring the policy mutex")
				}
			}()
			if err := awaitAdversarial(t, ctx, done, "pick after sampler release"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHALBScoreAllConcurrentPicksAndUpdates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"score_all_workers":true`)))
	a, b, c := pool[0], pool[1], pool[2]
	now := time.Now()
	p.now = func() time.Time { return now }
	p.StartSlowStart(c)
	p.registry.SetCPU(a.Name, 0, now)
	p.registry.SetCPU(b.Name, 0, now)
	p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess})
	p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})

	pick := func() {
		if got, err := p.Pick(ClassIO, pool); err != nil || (got != a && got != b) {
			t.Errorf("scored pick = %v, %v, want a tied worker outside slow start", got, err)
		}
	}
	start, done := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	for _, op := range []func(){
		pick,
		pick,
		func() { p.Observe(ClassIO, a, 10*time.Millisecond) },
		func() { p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeSuccess}) },
		func() { p.StartSlowStart(c) },
	} {
		wg.Go(func() {
			<-start
			for range 100 {
				op()
			}
		})
	}
	close(start)
	go func() {
		wg.Wait()
		close(done)
	}()
	awaitAdversarial(t, ctx, done, "concurrent score-all picks and updates")
	if got := p.Fallbacks(); got != 0 {
		t.Errorf("fallbacks = %d, want zero while worker c is excluded", got)
	}
}
