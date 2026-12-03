package health

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type firstEligible struct{}

func (firstEligible) Pick(_ router.Class, eligible []*router.Backend) (*router.Backend, error) {
	return eligible[0], nil
}

func testBackend(name string) *router.Backend {
	return &router.Backend{Name: name, URL: &url.URL{Scheme: "http", Host: name, Path: "/"}}
}

func response(code int) *http.Response {
	return &http.Response{StatusCode: code, Body: http.NoBody}
}

func startChecker(t *testing.T, checker *Checker) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		checker.Run(ctx)
	}()
	return cancel, done
}

func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func assertStatus(t *testing.T, checker *Checker, reg *router.Registry, name string, want State, wantSince time.Time) {
	t.Helper()
	got, since, ok := checker.Status(name)
	if !ok || got != want || !since.Equal(wantSince) {
		t.Fatalf("at %v: Status(%q) = (%q, %v, %t), want (%q, %v, true)", time.Now(), name, got, since, ok, want, wantSince)
	}
	eligible := slices.ContainsFunc(reg.Eligible(), func(b *router.Backend) bool { return b.Name == name })
	if wantEligible := want != Unhealthy; eligible != wantEligible {
		t.Fatalf("eligible(%q) = %t in state %q, want %t", name, eligible, want, wantEligible)
	}
}

func assertChoice(t *testing.T, reg *router.Registry, want *router.Backend) {
	t.Helper()
	routes := router.Routes{"/work": router.ClassLight}
	got, _, err := router.Choose(reg, routes, firstEligible{}, "/work")
	if want == nil {
		if got != nil || !errors.Is(err, router.ErrNoEligible) {
			t.Fatalf("Choose = (%v, %v), want (nil, ErrNoEligible)", got, err)
		}
	} else if got != want || err != nil {
		t.Fatalf("Choose = (%v, %v), want (%v, nil)", got, err, want)
	}
}

func TestStateTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := testBackend("worker")
		backends := []*router.Backend{backend}
		reg := router.NewRegistry(backends)
		start := time.Now()
		// The worker returns 200 except at the scripted failure times.
		failureSeconds := []int{2, 6, 12, 16, 18, 24, 52, 56, 60, 62}
		checker := NewChecker(backends, reg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.String() != "http://worker/readyz" {
				t.Errorf("probe = %s %s, want GET http://worker/readyz", req.Method, req.URL)
			}
			elapsedSeconds := int(time.Since(start) / time.Second)
			if slices.Contains(failureSeconds, elapsedSeconds) {
				return response(http.StatusServiceUnavailable), nil
			}
			if elapsedSeconds == 54 {
				time.Sleep(500 * time.Millisecond)
			}
			return response(http.StatusOK), nil
		}))

		assertStatus(t, checker, reg, backend.Name, Unhealthy, start)
		assertChoice(t, reg, nil)
		_, _, ok := checker.Status("unknown")
		if ok {
			t.Fatal("unknown backend has a status")
		}

		startChecker(t, checker)
		state, since := Unhealthy, start
		for second := 0; second <= 96; second += 2 {
			if second > 0 {
				advance(start.Add(time.Duration(second) * time.Second).Sub(time.Now()))
			} else {
				synctest.Wait()
			}
			switch second {
			case 10, 22, 66:
				state, since = Recovering, time.Now()
			case 18, 62:
				state, since = Unhealthy, time.Now()
			case 54:
				// This successful probe is still in flight. The old state holds.
				assertStatus(t, checker, reg, backend.Name, Recovering, since)
				advance(500 * time.Millisecond)
				state, since = Healthy, time.Now()
			case 96:
				// A successful probe exactly 30 seconds into recovery qualifies.
				state, since = Healthy, time.Now()
			}

			assertStatus(t, checker, reg, backend.Name, state, since)
			if state == Unhealthy {
				assertChoice(t, reg, nil)
			} else {
				assertChoice(t, reg, backend)
			}
		}
	})
}

