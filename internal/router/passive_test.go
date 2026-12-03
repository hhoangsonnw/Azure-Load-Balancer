package router

import (
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type passiveFixture struct {
	t       *testing.T
	reg     *Registry
	health  *passiveHealth
	policy  Policy
	backend []*Backend
	events  []PassiveEvent
}

func newPassiveFixture(t *testing.T, count, threshold, cap int) *passiveFixture {
	f := &passiveFixture{t: t, policy: new(RoundRobin)}
	for i := range count {
		f.backend = append(f.backend, &Backend{Name: strconv.Itoa(i)})
	}
	f.reg = NewRegistry(f.backend)
	for i := range count {
		f.ready(i, true)
	}
	f.health = newPassiveHealth(PassiveHealthConfig{threshold, 10, cap}, f.backend, &f.reg.eventSeq, func(event PassiveEvent) {
		f.events = append(f.events, event)
	})
	return f
}

func (f *passiveFixture) ready(index int, ready bool) {
	f.t.Helper()
	setEligible(f.t, f.reg, f.backend[index], ready)
}

func (f *passiveFixture) take(index int, kind passiveKind) passiveTicket {
	f.t.Helper()
	ticket, err := f.health.choose(f.reg, f.policy, ClassLight)
	if err != nil || ticket.backend != f.backend[index] || ticket.kind != kind {
		f.t.Fatalf("ticket = %+v, %v, want backend %d and kind %d", ticket, err, index, kind)
	}
	return ticket
}

func (f *passiveFixture) finish(ticket passiveTicket, kind OutcomeKind, want ...PassiveEventKind) {
	f.t.Helper()
	f.events = nil
	outcome := Outcome{Class: ClassLight, Backend: ticket.backend, Kind: kind}
	f.health.finish(ticket, outcome)
	var events []PassiveEventKind
	for _, event := range f.events {
		if event.Outcome != outcome {
			f.t.Errorf("event outcome = %+v, want %+v", event.Outcome, outcome)
		}
		events = append(events, event.Kind)
	}
	if !slices.Equal(events, want) {
		f.t.Fatalf("events = %v, want %v", events, want)
	}
}

func (f *passiveFixture) cooldown() time.Duration {
	return time.Duration(f.health.config.CooldownMS) * time.Millisecond
}

func TestPassiveState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 1, 1, 1)
		ticket := f.take(0, passiveNormal)
		if ticket.generation != 0 {
			t.Fatalf("starting generation = %d", ticket.generation)
		}
		f.finish(ticket, OutcomeBackendFailure, PassiveEjected)
		time.Sleep(f.cooldown() - time.Nanosecond)
		if got := f.take(0, passiveFailOpen); got.generation != 1 {
			t.Fatalf("OPEN generation = %d, want 1", got.generation)
		}
		time.Sleep(time.Nanosecond)
		probe := f.take(0, passiveProbe)
		if probe.generation != 1 {
			t.Fatalf("HALF-OPEN generation = %d, want 1", probe.generation)
		}
		f.finish(probe, OutcomeBackendFailure, PassiveProbeResult)
		time.Sleep(f.cooldown() - time.Nanosecond)
		if got := f.take(0, passiveFailOpen); got.generation != 2 {
			t.Fatalf("reopened generation = %d, want 2", got.generation)
		}
		time.Sleep(time.Nanosecond)
		f.finish(f.take(0, passiveProbe), OutcomeSuccess, PassiveProbeResult, PassiveClosed)
		if got := f.take(0, passiveNormal); got.generation != 3 {
			t.Fatalf("closed generation = %d, want 3", got.generation)
		}
	})
}

