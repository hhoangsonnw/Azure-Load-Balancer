// Package health tracks backend readiness and publishes routing eligibility.
package health

import (
	"context"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

const (
	probeInterval    = 2 * time.Second
	probeTimeout     = time.Second
	failureThreshold = 2
	successThreshold = 2
	recoveryWindow   = 30 * time.Second
)

// State is a backend's readiness state.
type State string

const (
	Unhealthy  State = "unhealthy"
	Recovering State = "recovering"
	Healthy    State = "healthy"
)

type backendStatus struct {
	backend *router.Backend
	state   State
	since   time.Time
	streak  int // Consecutive successes while unhealthy, or failures while eligible.
	joined  bool
}

// Checker probes backends and controls their routing eligibility.
type Checker struct {
	registry            *router.Registry
	transport           http.RoundTripper
	mu                  sync.RWMutex
	backends            map[string]*backendStatus
	onRecovery          func(*router.Backend)
	onEligibilityChange func(*router.Backend, bool, time.Time, uint64)
	events              sync.WaitGroup
}

// NewChecker starts all backends unhealthy. Backend names must be unique,
// as enforced by router.LoadConfig. The registry must contain those backends
// and start them ineligible. A supplied transport must honor the request
// context through completion, including reads from the response body.
func NewChecker(backends []*router.Backend, registry *router.Registry, transport http.RoundTripper) *Checker {
	now := time.Now()
	checker := &Checker{
		registry:  registry,
		transport: transport,
		backends:  make(map[string]*backendStatus, len(backends)),
	}
	for _, backend := range backends {
		checker.backends[backend.Name] = &backendStatus{backend: backend, state: Unhealthy, since: now}
	}
	return checker
}

// Status returns the current state and its entry time for a known backend.
func (c *Checker) Status(name string) (state State, since time.Time, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	backend, ok := c.backends[name]
	if !ok {
		return "", time.Time{}, false
	}
	return backend.state, backend.since, true
}

// OnRecovery registers a callback for backends that regain eligibility after
// having been eligible before. It runs under the checker's lock, before the
// backend is published as eligible, so no request can see the worker first and
// callbacks keep the order of the transitions. It must be fast, must not panic
// and must not call back into the Checker.
func (c *Checker) OnRecovery(f func(*router.Backend)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onRecovery = f
}

// OnEligibilityChange delivers transitions asynchronously after the checker
// unlocks. The sequence reflects registry change order.
func (c *Checker) OnEligibilityChange(f func(*router.Backend, bool, time.Time, uint64)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onEligibilityChange = f
}

// Run probes each backend until ctx is cancelled, then waits for all probe
// workers and eligibility callbacks to exit. A probe completed before cancellation may still update
// state before Run returns. No state changes from this run occur after it
// returns. Call Run at most once at a time per Checker.
func (c *Checker) Run(ctx context.Context) {
	transport := c.transport
	if transport == nil {
		cloned := newBackendTransport()
		defer cloned.CloseIdleConnections()
		transport = cloned
	}

	var workers sync.WaitGroup
	for _, backend := range c.backends {
		workers.Go(func() {
			c.runBackend(ctx, transport, backend)
		})
	}
	<-ctx.Done()
	workers.Wait()
	c.events.Wait()
}

func newBackendTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DisableKeepAlives = true
	return transport
}

func (c *Checker) runBackend(ctx context.Context, transport http.RoundTripper, backend *backendStatus) {
	target := backend.backend.URL.JoinPath("readyz").String()
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		success, completed := probe(ctx, transport, target)
		c.record(ctx, backend, success, completed)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func probe(ctx context.Context, transport http.RoundTripper, target string) (bool, time.Time) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false, time.Now()
	}
	resp, err := transport.RoundTrip(req)
	var readErr error
	if resp != nil && resp.Body != nil {
		// A protocol switch exposes a connection whose reads can outlive the probe context.
		if resp.StatusCode != http.StatusSwitchingProtocols {
			_, readErr = io.Copy(io.Discard, resp.Body)
		}
		resp.Body.Close()
	}
	completed := time.Now()
	deadline, _ := ctx.Deadline()
	success := err == nil && readErr == nil && resp != nil && resp.StatusCode == http.StatusOK &&
		completed.Before(deadline) && ctx.Err() == nil
	return success, completed
}

func (c *Checker) record(ctx context.Context, backend *backendStatus, success bool, completed time.Time) {
	old, next, notify := c.update(ctx, backend, success, completed)
	if old != next {
		diagnostic := func() { log.Printf("backend %q readiness %s -> %s", backend.backend.Name, old, next) }
		if notify == nil {
			diagnostic()
		} else {
			c.events.Go(func() {
				notify()
				diagnostic()
			})
		}
	}
}

func (c *Checker) update(ctx context.Context, backend *backendStatus, success bool, completed time.Time) (State, State, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	old := backend.state
	if ctx.Err() != nil {
		return old, old, nil
	}

	next := old
	switch {
	case old == Unhealthy && success:
		backend.streak++
		if backend.streak >= successThreshold {
			next = Recovering
		}
	case old != Unhealthy && !success:
		backend.streak++
		if backend.streak >= failureThreshold {
			next = Unhealthy
		}
	default:
		backend.streak = 0
		if old == Recovering && !completed.Before(backend.since.Add(recoveryWindow)) {
			next = Healthy
		}
	}

	if next != old {
		// A recovery starts the slow-start ramp before eligibility is published.
		recovery := old == Unhealthy && next == Recovering
		if recovery && backend.joined && c.onRecovery != nil {
			c.onRecovery(backend.backend)
		}
		// Hold the status lock across the registry write so Status cannot
		// return the old state once the new eligibility has been published.
		ready := next != Unhealthy
		changed, seq, err := c.registry.UpdateEligibility(backend.backend.Name, ready)
		if err != nil {
			return old, old, nil
		}
		backend.state, backend.since, backend.streak = next, completed, 0
		if recovery {
			backend.joined = true
		}
		if notify := c.onEligibilityChange; seq != 0 && notify != nil {
			return old, next, func() { notify(backend.backend, ready, changed, seq) }
		}
	}
	return old, next, nil
}
