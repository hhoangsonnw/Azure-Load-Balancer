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
		var callbacks atomic.Int32
		firstBlocked, releaseFirst := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseFirst) })
		defer release()
		checker.OnRecovery(func(backend *router.Backend) {
			if callbacks.Add(1) == 1 {
				// Suspend the first callback at entry, before it registers the ramp.
				close(firstBlocked)
				<-releaseFirst
			}
			policy.StartSlowStart(backend)
		})
		startChecker(t, checker)
		synctest.Wait()
		advance(probeInterval)
		pick := func() *router.Backend {
			t.Helper()
			got, err := policy.Pick(router.ClassLight, reg.Eligible())
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		if got := pick(); got != a || callbacks.Load() != 0 {
			t.Fatalf("startup picked %s, callbacks = %d, want a and no callback", got.Name, callbacks.Load())
		}
		recoverA := func() {
			ready.Store(false)
			advance(failureThreshold * probeInterval)
			assertStatus(t, checker, reg, a.Name, Unhealthy, time.Now())
			ready.Store(true)
			advance(successThreshold * probeInterval)
		}
		recoverA()
		select {
		case <-firstBlocked:
		default:
			t.Fatal("first recovery callback did not enter")
		}
		if got := pick(); got != b {
			t.Errorf("before recovery callback registered the zero ramp, Pick chose %s at full weight, want b", got.Name)
		}
		if !slices.Contains(reg.Eligible(), a) {
			// The callback gates eligibility publication, so release it before probing again.
			release()
			synctest.Wait()
			assertStatus(t, checker, reg, a.Name, Recovering, time.Now())
			if got := pick(); got != b {
				t.Errorf("pick after the gated callback = %s, want b", got.Name)
			}
			return
		}

		recoverA()
		assertStatus(t, checker, reg, a.Name, Recovering, time.Now())
		if got := pick(); got != b || callbacks.Load() != 2 {
			t.Fatalf("second recovery picked %s, callbacks = %d, want b and two callbacks", got.Name, callbacks.Load())
		}
		advance(recoveryWindow)
		release()
		synctest.Wait()
		if got := pick(); got != a {
			t.Errorf("first recovery callback ran last and restarted the expired second ramp, picked %s, want a", got.Name)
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
			checker.Status(backend.Name)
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
			checker.Status(backend.Name)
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
