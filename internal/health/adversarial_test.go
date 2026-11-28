package health

import (
	"bytes"
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

const expectedProbePeriod = 2 * time.Second

type checkerSnapshot struct {
	state    State
	since    time.Time
	streak   int
	eligible bool
}

// snapshot is for checkpoints where the checker cannot be updating.
func snapshot(checker *Checker, name string) checkerSnapshot {
	checker.mu.RLock()
	defer checker.mu.RUnlock()
	backend := checker.backends[name]
	return checkerSnapshot{
		state:  backend.state,
		since:  backend.since,
		streak: backend.streak,
		eligible: slices.ContainsFunc(checker.registry.Eligible(), func(b *router.Backend) bool {
			return b.Name == name
		}),
	}
}

func singleChecker(transport roundTripFunc) (*Checker, *router.Backend) {
	backend := testBackend("worker")
	backends := []*router.Backend{backend}
	return NewChecker(backends, router.NewRegistry(backends), transport), backend
}

func TestAdversarialCancellation(t *testing.T) {
	t.Run("before_run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls int
			checker, backend := singleChecker(func(*http.Request) (*http.Response, error) {
				calls++
				return response(http.StatusOK), nil
			})
			before := snapshot(checker, backend.Name)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			checker.Run(ctx)
			if after := snapshot(checker, backend.Name); calls != 0 || after != before {
				t.Fatalf("cancelled before Run: probes=%d, snapshot=%+v, want 0 and %+v", calls, after, before)
			}
		})
	})

	t.Run("around_completion_and_between_ticks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			timing := rand.New(rand.NewPCG(8, 9))
			for run := range 100 {
				latency := 2*time.Nanosecond + timing.N(time.Second-2*time.Nanosecond)
				offsets := []time.Duration{-latency / 2, -time.Nanosecond, 0, time.Nanosecond, (expectedProbePeriod - latency) / 2}
				offset := offsets[run%len(offsets)]
				var calls int
				checker, backend := singleChecker(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 2 {
						select {
						case <-req.Context().Done():
							return nil, req.Context().Err()
						case <-time.After(latency):
						}
					}
					return response(http.StatusOK), nil
				})
				start := time.Now()
				cancel, done := startChecker(t, checker)
				advance(expectedProbePeriod + latency + offset)

				before := snapshot(checker, backend.Name)
				want := checkerSnapshot{state: Unhealthy, since: start, streak: 1}
				if offset >= 0 {
					want = checkerSnapshot{state: Recovering, since: start.Add(expectedProbePeriod + latency), eligible: true}
				}
				cancel()
				<-done
				advance(2 * expectedProbePeriod)
				if after := snapshot(checker, backend.Name); before != want || after != before || calls != 2 {
					t.Fatalf("run %d (completion offset %v): probes=%d, before=%+v, after=%+v, want 2 and %+v", run, offset, calls, before, after, want)
				}
			}
		})
	})
}

// pauseAfterErr pauses the goroutine after it observes the current cancellation state.
type pauseAfterErr struct {
	context.Context
	armed   atomic.Bool
	checked chan struct{}
	resume  chan struct{}
}

func (ctx *pauseAfterErr) Err() error {
	err := ctx.Context.Err()
	if ctx.armed.Swap(false) {
		close(ctx.checked)
		<-ctx.resume
	}
	return err
}

func TestAdversarialCancellationAfterUpdateCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx := &pauseAfterErr{Context: parent, checked: make(chan struct{}), resume: make(chan struct{})}
		var calls int
		checker, backend := singleChecker(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 2 {
				ctx.armed.Store(true)
			}
			return response(http.StatusOK), nil
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			checker.Run(ctx)
		}()
		synctest.Wait()
		advance(expectedProbePeriod)
		select {
		case <-ctx.checked:
		default:
			t.Fatal("second probe did not reach the cancellation check")
		}
		cancel()
		synctest.Wait()
		// A completed probe may commit during cancellation, and Run joins the update before returning.
		select {
		case <-done:
			t.Error("Run returned while the update was paused")
		default:
		}
		close(ctx.resume)
		<-done
		after := snapshot(checker, backend.Name)
		if after.state != Recovering || !after.eligible {
			t.Errorf("at Run return: got %+v, want recovering and eligible", after)
		}
		advance(expectedProbePeriod)
		if got := snapshot(checker, backend.Name); got != after {
			t.Errorf("state changed after Run returned: at return=%+v, later=%+v", after, got)
		}
	})
}

