package router

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestPB49AdversarialFailOpenSnapshot(t *testing.T) {
	for _, ending := range []string{"none_ready", "closed_available"} {
		t.Run(ending, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newPassiveFixture(t, 1, 1, 1)
				f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
				f.events = nil
				pick, resume := make(chan struct{}), make(chan struct{})
				var once sync.Once
				stalled := adversarialPolicy(func(_ Class, eligible []*Backend) (*Backend, error) {
					once.Do(func() {
						close(pick)
						<-resume
					})
					return eligible[0], nil
				})
				done := make(chan error, 1)
				go func() {
					_, err := f.health.choose(f.reg, stalled, ClassLight)
					done <- err
				}()
				<-pick
				if ending == "none_ready" {
					f.ready(0, false)
					if _, err := f.health.choose(f.reg, f.policy, ClassLight); !errors.Is(err, ErrNoEligible) {
						t.Errorf("empty registry: %v, want %v", err, ErrNoEligible)
					}
				} else {
					time.Sleep(f.cooldown())
					f.finish(f.take(0, passiveProbe), OutcomeSuccess, PassiveProbeResult, PassiveClosed)
					f.take(0, passiveNormal)
				}
				close(resume)
				if err := <-done; err != nil && !(ending == "none_ready" && errors.Is(err, ErrNoEligible)) {
					t.Fatalf("original selection: %v", err)
				}
				var interval []PassiveEventKind
				for _, event := range f.events {
					if event.Kind == PassiveFailOpenStart || event.Kind == PassiveFailOpenEnd {
						interval = append(interval, event.Kind)
					}
				}
				if f.health.failOpen {
					t.Errorf("fail-open still active after %s selection, interval events: %v", ending, interval)
				}
			})
		})
	}
}

func TestPB49AdversarialEventTimestampTie(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPassiveFixture(t, 2, 1, 1)
		f.finish(f.take(0, passiveNormal), OutcomeBackendFailure, PassiveEjected)
		f.ready(0, false)
		time.Sleep(f.cooldown())
		pick, resume := make(chan struct{}), make(chan struct{})
		stalled := adversarialPolicy(func(_ Class, eligible []*Backend) (*Backend, error) {
			close(pick)
			<-resume
			return eligible[0], nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := f.health.choose(f.reg, stalled, ClassLight)
			done <- err
		}()
		// Selection promotes the unready backend before its policy call.
		// The other request can take and finish the probe before that call returns.
		<-pick
		f.ready(0, true)
		probe := f.take(0, passiveProbe)
		f.health.finish(probe, Outcome{Class: ClassLight, Backend: probe.backend, Kind: OutcomeSuccess}, "upstream_status")
		close(resume)
		if err := <-done; err != nil {
			t.Fatalf("original selection: %v", err)
		}
		// BuildEvents parses the wall timestamp and sorts stably. Round(0)
		// strips the monotonic reading, just as JSON encoding does.
		slices.SortStableFunc(f.events, func(a, b PassiveEvent) int {
			return a.Time.Round(0).Compare(b.Time.Round(0))
		})
		var kinds []PassiveEventKind
		for _, event := range f.events {
			kinds = append(kinds, event.Kind)
		}
		want := []PassiveEventKind{PassiveEjected, PassiveHalfOpen, PassiveProbeStarted, PassiveProbeResult, PassiveClosed}
		if !slices.Equal(kinds, want) {
			t.Fatalf("time-sorted state events = %v, want %v", kinds, want)
		}
	})
}
