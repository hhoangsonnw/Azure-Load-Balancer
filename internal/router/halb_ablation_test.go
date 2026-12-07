package router

import (
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

var halbAblationClasses = [...]Class{ClassLight, ClassCPU, ClassIO}

func pickHALBAblation(t *testing.T, p *HALB, class Class, pool []*Backend) *Backend {
	t.Helper()
	got, err := p.Pick(class, pool)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestHALBAblationDisabledPreservesSeededControl(t *testing.T) {
	for _, tc := range []struct{ name, fields string }{
		{"absent", ""},
		{"explicit false", `,"fixed_weights":false,"ignore_request_class":false,"score_all_workers":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := loadHALBAblation(t, halbAblationJSON(tc.fields))
				p, pool := halbFixture(cfg)
				var picks strings.Builder
				for i := range 36 {
					class := halbAblationClasses[i%3]
					for j, b := range pool {
						age := time.Duration(0)
						if j == 2 && i%4 == 0 {
							age = 7 * time.Second
						}
						p.registry.SetCPU(b.Name, float64((i+3*j)%11)/11, time.Now().Add(-age))
						p.Observe(class, b, time.Duration((i+5*j)%17+1)*time.Millisecond)
						kind := OutcomeSuccess
						if (i+j)%5 == 0 {
							kind = OutcomeBackendFailure
						}
						p.ObserveOutcome(Outcome{Backend: b, Kind: kind})
					}
					release := p.registry.ReserveUnits(pool[i%3].Name, i%4+1)
					picks.WriteString(pickHALBAblation(t, p, class, pool).Name)
					release()
					time.Sleep(time.Second)
				}
				const wantPicks = "babacaacabcabbabcaccbcbbbbabcabcbbba"
				if got := picks.String(); got != wantPicks {
					t.Fatalf("control picks = %q, want %q", got, wantPicks)
				}

				// Power-of-two signal terms keep the captured score bits portable
				// across architectures with and without fused multiply-add.
				p, pool = halbFixture(cfg)
				p.errors[pool[0]] = halbErrorSample{0.05, time.Now()}
				p.errors[pool[1]] = halbErrorSample{0, time.Now()}
				defer p.registry.ReserveUnits(pool[0].Name, 4)()
				wantBits := [...]uint64{0x3fdccccccccccccd, 0x3fd7333333333333, 0x3fde666666666667}
				for i, class := range halbAblationClasses {
					p.Observe(class, pool[0], 10*time.Millisecond)
					got, _ := p.scoreCandidates(class, pool[0], pool[1], p.pickWeights(class), 0.25, 0.5, true)
					if bits := math.Float64bits(got); bits != wantBits[i] {
						t.Errorf("%s control score bits = %#x, want %#x", class, bits, wantBits[i])
					}
				}
			})
		})
	}
}

func TestHALBFixedWeightsKeepClassLatencyAndCost(t *testing.T) {
	input := strings.Replace(halbAblationJSON(`,"fixed_weights":true`), `"cpu":10,"io":10`, `"cpu":20,"io":40`, 1)
	input = strings.Replace(input, `"cpu":1,"io":1`, `"cpu":4,"io":2`, 1)
	p, pool := halbFixture(loadHALBAblation(t, input))
	a, b := pool[0], pool[1]
	p.registry.SetCPU(a.Name, 0.45, time.Now())
	p.registry.SetCPU(b.Name, 0.90, time.Now())
	p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
	p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})
	for _, tc := range []struct {
		class        Class
		latency, ref float64
		cost         int
		winner       *Backend
	}{{ClassLight, 5, 10, 1, a}, {ClassCPU, 30, 20, 4, b}, {ClassIO, 100, 40, 2, b}} {
		t.Run(string(tc.class), func(t *testing.T) {
			p.Observe(tc.class, a, time.Duration(tc.latency)*time.Millisecond)
			if units := p.config.CostUnits.forClass(tc.class); units != tc.cost {
				t.Fatalf("class cost = %d, want %d", units, tc.cost)
			}
			defer p.registry.ReserveUnits(a.Name, p.config.CostUnits.forClass(tc.class))()
			got, _ := p.scorePair(tc.class, a, b)
			want := (0.85/3)*0.45 + (1.0/3)*tc.latency/(tc.ref+tc.latency) +
				0.25*float64(tc.cost)/float64(4+tc.cost) + (0.40/3)*(20.0/21)
			checkHALBValue(t, "score", got, want)
			if picked := pickHALBAblation(t, p, tc.class, pool[:2]); picked != tc.winner {
				t.Errorf("picked %s, want %s", picked.Name, tc.winner.Name)
			}
		})
	}
}

func TestHALBIgnoreRequestClassSharesLatencyAndPicks(t *testing.T) {
	p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"ignore_request_class":true`)))
	a, b := pool[0], pool[1]
	p.registry.SetCPU(a.Name, 0.2, time.Now())
	p.registry.SetCPU(b.Name, 0.2, time.Now())
	p.Observe(ClassLight, a, 5*time.Millisecond)
	p.Observe(ClassCPU, a, 45*time.Millisecond) // Shared EWMA is 13 ms.
	p.Observe(ClassIO, b, 14*time.Millisecond)
	for _, class := range halbAblationClasses {
		t.Run(string(class), func(t *testing.T) {
			got, _ := p.scorePair(class, a, b)
			checkHALBValue(t, "shared latency score", got, (0.85/3)*0.2+(1.0/3)*(13.0/23))
			if got := pickHALBAblation(t, p, class, pool[:2]); got != a {
				t.Errorf("picked %s, want %s", got.Name, a.Name)
			}
		})
	}
	// The shared profile favors b here, while light and I/O profiles favor a.
	p.registry.SetCPU(a.Name, 0.45, time.Now())
	p.Observe(ClassIO, b, 100*time.Millisecond)
	for _, class := range halbAblationClasses {
		if got := pickHALBAblation(t, p, class, pool[:2]); got != b {
			t.Errorf("picked %s for %s, want %s", got.Name, class, b.Name)
		}
	}
}

func TestHALBScoreAllWorkersSelection(t *testing.T) {
	const picks = 3000
	cfg := loadHALBAblation(t, halbAblationJSON(`,"score_all_workers":true`))
	t.Run("global minimum versus two choices", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, pool := halbFixture(cfg)
			control := NewHALB(p.registry, 42, testHALBConfig)
			for i, b := range pool {
				p.registry.SetCPU(b.Name, float64(i)/4, time.Now())
			}
			var best int
			for range picks {
				if got := pickHALBAblation(t, p, ClassLight, pool); got != pool[0] {
					t.Fatalf("score all picked %s, want %s", got.Name, pool[0].Name)
				}
				switch got := pickHALBAblation(t, control, ClassLight, pool); got {
				case pool[0]:
					best++
				case pool[1]:
				default:
					t.Fatalf("two choices picked worst worker %s", got.Name)
				}
			}
			if best < 1900 || best > 2100 {
				t.Errorf("two choices picked best %d/%d times, want about 2/3", best, picks)
			}
		})
	})
	t.Run("seeded ties including concurrent picks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, pool := halbFixture(cfg)
			replay := NewHALB(p.registry, 42, cfg)
			p.registry.SetCPU(pool[0].Name, 0.2, time.Now())
			p.registry.SetCPU(pool[1].Name, 0.8, time.Now())
			p.registry.SetCPU(pool[2].Name, 0.2, time.Now())
			var first int
			for range picks {
				got := pickHALBAblation(t, p, ClassIO, pool)
				if again := pickHALBAblation(t, replay, ClassIO, pool); got != again || got == pool[1] {
					t.Fatalf("got %s and replay %s, want identical tied picks", got.Name, again.Name)
				}
				if got == pool[0] {
					first++
				}
			}
			if first < 1400 || first > 1600 {
				t.Errorf("first worker won %d/%d ties, want about half", first, picks)
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					for range 100 {
						if got, err := p.Pick(ClassIO, pool); err != nil || (got != pool[0] && got != pool[2]) {
							t.Errorf("concurrent pick = %v, %v, want a tied worker", got, err)
						}
					}
				})
			}
			wg.Wait()

			p.registry.SetCPU(pool[1].Name, 0.2, time.Now())
			wins := make(map[*Backend]int)
			for range picks {
				wins[pickHALBAblation(t, p, ClassIO, pool)]++
			}
			for _, b := range pool {
				if wins[b] < 900 || wins[b] > 1100 {
					t.Errorf("%s won %d/%d three-way ties, want about 1/3", b.Name, wins[b], picks)
				}
			}
		})
	})
	for _, tc := range []struct {
		name     string
		age      time.Duration
		fallback bool
	}{{"six seconds is fresh", 6 * time.Second, false}, {"stale CPU", 6*time.Second + time.Nanosecond, true}, {"missing CPU", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, pool := halbFixture(cfg)
				defer p.registry.Reserve(pool[0].Name)()
				defer p.registry.Reserve(pool[1].Name)()
				p.registry.SetCPU(pool[0].Name, 0.1, time.Now())
				p.registry.SetCPU(pool[1].Name, 0.3, time.Now())
				if tc.age != 0 {
					p.registry.SetCPU(pool[2].Name, 0.9, time.Now().Add(-tc.age))
				}
				want, fallbacks := pool[0], uint64(0)
				if tc.fallback {
					want, fallbacks = pool[2], 1
					control := NewHALB(p.registry, 42, testHALBConfig)
					for _, picker := range []*HALB{control, p} {
						if got := pickHALBAblation(t, picker, ClassLight, pool[2:]); got != want || picker.Fallbacks() != 0 {
							t.Fatalf("single worker with score_all_workers=%t: picked %s with %d fallbacks, want %s with zero", picker.config.ScoreAllWorkers, got.Name, picker.Fallbacks(), want.Name)
						}
					}
				}
				if got := pickHALBAblation(t, p, ClassLight, pool); got != want || p.Fallbacks() != fallbacks {
					t.Fatalf("picked %s with %d fallbacks, want %s with %d", got.Name, p.Fallbacks(), want.Name, fallbacks)
				}
			})
		})
	}
}

