package main

import (
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func TestPassiveIntegration(t *testing.T) {
	policies := []string{"rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay"}
	matrix := func(t *testing.T, policy string, awareness bool) {
		t.Helper()
		t.Run("stopped_worker", func(t *testing.T) {
			t.Parallel()
			integrationStopped(t, policy, awareness)
		})
		t.Run("workload_fault", func(t *testing.T) {
			t.Parallel()
			integrationEjection(t, policy, awareness,
				integrationBehavior{status: http.StatusInternalServerError}, http.StatusInternalServerError, "upstream_status")
		})
		t.Run("slowdown", func(t *testing.T) {
			t.Run("below_both_timeouts", func(t *testing.T) {
				t.Parallel()
				integrationBelowDeadline(t, policy, awareness)
			})
			t.Run("response_header_timeout", func(t *testing.T) {
				t.Parallel()
				integrationEjection(t, policy, awareness,
					integrationBehavior{delay: 2 * integrationDeadline}, http.StatusBadGateway, "transport_failure")
			})
			t.Run("forwarding_deadline_during_body", func(t *testing.T) {
				t.Parallel()
				integrationEjection(t, policy, awareness,
					integrationBehavior{stall: true}, http.StatusOK, "deadline")
			})
		})
	}
	for _, policy := range policies {
		t.Run(policy, func(t *testing.T) {
			t.Parallel()
			if policy == "halb" {
				t.Run("halb_outcomes", func(t *testing.T) {
					for _, awareness := range []struct {
						name    string
						enabled bool
					}{{"error_awareness_on", true}, {"error_awareness_off", false}} {
						t.Run(awareness.name, func(t *testing.T) {
							t.Parallel()
							matrix(t, policy, awareness.enabled)
						})
					}
				})
				return
			}
			matrix(t, policy, true)
		})
	}
	t.Run("slow_start", func(t *testing.T) {
		t.Parallel()
		for _, policy := range policies {
			t.Run(policy, func(t *testing.T) {
				for _, recovery := range []string{"readiness_recovery", "passive_probe"} {
					t.Run(recovery, func(t *testing.T) {
						integrationSlowStart(t, policy, recovery)
					})
				}
			})
		}
	})
	t.Run("event_file", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []struct {
			name    string
			enabled bool
		}{{"passive_on", true}, {"passive_off", false}} {
			t.Run(mode.name, func(t *testing.T) {
				workers := integrationWorkers(t, 1)
				a := workers[0]
				a.unready.Store(true)
				synctest.Test(t, func(t *testing.T) {
					p := newIntegrationProxy(t, "rr", workers, mode.enabled, true)
					p.request(t).check(t, "", http.StatusServiceUnavailable, false)
					if got := p.events(t); len(got) != 0 {
						t.Fatalf("events in the no-event run = %v", got)
					}
					a.unready.Store(false)
					p.ready(t, a.name)
					p.request(t).check(t, a.name, http.StatusOK, false)
					synctest.Wait()
					events := p.events(t)
					if len(events) != 1 || events[0].Kind != router.ReadinessChanged ||
						events[0].Backend != a.name || events[0].Cause != "probe_success" ||
						events[0].Ready == nil || !*events[0].Ready {
						t.Fatalf("events after readiness join = %+v", events)
					}
				})
			})
		}
		t.Run("fail_open_respects_readiness", integrationFailOpen)
	})
}

