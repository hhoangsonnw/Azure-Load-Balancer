package router

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestPassiveAdversarialPoolConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const backends, cap, burst = 4, 2, 8
		f := newPassiveFixture(t, backends, 1, cap)
		f.health.observe = nil // Exercise concurrent application without the fixture's event slice.
		original := make([]passiveTicket, backends)
		for i := range original {
			original[i] = f.take(i, passiveNormal)
		}
		finish := func(ticket passiveTicket, kind OutcomeKind) {
			f.health.finish(ticket, Outcome{ClassLight, ticket.backend, kind})
		}
		cross := func(tickets []passiveTicket) {
			start := make(chan struct{})
			var workers sync.WaitGroup
			for _, ticket := range tickets {
				for range burst {
					workers.Go(func() {
						<-start
						finish(ticket, OutcomeBackendFailure)
					})
				}
			}
			close(start)
			workers.Wait()
		}
		checkCount := func(want int) {
			t.Helper()
			var actual int
			for _, state := range f.health.backends {
				if state.mode != passiveClosed {
					actual++
				}
			}
			if actual != want || f.health.ejected != want {
				t.Fatalf("ejected states = %d, cached count = %d, want %d", actual, f.health.ejected, want)
			}
			if !slices.Equal(f.reg.Eligible(), f.backend) {
				t.Fatal("passive outcomes changed readiness")
			}
		}

		cross(original)
		checkCount(cap)
		for cycle := range burst {
			for attempt := range 3 {
				time.Sleep(f.cooldown())
				var workers sync.WaitGroup
				picks := make(chan passiveTicket, burst)
				for range burst {
					workers.Go(func() {
						ticket, err := f.health.choose(f.reg, f.policy, ClassLight)
						if err != nil {
							t.Errorf("choose: %v", err)
						} else if ticket.kind == passiveProbe {
							picks <- ticket
						}
					})
				}
				workers.Wait()
				close(picks)

				held := make(map[*Backend]passiveTicket)
				for ticket := range picks {
					if _, duplicate := held[ticket.backend]; duplicate {
						t.Errorf("duplicate probe for %s", ticket.backend.Name)
					}
					held[ticket.backend] = ticket
				}
				if len(held) != cap {
					t.Fatalf("cycle %d, attempt %d: %d probes, want %d", cycle, attempt, len(held), cap)
				}
				for _, old := range original {
					if current, ok := held[old.backend]; ok {
						if old.generation == current.generation {
							t.Fatalf("old ticket for %s has current generation %d", old.backend.Name, old.generation)
						}
						finish(old, OutcomeSuccess)
						finish(old, OutcomeBackendFailure)
						state := f.health.backends[old.backend]
						if state.mode != passiveHalfOpen || !state.reserved {
							t.Errorf("stale outcome changed live probe for %s: %+v", old.backend.Name, state)
						}
					}
				}

				kind, want := OutcomeBackendFailure, cap
				if attempt == 2 {
					kind, want = OutcomeSuccess, 0
				}
				for _, ticket := range held {
					workers.Go(func() { finish(ticket, kind) })
				}
				workers.Wait()
				checkCount(want)
			}

			// A ticket from generation zero must also be harmless after recovery.
			want := make(map[*Backend]passiveBackend)
			for _, old := range original {
				want[old.backend] = *f.health.backends[old.backend]
			}
			// Restrict this check to tickets that actually became stale.
			for _, old := range original {
				if want[old.backend].generation != old.generation {
					finish(old, OutcomeSuccess)
					finish(old, OutcomeBackendFailure)
					if got := *f.health.backends[old.backend]; got != want[old.backend] {
						t.Errorf("stale outcomes changed recovered backend %s: %+v", old.backend.Name, got)
					}
				}
			}
			current := make([]passiveTicket, backends)
			for i := range current {
				ticket, err := f.health.choose(f.reg, f.policy, ClassLight)
				if err != nil || ticket.kind != passiveNormal {
					t.Fatalf("after recovery: ticket = %+v, error = %v", ticket, err)
				}
				current[i] = ticket
			}
			cross(current)
			checkCount(cap)
		}
	})
}