func TestAdversarialTransportIgnoresCancellation(t *testing.T) {
	for _, hangInBody := range []bool{false, true} {
		name := "round_trip"
		if hangInBody {
			name = "body_read"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				body := &adversarialBody{read: func([]byte) (int, error) {
					<-release
					return 0, errors.New("released body")
				}}
				var calls int
				checker, backend := singleChecker(func(*http.Request) (*http.Response, error) {
					calls++
					if calls <= 2 {
						return response(http.StatusOK), nil
					}
					if hangInBody {
						return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
					}
					<-release
					return response(http.StatusServiceUnavailable), nil
				})
				cancel, done := startChecker(t, checker)
				advance(expectedProbePeriod)
				before := snapshot(checker, backend.Name)
				advance(expectedProbePeriod + 5*time.Second)
				if atDeadline := snapshot(checker, backend.Name); calls != 3 || atDeadline != before || !atDeadline.eligible {
					t.Errorf("at detection deadline: probes=%d, snapshot=%+v, want 3 and unchanged eligible state %+v", calls, atDeadline, before)
				}
				cancel()
				synctest.Wait()
				select {
				case <-done:
					t.Error("Run returned while transport was blocked")
				default:
				}
				if body.closes != 0 {
					t.Error("blocked body closed before Read returned")
				}
				close(release)
				<-done
				if after := snapshot(checker, backend.Name); after != before {
					t.Errorf("late completion changed state: before=%+v, after=%+v", before, after)
				}
				if hangInBody && body.closes != 1 {
					t.Errorf("body closed %d times, want 1 after release", body.closes)
				}
			})
		})
	}
}

func TestAdversarialStatusAndEligibilitySnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		checker, backend := singleChecker(func(*http.Request) (*http.Response, error) {
			code := http.StatusOK
			if calls%4 >= 2 {
				code = http.StatusServiceUnavailable
			}
			calls++
			return response(code), nil
		})
		startChecker(t, checker)
		synctest.Wait()
		for transition := range 8 {
			type observation struct {
				state    State
				eligible bool
			}
			updated := make(chan struct{})
			statusFirst, registryFirst := make(chan observation, 1), make(chan observation, 1)
			go func() {
				state, _, _ := checker.Status(backend.Name)
				<-updated
				statusFirst <- observation{state, len(checker.registry.Eligible()) != 0}
			}()
			go func() {
				eligible := len(checker.registry.Eligible()) != 0
				<-updated
				state, _, _ := checker.Status(backend.Name)
				registryFirst <- observation{state, eligible}
			}()
			synctest.Wait() // Both readers have taken their first sample.
			delay := 2 * expectedProbePeriod
			if transition == 0 {
				delay = expectedProbePeriod
			}
			advance(delay) // Both production writes have finished before the second samples.
			close(updated)
			old, next := Unhealthy, Recovering
			if transition%2 == 1 {
				old, next = next, old
			}
			if got, want := <-statusFirst, (observation{old, next != Unhealthy}); got != want {
				t.Errorf("transition %d, Status then Eligible: got %+v, want %+v", transition, got, want)
			}
			if got, want := <-registryFirst, (observation{next, old != Unhealthy}); got != want {
				t.Errorf("transition %d, Eligible then Status: got %+v, want %+v", transition, got, want)
			}
			assertStatus(t, checker, checker.registry, backend.Name, next, time.Now())
		}
	})
}

