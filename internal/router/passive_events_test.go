package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func (h *passiveHealth) choose(reg *Registry, policy Policy, class Class) (passiveTicket, error) {
	ticket, events, err := h.chooseWithEvents(reg, policy, class)
	h.emit(events...)
	return ticket, err
}

func TestPassiveEventsStateSequence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 2, 2, 1)
		first := passiveTicket{f.backend[0], 0, passiveNormal}
		other := passiveTicket{f.backend[1], 0, passiveNormal}
		finish := func(ticket passiveTicket, kind OutcomeKind) {
			f.health.finish(ticket, Outcome{ClassLight, ticket.backend, kind}, "upstream_status")
			time.Sleep(time.Nanosecond)
		}
		finish(first, OutcomeSuccess) // No streak to reset.
		finish(other, OutcomeBackendFailure)
		finish(other, OutcomeSuccess)
		finish(first, OutcomeBackendFailure)
		finish(first, OutcomeBackendFailure)
		finish(first, OutcomeBackendFailure) // Stale.
		for range 3 {
			finish(other, OutcomeBackendFailure)
		}
		f.ready(1, false)
		badPolicy := adversarialPolicy(func(Class, []*Backend) (*Backend, error) { return nil, errors.New("rejected") })
		if _, err := f.health.choose(f.reg, badPolicy, ClassLight); err == nil {
			t.Fatal("policy rejection succeeded")
		}
		failOpen := f.take(0, passiveFailOpen)
		finish(failOpen, OutcomeSuccess)
		f.take(0, passiveFailOpen) // No second start.
		time.Sleep(f.cooldown())
		probe := f.take(0, passiveProbe) // No end when reserving a probe.
		finish(probe, OutcomeBackendFailure)
		f.take(0, passiveFailOpen) // Still in the same interval.
		time.Sleep(f.cooldown())
		finish(f.take(0, passiveProbe), OutcomeNone)
		finish(f.take(0, passiveProbe), OutcomeClient)
		finish(f.take(0, passiveProbe), OutcomeAmbiguous)
		finish(f.take(0, passiveProbe), OutcomeSuccess)
		f.take(0, passiveNormal)
		f.ready(1, true)
		finish(other, OutcomeBackendFailure) // This ejection has a run of four.
		f.ready(0, false)
		f.take(1, passiveFailOpen)
		f.ready(1, false)
		if _, err := f.health.choose(f.reg, f.policy, ClassLight); !errors.Is(err, ErrNoEligible) {
			t.Fatalf("empty readiness = %v", err)
		}
		f.health.choose(f.reg, f.policy, ClassLight) // No second end.
		var names []string
		for _, event := range f.events {
			names = append(names, string(event.Kind))
		}
		want := []string{
			"streak_reset", "ejected", "outcome_ignored", "ejection_blocked", "ejection_blocked",
			"fail_open_start", "outcome_ignored", "half_open", "probe_start", "probe_result",
			"half_open", "probe_start", "probe_result", "probe_start", "probe_result",
			"probe_start", "probe_result", "probe_start", "probe_result", "closed",
			"fail_open_end", "ejected", "fail_open_start", "fail_open_end",
		}
		if !slices.Equal(names, want) {
			t.Fatalf("event sequence = %v, want %v", names, want)
		}
		var last, opened time.Time
		for _, event := range f.events {
			if event.Time.IsZero() || event.Time.Before(last) || event.Cause == "" {
				t.Fatalf("event time or cause = %+v, preceding time %s", event, last)
			}
			last = event.Time
			switch event.Kind {
			case PassiveEjected:
				failures := 2
				if event.Outcome.Backend == f.backend[1] {
					failures = 4
				}
				if event.Failures != failures || event.Generation == nil || *event.Generation != 1 {
					t.Errorf("ejection = %+v, want failures=%d and generation=1", event, failures)
				}
				opened = event.Time
			case PassiveStreakReset:
				if event.Failures != 1 || event.Generation == nil || *event.Generation != 0 {
					t.Errorf("streak reset = %+v, want failures=1 and generation=0", event)
				}
			case PassiveHalfOpen:
				if event.CooldownEnd == nil || !event.CooldownEnd.Equal(opened.Add(f.cooldown())) || event.Time.Before(*event.CooldownEnd) {
					t.Errorf("half-open = %+v, ejection time %s", event, opened)
				}
			case PassiveProbeResult:
				if event.Outcome.Kind == OutcomeBackendFailure {
					opened = event.Time
				}
			}
		}
		for index, cause := range map[int]string{2: "stale_generation", 6: "fail_open", 20: "closed_available", 23: "none_ready"} {
			if got := f.events[index].Cause; got != cause {
				t.Errorf("%s cause = %s, want %s", f.events[index].Kind, got, cause)
			}
		}
	})
}

func TestPassiveEventsOutcomeCauses(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name  string
		setup func(*forwardingObservation)
		kind  OutcomeKind
		cause string
	}{
		{"upstream status", func(o *forwardingObservation) {
			o.recordRoundTrip(&http.Response{StatusCode: 500}, nil)
		}, OutcomeBackendFailure, "upstream_status"},
		{"transport failure", func(o *forwardingObservation) {
			o.recordRoundTrip(nil, io.ErrUnexpectedEOF)
		}, OutcomeBackendFailure, "transport_failure"},
		{"request body", func(o *forwardingObservation) {
			o.begin(clientRead)
			o.end(clientRead, 0, io.ErrUnexpectedEOF)
		}, OutcomeClient, "request_body"},
		{"response body", func(o *forwardingObservation) {
			o.begin(upstreamRead)
			o.end(upstreamRead, 0, io.ErrUnexpectedEOF)
		}, OutcomeBackendFailure, "response_body"},
		{"response write", func(o *forwardingObservation) {
			o.begin(downstreamWrite)
			o.end(downstreamWrite, 0, io.ErrShortWrite)
		}, OutcomeClient, "response_write"},
		{"deadline", func(o *forwardingObservation) {
			o.deadline = time.Now()
		}, OutcomeAmbiguous, "deadline"},
		{"client cancel", func(o *forwardingObservation) {
			o.client = cancelled
		}, OutcomeClient, "client_cancel"},
		{"no upstream contact", func(o *forwardingObservation) {
			o.contact = false
		}, OutcomeNone, "no_upstream_contact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := forwardingObservation{
				client: t.Context(), forward: t.Context(), contact: true, deadline: time.Now().Add(time.Hour),
			}
			tc.setup(&o)
			if kind, cause := o.terminalWithCause(false); kind != tc.kind || cause != tc.cause {
				t.Errorf("outcome = (%v, %s), want (%v, %s)", kind, cause, tc.kind, tc.cause)
			}
		})
	}
}