func TestPassiveAdversarialFailOpenOrderAndReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 3, 1, 2)
		wanted := 0
		f.policy = adversarialPolicy(func(_ Class, eligible []*Backend) (*Backend, error) {
			if !slices.Equal(eligible, []*Backend{f.backend[wanted]}) {
				t.Errorf("pool = %v, want only backend %d", eligible, wanted)
			}
			return f.backend[wanted], nil
		})
		selectOnly := func(index int) passiveTicket {
			t.Helper()
			for i := range f.backend {
				f.ready(i, i == index)
			}
			wanted = index
			return f.take(index, passiveNormal)
		}
		f.finish(selectOnly(0), OutcomeBackendFailure, PassiveEjected)
		time.Sleep(f.cooldown() / 2)
		f.finish(selectOnly(1), OutcomeBackendFailure, PassiveEjected)

		for i := range f.backend {
			f.ready(i, true)
		}
		wanted = 2
		f.take(2, passiveNormal)
		time.Sleep(f.cooldown() / 2)
		probe := f.take(0, passiveProbe) // An unclaimed probe bypasses the ready CLOSED pool.
		f.take(2, passiveNormal)

		f.ready(2, false)
		wanted = 1
		f.finish(f.take(1, passiveFailOpen), OutcomeSuccess, PassiveIgnored)
		f.ready(1, false)
		wanted = 0
		f.finish(f.take(0, passiveFailOpen), OutcomeBackendFailure, PassiveIgnored)
		f.ready(0, false)
		if _, err := f.health.choose(f.reg, f.policy, ClassLight); !errors.Is(err, ErrNoEligible) {
			t.Fatalf("no ready backend: %v, want ErrNoEligible", err)
		}

		time.Sleep(f.cooldown() / 2)
		f.ready(1, true)
		second := f.take(1, passiveProbe)
		f.ready(0, true)
		f.ready(0, false) // The held probe outlives a complete readiness flap.
		f.finish(probe, OutcomeSuccess, PassiveProbeResult, PassiveClosed)
		if !slices.Equal(f.reg.Eligible(), []*Backend{f.backend[1]}) {
			t.Fatal("successful probe made its backend ready")
		}
		f.finish(second, OutcomeBackendFailure, PassiveProbeResult, PassiveEjected)
		if !slices.Equal(f.reg.Eligible(), []*Backend{f.backend[1]}) {
			t.Fatal("failed probe made its backend unready")
		}
		f.ready(1, false)
		f.ready(0, true)
		f.take(0, passiveNormal) // The success applied while unready.
	})
}

