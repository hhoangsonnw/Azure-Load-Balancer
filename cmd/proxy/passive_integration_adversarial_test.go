package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func TestPassiveIntegrationStoppedEjects(t *testing.T) {
	for _, policy := range []string{"rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay"} {
		modes := []bool{true}
		if policy == "halb" {
			modes = append(modes, false)
		}
		for _, awareness := range modes {
			t.Run(fmt.Sprintf("%s/awareness=%t", policy, awareness), func(t *testing.T) {
				t.Parallel()
				stoppedEjects(t, policy, awareness)
			})
		}
	}
}

func stoppedEjects(t *testing.T, policy string, awareness bool) {
	t.Helper()
	workers := integrationWorkers(t, 3)
	a, b, c := workers[0], workers[1], workers[2]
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

		failures := 0
		for range 2 * len(workers) * integrationThreshold {
			reply := p.request(t)
			synctest.Wait()
			observations := make(map[integrationObservation]int)
			if reply.status == http.StatusBadGateway {
				reply.check(t, "", http.StatusBadGateway, false)
				observations[integrationObservation{a.name, router.ClassLight, router.OutcomeBackendFailure}]++
				failures++
			} else {
				integrationSuccess(t, reply, observations, b.name, c.name)
			}
			p.assertHALB(t, observations)
			p.ready(t, a.name, b.name, c.name)
			if got := integrationEvents(p.events(t), router.PassiveEjected); len(got) != 0 && failures < integrationThreshold {
				t.Fatalf("ejected after only %d connection failures: %+v", failures, got)
			}
			if failures == integrationThreshold {
				break
			}
		}
		ejections := integrationEvents(p.events(t), router.PassiveEjected)
		if len(ejections) != 1 || ejections[0].Backend != a.name || ejections[0].Failures != integrationThreshold ||
			ejections[0].Cause != "transport_failure" || ejections[0].Outcome != "backend_failure" {
			t.Fatalf("after %d refused connections, ejections = %+v", failures, ejections)
		}
		p.ready(t, b.name, c.name)

		for _, w := range []*integrationWorker{b, c} {
			w.behavior.Store(&integrationBehavior{status: http.StatusInternalServerError})
		}
		count := 2*integrationThreshold - 1
		replies := p.clients(t, count)
		observations := make(map[integrationObservation]int)
		for range count {
			reply := <-replies
			if reply.backend != b.name && reply.backend != c.name {
				t.Fatalf("traffic reached an unready worker: %+v", reply)
			}
			reply.check(t, reply.backend, http.StatusInternalServerError, false)
			observations[integrationObservation{reply.backend, router.ClassLight, router.OutcomeBackendFailure}]++
		}
		synctest.Wait()
		p.assertHALB(t, observations)
		blocked := integrationEvents(p.events(t), router.PassiveEjectionBlocked)
		if len(blocked) == 0 {
			t.Fatal("unready ejected backend stopped occupying the only ejection slot")
		}
		for _, event := range blocked {
			if (event.Backend != b.name && event.Backend != c.name) ||
				event.Outcome != "backend_failure" || event.Cause != "upstream_status" {
				t.Errorf("unexpected cap event: %+v", event)
			}
		}
		b.unready.Store(true)
		c.unready.Store(true)
		p.ready(t)
		p.request(t).check(t, "", http.StatusServiceUnavailable, false)
		synctest.Wait()
		p.assertHALB(t, nil)
		if got := integrationEvents(p.events(t), router.PassiveFailOpenStart); len(got) != 0 {
			t.Fatalf("fail-open overrode readiness: %+v", got)
		}

		close(restart)
		if err := <-restarted; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.server.Close)
		p.ready(t, a.name)
		synctest.Wait()
		var readiness []bool
		var rejoined uint64
		for _, event := range integrationEvents(p.events(t), router.ReadinessChanged) {
			if event.Backend == a.name {
				readiness = append(readiness, *event.Ready)
				rejoined = event.Seq
			}
		}
		if !slices.Equal(readiness, []bool{true, false, true}) {
			t.Fatalf("stopped worker readiness sequence = %v", readiness)
		}
		for _, kind := range []router.PassiveEventKind{router.PassiveClosed, router.PassiveProbeStarted} {
			if got := integrationEvents(p.events(t), kind); len(got) != 0 {
				t.Fatalf("readiness alone produced %s: %+v", kind, got)
			}
		}
		integrationSuccesses(t, p, 1, a.name)
		p.ready(t, a.name)
		events := p.events(t)
		integrationRecoveryEvents(t, events, ejections[0], a.name)
		if probe := integrationEvents(events, router.PassiveProbeStarted)[0]; probe.Seq <= rejoined {
			t.Errorf("probe took the reservation before readiness rejoined: %+v", probe)
		}
	})
}