func TestAdversarialDetectionAcrossProbePeriod(t *testing.T) {
	// Sample the whole phase including the discontinuity where a probe has just started.
	offsets := []time.Duration{-time.Nanosecond, 0, time.Nanosecond}
	for offset := 100 * time.Millisecond; offset < expectedProbePeriod; offset += 100 * time.Millisecond {
		offsets = append(offsets, offset)
	}
	offsets = append(offsets, expectedProbePeriod-time.Nanosecond)
	for _, latency := range []time.Duration{0, time.Nanosecond, 250 * time.Millisecond, 500 * time.Millisecond, 750 * time.Millisecond, time.Second - time.Nanosecond, time.Second, -1} {
		name := latency.String()
		if latency == -1 {
			name = "hang_until_timeout"
		}
		t.Run(name, func(t *testing.T) {
			for _, offset := range offsets {
				checkDetection(t, offset, latency, false)
			}
			// At the same timestamp the probe can sample first, giving the full 5s worst case.
			checkDetection(t, 0, latency, true)
		})
	}
}

func checkDetection(t *testing.T, offset, latency time.Duration, probeFirst bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		const firstFaultTick = 4 * time.Second
		faultAt := firstFaultTick + offset
		var starts []time.Duration
		checker, backend := singleChecker(func(req *http.Request) (*http.Response, error) {
			elapsed := time.Since(start)
			starts = append(starts, elapsed)
			if elapsed < faultAt || (elapsed == faultAt && probeFirst) {
				return response(http.StatusOK), nil
			}
			if latency == -1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			time.Sleep(latency)
			return response(http.StatusServiceUnavailable), nil
		})
		startChecker(t, checker)
		secondFailureStart := firstFaultTick + expectedProbePeriod
		if offset > 0 || probeFirst {
			secondFailureStart += expectedProbePeriod
		}
		completion := secondFailureStart + latency
		if latency == -1 {
			completion = secondFailureStart + time.Second
		}
		advance(completion - time.Nanosecond)
		if got := snapshot(checker, backend.Name); !got.eligible || got.streak != 1 {
			t.Errorf("fault offset %v, latency %v, probe first %t: second failure recorded early or first missed, snapshot=%+v", offset, latency, probeFirst, got)
		}
		advance(time.Nanosecond)
		got := snapshot(checker, backend.Name)
		if got.state != Unhealthy || got.eligible || got.streak != 0 || got.since != time.Now() || got.since.Sub(start.Add(faultAt)) > 5*time.Second {
			t.Errorf("fault offset %v, latency %v, probe first %t: at %v snapshot=%+v, want unhealthy and ineligible within 5s of fault", offset, latency, probeFirst, completion, got)
		}
		for i, started := range starts {
			if want := time.Duration(i) * expectedProbePeriod; started != want {
				t.Errorf("fault offset %v, latency %v: probe %d started at %v, want %v", offset, latency, i, started, want)
			}
		}
	})
}

func TestAdversarialLateProbeSchedule(t *testing.T) {
	for _, delay := range []time.Duration{time.Second - time.Nanosecond, time.Second, time.Second + time.Nanosecond, 2*time.Second + time.Nanosecond, 4*time.Second - time.Nanosecond} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var starts []time.Duration
				checker, backend := singleChecker(func(req *http.Request) (*http.Response, error) {
					starts = append(starts, time.Since(start))
					if len(starts) == 1 {
						if delay < time.Second {
							time.Sleep(delay)
						} else {
							<-req.Context().Done()
							time.Sleep(delay - time.Second)
						}
					}
					return response(http.StatusOK), nil
				})
				startChecker(t, checker)
				advance(6 * time.Second)
				wantSince := start.Add(2 * time.Second)
				if delay >= time.Second {
					wantSince = start.Add(4 * time.Second)
				}
				assertStatus(t, checker, checker.registry, backend.Name, Recovering, wantSince)
				// A transport that ignores its timeout can leave one tick queued before normal cadence resumes.
				if want := []time.Duration{0, max(delay, expectedProbePeriod), 4 * time.Second, 6 * time.Second}; !slices.Equal(starts, want) {
					t.Errorf("first probe took %v: starts=%v, want %v", delay, starts, want)
				}
			})
		})
	}
}

