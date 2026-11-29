package router

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"testing"
)

func TestSmoothWRR(t *testing.T) {
	a, b, c := &Backend{Weight: 5}, &Backend{Weight: 1}, &Backend{Weight: 1}
	pool := []*Backend{a, b, c}

	t.Run("order and full cycles", func(t *testing.T) {
		policy := new(SmoothWRR)
		order := []*Backend{a, a, b, a, c, a, a}
		for cycle := range 5 {
			counts := make(map[*Backend]int)
			for i, want := range order {
				got, err := policy.Pick(ClassLight, pool)
				if err != nil || (cycle == 0 && got != want) {
					t.Fatalf("cycle %d pick %d = %p, %v, want %p", cycle, i, got, err, want)
				}
				counts[got]++
			}
			for _, backend := range pool {
				if counts[backend] != backend.Weight {
					t.Errorf("cycle %d picked backend %p %d times, want %d", cycle, backend, counts[backend], backend.Weight)
				}
			}
		}
	})
	t.Run("default weights", func(t *testing.T) {
		policy := new(SmoothWRR)
		defaults := []*Backend{{}, {}, {}}
		for range 3 {
			for _, want := range defaults {
				assertPolicyPick(t, policy, defaults, want)
			}
		}
	})
	t.Run("changing eligibility", func(t *testing.T) {
		policy := new(SmoothWRR)
		assertPolicyPick(t, policy, pool, a)
		assertPolicyPick(t, policy, []*Backend{a, c}, a)
		assertPolicyPick(t, policy, pool, a)
		assertPolicyPick(t, policy, pool, a)
		if got, err := policy.Pick(ClassCPU, nil); got != nil || !errors.Is(err, ErrNoEligible) {
			t.Fatalf("empty pick = %v, %v, want nil, ErrNoEligible", got, err)
		}
		assertPolicyPick(t, policy, pool, a)
		assertPolicyPick(t, policy, pool, a)
		assertPolicyPick(t, policy, []*Backend{c, b, a}, c)
	})
	t.Run("large scores", func(t *testing.T) {
		policy := new(SmoothWRR)
		quarter := math.MaxInt / 4
		a, b, c := &Backend{Weight: quarter}, &Backend{Weight: quarter}, &Backend{Weight: math.MaxInt - 2*quarter}
		pool := []*Backend{a, b, c}
		assertPolicyPick(t, policy, pool, c)
		assertPolicyPick(t, policy, pool, a)
		assertPolicyPick(t, policy, []*Backend{b, c}, c)
		assertPolicyPick(t, policy, []*Backend{a, c}, c)

		// The third pick's score for heavy exceeds MaxInt before subtraction.
		heavy := &Backend{Weight: 3 * quarter}
		pair := []*Backend{a, heavy}
		for _, want := range []*Backend{heavy, a, heavy} {
			assertPolicyPick(t, policy, pair, want)
		}
	})
	t.Run("concurrent", func(t *testing.T) {
		assertConcurrentPicks(t, new(SmoothWRR), pool, []int{100, 20, 20})
	})
}

func TestSmoothWRRRestoredEligibility(t *testing.T) {
	a, b, c := &Backend{Weight: 5}, &Backend{Weight: 1}, &Backend{Weight: 1}
	ab, ac := []*Backend{a, b}, []*Backend{a, c}
	policy := new(SmoothWRR)
	for range 4 {
		for _, eligible := range [][]*Backend{ab, ab, ac} {
			if _, err := policy.Pick(ClassLight, eligible); err != nil {
				t.Fatal(err)
			}
		}
	}

	pool := []*Backend{a, b, c}
	counts := make(map[*Backend]int)
	for range 7 {
		got, err := policy.Pick(ClassLight, pool)
		if err != nil {
			t.Fatal(err)
		}
		counts[got]++
	}
	if got, want := [3]int{counts[a], counts[b], counts[c]}, [3]int{5, 1, 1}; got != want {
		t.Fatalf("restored cycle counts = %v, want %v", got, want)
	}
}