func TestPassiveIntegrationHALBNeutralOutcomes(t *testing.T) {
	for _, awareness := range []bool{true, false} {
		t.Run(fmt.Sprintf("awareness=%t", awareness), func(t *testing.T) {
			t.Parallel()
			workers := integrationWorkers(t, 1)
			a := workers[0]
			cancelNormal, cancelProbe := newHeldIntegrationRequest(), newHeldIntegrationRequest()
			synctest.Test(t, func(t *testing.T) {
				p := newIntegrationProxy(t, "halb", workers, true, awareness)
				p.ready(t, a.name)
				strike := func() {
					a.behavior.Store(&integrationBehavior{status: http.StatusInternalServerError})
					p.request(t).check(t, a.name, http.StatusInternalServerError, false)
					synctest.Wait()
					p.assertHALB(t, map[integrationObservation]int{{a.name, router.ClassLight, router.OutcomeBackendFailure}: 1})
				}
				type neutralCase struct {
					name, outcome, cause string
					kind                 router.OutcomeKind
					response, want       int
					method               string
				}
				cases := []neutralCase{
					{"upstream_4xx", "client", "upstream_status", router.OutcomeClient, http.StatusNotFound, http.StatusNotFound, http.MethodGet},
					{"refused_101", "ambiguous", "incomplete_response", router.OutcomeAmbiguous, http.StatusSwitchingProtocols, http.StatusBadGateway, http.MethodGet},
					{"cancellation", "client", "client_cancel", router.OutcomeClient, 0, 0, http.MethodGet},
					{"connect", "rejected", "no_upstream_contact", router.OutcomeNone, 0, http.StatusBadGateway, http.MethodConnect},
				}
				exercise := func(tc neutralCase, held heldIntegrationRequest) {
					t.Helper()
					want := make(map[integrationObservation]int)
					if tc.kind != router.OutcomeNone {
						want[integrationObservation{a.name, router.ClassLight, tc.kind}]++
					}
					switch {
					case tc.response != 0:
						a.behavior.Store(&integrationBehavior{status: tc.response})
						p.request(t).check(t, a.name, tc.want, false)
					case tc.kind == router.OutcomeNone:
						a.behavior.Store(nil)
						neutralRequest(t, p, t.Context(), tc.method, a.name, tc.want)
					default:
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						done := make(chan struct{})
						a.behavior.Store(held.behavior())
						go func() {
							defer close(done)
							neutralRequest(t, p, ctx, tc.method, a.name, tc.want)
						}()
						select {
						case <-held.entered:
							cancel()
							<-done
						case <-done:
							t.Fatal("client request ended before it contacted the worker")
						}
					}
					synctest.Wait()
					p.assertHALB(t, want)
				}
				for range integrationThreshold - 1 {
					strike()
				}
				for _, tc := range cases {
					t.Logf("normal request: %s", tc.name)
					exercise(tc, cancelNormal)
				}
				if got := integrationEvents(p.events(t), router.PassiveEjected); len(got) != 0 {
					t.Fatalf("neutral requests incremented the failure streak: %+v", got)
				}
				strike()
				ejections := integrationEvents(p.events(t), router.PassiveEjected)
				if len(ejections) != 1 || ejections[0].Failures != integrationThreshold || ejections[0].Generation == nil {
					t.Fatalf("neutral requests reset the failure streak: %+v", ejections)
				}
				synctest.Sleep(integrationCooldown)
				previous := ejections[0].Seq
				for i, tc := range cases {
					t.Logf("designated probe: %s", tc.name)
					exercise(tc, cancelProbe)
					events := p.events(t)
					probes := integrationEvents(events, router.PassiveProbeStarted)
					results := integrationEvents(events, router.PassiveProbeResult)
					if len(probes) != i+1 || len(results) != i+1 {
						t.Fatalf("%s probe did not start and release: starts %+v, results %+v", tc.name, probes, results)
					}
					start, result := probes[i], results[i]
					if start.Seq <= previous || result.Seq <= start.Seq ||
						result.Backend != a.name || result.Generation == nil || *result.Generation != *ejections[0].Generation ||
						result.Outcome != tc.outcome || result.Cause != tc.cause {
						t.Errorf("%s probe result = %+v, want %s/%s in the ejection generation", tc.name, result, tc.outcome, tc.cause)
					}
					previous = result.Seq
					if got := integrationEvents(events, router.PassiveClosed); len(got) != 0 {
						t.Errorf("%s probe closed the circuit: %+v", tc.name, got)
					}
				}
				a.behavior.Store(nil)
				integrationSuccesses(t, p, 1, a.name)
				events := p.events(t)
				closed := integrationEvents(events, router.PassiveClosed)
				if len(closed) != 1 || closed[0].Seq <= previous || closed[0].Outcome != "success" ||
					len(integrationEvents(events, router.PassiveHalfOpen)) != 1 ||
					len(integrationEvents(events, router.PassiveProbeStarted)) != len(cases)+1 {
					t.Errorf("neutral probes prevented the next immediate success from closing the original half-open circuit: %+v", events)
				}
			})
		})
	}
}