func TestProbeScheduleAndTimeoutDetection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backends := []*router.Backend{testBackend("slow"), testBackend("fast")}
		reg := router.NewRegistry(backends)
		start := time.Now()
		var slowStarts, fastStarts, timeouts []time.Duration
		checker := NewChecker(backends, reg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			elapsed := time.Since(start)
			if req.URL.Host == "fast" {
				fastStarts = append(fastStarts, elapsed)
				time.Sleep(900 * time.Millisecond)
				return response(http.StatusOK), nil
			}
			slowStarts = append(slowStarts, elapsed)
			if elapsed <= 2*time.Second {
				return response(http.StatusOK), nil
			}
			<-req.Context().Done()
			timeouts = append(timeouts, time.Since(start))
			return nil, req.Context().Err()
		}))
		startChecker(t, checker)
		advance(2 * time.Second)
		assertStatus(t, checker, reg, "slow", Recovering, start.Add(2*time.Second))

		advance(time.Nanosecond)
		faultAt := time.Now() // The fault starts just after the successful probe at 2s.
		advance(3*time.Second - time.Nanosecond)
		assertStatus(t, checker, reg, "slow", Recovering, start.Add(2*time.Second))

		advance(2*time.Second - time.Nanosecond)
		assertStatus(t, checker, reg, "slow", Recovering, start.Add(2*time.Second))
		advance(time.Nanosecond)
		assertStatus(t, checker, reg, "slow", Unhealthy, start.Add(7*time.Second))
		latency := time.Since(faultAt)
		if latency > 5*time.Second {
			t.Fatalf("fault detection took %v, want at most 5s", latency)
		}
		t.Logf("fault detected after %v", latency)
		assertStatus(t, checker, reg, "fast", Recovering, start.Add(2900*time.Millisecond))
		wantStarts := []time.Duration{0, 2 * time.Second, 4 * time.Second, 6 * time.Second}
		if !slices.Equal(slowStarts, wantStarts) || !slices.Equal(fastStarts, wantStarts) {
			t.Errorf("probe starts: slow %v, fast %v, want %v each", slowStarts, fastStarts, wantStarts)
		}
		if want := []time.Duration{5 * time.Second, 7 * time.Second}; !slices.Equal(timeouts, want) {
			t.Errorf("slow probe timeouts = %v, want %v", timeouts, want)
		}
	})
}

type trackedBody struct {
	*strings.Reader
	closes int
}

func (b *trackedBody) Close() error {
	b.closes++
	return nil
}

func TestProbeFailuresAndBodyCleanup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		err     error
		timeout bool
	}{
		{name: "informational", code: http.StatusContinue},
		{name: "other_2xx", code: http.StatusCreated},
		{name: "no_content", code: http.StatusNoContent},
		{name: "redirect", code: http.StatusFound},
		{name: "not_found", code: http.StatusNotFound},
		{name: "unavailable", code: http.StatusServiceUnavailable},
		{name: "transport_error", err: errors.New("transport failed")},
		{name: "200_at_timeout", code: http.StatusOK, timeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backends := []*router.Backend{testBackend("worker")}
				reg := router.NewRegistry(backends)
				var calls int
				var bodies []*trackedBody
				checker := NewChecker(backends, reg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					code := http.StatusOK
					if calls > 2 {
						if tc.timeout {
							<-req.Context().Done()
						}
						if tc.err != nil {
							return nil, tc.err
						}
						code = tc.code
					}
					body := &trackedBody{Reader: strings.NewReader("probe response")}
					bodies = append(bodies, body)
					return &http.Response{
						StatusCode: code,
						Header:     http.Header{"Location": {"/redirected"}},
						Body:       body,
					}, nil
				}))
				start := time.Now()
				startChecker(t, checker)
				advance(2 * time.Second)
				assertStatus(t, checker, reg, "worker", Recovering, start.Add(2*time.Second))
				advance(4 * time.Second)
				if tc.timeout {
					assertStatus(t, checker, reg, "worker", Recovering, start.Add(2*time.Second))
					advance(time.Second)
				}
				assertStatus(t, checker, reg, "worker", Unhealthy, time.Now())
				if calls != 4 {
					t.Errorf("made %d requests, want 4", calls)
				}
				for i, body := range bodies {
					if body.Len() != 0 || body.closes != 1 {
						t.Errorf("response %d: %d unread bytes and %d closes, want 0 and 1", i, body.Len(), body.closes)
					}
				}
			})
		})
	}
}