func integrationStopped(t *testing.T, policy string, awareness bool) {
	workers := integrationWorkers(t, 3)
	a, b, c := workers[0], workers[1], workers[2]
	// Start the replacement listener outside the bubble, like the original.
	restart, restarted := make(chan struct{}), make(chan error, 1)
	go func() {
		select {
		case <-restart:
			restarted <- a.restart(t)
		case <-t.Context().Done():
		}
	}()
	synctest.Test(t, func(t *testing.T) {
		p := newIntegrationProxy(t, policy, workers, true, awareness)
		p.ready(t, a.name, b.name, c.name)
		a.server.Close()

		// Fewer than five requests can fail before readiness exclusion, so a
		// restart should restore routing without waiting for a passive probe.
		observations := make(map[integrationObservation]int)
		failures := 0
		replies := p.clients(t, integrationThreshold-1)
		for range integrationThreshold - 1 {
			reply := <-replies
			if reply.status == http.StatusBadGateway {
				reply.check(t, "", http.StatusBadGateway, false)
				failures++
				observations[integrationObservation{a.name, router.ClassLight, router.OutcomeBackendFailure}]++
				continue
			}
			integrationSuccess(t, reply, observations, b.name, c.name)
		}
		if failures == 0 {
			t.Fatal("the stopped listener did not produce a client-visible connection failure")
		}
		p.assertHALB(t, observations)

		p.ready(t, b.name, c.name)
		integrationSuccesses(t, p, integrationThreshold, b.name, c.name)
		close(restart)
		if err := <-restarted; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.server.Close)
		p.ready(t, a.name, b.name, c.name)
		if policy == "halb" {
			synctest.Sleep(integrationRamp) // The slow-start subtest checks admission during this window.
		}
		seen := integrationSuccesses(t, p, 3*integrationThreshold, a.name, b.name, c.name)
		if seen[a.name] == 0 {
			t.Errorf("restarted worker %s received no requests", a.name)
		}
		p.stop()
		var readiness []bool
		var resets int
		for _, event := range p.events(t) {
			switch event.Kind {
			case router.ReadinessChanged:
				if event.Backend == a.name {
					if event.Ready == nil || event.Cause != map[bool]string{true: "probe_success", false: "probe_failure"}[*event.Ready] {
						t.Fatalf("invalid readiness transition: %+v", event)
					}
					readiness = append(readiness, *event.Ready)
				}
			case router.PassiveStreakReset:
				resets++
				if event.Backend != a.name || event.Outcome != "success" || event.Cause != "upstream_status" || event.Failures != failures {
					t.Errorf("restart reset = %+v, want %d connection failures preserved across readiness changes", event, failures)
				}
			default:
				t.Errorf("unexpected passive transition for a short stop: %+v", event)
			}
		}
		if resets != 1 || !slices.Equal(readiness, []bool{true, false, true}) {
			t.Errorf("streak resets = %d, readiness = %v, want one reset and join/exclude/rejoin", resets, readiness)
		}
	})
}

func integrationSuccess(t *testing.T, reply integrationReply, observations map[integrationObservation]int, allowed ...string) {
	t.Helper()
	if !slices.Contains(allowed, reply.backend) {
		t.Errorf("reply reached %q, want one of %v", reply.backend, allowed)
	}
	reply.check(t, reply.backend, http.StatusOK, false)
	if observations != nil {
		observations[integrationObservation{reply.backend, router.ClassLight, router.OutcomeSuccess}]++
	}
}

func integrationSuccesses(t *testing.T, p *integrationProxy, count int, allowed ...string) map[string]int {
	t.Helper()
	observations := make(map[integrationObservation]int)
	hits := make(map[string]int)
	replies := p.clients(t, count)
	for range count {
		reply := <-replies
		integrationSuccess(t, reply, observations, allowed...)
		hits[reply.backend]++
	}
	p.assertHALB(t, observations)
	return hits
}

func integrationBelowDeadline(t *testing.T, policy string, awareness bool) {
	workers := integrationWorkers(t, 3)
	a, b, c := workers[0], workers[1], workers[2]
	a.behavior.Store(&integrationBehavior{delay: integrationHeaders / 4})
	p := newIntegrationProxy(t, policy, workers, true, awareness)
	p.ready(t, a.name, b.name, c.name)
	// Each latency policy samples the unmeasured workers before comparing
	// their successful response times. Keep capacity equal for sequential picks.
	hits := make(map[string]int)
	get := func() string {
		reply := p.request(t)
		observations := make(map[integrationObservation]int)
		integrationSuccess(t, reply, observations, a.name, b.name, c.name)
		p.assertHALB(t, observations)
		hits[reply.backend]++
		return reply.backend
	}
	for range 3 * integrationThreshold {
		get()
	}
	if hits[a.name] == 0 || hits[b.name] == 0 || hits[c.name] == 0 {
		t.Fatalf("initial workload did not reach every backend: %v", hits)
	}
	if policy == "lrt" || policy == "lrt-decay" {
		for range 3 * integrationThreshold {
			if got := get(); got == a.name {
				t.Errorf("%s picked the slower backend %q after observing its successful latency", policy, got)
			}
		}
	}
	for _, event := range p.events(t) {
		if event.Kind != router.ReadinessChanged {
			t.Errorf("slow successful responses emitted a passive event: %+v", event)
		}
	}
}

