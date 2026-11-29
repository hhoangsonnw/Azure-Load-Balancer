package router

import (
	"math/rand/v2"
	"testing"
)

func TestP2C(t *testing.T) {
	a, b, c, d := &Backend{Name: "a"}, &Backend{Name: "b"}, &Backend{Name: "c"}, &Backend{Name: "d"}
	pool := []*Backend{a, b, c, d}
	reg := NewRegistry(pool)
	const seed = 1

	t.Run("pool size and fewer active", func(t *testing.T) {
		p := NewPowerOfTwoChoices(reg, seed)
		if got, err := p.Pick(ClassIO, nil); got != nil || err != ErrNoEligible {
			t.Fatalf("empty pick = %v, %v, want nil, ErrNoEligible", got, err)
		}
		assertPolicyPick(t, p, []*Backend{b}, b)
		releaseA := reg.Reserve(a.Name)
		for range 30 {
			assertPolicyPick(t, p, pool[:2], b)
		}
		releaseA()
		defer reg.Reserve(b.Name)()
		for range 30 {
			assertPolicyPick(t, p, pool[:2], a)
		}
	})

	t.Run("distinct uniform pairs and tie to first", func(t *testing.T) {
		tied := NewPowerOfTwoChoices(reg, seed)
		penalized := NewPowerOfTwoChoices(reg, seed)
		rng := rand.New(rand.NewPCG(seed, seed))
		counts := make(map[[2]*Backend]int)
		// Equal loads reveal the first draw. On the same RNG sequence,
		// giving that backend extra work reveals the second draw.
		const draws = 12000
		for range draws {
			first, err := tied.Pick(ClassCPU, pool)
			if err != nil {
				t.Fatal(err)
			}
			if want := pool[rng.IntN(len(pool))]; first != want {
				t.Fatalf("equal loads picked %s, want first draw %s", first.Name, want.Name)
			}
			rng.IntN(len(pool) - 1)
			release := reg.Reserve(first.Name)
			second, err := penalized.Pick(ClassIO, pool)
			release()
			if err != nil || second == first {
				t.Fatalf("first = %v, second = %v, error = %v, want two distinct picks", first, second, err)
			}
			counts[[2]*Backend{first, second}]++
		}
		want := draws / (len(pool) * (len(pool) - 1))
		for _, first := range pool {
			for _, second := range pool {
				if first == second {
					continue
				}
				if got := counts[[2]*Backend{first, second}]; got < want-want/10 || got > want+want/10 {
					t.Errorf("pair %s,%s sampled %d times, want within 10%% of %d", first.Name, second.Name, got, want)
				}
			}
		}
	})

	t.Run("seed and concurrency", func(t *testing.T) {
		first := NewPowerOfTwoChoices(reg, seed)
		same := NewPowerOfTwoChoices(reg, seed)
		different := NewPowerOfTwoChoices(reg, seed+1)
		counts := make([]int, len(pool))
		differs := false
		for range 200 {
			pick, err := first.Pick(ClassLight, pool)
			if err != nil {
				t.Fatal(err)
			}
			assertPolicyPick(t, same, pool, pick)
			other, err := different.Pick(ClassLight, pool)
			if err != nil {
				t.Fatal(err)
			}
			differs = differs || pick != other
			for i, backend := range pool {
				if backend == pick {
					counts[i]++
				}
			}
		}
		if !differs {
			t.Fatal("different seed gave the same sequence")
		}
		assertConcurrentPicks(t, NewPowerOfTwoChoices(reg, seed), pool, counts)
	})
}