type heldIntegrationRequest struct {
	entered, gate chan struct{}
}

func newHeldIntegrationRequest() heldIntegrationRequest {
	return heldIntegrationRequest{make(chan struct{}), make(chan struct{})}
}

func (h heldIntegrationRequest) behavior() *integrationBehavior {
	return &integrationBehavior{entered: h.entered, gate: h.gate}
}

func neutralRequest(t *testing.T, p *integrationProxy, ctx context.Context, method, backend string, status int) {
	t.Helper()
	const id = "neutral-special-request"
	req := httptest.NewRequestWithContext(ctx, method, "/light", nil)
	req.URL.Scheme, req.URL.Host = "http", "example.com"
	req.RequestURI = ""
	req.Close = true
	req.Header.Set("X-Request-ID", id)
	resp, err := p.client.Do(req)
	if resp != nil {
		_, readErr := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err == nil {
			err = readErr
		}
	}
	hit := ""
	for _, worker := range p.workers {
		if _, ok := worker.hits.LoadAndDelete(id); ok {
			hit = worker.name
		}
	}
	if status == 0 {
		if !errors.Is(err, context.Canceled) || hit != backend {
			t.Errorf("cancelled request reached %q and returned %v, want %q and context.Canceled", hit, err, backend)
		}
	} else if err != nil || resp == nil || resp.StatusCode != status || hit != "" {
		t.Errorf("rejected %s response = %v, %v, upstream hit = %q, want status %d without contact", method, resp, err, hit, status)
	}
}