func integrationEjection(t *testing.T, policy string, awareness bool, fault integrationBehavior, status int, cause string) {
	workers := integrationWorkers(t, 3)
	a, b, c := workers[0], workers[1], workers[2]
	p := newIntegrationProxy(t, policy, workers, true, awareness)
	p.ready(t, a.name, b.name, c.name)
	if p.halb != nil && cause == "upstream_status" {
		// Give the target a latency sample and enough CPU headroom to keep
		// receiving requests as its error estimate rises.
		p.enableHALBScoring(t, 0, 1, 1)
		if hits := integrationSuccesses(t, p, len(workers), a.name, b.name, c.name); hits[a.name] == 0 {
			t.Fatalf("HALB warmup did not reach %s: %v", a.name, hits)
		}
	}
	a.behavior.Store(&fault)
	integrationStrike(t, p, a.name, b.name, c.name, status, fault.stall)
	ejections := integrationEvents(p.events(t), router.PassiveEjected)
	if len(ejections) != 1 || ejections[0].Backend != a.name || ejections[0].Failures != integrationThreshold ||
		ejections[0].Outcome != "backend_failure" || ejections[0].Cause != cause {
		t.Fatalf("ejection = %+v, want %s after %d %s failures", ejections, a.name, integrationThreshold, cause)
	}
	p.ready(t, a.name, b.name, c.name)

	t.Run("concurrency", func(t *testing.T) {
		b.behavior.Store(&fault)
		c.behavior.Store(&fault)
		observations := make(map[integrationObservation]int)
		const count = 2*integrationThreshold - 1 // One of the two eligible workers must reach the threshold.
		replies := p.clients(t, count)
		for range count {
			reply := <-replies
			if reply.backend != b.name && reply.backend != c.name {
				t.Errorf("ejected backend received a normal request: %+v", reply)
			}
			reply.check(t, reply.backend, status, fault.stall)
			observations[integrationObservation{reply.backend, router.ClassLight, router.OutcomeBackendFailure}]++
		}
		p.assertHALB(t, observations)
		blocked := integrationEvents(p.events(t), router.PassiveEjectionBlocked)
		blockedByBackend := make(map[string]int)
		for _, event := range blocked {
			blockedByBackend[event.Backend]++
			if (event.Backend != b.name && event.Backend != c.name) || event.Outcome != "backend_failure" ||
				event.Cause != cause {
				t.Errorf("invalid blocked ejection: %+v", event)
			}
		}

		for _, name := range []string{b.name, c.name} {
			failures := observations[integrationObservation{name, router.ClassLight, router.OutcomeBackendFailure}]
			if want := max(0, failures-integrationThreshold+1); blockedByBackend[name] != want {
				t.Errorf("%s had %d blocked ejections after %d failures, want %d", name, blockedByBackend[name], failures, want)
			}
		}

		b.behavior.Store(nil)
		c.behavior.Store(nil)
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		a.behavior.Store(&integrationBehavior{gate: gate})
		time.Sleep(time.Until(ejections[0].Time.Add(integrationCooldown)))
		replies = p.clients(t, count)
		clear(observations)
		for range count - 1 {
			integrationSuccess(t, <-replies, observations, b.name, c.name)
		}
		probes := integrationEvents(p.events(t), router.PassiveProbeStarted)
		if len(probes) != 1 || probes[0].Backend != a.name ||
			probes[0].Cause != "recovery_reserved" ||
			probes[0].Time.Before(ejections[0].Time.Add(integrationCooldown)) {
			t.Errorf("designated probes while the recovery response is held = %+v", probes)
		}
		if got := integrationEvents(p.events(t), router.PassiveClosed); len(got) != 0 {
			t.Errorf("concurrent normal traffic resolved the outstanding probe: %+v", got)
		}
		release()
		integrationSuccess(t, <-replies, observations, a.name)
		p.assertHALB(t, observations)
	})
	p.ready(t, a.name, b.name, c.name)
	p.stop()
	events := p.events(t)
	integrationRecoveryEvents(t, events, ejections[0], a.name)
	// A passive exclusion and recovery do not publish any readiness changes.
	if got := integrationEvents(events, router.ReadinessChanged); len(got) != len(workers) {
		t.Errorf("readiness events during workload fault = %+v, want only initial readiness joins", got)
	}
}