func TestHALBScoreAllWorkersRespectsSlowStartAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"score_all_workers":true`)))
		p.StartSlowStart(pool[2])
		p.registry.SetCPU(pool[0].Name, 0.9, time.Now())
		p.registry.SetCPU(pool[1].Name, 0.6, time.Now())
		for range 20 {
			if got := pickHALBAblation(t, p, ClassLight, pool); got != pool[1] || p.Fallbacks() != 0 {
				t.Fatalf("ramping worker lacks CPU: picked %s with %d fallbacks, want %s with zero", got.Name, p.Fallbacks(), pool[1].Name)
			}
		}
		p.registry.SetCPU(pool[2].Name, 0.0, time.Now())
		if got := pickHALBAblation(t, p, ClassLight, pool); got != pool[1] {
			t.Fatalf("ramping worker has best CPU: picked %s, want %s", got.Name, pool[1].Name)
		}
		time.Sleep(time.Duration(p.config.SlowStartMS) * time.Millisecond)
		for i, b := range pool {
			p.registry.SetCPU(b.Name, float64(2-i)/4, time.Now())
		}
		for range 20 {
			if got := pickHALBAblation(t, p, ClassLight, pool); got != pool[2] || p.Fallbacks() != 0 {
				t.Fatalf("ramp complete: picked %s with %d fallbacks, want %s with zero", got.Name, p.Fallbacks(), pool[2].Name)
			}
		}
	})
}

func TestHALBScoreAllWorkersDegradesOnlyWithCompleteErrorEstimates(t *testing.T) {
	for i, name := range []string{"first", "second", "third"} {
		t.Run(name, func(t *testing.T) {
			p, pool := halbFixture(loadHALBAblation(t, halbAblationJSON(`,"score_all_workers":true`)))
			// Rotate which worker needs the multiplier to lose.
			a, b, c := pool[i], pool[(i+1)%3], pool[(i+2)%3]
			now := time.Now()
			p.registry.SetCPU(a.Name, 0, now)
			p.registry.SetCPU(b.Name, 0.17, now)
			p.registry.SetCPU(c.Name, 0.75, now)
			p.errors[a] = halbErrorSample{0.20, now}
			p.errors[b] = halbErrorSample{0, now}
			p.errors[c] = halbErrorSample{0, now}
			if got := pickHALBAblation(t, p, ClassCPU, pool); got != a {
				t.Fatalf("normal mode picked %s, want %s", got.Name, a.Name)
			}
			p.degraded = true
			if got := pickHALBAblation(t, p, ClassCPU, pool); got != b {
				t.Fatalf("degraded mode picked %s, want %s", got.Name, b.Name)
			}
			delete(p.errors, c)
			p.registry.SetCPU(b.Name, 0.10, now)
			if got := pickHALBAblation(t, p, ClassCPU, pool); got != a {
				t.Fatalf("degraded mode with missing estimate picked %s, want %s", got.Name, a.Name)
			}
		})
	}
}

func TestHALBAblationsErrorAwarenessOffDoesNotRescale(t *testing.T) {
	for _, key := range halbAblationSwitches[:2] {
		t.Run(key, func(t *testing.T) {
			input := halbAblationJSON(`,"` + key + `":true,"error_awareness":false`)
			p, pool := halbFixture(loadHALBAblation(t, input))
			a, b := pool[0], pool[1]
			p.ObserveOutcome(Outcome{Backend: a, Kind: OutcomeBackendFailure})
			p.ObserveOutcome(Outcome{Backend: b, Kind: OutcomeSuccess})
			p.registry.SetCPU(a.Name, 0.45, time.Now())
			p.Observe(ClassIO, a, 30*time.Millisecond)
			defer p.registry.ReserveUnits(a.Name, 2)()
			got, _ := p.scorePair(ClassIO, a, b)
			checkHALBValue(t, "score without error term", got, (0.85/3)*0.45+(1.0/3)*0.75+0.25/3)
			if w := p.weights(ClassIO); w.error != 0 {
				t.Errorf("error weight = %v, want zero", w.error)
			}
		})
	}
}