func TestPassiveEligibility(t *testing.T) {
	t.Run("cap includes unready and all failures keep traffic moving", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newPassiveFixture(t, 3, 1, 1)
			f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
			f.ready(0, false)
			for _, index := range []int{2, 1, 2, 1} {
				f.finish(f.take(index, passiveNormal), OutcomeBackendFailure, PassiveEjectionBlocked)
			}
			f.ready(1, false)
			f.ready(2, false)
			time.Sleep(f.cooldown())
			if _, err := f.health.choose(f.reg, f.policy, ClassLight); err != ErrNoEligible {
				t.Fatalf("no ready backends error = %v, want ErrNoEligible", err)
			}
			state := f.health.backends[f.backend[0]]
			if state.mode != passiveOpen {
				t.Fatalf("no-ready selection advanced state to %d", state.mode)
			}
			f.ready(2, true)
			f.finish(f.take(2, passiveNormal), OutcomeBackendFailure, PassiveEjectionBlocked)
			if state.mode != passiveHalfOpen || state.reserved {
				t.Fatal("expired unready backend must advance without claiming a probe")
			}
			f.ready(0, true)
			f.finish(f.take(0, passiveProbe), OutcomeSuccess, PassiveProbeResult, PassiveClosed)
			f.policy = adversarialPolicy(func(_ Class, eligible []*Backend) (*Backend, error) {
				return eligible[len(eligible)-1], nil
			})
			f.finish(f.take(2, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		})
	})
	t.Run("fail open prefers OPEN over reserved HALF-OPEN", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newPassiveFixture(t, 2, 1, 2)
			f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
			time.Sleep(time.Nanosecond)
			f.finish(f.take(1, passiveNormal), OutcomeBackendFailure, PassiveEjected)
			time.Sleep(f.cooldown() - time.Nanosecond)
			probe := f.take(0, passiveProbe)
			f.finish(f.take(1, passiveFailOpen), OutcomeSuccess, PassiveIgnored)
			time.Sleep(time.Nanosecond)
			secondProbe := f.take(1, passiveProbe)
			f.finish(f.take(1, passiveFailOpen), OutcomeBackendFailure, PassiveIgnored)
			f.finish(f.take(0, passiveFailOpen), OutcomeSuccess, PassiveIgnored)
			f.finish(probe, OutcomeSuccess, PassiveProbeResult, PassiveClosed)
			f.finish(secondProbe, OutcomeBackendFailure, PassiveProbeResult)
			f.take(0, passiveNormal)
		})
	})
	t.Run("policy cannot choose an ejected backend outside the pool", func(t *testing.T) {
		f := newPassiveFixture(t, 2, 1, 1)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		f.policy = adversarialPolicy(func(_ Class, eligible []*Backend) (*Backend, error) {
			eligible[0] = f.backend[0]
			return eligible[0], nil
		})
		if _, err := f.health.choose(f.reg, f.policy, ClassLight); err == nil {
			t.Fatal("policy picked an ineligible backend")
		}
	})
}

func TestPassiveDisabled(t *testing.T) {
	upstream := func(status int, label string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(label))
		}))
		t.Cleanup(server.Close)
		return server
	}
	a, b := upstream(500, "a"), upstream(200, "b")
	cfg := proxyTestConfig(t, a.URL, b.URL)
	reg := NewRegistry(cfg.Backends)
	for _, backend := range cfg.Backends {
		setEligible(t, reg, backend, true)
	}
	proxy := NewProxy(cfg, reg, new(RoundRobin), WithPassiveEvents(func(event PassiveEvent) {
		t.Errorf("passive event while absent: %+v", event)
	}))
	for range 2 {
		serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), 500, "a")
		serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), 200, "b")
	}
	for _, backend := range cfg.Backends {
		setEligible(t, reg, backend, false)
	}
	serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), 503, "")
}