func integrationStrike(t *testing.T, p *integrationProxy, target, b, c string, status int, partial bool) {
	t.Helper()
	failures := 0
	// Seeded P2C may need more requests than the three-worker rotation.
	for range 2 * len(p.workers) * integrationThreshold {
		reply := p.request(t)
		observations := make(map[integrationObservation]int)
		if reply.backend == target {
			reply.check(t, target, status, partial)
			failures++
			observations[integrationObservation{target, router.ClassLight, router.OutcomeBackendFailure}]++
		} else {
			integrationSuccess(t, reply, observations, b, c)
		}
		p.assertHALB(t, observations)
		if failures == integrationThreshold {
			return
		}
		if got := integrationEvents(p.events(t), router.PassiveEjected); len(got) != 0 {
			t.Fatalf("ejected before the threshold after %d failures: %+v", failures, got)
		}
	}
	t.Fatalf("delivered only %d failures to %s, want %d", failures, target, integrationThreshold)
}

func integrationEvents(events []integrationEvent, kind router.PassiveEventKind) []integrationEvent {
	var matching []integrationEvent
	for _, event := range events {
		if event.Kind == kind {
			matching = append(matching, event)
		}
	}
	return matching
}

func integrationRecoveryEvents(t *testing.T, events []integrationEvent, ejection integrationEvent, backend string) {
	t.Helper()
	// Reconstruct the two X-3 bounds in decision order. Log callback order
	// can differ from decision order when requests complete concurrently.
	var ejected, reserved int
	for _, event := range events {
		switch event.Kind {
		case router.PassiveEjected:
			ejected++
		case router.PassiveClosed:
			ejected--
		case router.PassiveProbeStarted:
			reserved++
		case router.PassiveProbeResult:
			reserved--
		}
		if ejected < 0 || ejected > 1 || reserved < 0 || reserved > 1 {
			t.Errorf("event %+v left %d ejections and %d outstanding probes", event, ejected, reserved)
		}
	}
	if ejected != 0 || reserved != 0 {
		t.Errorf("final ejection count = %d, reserved probes = %d, want both zero", ejected, reserved)
	}
	prev := ejection.Seq
	for _, want := range []struct {
		kind    router.PassiveEventKind
		cause   string
		outcome string
	}{
		{router.PassiveHalfOpen, "cooldown_elapsed", ""},
		{router.PassiveProbeStarted, "recovery_reserved", ""},
		{router.PassiveProbeResult, "upstream_status", "success"},
		{router.PassiveClosed, "upstream_status", "success"},
	} {
		got := integrationEvents(events, want.kind)
		if len(got) != 1 || got[0].Backend != backend || got[0].Seq <= prev ||
			got[0].Cause != want.cause || got[0].Outcome != want.outcome {
			t.Fatalf("%s events = %+v, want one for %s with cause %q and outcome %q after seq %d",
				want.kind, got, backend, want.cause, want.outcome, prev)
		}
		prev = got[0].Seq
		if want.kind == router.PassiveHalfOpen &&
			(got[0].CooldownEnd == nil || !got[0].CooldownEnd.Equal(ejection.Time.Add(integrationCooldown)) ||
				got[0].Time.Before(*got[0].CooldownEnd)) {
			t.Errorf("invalid cooldown boundary: %+v, ejected at %v", got[0], ejection.Time)
		}
	}
}

func integrationSlowStart(t *testing.T, policy, recovery string) {
	t.Helper()
	// The loopback listeners live outside the fake-clock bubble. Successful
	// replies close each socket so the fake clock can advance between requests.
	workers := integrationWorkers(t, 2)
	a, b := workers[0], workers[1]
	synctest.Test(t, func(t *testing.T) {
		p := newIntegrationProxy(t, policy, workers, true, true)
		// The returning worker has CPU headroom so it wins after admission
		// resumes, even when a successful probe leaves a nonzero error EWMA.
		p.enableHALBScoring(t, 0, 1)
		defer p.registry.Reserve(b.name)()
		synctest.Wait() // Start all readiness tickers at the same fake instant.
		advance := func(d time.Duration) {
			synctest.Sleep(d)
			synctest.Wait()
		}
		advance(readinessProbeInterval)
		p.ready(t, a.name, b.name)
		requests := 2 * integrationThreshold
		share := func() int {
			t.Helper()
			hits := 0
			for range requests {
				reply := p.request(t)
				observations := make(map[integrationObservation]int)
				integrationSuccess(t, reply, observations, a.name, b.name)
				p.assertHALB(t, observations)
				if reply.backend == a.name {
					hits++
				}
			}
			return hits
		}
		full := requests
		if policy == "rr" || policy == "wrr" {
			full /= 2
		}
		// LRT samples both workers before comparing their equal fake latencies.
		if policy == "lrt" || policy == "lrt-decay" {
			for range len(workers) {
				reply := p.request(t)
				integrationSuccess(t, reply, nil, a.name, b.name)
			}
		}
		if got := share(); got != full {
			t.Fatalf("startup share = %d/%d, want %d/%d", got, requests, full, requests)
		}
		switch recovery {
		case "readiness_recovery":
			a.unready.Store(true)
			advance(2 * readinessProbeInterval)
			p.ready(t, b.name)
			integrationSuccesses(t, p, integrationThreshold, b.name)
			a.unready.Store(false)
			advance(2 * readinessProbeInterval)
			p.ready(t, a.name, b.name)
		case "passive_probe":
			a.behavior.Store(&integrationBehavior{status: http.StatusInternalServerError})
			integrationStrike(t, p, a.name, b.name, "", http.StatusInternalServerError, false)
			p.ready(t, a.name, b.name)
			a.behavior.Store(nil)
			advance(integrationCooldown)
			integrationSuccesses(t, p, 1, a.name)
		}
		early := full
		if policy == "halb" {
			early = 0
		}
		if got := share(); got != early {
			t.Errorf("%s immediate share = %d/%d, want %d/%d", recovery, got, requests, early, requests)
		}
		advance(integrationRamp)
		if got := share(); got != full {
			t.Errorf("%s share after slow_start_ms = %d/%d, want startup share %d/%d", recovery, got, requests, full, requests)
		}
	})
}