func TestProbeRejectsSwitchingProtocols(t *testing.T) {
	guard, stop := context.WithTimeout(t.Context(), probeInterval+probeTimeout)
	defer stop()
	upgraded := make(chan net.Conn)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n"); err != nil {
			conn.Close()
			t.Error(err)
			return
		}
		if err := rw.Flush(); err != nil {
			conn.Close()
			t.Error(err)
			return
		}
		select {
		case upgraded <- conn:
		case <-guard.Done():
			conn.Close()
		}
	}))
	defer server.Close()

	backend := testBackend(server.Listener.Addr().String())
	backends := []*router.Backend{backend}
	checker := NewChecker(backends, router.NewRegistry(backends), nil)
	// One failed probe should demote this recovering backend.
	status := checker.backends[backend.Name]
	checker.record(t.Context(), status, true, time.Now())
	checker.record(t.Context(), status, true, time.Now())
	checker.record(t.Context(), status, false, time.Now())
	cancel, done := startChecker(t, checker)
	defer func() {
		cancel()
		<-done
	}()

	select {
	case conn := <-upgraded:
		defer conn.Close() // Also unblocks a probe stuck draining the upgraded connection.
		deadline, _ := guard.Deadline()
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("upgraded connection read = %v, want EOF from probe closing it", err)
		}
	case <-guard.Done():
		t.Fatal("probe did not receive the upgrade within the guard timeout")
	}
	waitForProbeState(t, guard, checker, backend.Name, Unhealthy)
}

func TestDefaultProbeTransport(t *testing.T) {
	var proxyCalls, connections atomic.Int32
	transport := http.DefaultTransport.(*http.Transport)
	previous := transport.Proxy
	transport.Proxy = func(*http.Request) (*url.URL, error) {
		proxyCalls.Add(1)
		return nil, nil
	}
	t.Cleanup(func() { transport.Proxy = previous })

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	backend := testBackend(server.Listener.Addr().String())
	backends := []*router.Backend{backend}
	checker := NewChecker(backends, router.NewRegistry(backends), nil)
	cancel, done := startChecker(t, checker)
	defer func() {
		cancel()
		<-done
	}()

	guard, stop := context.WithTimeout(t.Context(), probeInterval+probeTimeout)
	defer stop()
	waitForProbeState(t, guard, checker, backend.Name, Recovering)
	if got := proxyCalls.Load(); got != 0 {
		t.Errorf("default probe transport called Proxy %d times, want 0", got)
	}
	if got := connections.Load(); got != 2 {
		t.Errorf("two probes opened %d connections, want 2", got)
	}
}

func waitForProbeState(t *testing.T, guard context.Context, checker *Checker, name string, want State) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, _, _ := checker.Status(name)
		if state == want {
			return
		}
		select {
		case <-ticker.C:
		case <-guard.Done():
			t.Fatalf("backend %q state = %q, want %q within the guard timeout", name, state, want)
		}
	}
}

func TestCancelDiscardsInFlightProbe(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes []int
		state State
		since time.Duration
	}{
		{name: "late_success", codes: []int{200, 200}, state: Unhealthy},
		{name: "late_failure", codes: []int{200, 200, 503, 503}, state: Recovering, since: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backends := []*router.Backend{testBackend("worker")}
				reg := router.NewRegistry(backends)
				release := make(chan struct{})
				releaseProbe := sync.OnceFunc(func() { close(release) })
				defer releaseProbe()
				cancelled := make(chan struct{})
				body := &trackedBody{Reader: strings.NewReader("discarded response")}
				calls := 0
				checker := NewChecker(backends, reg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
					code := tc.codes[calls]
					calls++
					if calls == len(tc.codes) {
						<-req.Context().Done()
						close(cancelled)
						<-release
						return &http.Response{StatusCode: code, Body: body}, nil
					}
					return response(code), nil
				}))
				start := time.Now()
				cancel, done := startChecker(t, checker)
				advance(time.Duration(len(tc.codes)-1) * 2 * time.Second)
				assertStatus(t, checker, reg, "worker", tc.state, start.Add(tc.since))

				cancel()
				<-cancelled
				synctest.Wait()
				select {
				case <-done:
					t.Error("Run returned with a probe still in flight")
				default:
				}
				releaseProbe()
				<-done
				assertStatus(t, checker, reg, "worker", tc.state, start.Add(tc.since))
				if body.Len() != 0 || body.closes != 1 {
					t.Errorf("discarded response: %d unread bytes and %d closes, want 0 and 1", body.Len(), body.closes)
				}
			})
		})
	}
}

