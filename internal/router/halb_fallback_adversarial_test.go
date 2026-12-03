package router

import (
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestHALBAdversarialFallbackCandidateMatrix(t *testing.T) {
	const (
		fresh   = 6 * time.Second
		old     = fresh + time.Nanosecond
		missing = -1
	)
	// OQ-93 (EV-128) replaces CPU omission with fallback over the full pool.
	for _, tc := range []struct {
		name                   string
		first, second, outside time.Duration
		fallback               bool
	}{
		{"both fresh at boundary, outsider stale", fresh, fresh, old, false},
		{"both fresh, outsider missing", fresh - time.Nanosecond, fresh - time.Nanosecond, missing, false},
		{"first old", old, fresh, fresh, true},
		{"second old", fresh, old, fresh, true},
		{"both old, outsider fresh", old, old, fresh, true},
		{"first missing", missing, fresh, fresh, true},
		{"second missing", fresh, missing, fresh, true},
		{"both missing", missing, missing, fresh, true},
		{"first missing, second old", missing, old, fresh, true},
		{"first old, second missing", old, missing, fresh, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, pool := halbFixture(testHALBConfig)
				p2c := NewPowerOfTwoChoices(p.registry, 42)
				a, b := p2c.sampler.draw(pool)
				outside := pool[slices.IndexFunc(pool, func(backend *Backend) bool {
					return backend != a && backend != b
				})]
				defer p.registry.Reserve(a.Name)()
				defer p.registry.Reserve(b.Name)()
				for _, reading := range []struct {
					backend *Backend
					age     time.Duration
					cpu     float64
				}{{a, tc.first, .9}, {b, tc.second, 0}, {outside, tc.outside, 0}} {
					if reading.age != missing {
						p.registry.SetCPU(reading.backend.Name, reading.cpu, time.Now().Add(-reading.age))
					}
				}
				want, count := b, uint64(0)
				if tc.fallback {
					want, count = outside, 1
				}
				if got, err := p.Pick(ClassCPU, pool); got != want || err != nil || p.Fallbacks() != count {
					t.Fatalf("pick = %v, %v, count %d, want %v with count %d", got, err, p.Fallbacks(), want, count)
				}
			})
		})
	}
}

func TestHALBAdversarialFallbackSeedAndLeastRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const seed = 149
		pool := []*Backend{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"}}
		reg := NewRegistry(pool)
		p := NewHALB(reg, seed, testHALBConfig)
		p2c := NewPowerOfTwoChoices(reg, seed)
		lr := NewLeastRequests(reg)
		pb20 := rand.New(rand.NewPCG(seed, seed))
		for i, backend := range pool {
			p.Observe(ClassCPU, backend, time.Duration(i+1)*time.Millisecond)
			p.ObserveOutcome(Outcome{Backend: backend, Kind: OutcomeBackendFailure})
		}
		latencies, outcomes := maps.Clone(p.latencies), maps.Clone(p.errors)
		var count uint64
		for i := range 180 {
			size := i % (len(pool) + 1)
			eligible := slices.Clone(pool[:size])
			if i%2 == 0 {
				slices.Reverse(eligible)
			}
			if size < 2 {
				got, err := p.Pick(ClassCPU, eligible)
				if (size == 0 && (got != nil || err != ErrNoEligible)) ||
					(size == 1 && (got != eligible[0] || err != nil)) || p.Fallbacks() != count {
					t.Fatalf("pick with %d eligible = %v, %v, count %d", size, got, err, p.Fallbacks())
				}
				continue
			}

			// Replay the original ordered PCG pair independently of the shared sampler.
			first, second := pb20.IntN(size), pb20.IntN(size-1)
			if second >= first {
				second++
			}
			a, b := p2c.sampler.draw(eligible)
			if a != eligible[first] || b != eligible[second] {
				t.Fatalf("round %d: P2C drew %v, %v; PB-20 oracle indices = %d, %d", i, a, b, first, second)
			}
			for _, backend := range eligible {
				reg.SetCPU(backend.Name, .95, time.Now())
			}
			want, class := a, ClassCPU
			switch i % 4 {
			case 0:
				class = ClassIO // Equal scores make the candidate order visible.
			case 1:
				want = b
			}
			if class == ClassCPU {
				reg.SetCPU(want.Name, 0, time.Now())
			}
			release := func() {}
			if i%5 < 3 {
				reg.SetCPU(b.Name, .95, time.Now().Add(-7*time.Second))
				if i%2 == 0 {
					release = reg.ReserveUnits(a.Name, 14)
				}
				want, _ = lr.Pick(class, eligible)
				count++
			}
			got, err := p.Pick(class, eligible)
			release()
			if got != want || err != nil || p.Fallbacks() != count {
				t.Fatalf("round %d: pick = %v, %v, count %d, want %v with count %d", i, got, err, p.Fallbacks(), want, count)
			}
		}
		if got, want := p.sampler.rng.Uint64(), pb20.Uint64(); got != want {
			t.Fatalf("HALB RNG stream diverged after mixed choices: next = %d, want %d", got, want)
		}
		if !maps.Equal(latencies, p.latencies) || !maps.Equal(outcomes, p.errors) {
			t.Fatal("Pick changed stored scoring state")
		}
	})
}

func TestHALBAdversarialFallbackCounterConcurrentObservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := []*Backend{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}}
		reg := NewRegistry(pool)
		p := NewHALB(reg, 42, testHALBConfig)
		stale, fresh := pool[:2], pool[2:]
		now := time.Now()
		for _, b := range fresh {
			reg.SetCPU(b.Name, .5, now)
		}
		const goroutines, rounds = 24, 96
		start := make(chan struct{})
		var group sync.WaitGroup
		for range goroutines {
			group.Go(func() {
				<-start
				var previous uint64
				for i := range rounds {
					reg.SetCPU(stale[i%2].Name, .9, now.Add(-7*time.Second))
					reg.SetCPU(fresh[i%2].Name, .1, now)
					p.Observe(ClassCPU, fresh[i%2], time.Millisecond)
					p.ObserveOutcome(Outcome{Backend: fresh[i%2], Kind: OutcomeSuccess})
					for _, eligible := range [][]*Backend{stale, fresh, fresh[:1], nil} {
						got, err := p.Pick(ClassCPU, eligible)
						if len(eligible) == 0 {
							if got != nil || err != ErrNoEligible {
								t.Errorf("empty pick = %v, %v", got, err)
							}
						} else if err != nil || !slices.Contains(eligible, got) {
							t.Errorf("pick = %v, %v for pool %v", got, err, eligible)
						}
					}
					current := p.Fallbacks()
					if current <= previous {
						t.Errorf("fallback count after another stale pick = %d, previous %d", current, previous)
					}
					previous = current
				}
			})
		}
		close(start)
		group.Wait()
		if got := p.Fallbacks(); got != goroutines*rounds {
			t.Errorf("fallback count = %d, want %d", got, goroutines*rounds)
		}
	})
}