func TestSmoothWRRCyclesAfterEligibilityChurn(t *testing.T) {
	a, b, c, d := &Backend{Weight: 5}, &Backend{Weight: 3}, &Backend{Weight: 2}, &Backend{Weight: 1}
	pools := [][]*Backend{{a, b}, {b, c}, {a, b, c, d}, {c, d}, {d}, {a, c, d}, {a, b, c}}
	policy := new(SmoothWRR)
	for round := range 32 {
		for step, eligible := range pools {
			total := 0
			for _, backend := range eligible {
				total += backend.Weight
			}
			counts := make(map[*Backend]int)
			for range total {
				got, err := policy.Pick(ClassLight, eligible)
				if err != nil {
					t.Fatalf("round %d step %d: %v", round, step, err)
				}
				counts[got]++
			}
			for i, backend := range eligible {
				if got, want := counts[backend], backend.Weight; got != want {
					t.Fatalf("round %d step %d backend %d picked %d times, want %d", round, step, i, got, want)
				}
			}
			// Leave the current cycle partway through before the next change.
			for range 1 + round%total {
				if _, err := policy.Pick(ClassLight, eligible); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestLeastRequests(t *testing.T) {
	a, b, c := &Backend{Name: "a"}, &Backend{Name: "b"}, &Backend{Name: "c"}
	pool := []*Backend{a, b, c}

	t.Run("fewest and subset ties", func(t *testing.T) {
		registry := NewRegistry(pool)
		policy := NewLeastRequests(registry)
		defer registry.Reserve(b.Name)()
		defer registry.Reserve(a.Name)()
		defer registry.Reserve(a.Name)()
		assertPolicyPick(t, policy, pool, c)
		defer registry.Reserve(c.Name)()
		for _, want := range []*Backend{b, c, b, c} {
			assertPolicyPick(t, policy, pool, want)
		}
	})
	t.Run("all tied in configured order", func(t *testing.T) {
		policy := NewLeastRequests(NewRegistry(pool))
		reversed := []*Backend{c, b, a}
		for range 3 {
			for _, want := range pool {
				assertPolicyPick(t, policy, reversed, want)
			}
		}
	})
	t.Run("changing eligibility", func(t *testing.T) {
		policy := NewLeastRequests(NewRegistry(pool))
		assertPolicyPick(t, policy, pool, a)
		assertPolicyPick(t, policy, pool, b)
		if got, err := policy.Pick(ClassCPU, nil); got != nil || !errors.Is(err, ErrNoEligible) {
			t.Fatalf("empty pick = %v, %v, want nil, ErrNoEligible", got, err)
		}
		assertPolicyPick(t, policy, []*Backend{a, c}, c)
		assertPolicyPick(t, policy, []*Backend{a, b}, a)
		assertPolicyPick(t, policy, []*Backend{b, c}, b)
		assertPolicyPick(t, policy, []*Backend{a, c}, c)
	})
	t.Run("concurrent", func(t *testing.T) {
		assertConcurrentPicks(t, NewLeastRequests(NewRegistry(pool)), pool, []int{20, 20, 20})
	})
}

func TestLeastRequestsProxy(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	busy := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/light" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	free := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	cfg := proxyTestConfig(t, busy.URL, free.URL)
	registry := NewRegistry(cfg.Backends)
	for _, backend := range cfg.Backends {
		setEligible(t, registry, backend, true)
	}
	proxy := startActiveWorkServer(t, NewProxy(cfg, registry, NewLeastRequests(registry)))

	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	blockedDone := make(chan error, 1)
	go func() {
		resp, err := getActiveWorkResponse(ctx, proxy, "/light")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				err = fmt.Errorf("status = %d, want %d from busy backend", resp.StatusCode, http.StatusNoContent)
			}
		}
		blockedDone <- err
	}()

	awaitActiveWorkSignal(t, ctx, entered, "busy backend to receive the request")
	checkActiveWork(t, registry, cfg.Backends[0].Name, 1)
	for range 2 {
		resp, err := getActiveWorkResponse(ctx, proxy, "/cpu")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("status = %d, want %d from free backend", resp.StatusCode, http.StatusAccepted)
		}
		waitForActiveWork(t, ctx, registry, cfg.Backends[1].Name, 0)
	}
	checkActiveWork(t, registry, cfg.Backends[0].Name, 1)
	unblock()
	select {
	case err := <-blockedDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func assertPolicyPick(t *testing.T, policy Policy, pool []*Backend, want *Backend) {
	t.Helper()
	if got, err := policy.Pick(ClassIO, pool); got != want || err != nil {
		t.Fatalf("pick = %p, %v, want %p", got, err, want)
	}
}

func assertConcurrentPicks(t *testing.T, policy Policy, pool []*Backend, want []int) {
	t.Helper()
	total := 0
	for _, count := range want {
		total += count
	}
	picks := make(chan *Backend, total)
	var workers sync.WaitGroup
	for range total {
		workers.Go(func() {
			backend, err := policy.Pick(ClassCPU, pool)
			if err != nil {
				t.Errorf("pick: %v", err)
				return
			}
			picks <- backend
		})
	}
	workers.Wait()
	close(picks)
	counts := make(map[*Backend]int)
	for backend := range picks {
		counts[backend]++
	}
	for i, backend := range pool {
		if counts[backend] != want[i] {
			t.Errorf("backend %d picked %d times, want %d", i, counts[backend], want[i])
		}
	}
}
