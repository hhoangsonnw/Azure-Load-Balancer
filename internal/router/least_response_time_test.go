package router

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLRT(t *testing.T) {
	cfg, err := LoadConfig(strings.NewReader(routerConfig))
	if err != nil {
		t.Fatal(err)
	}
	pool := cfg.Backends
	a, b, c := pool[0], pool[1], pool[2]

	t.Run("EWMA", func(t *testing.T) {
		for _, tt := range []struct {
			name  string
			alpha float64
			want  [3]time.Duration
		}{
			{"default", cfg.LRTEWMAAlpha, [3]time.Duration{100, 120, 116}},
			{"configured", 0.5, [3]time.Duration{100, 150, 125}},
			{"upper bound", 1, [3]time.Duration{100, 200, 100}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				reg := NewRegistry(pool)
				p := NewLeastResponseTime(reg, tt.alpha)
				for i, sample := range []time.Duration{100, 200, 100} {
					p.Observe(ClassIO, a, sample*time.Millisecond)
					want := tt.want[i] * time.Millisecond
					if got := p.averages[latencyKey{ClassIO, a}]; got != float64(want) {
						t.Fatalf("sample %d average = %g ns, want %v", i, got, want)
					}
				}
				p.Observe(ClassIO, b, 150*time.Millisecond)
				defer reg.Reserve(a.Name)()
				assertPolicyPick(t, p, pool[:2], a)
			})
		}
	})

	t.Run("class and active count", func(t *testing.T) {
		reg := NewRegistry(pool)
		p := NewLeastResponseTime(reg, cfg.LRTEWMAAlpha)
		p.Observe(ClassIO, a, 0)
		releaseB := reg.Reserve(b.Name)
		defer releaseB()
		assertPolicyPick(t, p, pool, c)
		assertPolicyPick(t, p, pool[:2], b)
		p.Observe(ClassIO, b, 0)
		assertPolicyPick(t, p, pool[:2], a)
		p.Observe(ClassCPU, a, 2*time.Millisecond)
		p.Observe(ClassCPU, b, time.Millisecond)
		if got, err := p.Pick(ClassCPU, pool[:2]); got != b || err != nil {
			t.Fatalf("CPU pick = %v, %v, want %s", got, err, b.Name)
		}
		assertPolicyPick(t, p, pool[:2], a)
	})

	t.Run("rotation in configured order", func(t *testing.T) {
		p := NewLeastResponseTime(NewRegistry(pool), cfg.LRTEWMAAlpha)
		reverse := []*Backend{c, b, a}
		for _, sampled := range []bool{false, true} {
			if sampled {
				for _, backend := range pool {
					p.Observe(ClassIO, backend, time.Millisecond)
				}
			}
			for range 2 {
				for _, want := range pool {
					if _, err := p.Pick(ClassLight, pool[:1]); err != nil {
						t.Fatal(err)
					}
					assertPolicyPick(t, p, reverse, want)
				}
			}
		}
	})

	t.Run("eligibility and empty", func(t *testing.T) {
		reg := NewRegistry(pool)
		p := NewLeastResponseTime(reg, cfg.LRTEWMAAlpha)
		p.Observe(ClassIO, a, 20*time.Millisecond)
		p.Observe(ClassIO, b, 10*time.Millisecond)
		setEligible(t, reg, a, true)
		setEligible(t, reg, b, true)
		assertPolicyPick(t, p, reg.Eligible(), b)
		setEligible(t, reg, a, false)
		assertPolicyPick(t, p, reg.Eligible(), b)
		setEligible(t, reg, a, true)
		assertPolicyPick(t, p, reg.Eligible(), b)
		setEligible(t, reg, a, false)
		setEligible(t, reg, b, false)
		if got, err := p.Pick(ClassIO, reg.Eligible()); got != nil || err != ErrNoEligible {
			t.Fatalf("empty pick = %v, %v, want nil, ErrNoEligible", got, err)
		}
		setEligible(t, reg, a, true)
		setEligible(t, reg, b, true)
		assertPolicyPick(t, p, reg.Eligible(), b)
	})

	t.Run("concurrent samples and picks", func(t *testing.T) {
		p := NewLeastResponseTime(NewRegistry(pool), cfg.LRTEWMAAlpha)
		var workers sync.WaitGroup
		for i, backend := range pool {
			p.Observe(ClassIO, backend, time.Duration(i+1)*time.Millisecond)
			workers.Go(func() {
				for range 100 {
					p.Observe(ClassIO, backend, time.Duration(i+1)*time.Millisecond)
				}
			})
		}
		for range 3 {
			workers.Go(func() {
				for range 100 {
					if got, err := p.Pick(ClassIO, pool); got != a || err != nil {
						t.Errorf("pick = %v, %v, want %s", got, err, a.Name)
						return
					}
				}
			})
		}
		workers.Wait()
	})
}