func TestAdversarialLateFaultExceedsDetectionLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		faultAt := start.Add(expectedProbePeriod + time.Nanosecond)
		checker, backend := singleChecker(func(req *http.Request) (*http.Response, error) {
			if time.Now().Before(faultAt) {
				return response(http.StatusOK), nil
			}
			<-req.Context().Done()
			time.Sleep(2 * time.Second)
			return nil, req.Context().Err()
		})
		cancel, done := startChecker(t, checker)
		defer func() {
			cancel()
			<-done // The ticker may have already started a third probe that also returns late.
		}()
		advance(10 * time.Second)
		got := snapshot(checker, backend.Name)
		if got.state != Unhealthy || got.eligible {
			t.Fatalf("two late failing probes left backend eligible: %+v", got)
		}
		// The 5s detection bound requires a transport that honors the request context.
		if want := start.Add(10 * time.Second); !got.since.Equal(want) {
			t.Errorf("two late failures set since to %v, want %v", got.since, want)
		}
	})
}

func TestAdversarialRecoveryBoundary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset time.Duration
		code   int
		state  State
		streak int
	}{
		{"one_ns_before", -time.Nanosecond, http.StatusOK, Recovering, 0},
		{"exactly", 0, http.StatusOK, Healthy, 0},
		{"one_ns_after", time.Nanosecond, http.StatusOK, Healthy, 0},
		{"failure_exactly", 0, http.StatusServiceUnavailable, Recovering, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				checker, backend := singleChecker(func(*http.Request) (*http.Response, error) {
					switch time.Since(start) {
					case 2 * time.Second:
						time.Sleep(500 * time.Millisecond)
					case 32 * time.Second:
						time.Sleep(500*time.Millisecond + tc.offset)
						return response(tc.code), nil
					}
					return response(http.StatusOK), nil
				})
				startChecker(t, checker)
				recoveryStart := start.Add(2500 * time.Millisecond)
				boundaryProbe := recoveryStart.Add(30*time.Second + tc.offset)
				advance(boundaryProbe.Sub(time.Now()) - time.Nanosecond)
				assertStatus(t, checker, checker.registry, backend.Name, Recovering, recoveryStart)
				advance(time.Nanosecond)
				since := recoveryStart
				if tc.state == Healthy {
					since = boundaryProbe
				}
				assertStatus(t, checker, checker.registry, backend.Name, tc.state, since)
				if got := snapshot(checker, backend.Name).streak; got != tc.streak {
					t.Errorf("boundary streak = %d, want %d", got, tc.streak)
				}
				advance(start.Add(34 * time.Second).Sub(time.Now()))
				if tc.state != Healthy {
					since = time.Now()
				}
				assertStatus(t, checker, checker.registry, backend.Name, Healthy, since)
				if got := snapshot(checker, backend.Name).streak; got != 0 {
					t.Errorf("promotion streak = %d, want 0", got)
				}
			})
		})
	}
}

func TestAdversarialRecoveryFlapping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		checker, backend := singleChecker(func(*http.Request) (*http.Response, error) {
			switch time.Since(start) {
			case 4 * time.Second, 6 * time.Second, 10 * time.Second, 16 * time.Second, 18 * time.Second, 50 * time.Second, 54 * time.Second, 56 * time.Second:
				return response(http.StatusServiceUnavailable), nil
			default:
				return response(http.StatusOK), nil
			}
		})
		startChecker(t, checker)
		for _, step := range []struct {
			at, since time.Duration
			state     State
			streak    int
		}{
			{0, 0, Unhealthy, 1}, {2, 2, Recovering, 0}, {4, 2, Recovering, 1},
			{6, 6, Unhealthy, 0}, {8, 6, Unhealthy, 1}, {10, 6, Unhealthy, 0},
			{12, 6, Unhealthy, 1}, {14, 14, Recovering, 0}, {16, 14, Recovering, 1},
			{18, 18, Unhealthy, 0}, {20, 18, Unhealthy, 1}, {22, 22, Recovering, 0},
			{32, 22, Recovering, 0}, {44, 22, Recovering, 0}, {50, 22, Recovering, 1},
			{52, 52, Healthy, 0}, {54, 52, Healthy, 1}, {56, 56, Unhealthy, 0},
		} {
			advance(start.Add(step.at * time.Second).Sub(time.Now()))
			assertStatus(t, checker, checker.registry, backend.Name, step.state, start.Add(step.since*time.Second))
			if got := snapshot(checker, backend.Name).streak; got != step.streak {
				t.Errorf("at %ds: streak=%d, want %d", step.at, got, step.streak)
			}
		}
	})
}