func TestPassiveAdversarialPolicyAndProbePanic(t *testing.T) {
	upstreamCalls := make(chan struct{}, 4)
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls <- struct{}{}
		if r.URL.RawQuery == "prime" {
			w.WriteHeader(http.StatusInternalServerError)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	cfg.PassiveHealth = &PassiveHealthConfig{1, 1, 1}
	reg := NewRegistry(cfg.Backends)
	backend := cfg.Backends[0]
	setEligible(t, reg, backend, true)
	var picks atomic.Int32
	policy := adversarialPolicy(func(_ Class, eligible []*Backend) (*Backend, error) {
		switch picks.Add(1) {
		case 1:
			return nil, errors.New("test policy error")
		case 2:
			panic(http.ErrAbortHandler)
		}
		return eligible[0], nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	exits := make(chan any, 4)
	outcomes := make(chan Outcome, 4)
	events := make(chan PassiveEvent, 8)
	var probeStarts atomic.Int32
	h := NewProxy(cfg, reg, policy,
		WithOutcomeConsumer(func(o Outcome) { outcomes <- o }),
		WithPassiveEvents(func(e PassiveEvent) {
			events <- e
			if e.Kind == PassiveProbeStarted && probeStarts.Add(1) == 1 {
				panic(http.ErrAbortHandler)
			}
		}),
	)
	server := servePassiveAdversarial(t, cfg, h, exits)
	get := func(path string, status int, panicValue any) {
		t.Helper()
		adversarialRequestStatus(t, server, path, status)
		checkAdversarialExit(t, ctx, exits, panicValue)
		checkActiveWork(t, reg, backend.Name, 0)
	}
	get("/light", http.StatusBadGateway, nil)
	get("/light", 0, http.ErrAbortHandler)
	if len(upstreamCalls)+len(outcomes)+len(events) != 0 {
		t.Fatal("policy exits recorded upstream work or a passive outcome")
	}

	get("/light?prime", http.StatusInternalServerError, nil)
	awaitAdversarial(t, ctx, outcomes, "priming outcome")
	awaitAdversarial(t, ctx, upstreamCalls, "priming upstream call")
	if e := awaitAdversarial(t, ctx, events, "ejection"); e.Kind != PassiveEjected {
		t.Fatalf("priming event = %+v, want ejected", e)
	}
	time.Sleep(time.Duration(cfg.PassiveHealth.CooldownMS) * time.Millisecond)
	get("/light", 0, http.ErrAbortHandler)
	for _, kind := range []PassiveEventKind{PassiveProbeStarted, PassiveProbeResult} {
		want := PassiveEvent{kind, Outcome{ClassLight, backend, OutcomeNone}}
		if got := awaitAdversarial(t, ctx, events, string(kind)); got != want {
			t.Errorf("panic event = %+v, want %+v", got, want)
		}
	}
	if len(upstreamCalls)+len(outcomes)+len(events) != 0 {
		t.Fatal("panic before forwarding produced upstream work or an extra event")
	}
	get("/light", http.StatusNoContent, nil)
	for _, kind := range []PassiveEventKind{PassiveProbeStarted, PassiveProbeResult, PassiveClosed} {
		if got := awaitAdversarial(t, ctx, events, string(kind)); got.Kind != kind {
			t.Errorf("recovery event = %+v, want %s", got, kind)
		}
	}
	if len(upstreamCalls) != 1 || len(outcomes) != 1 || len(events) != 0 || picks.Load() != 3 {
		t.Fatalf("after recovery: upstream calls=%d outcomes=%d events=%d policy picks=%d",
			len(upstreamCalls), len(outcomes), len(events), picks.Load())
	}
}

func adversarialRequestStatus(t *testing.T, server *httptest.Server, path string, status int) {
	t.Helper()
	// A reused downstream connection lets the test client replay an aborted GET.
	server.Client().CloseIdleConnections()
	res, err := server.Client().Get(server.URL + path)
	if err != nil {
		if status != 0 {
			t.Fatalf("request %s failed: %v", path, err)
		}
		return
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		t.Fatalf("request %s = %d, want %d", path, res.StatusCode, status)
	}
}

// AC-44 requires delivery to every registered consumer.
func TestPassiveAdversarialCallbackFanout_BrokenClaim6(t *testing.T) {
	for _, source := range []string{"outcome consumer", "probe result event"} {
		t.Run(source, func(t *testing.T) {
			upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RawQuery == "prime" {
					w.WriteHeader(http.StatusInternalServerError)
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			cfg := proxyTestConfig(t, upstream.URL)
			cfg.PassiveHealth = &PassiveHealthConfig{1, 1, 1}
			reg := NewRegistry(cfg.Backends)
			backend := cfg.Backends[0]
			setEligible(t, reg, backend, true)
			exits := make(chan any, 4)
			first, second := make(chan Outcome, 4), make(chan Outcome, 4)
			events := make(chan PassiveEvent, 8)
			var panicked atomic.Bool
			h := NewProxy(cfg, reg, new(RoundRobin),
				WithOutcomeConsumer(func(o Outcome) {
					first <- o
					if source == "outcome consumer" && o.Kind == OutcomeSuccess && panicked.CompareAndSwap(false, true) {
						panic(http.ErrAbortHandler)
					}
				}),
				WithOutcomeConsumer(func(o Outcome) { second <- o }),
				WithPassiveEvents(func(e PassiveEvent) {
					events <- e
					if source == "probe result event" && e.Kind == PassiveProbeResult && panicked.CompareAndSwap(false, true) {
						panic(http.ErrAbortHandler)
					}
				}),
			)
			server := servePassiveAdversarial(t, cfg, h, exits)
			ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
			defer cancel()
			adversarialRequestStatus(t, server, "/light?prime", http.StatusInternalServerError)
			checkAdversarialExit(t, ctx, exits, nil)
			awaitAdversarial(t, ctx, first, "priming first consumer")
			awaitAdversarial(t, ctx, second, "priming second consumer")
			awaitAdversarial(t, ctx, events, "priming ejection")
			time.Sleep(time.Duration(cfg.PassiveHealth.CooldownMS) * time.Millisecond)

			// The callback may be isolated or may abort the HTTP response.
			// Either way all consumers must see the already-computed outcome.
			server.Client().CloseIdleConnections()
			res, err := server.Client().Get(server.URL + "/light")
			if res != nil {
				res.Body.Close()
				if err != nil || res.StatusCode != http.StatusNoContent {
					t.Errorf("reply after callback panic = %d, %v", res.StatusCode, err)
				}
			}
			if got := awaitAdversarial(t, ctx, exits, "callback panic exit"); got != nil && got != http.ErrAbortHandler {
				t.Errorf("unexpected panic: %v", got)
			}
			if !panicked.Load() {
				t.Fatal("callback did not execute its panic")
			}
			checkActiveWork(t, reg, backend.Name, 0)
			want := Outcome{ClassLight, backend, OutcomeSuccess}
			for i, consumer := range []chan Outcome{first, second} {
				got := drainPassiveAdversarial(consumer)
				if !slices.Equal(got, []Outcome{want}) {
					t.Errorf("consumer %d received %v, want exactly one success %+v", i+1, got, want)
				}
			}
			got := drainPassiveAdversarial(events)
			wantEvents := []PassiveEvent{
				{PassiveProbeStarted, Outcome{ClassLight, backend, OutcomeNone}},
				{PassiveProbeResult, want},
				{PassiveClosed, want},
			}
			if !slices.Equal(got, wantEvents) {
				t.Errorf("probe callbacks = %+v, want %+v", got, wantEvents)
			}

			adversarialRequestStatus(t, server, "/light", http.StatusNoContent)
			checkAdversarialExit(t, ctx, exits, nil)
			if got := drainPassiveAdversarial(events); len(got) != 0 {
				t.Errorf("probe reservation or transition persisted after panic: %+v", got)
			}
			checkActiveWork(t, reg, backend.Name, 0)
		})
	}
}

func drainPassiveAdversarial[T any](ch <-chan T) []T {
	var events []T
	for len(ch) != 0 {
		events = append(events, <-ch)
	}
	return events
}

// The event stream in ADR-11 §8 must distinguish transitions and fail-open
// intervals even when the decision's outcome alone cannot reconstruct them.
func TestPassiveAdversarialEventTimeline_BrokenClaim10(t *testing.T) {
	t.Parallel()
	upstream := startActiveWorkServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "failure" {
			w.WriteHeader(http.StatusInternalServerError)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	cfg := proxyTestConfig(t, upstream.URL)
	cfg.PassiveHealth = &PassiveHealthConfig{2, 1000, 1}
	reg := NewRegistry(cfg.Backends)
	backend := cfg.Backends[0]
	setEligible(t, reg, backend, true)
	exits := make(chan any, 8)
	events := make(chan PassiveEvent, 16)
	server := servePassiveAdversarial(t, cfg, NewProxy(cfg, reg, new(RoundRobin),
		WithPassiveEvents(func(e PassiveEvent) { events <- e })), exits)
	ctx, cancel := context.WithTimeout(t.Context(), activeWorkTimeout)
	defer cancel()
	get := func(path string, status int) {
		t.Helper()
		adversarialRequestStatus(t, server, path, status)
		checkAdversarialExit(t, ctx, exits, nil)
	}
	get("/light?failure", http.StatusInternalServerError)
	get("/light", http.StatusNoContent) // Reset a streak of one.
	get("/light?failure", http.StatusInternalServerError)
	get("/light?failure", http.StatusInternalServerError) // Eject.
	get("/light", http.StatusNoContent)                   // Start fail-open and ignore its success.
	time.Sleep(time.Duration(cfg.PassiveHealth.CooldownMS) * time.Millisecond)
	get("/light?failure", http.StatusInternalServerError) // Half-open, probe fails, reopens.
	setEligible(t, reg, backend, false)
	get("/light", http.StatusServiceUnavailable) // End fail-open without a forwarded request.

	got := drainPassiveAdversarial(events)
	kinds := make([]PassiveEventKind, 0, len(got))
	for _, e := range got {
		kinds = append(kinds, e.Kind)
	}
	want := []PassiveEventKind{
		"streak_reset", PassiveEjected, "fail_open_start", PassiveIgnored, "half_open",
		PassiveProbeStarted, PassiveProbeResult, PassiveEjected, "fail_open_end",
	}
	if !slices.Equal(kinds, want) {
		t.Errorf("event order = %v, want %v per ADR-11 §8", kinds, want)
	}
	// Reopening is currently reported as an ejection after the failed result.
	// Probe reopens without moving another backend out of the CLOSED pool.
	for i, e := range got {
		if e.Kind == PassiveProbeResult {
			want := PassiveEvent{PassiveEjected, Outcome{ClassLight, backend, OutcomeBackendFailure}}
			if e.Outcome != want.Outcome || i+1 >= len(got) || got[i+1] != want {
				t.Errorf("failed probe result and reopening = %+v, want result followed by %+v", got[i:], want)
			}
		}
	}
}