func TestConcurrentStatusAndEligible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backends := []*router.Backend{testBackend("worker")}
		reg := router.NewRegistry(backends)
		calls := 0
		checker := NewChecker(backends, reg, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls%4 < 2 {
				return response(http.StatusServiceUnavailable), nil
			}
			return response(http.StatusOK), nil
		}))
		cancel, done := startChecker(t, checker)
		for range 4 {
			go func() {
				for range 16 {
					time.Sleep(time.Second)
					state, _, ok := checker.Status("worker")
					if !ok || (state != Unhealthy && state != Recovering) {
						t.Errorf("unexpected status (%s, %t)", state, ok)
					}
					if eligible := reg.Eligible(); len(eligible) > 1 {
						t.Errorf("eligible = %v, want at most one backend", eligible)
					}
				}
			}()
		}
		advance(16 * time.Second)
		cancel()
		<-done
	})
}

func TestEmptyPoolWaitsForCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := router.NewRegistry(nil)
		checker := NewChecker(nil, reg, nil)
		cancel, done := startChecker(t, checker)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("Run returned before cancellation")
		default:
		}
		assertChoice(t, reg, nil)
		cancel()
		<-done
	})
}

func TestSlowStartCheckerRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := testBackend("worker")
		backends := []*router.Backend{backend}
		reg := router.NewRegistry(backends)
		var ready atomic.Bool
		ready.Store(true)
		checker := NewChecker(backends, reg, roundTripFunc(func(*http.Request) (*http.Response, error) {
			if !ready.Load() {
				return response(http.StatusServiceUnavailable), nil
			}
			return response(http.StatusOK), nil
		}))
		cancel, done := startChecker(t, checker)
		defer func() {
			cancel()
			<-done
		}()
		synctest.Wait()

		recovered := make(chan *router.Backend, 2)
		checker.OnRecovery(func(b *router.Backend) {
			// Runs before the backend is published as eligible.
			if slices.Contains(reg.Eligible(), b) {
				t.Error("recovery callback ran after eligibility was published")
			}
			recovered <- b
		})
		advance(probeInterval)
		assertStatus(t, checker, reg, backend.Name, Recovering, time.Now())
		if len(recovered) != 0 {
			t.Fatal("first join triggered a recovery")
		}
		ready.Store(false)
		advance(2 * probeInterval)
		assertStatus(t, checker, reg, backend.Name, Unhealthy, time.Now())
		ready.Store(true)
		advance(probeInterval)
		assertChoice(t, reg, nil)
		advance(probeInterval)
		assertStatus(t, checker, reg, backend.Name, Recovering, time.Now())
		if len(recovered) != 1 || <-recovered != backend {
			t.Fatal("second successful probe did not notify exactly once")
		}
		advance(recoveryWindow)
		assertStatus(t, checker, reg, backend.Name, Healthy, time.Now())
		if len(recovered) != 0 {
			t.Fatal("Recovering to Healthy triggered a recovery")
		}
		cancel()
		<-done
	})
}

func TestSlowStartCheckerObserverRegistrationWhileRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := testBackend("worker")
		backends := []*router.Backend{backend}
		reg := router.NewRegistry(backends)
		var probes int
		checker := NewChecker(backends, reg, roundTripFunc(func(*http.Request) (*http.Response, error) {
			probes++
			if probes == 3 || probes == 4 {
				return response(http.StatusServiceUnavailable), nil
			}
			return response(http.StatusOK), nil
		}))
		startChecker(t, checker)
		synctest.Wait()
		advance(4 * probeInterval)
		go func() {
			time.Sleep(probeInterval)
			for range 100 {
				checker.OnRecovery(func(*router.Backend) {})
				checker.OnRecovery(nil)
			}
		}()
		advance(probeInterval)
		assertStatus(t, checker, reg, backend.Name, Recovering, time.Now())
	})
}