type adversarialBody struct {
	read   func([]byte) (int, error)
	closes int
}

func (b *adversarialBody) Read(buf []byte) (int, error) {
	return b.read(buf)
}

func (b *adversarialBody) Close() error {
	b.closes++
	return nil
}

func TestAdversarialProbeResponses(t *testing.T) {
	fault := errors.New("scripted probe error")
	for _, tc := range []struct {
		name     string
		response bool
		body     string
		err      error
		success  bool
		elapsed  time.Duration
	}{
		{name: "read_error", response: true, body: "error"},
		{name: "read_hangs_until_context_done", response: true, body: "hang", elapsed: time.Second},
		{name: "large_body", response: true, body: "large", success: true},
		{name: "nil_body", response: true, success: true},
		{name: "response_and_error", response: true, body: "small", err: fault},
		{name: "nil_response_and_nil_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var body *adversarialBody
				var reader *strings.Reader
				transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if !tc.response {
						return nil, tc.err
					}
					resp := &http.Response{StatusCode: http.StatusOK}
					switch tc.body {
					case "error":
						body = &adversarialBody{read: func([]byte) (int, error) { return 0, fault }}
					case "hang":
						body = &adversarialBody{read: func([]byte) (int, error) {
							<-req.Context().Done()
							return 0, req.Context().Err()
						}}
					case "large", "small":
						size := 1
						if tc.body == "large" {
							size = 4 << 20
						}
						reader = strings.NewReader(strings.Repeat("x", size))
						body = &adversarialBody{read: reader.Read}
					}
					if body != nil {
						resp.Body = body
					}
					return resp, tc.err
				})
				start := time.Now()
				ok, completed := probe(t.Context(), transport, "http://worker/readyz")
				if elapsed := completed.Sub(start); ok != tc.success || elapsed != tc.elapsed {
					t.Errorf("probe = (%t, %v), want (%t, %v)", ok, elapsed, tc.success, tc.elapsed)
				}
				if body != nil && body.closes != 1 {
					t.Errorf("body closed %d times, want 1", body.closes)
				}
				if reader != nil && reader.Len() != 0 {
					t.Errorf("body has %d unread bytes", reader.Len())
				}
			})
		})
	}

	t.Run("https_with_trailing_slash", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			checker, backend := singleChecker(func(req *http.Request) (*http.Response, error) {
				if got := req.Method + " " + req.URL.String(); got != "GET https://worker/readyz" {
					t.Errorf("request = %q, want GET https://worker/readyz", got)
				}
				return response(http.StatusOK), nil
			})
			backend.URL.Scheme = "https"
			startChecker(t, checker)
			advance(expectedProbePeriod)
			assertStatus(t, checker, checker.registry, backend.Name, Recovering, time.Now())
		})
	})
}