func TestPassiveProbation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 3, 1, 2)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		f.finish(f.take(2, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		time.Sleep(f.cooldown())
		var picks int
		f.policy = adversarialPolicy(func(_ Class, eligible []*Backend) (*Backend, error) {
			picks++
			return eligible[0], nil
		})
		probe := f.take(0, passiveProbe) // Same cooldown end, first in configured order.
		time.Sleep(time.Nanosecond)
		f.finish(probe, OutcomeClient, PassiveProbeResult)
		probe = f.take(2, passiveProbe) // Waited longer than the just released backend.
		f.ready(2, false)
		f.finish(f.take(0, passiveProbe), OutcomeAmbiguous, PassiveProbeResult)
		f.finish(f.take(0, passiveProbe), OutcomeNone, PassiveProbeResult)
		f.finish(f.take(0, passiveProbe), OutcomeSuccess, PassiveProbeResult, PassiveClosed)
		if picks != 0 {
			t.Fatalf("policy called %d times for probes", picks)
		}
		f.take(0, passiveNormal)
		f.finish(probe, OutcomeSuccess, PassiveProbeResult, PassiveClosed)
		if slices.Contains(f.reg.Eligible(), f.backend[2]) {
			t.Fatal("probe success restored active readiness")
		}
		f.ready(0, false)
		f.ready(1, false)
		f.ready(2, true)
		f.take(2, passiveNormal) // The in-flight probe closed it while unready.
	})
}

func TestPassiveConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 1, 1, 1)
		var ejections, ignored atomic.Int32
		f.health.observe = func(event PassiveEvent) {
			switch event.Kind {
			case PassiveEjected:
				ejections.Add(1)
			case PassiveIgnored:
				ignored.Add(1)
			}
		}
		const requests = 16
		old := f.take(0, passiveNormal)
		var workers sync.WaitGroup
		for range requests {
			workers.Go(func() {
				f.health.finish(old, Outcome{Kind: OutcomeBackendFailure, Backend: old.backend})
			})
		}
		workers.Wait()
		if ejections.Load() != 1 || ignored.Load() != requests-1 {
			t.Fatalf("ejections = %d, ignored = %d", ejections.Load(), ignored.Load())
		}

		time.Sleep(f.cooldown())
		var claimed atomic.Int32
		for range requests {
			workers.Go(func() {
				ticket, err := f.health.choose(f.reg, f.policy, ClassLight)
				if err != nil || ticket.kind == passiveNormal {
					t.Errorf("ticket = %+v, error = %v", ticket, err)
				}
				if ticket.kind == passiveProbe {
					claimed.Add(1)
				} else {
					f.health.finish(ticket, Outcome{Kind: OutcomeSuccess, Backend: old.backend})
				}
			})
		}
		workers.Wait()
		if claimed.Load() != 1 || !f.health.backends[old.backend].reserved {
			t.Fatalf("recovery claims = %d, want exactly one reservation held", claimed.Load())
		}
		f.health.finish(old, Outcome{Kind: OutcomeSuccess, Backend: old.backend})
		if f.health.backends[old.backend].mode != passiveHalfOpen || !f.health.backends[old.backend].reserved {
			t.Fatal("old request resolved probation")
		}
	})
}

func TestPassiveProbationLongestWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 2, 1, 2)
		backendZero := f.take(0, passiveNormal)
		f.finish(f.take(1, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		time.Sleep(time.Nanosecond)
		f.finish(backendZero, OutcomeBackendFailure, PassiveEjected)
		time.Sleep(f.cooldown())
		f.take(1, passiveProbe)
		f.take(0, passiveProbe)
	})
}

func TestPassiveContractCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 2, 1, 1)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		for range 2 {
			time.Sleep(f.cooldown() - time.Nanosecond)
			f.take(1, passiveNormal)
			time.Sleep(time.Nanosecond)
			f.finish(f.take(0, passiveProbe), OutcomeBackendFailure, PassiveProbeResult)
		}
	})
}

func TestPassiveContractConcurrentThreshold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 1, 2, 1)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure)
		events := make(chan PassiveEvent, 2)
		f.health.observe = func(event PassiveEvent) { events <- event }
		start := make(chan struct{})
		var workers sync.WaitGroup
		for range 2 {
			ticket := f.take(0, passiveNormal)
			workers.Go(func() {
				<-start
				f.health.finish(ticket, Outcome{ClassLight, ticket.backend, OutcomeBackendFailure})
			})
		}
		close(start)
		workers.Wait()
		close(events)
		var kinds []PassiveEventKind
		for event := range events {
			kinds = append(kinds, event.Kind)
		}
		slices.Sort(kinds)
		if want := []PassiveEventKind{PassiveEjected, PassiveIgnored}; !slices.Equal(kinds, want) {
			t.Fatalf("events = %v, want one ejection and one stale outcome", kinds)
		}
	})
}

func TestPassiveContractSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 1, 1, 1)
		initial := f.take(0, passiveNormal)
		picking, continuePick := make(chan struct{}), make(chan struct{})
		chosen := make(chan passiveTicket, 1)
		go func() {
			ticket, err := f.health.choose(f.reg, adversarialPolicy(func(_ Class, eligible []*Backend) (*Backend, error) {
				close(picking)
				<-continuePick
				return eligible[0], nil
			}), ClassLight)
			if err != nil {
				t.Error(err)
			}
			chosen <- ticket
		}()
		<-picking
		f.finish(initial, OutcomeBackendFailure, PassiveEjected)
		time.Sleep(f.cooldown())
		f.finish(f.take(0, passiveProbe), OutcomeSuccess, PassiveProbeResult, PassiveClosed)
		close(continuePick)
		stale := <-chosen
		if stale.generation != initial.generation {
			t.Fatalf("policy's ticket generation = %d, want snapshot %d", stale.generation, initial.generation)
		}
		f.finish(stale, OutcomeBackendFailure, PassiveIgnored)
		f.finish(stale, OutcomeSuccess, PassiveIgnored)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
	})
}

func TestPassiveContractStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 1, 2, 1)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure)
		f.finish(f.take(0, passiveNormal), OutcomeSuccess, PassiveStreakReset)
		for _, outcome := range []OutcomeKind{OutcomeBackendFailure, OutcomeClient, OutcomeAmbiguous, OutcomeNone} {
			f.finish(f.take(0, passiveNormal), outcome)
		}
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		time.Sleep(f.cooldown())
		f.finish(f.take(0, passiveProbe), OutcomeSuccess, PassiveProbeResult, PassiveClosed)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
	})
}

func TestPassiveContractBlockedEjectionRetainsStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 2, 2, 1)
		f.ready(1, false)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		f.ready(1, true)
		f.finish(f.take(1, passiveNormal), OutcomeBackendFailure)
		f.finish(f.take(1, passiveNormal), OutcomeBackendFailure, PassiveEjectionBlocked)
		time.Sleep(f.cooldown())
		f.finish(f.take(0, passiveProbe), OutcomeSuccess, PassiveProbeResult, PassiveClosed)
		f.ready(0, false)
		f.finish(f.take(1, passiveNormal), OutcomeBackendFailure, PassiveEjected)
	})
}