func TestPassiveIntegrationStaleOutcomesAndReadinessDuringProbe(t *testing.T) {
	t.Parallel()
	workers := integrationWorkers(t, 2)
	a, b := workers[0], workers[1]
	success, failure, recovering := newHeldIntegrationRequest(), newHeldIntegrationRequest(), newHeldIntegrationRequest()
	p := newIntegrationProxy(t, "rr", workers, true, true)
	p.ready(t, a.name, b.name)
	joined := time.Now()

	hold := func(held heldIntegrationRequest) <-chan integrationReply {
		t.Helper()
		a.behavior.Store(held.behavior())
		reply := p.clients(t, 1)
		select {
		case <-held.entered:
		case got := <-reply:
			t.Fatalf("held request did not reach %s: %+v", a.name, got)
		}
		return reply
	}
	oldSuccess := hold(success)
	p.request(t).check(t, b.name, http.StatusOK, false)
	oldFailure := hold(failure)
	a.behavior.Store(&integrationBehavior{status: http.StatusInternalServerError})
	integrationStrike(t, p, a.name, b.name, "", http.StatusInternalServerError, false)
	ejections := integrationEvents(p.events(t), router.PassiveEjected)
	if len(ejections) != 1 || ejections[0].Generation == nil {
		t.Fatalf("wanted one ejection with a new generation: %+v", ejections)
	}
	close(success.gate)
	(<-oldSuccess).check(t, a.name, http.StatusOK, false)
	(<-oldFailure).check(t, a.name, http.StatusBadGateway, false)
	ignored := integrationEvents(p.events(t), router.PassiveIgnored)
	if len(ignored) != 2 || ignored[0].Outcome != "success" || ignored[1].Outcome != "backend_failure" {
		t.Fatalf("expected both kinds of late outcomes to be ignored: %+v", ignored)
	}
	for _, event := range ignored {
		if event.Backend != a.name || event.Cause != "stale_generation" || event.Seq <= ejections[0].Seq ||
			event.Generation == nil || *event.Generation >= *ejections[0].Generation {
			t.Errorf("incorrect stale outcome: %+v", event)
		}
	}

	// Get one failed active check, then reserve the probe just before the
	// second check removes readiness, within the response-header budget.
	a.unready.Store(true)
	time.Sleep(time.Until(joined.Add(2*readinessProbeInterval - integrationHeaders/2)))
	probe := hold(recovering)
	candidates := p.clients(t, 2*integrationThreshold)
	p.ready(t, b.name)
	for range 2 * integrationThreshold {
		(<-candidates).check(t, b.name, http.StatusOK, false)
	}
	integrationSuccesses(t, p, integrationThreshold, b.name)
	events := p.events(t)
	starts := integrationEvents(events, router.PassiveProbeStarted)
	if len(starts) != 1 || len(integrationEvents(events, router.PassiveProbeResult)) != 0 {
		t.Fatalf("expected exactly one held probe across the readiness loss: %+v", events)
	}
	var unready uint64
	for _, event := range integrationEvents(events, router.ReadinessChanged) {
		if event.Backend == a.name && event.Ready != nil && !*event.Ready {
			unready = event.Seq
		}
	}
	if unready <= starts[0].Seq {
		t.Fatalf("readiness loss seq %d did not occur during probe %+v", unready, starts[0])
	}
	close(recovering.gate)
	(<-probe).check(t, a.name, http.StatusOK, false)
	events = p.events(t)
	integrationRecoveryEvents(t, events, ejections[0], a.name)
	if closed := integrationEvents(events, router.PassiveClosed)[0]; closed.Seq <= unready {
		t.Errorf("probe closed outside the readiness exclusion: %+v", closed)
	}
	integrationSuccesses(t, p, integrationThreshold, b.name)
	a.behavior.Store(nil)
	a.unready.Store(false)
	p.ready(t, a.name, b.name)
	if hits := integrationSuccesses(t, p, integrationThreshold, a.name, b.name); hits[a.name] == 0 {
		t.Errorf("rejoined worker received no normal traffic: %v", hits)
	}
}