func integrationFailOpen(t *testing.T) {
	workers := integrationWorkers(t, 1)
	a := workers[0]
	entered, gate := make(chan struct{}), make(chan struct{})
	synctest.Test(t, func(t *testing.T) {
		p := newIntegrationProxy(t, "rr", workers, true, true)
		p.ready(t, a.name)
		a.behavior.Store(&integrationBehavior{status: http.StatusInternalServerError})
		integrationStrike(t, p, a.name, "", "", http.StatusInternalServerError, false)
		a.behavior.Store(nil)
		integrationSuccesses(t, p, 1, a.name) // OPEN, but still the only ready worker.
		a.unready.Store(true)
		p.ready(t)
		p.request(t).check(t, "", http.StatusServiceUnavailable, false)
		if got := integrationEvents(p.events(t), router.PassiveProbeStarted); len(got) != 0 {
			t.Errorf("readiness-excluded worker got a probe: %+v", got)
		}

		a.unready.Store(false)
		p.ready(t, a.name)
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		a.behavior.Store(&integrationBehavior{entered: entered, gate: gate})
		probe := p.clients(t, 1)
		select {
		case <-entered:
		case reply := <-probe:
			t.Fatalf("probe finished before reaching the worker: %+v", reply)
		}
		a.behavior.Store(nil)
		integrationSuccesses(t, p, integrationThreshold, a.name)
		if got := integrationEvents(p.events(t), router.PassiveClosed); len(got) != 0 {
			t.Errorf("successful fail-open requests resolved the reserved probe: %+v", got)
		}
		release()
		(<-probe).check(t, a.name, http.StatusOK, false)
		integrationSuccesses(t, p, 1, a.name) // A normal assignment ends fail-open.

		events := p.events(t)
		ejections := integrationEvents(events, router.PassiveEjected)
		if len(ejections) != 1 {
			t.Fatalf("wanted one ejection, got %+v", ejections)
		}
		integrationRecoveryEvents(t, events, ejections[0], a.name)
		starts := integrationEvents(events, router.PassiveFailOpenStart)
		ends := integrationEvents(events, router.PassiveFailOpenEnd)
		if len(starts) != 2 || starts[0].Backend != a.name || starts[1].Backend != a.name ||
			starts[0].Cause != "none_closed" || starts[1].Cause != "none_closed" ||
			len(ends) != 2 || ends[0].Cause != "none_ready" || ends[1].Cause != "closed_available" ||
			ends[1].Backend != a.name || !(starts[0].Seq < ends[0].Seq && ends[0].Seq < starts[1].Seq && starts[1].Seq < ends[1].Seq) {
			t.Errorf("invalid fail-open intervals: starts %+v, ends %+v", starts, ends)
		}
		ignored := integrationEvents(events, router.PassiveIgnored)
		if len(ignored) != integrationThreshold+1 {
			t.Errorf("ignored fail-open successes = %d, want %d", len(ignored), integrationThreshold+1)
		}
		for _, event := range ignored {
			if event.Backend != a.name || event.Cause != "fail_open" || event.Outcome != "success" {
				t.Errorf("invalid ignored fail-open success: %+v", event)
			}
		}
	})
}