func TestPassiveContractConfig(t *testing.T) {
	for _, tc := range []struct {
		name, block, field string
		want               *PassiveHealthConfig
	}{
		{name: "absent"},
		{name: "configured", block: `{"consecutive_failures":2,"cooldown_ms":10,"max_ejected":1}`, want: &PassiveHealthConfig{2, 10, 1}},
		{name: "null", block: "null", field: "passive_health"},
		{name: "array", block: "[]", field: "passive_health"},
		{name: "missing threshold", block: `{"cooldown_ms":10,"max_ejected":1}`, field: "consecutive_failures"},
		{name: "missing cooldown", block: `{"consecutive_failures":2,"max_ejected":1}`, field: "cooldown_ms"},
		{name: "missing cap", block: `{"consecutive_failures":2,"cooldown_ms":10}`, field: "max_ejected"},
		{name: "zero threshold", block: `{"consecutive_failures":0,"cooldown_ms":10,"max_ejected":1}`, field: "consecutive_failures"},
		{name: "negative threshold", block: `{"consecutive_failures":-1,"cooldown_ms":10,"max_ejected":1}`, field: "consecutive_failures"},
		{name: "null threshold", block: `{"consecutive_failures":null,"cooldown_ms":10,"max_ejected":1}`, field: "consecutive_failures"},
		{name: "zero cooldown", block: `{"consecutive_failures":2,"cooldown_ms":0,"max_ejected":1}`, field: "cooldown_ms"},
		{name: "negative cooldown", block: `{"consecutive_failures":2,"cooldown_ms":-1,"max_ejected":1}`, field: "cooldown_ms"},
		{name: "overflow cooldown", block: `{"consecutive_failures":2,"cooldown_ms":` + strconv.FormatInt(math.MaxInt64/int64(time.Millisecond)+1, 10) + `,"max_ejected":1}`, field: "cooldown_ms"},
		{name: "zero cap", block: `{"consecutive_failures":2,"cooldown_ms":10,"max_ejected":0}`, field: "max_ejected"},
		{name: "negative cap", block: `{"consecutive_failures":2,"cooldown_ms":10,"max_ejected":-1}`, field: "max_ejected"},
		{name: "unknown field", block: `{"consecutive_failures":2,"cooldown_ms":10,"max_ejected":1,"probes":2}`, field: "probes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := routerConfig
			if tc.block != "" {
				input = strings.Replace(input, `"backends":`, `"passive_health":`+tc.block+`,"backends":`, 1)
			}
			cfg, err := LoadConfig(strings.NewReader(input))
			if tc.field != "" {
				if err == nil || !strings.Contains(err.Error(), tc.field) {
					t.Fatalf("error = %v, want %s", err, tc.field)
				}
				return
			}
			if err != nil || (cfg.PassiveHealth == nil) != (tc.want == nil) ||
				(tc.want != nil && *cfg.PassiveHealth != *tc.want) {
				t.Fatalf("passive config = %+v, %v, want %+v", cfg.PassiveHealth, err, tc.want)
			}
		})
	}
}

func TestPassiveProbationLRT(t *testing.T) {
	for _, measured := range []bool{false, true} {
		name := "broken from start"
		if measured {
			name = "measured fast then broken"
		}
		t.Run(name, func(t *testing.T) {
			var fail atomic.Bool
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/readyz" && fail.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer a.Close()
			b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("healthy"))
			}))
			defer b.Close()
			cfg := proxyTestConfig(t, a.URL, b.URL)
			cfg.PassiveHealth = &PassiveHealthConfig{2, time.Hour.Milliseconds(), 1}
			reg := NewRegistry(cfg.Backends)
			policy := NewLeastResponseTime(reg, cfg.LRTEWMAAlpha)
			policy.Observe(ClassLight, cfg.Backends[1], time.Minute)
			var events []PassiveEvent
			proxy := NewProxy(cfg, reg, policy, WithPassiveEvents(func(event PassiveEvent) { events = append(events, event) }))
			for _, backend := range cfg.Backends {
				setEligible(t, reg, backend, true)
			}
			if measured {
				serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), 204, "")
				if got := policy.averages[latencyKey{ClassLight, cfg.Backends[0]}]; got <= 0 || got >= float64(time.Minute) {
					t.Fatalf("fast backend latency = %v", time.Duration(got))
				}
			}
			fail.Store(true)
			for range cfg.PassiveHealth.ConsecutiveFailures {
				serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), 503, "")
			}
			serve(t, proxy, httptest.NewRequest(http.MethodGet, "/light", nil), 200, "healthy")
			res, err := a.Client().Get(a.URL + "/readyz")
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 204 || !slices.Equal(reg.Eligible(), cfg.Backends) {
				t.Fatal("ejection changed readiness")
			}
			want := PassiveEvent{Kind: PassiveEjected, Outcome: Outcome{ClassLight, cfg.Backends[0], OutcomeBackendFailure}}
			if len(events) != 1 || events[0].Kind != want.Kind || events[0].Outcome != want.Outcome {
				t.Fatalf("events = %+v, want %+v", events, want)
			}
		})
	}
}