func TestAdversarialConstruction(t *testing.T) {
	t.Run("duplicate_names", func(t *testing.T) {
		t.Skip("duplicate names violate the constructor precondition; router.LoadConfig rejects them")
		synctest.Test(t, func(t *testing.T) {
			first, last := testBackend("first"), testBackend("last")
			first.Name, last.Name = "duplicate", "duplicate"
			backends := []*router.Backend{first, last}
			reg := router.NewRegistry(backends)
			var probed []string
			checker := NewChecker(backends, reg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				probed = append(probed, req.URL.Host)
				return response(http.StatusOK), nil
			}))
			startChecker(t, checker)
			advance(expectedProbePeriod)
			eligible := reg.Eligible()
			routes := router.Routes{"/work": router.ClassLight}
			chosen, _, err := router.Choose(reg, routes, firstEligible{}, "/work")
			for _, backend := range eligible {
				if !slices.Contains(probed, backend.URL.Host) {
					t.Errorf("probes=%v: unprobed backend %s is eligible, Choose=(%v, %v)", probed, backend.URL.Host, chosen, err)
				}
			}
		})
	})

	t.Run("missing_registry_member", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := new(bytes.Buffer)
			previous := log.Writer()
			log.SetOutput(logs)
			defer log.SetOutput(previous)
			checker, backend := singleChecker(func(*http.Request) (*http.Response, error) {
				return response(http.StatusOK), nil
			})
			checker.registry = router.NewRegistry(nil)
			start := time.Now()
			cancel, done := startChecker(t, checker)
			advance(2 * expectedProbePeriod)
			cancel()
			<-done
			if err := checker.registry.SetEligible(backend.Name, true); err == nil {
				t.Error("test registry unexpectedly accepts missing member")
			}
			assertStatus(t, checker, checker.registry, backend.Name, Unhealthy, start)
			if got := snapshot(checker, backend.Name).streak; got != 3 || logs.Len() != 0 {
				t.Errorf("missing registry member: streak=%d, logs=%q, want streak 3 and silence", got, logs.String())
			}
		})
	})

	t.Run("no_backends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reg := router.NewRegistry(nil)
			checker := NewChecker(nil, reg, roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("empty checker made a probe")
				return nil, nil
			}))
			cancel, done := startChecker(t, checker)
			advance(2 * expectedProbePeriod)
			select {
			case <-done:
				t.Error("Run with no backends returned before cancellation")
			default:
			}
			assertChoice(t, reg, nil)
			cancel()
			<-done
		})
	})

	t.Run("sequential_run_retains_streak", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls int
			checker, backend := singleChecker(func(*http.Request) (*http.Response, error) {
				calls++
				return response(http.StatusOK), nil
			})
			start := time.Now()
			cancel, done := startChecker(t, checker)
			synctest.Wait()
			cancel()
			<-done
			advance(2 * expectedProbePeriod)
			if got := snapshot(checker, backend.Name); got.state != Unhealthy || got.since != start || got.streak != 1 || got.eligible || calls != 1 {
				t.Errorf("between Runs: probes=%d, snapshot=%+v, want one probe and one retained success", calls, got)
			}
			cancel, done = startChecker(t, checker)
			synctest.Wait()
			assertStatus(t, checker, checker.registry, backend.Name, Recovering, time.Now())
			if calls != 2 {
				t.Errorf("probes=%d, want one immediate probe per Run", calls)
			}
			cancel()
			<-done
		})
	})
}

type adversarialPolicy func([]*router.Backend) (*router.Backend, error)

func (pick adversarialPolicy) Pick(_ router.Class, eligible []*router.Backend) (*router.Backend, error) {
	return pick(eligible)
}

func TestAdversarialChooseAcrossDemotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backends := []*router.Backend{testBackend("first"), testBackend("second")}
		reg := router.NewRegistry(backends)
		start := time.Now()
		checker := NewChecker(backends, reg, roundTripFunc(func(*http.Request) (*http.Response, error) {
			if time.Since(start) >= 2*expectedProbePeriod {
				return response(http.StatusServiceUnavailable), nil
			}
			return response(http.StatusOK), nil
		}))
		assertChoice(t, reg, nil)
		startChecker(t, checker)
		advance(expectedProbePeriod)
		assertChoice(t, reg, backends[0])

		inPick, demoted := make(chan struct{}), make(chan struct{})
		type selection struct {
			backend *router.Backend
			err     error
		}
		selected := make(chan selection, 1)
		go func() {
			policy := adversarialPolicy(func(eligible []*router.Backend) (*router.Backend, error) {
				close(inPick)
				<-demoted
				return eligible[0], nil
			})
			routes := router.Routes{"/work": router.ClassLight}
			backend, _, err := router.Choose(reg, routes, policy, "/work")
			selected <- selection{backend, err}
		}()
		select {
		case <-inPick:
		case got := <-selected:
			t.Fatalf("Choose returned without Pick: %+v", got)
		}
		advance(2 * expectedProbePeriod)
		close(demoted)
		for _, backend := range backends {
			assertStatus(t, checker, reg, backend.Name, Unhealthy, time.Now())
		}
		// Choose uses its eligibility snapshot, so an in-flight request may still go to a demoted backend.
		if got := <-selected; got.backend != backends[0] || got.err != nil {
			t.Errorf("overlapping Choose returned after demotion: backend=%v, err=%v, want %v and nil", got.backend, got.err, backends[0])
		}
		assertChoice(t, reg, nil)
	})
}
