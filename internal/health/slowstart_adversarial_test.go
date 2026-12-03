package health

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func TestAdversarialReadinessPublishesBeforeRamp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testBackend("a"), testBackend("b")
		pool := []*router.Backend{a, b}
		reg := router.NewRegistry(pool)
		policy := router.NewHALB(reg, 42, router.HALBConfig{})
		defer reg.Reserve(b.Name)()
		var ready atomic.Bool
		ready.Store(true)
		checker := NewChecker(pool, reg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == a.Name && !ready.Load() {
				return response(http.StatusServiceUnavailable), nil
			}
			return response(http.StatusOK), nil
		}))
		var callbacks, early atomic.Int32
		checker.OnRecovery(func(backend *router.Backend) {
			callbacks.Add(1)
			// The ramp must exist before the worker is published as eligible.
			if slices.Contains(reg.Eligible(), backend) {
				early.Add(1)
			}
			policy.StartSlowStart(backend)
		})
		startChecker(t, checker)
		synctest.Wait()
		advance(probeInterval)
		for range 3 {
			ready.Store(false)
			advance(failureThreshold * probeInterval)
			assertStatus(t, checker, reg, a.Name, Unhealthy, time.Now())
			ready.Store(true)
			advance(successThreshold * probeInterval)
			assertStatus(t, checker, reg, a.Name, Recovering, time.Now())
			// Every pick right after the join sees the ramp at zero, so a never wins over b.
			for range 20 {
				got, err := policy.Pick(router.ClassLight, reg.Eligible())
				if err != nil || got != b {
					t.Fatalf("pick after recovery = %v, %v; want b while a ramps", got, err)
				}
			}
			advance(recoveryWindow)
		}
		if callbacks.Load() != 3 || early.Load() != 0 {
			t.Fatalf("callbacks = %d, published before the callback = %d; want 3 and 0", callbacks.Load(), early.Load())
		}
	})
}

func TestAdversarialRecoveryObserverLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testBackend("a"), testBackend("b")
		pool := []*router.Backend{a, b}
		reg := router.NewRegistry(pool)
		var unready atomic.Pointer[router.Backend]
		checker := NewChecker(pool, reg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if backend := unready.Load(); backend != nil && req.URL.Host == backend.Name {
				return response(http.StatusServiceUnavailable), nil
			}
			return response(http.StatusOK), nil
		}))
		startChecker(t, checker)
		synctest.Wait()
		var mu sync.Mutex
		var notifications []string
		observe := func(backend *router.Backend) {
			mu.Lock()
			defer mu.Unlock()
			notifications = append(notifications, backend.Name)
		}
		checkEvents := func(want ...string) {
			t.Helper()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(notifications, want) {
				t.Fatalf("notifications = %v, want %v", notifications, want)
			}
		}
		bounce := func(backend *router.Backend) {
			unready.Store(backend)
			advance(failureThreshold * probeInterval)
			assertStatus(t, checker, reg, backend.Name, Unhealthy, time.Now())
			unready.Store(nil)
			advance(successThreshold * probeInterval)
			assertStatus(t, checker, reg, backend.Name, Recovering, time.Now())
		}
		checker.OnRecovery(observe)
		advance(probeInterval)
		checkEvents()
		bounce(a)
		bounce(b)
		advance(recoveryWindow)
		checkEvents("a", "b")
		checker.OnRecovery(nil)
		bounce(a)
		checkEvents("a", "b")
		checker.OnRecovery(observe)
		bounce(a)
		checkEvents("a", "b", "a")
	})
}

func TestAdversarialRecoveryDuringHALBTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testBackend("a"), testBackend("b")
		pool := []*router.Backend{a, b}
		reg := router.NewRegistry(pool)
		policy := router.NewHALB(reg, 42, router.HALBConfig{ErrorAwareness: true, CapacityUnits: 1})
		var probes atomic.Int32
		checker := NewChecker(pool, reg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == a.Name {
				switch probes.Add(1) {
				case 3, 4, 7, 8:
					return response(http.StatusServiceUnavailable), nil
				}
			}
			reg.SetCPU(req.URL.Host, .5, time.Now())
			return response(http.StatusOK), nil
		}))
		var callbacks atomic.Int32
		observe := func(backend *router.Backend) {
			policy.StartSlowStart(backend)
			callbacks.Add(1)
		}
		checker.OnRecovery(observe)
		cancel, done := startChecker(t, checker)
		advance(probeInterval)

		var traffic sync.WaitGroup
		for _, work := range []func(){
			func() {
				eligible := reg.Eligible()
				got, err := policy.Pick(router.ClassLight, eligible)
				if err != nil || !slices.Contains(eligible, got) {
					t.Errorf("Pick = %v, %v for eligible %v", got, err, eligible)
				}
			},
			func() { policy.Observe(router.ClassLight, a, time.Millisecond) },
			func() { policy.ObserveOutcome(router.Outcome{Backend: a, Kind: router.OutcomeBackendFailure}) },
			func() { policy.StartSlowStart(a) },
			func() { checker.OnRecovery(observe) },
		} {
			traffic.Go(func() {
				for range 8 {
					time.Sleep(probeInterval)
					for range 64 {
						work()
					}
				}
			})
		}
		traffic.Wait()
		synctest.Wait()
		cancel()
		<-done
		if got := callbacks.Load(); got != 2 {
			t.Fatalf("concurrent recovery callbacks = %d, want 2", got)
		}
	})
}

func TestAdversarialUnrecoveredCallbackPanicTerminatesProcess(t *testing.T) {
	const child, marker = "PB22_CHECKER_PANIC_CHILD", "PB-22 recovery callback panic"
	if os.Getenv(child) == "1" {
		synctest.Test(t, func(t *testing.T) {
			backend := testBackend("worker")
			pool := []*router.Backend{backend}
			checker := NewChecker(pool, router.NewRegistry(pool), nil)
			checker.OnRecovery(func(*router.Backend) { panic(marker) })
			status := checker.backends[backend.Name]
			for _, success := range []bool{true, true, false, false, true, true} {
				checker.record(t.Context(), status, success, time.Now())
			}
			synctest.Wait()
		})
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), recoveryWindow)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAdversarialUnrecoveredCallbackPanicTerminatesProcess$")
	cmd.Env = append(os.Environ(), child+"=1")
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "panic: "+marker) {
		t.Fatalf("callback panic subprocess = %v, output %s; want documented process termination", err, output)
	}
}
