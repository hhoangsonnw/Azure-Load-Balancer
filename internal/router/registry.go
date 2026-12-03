package router

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type Policy interface {
	Pick(class Class, eligible []*Backend) (*Backend, error)
}

// LatencyObserver receives samples from completed proxy responses.
type LatencyObserver interface {
	Observe(class Class, backend *Backend, latency time.Duration)
}

var (
	ErrUnmappedRoute = errors.New("unmapped route")
	ErrNoEligible    = errors.New("no eligible backend")
)

type Registry struct {
	backends []*Backend
	eventSeq atomic.Uint64
	mu       sync.RWMutex
	eligible map[string]bool
	active   map[string]*backendWork // Entries are fixed at construction.
	cpu      map[string]cpuSample
}

type backendWork struct {
	requests atomic.Int64
	unitsMu  sync.Mutex
	units    big.Int // Valid concurrent reservations can exceed the range of an int.
}

type cpuSample struct {
	utilization float64
	received    time.Time
}

func NewRegistry(backends []*Backend) *Registry {
	reg := &Registry{
		backends: slices.Clone(backends),
		eligible: make(map[string]bool, len(backends)),
		active:   make(map[string]*backendWork, len(backends)),
		cpu:      make(map[string]cpuSample, len(backends)),
	}
	for _, backend := range backends {
		reg.eligible[backend.Name] = false
		reg.active[backend.Name] = new(backendWork)
	}
	return reg
}

// Reserve counts one request for a configured backend until release is called.
func (r *Registry) Reserve(name string) (release func()) {
	count := &r.active[name].requests
	count.Add(1)
	return func() { count.Add(-1) }
}

// ReserveUnits counts one request and its cost until release is called.
func (r *Registry) ReserveUnits(name string, units int) (release func()) {
	work := r.active[name]
	cost := big.NewInt(int64(units))
	work.unitsMu.Lock()
	work.units.Add(&work.units, cost)
	work.requests.Add(1)
	work.unitsMu.Unlock()
	return func() {
		work.unitsMu.Lock()
		work.units.Sub(&work.units, cost)
		work.requests.Add(-1)
		work.unitsMu.Unlock()
	}
}

// Active returns the number of requests in flight for the named backend.
func (r *Registry) Active(name string) int {
	if count := r.active[name]; count != nil {
		return int(count.requests.Load())
	}
	return 0
}

// ActiveUnits returns the total in-flight cost for scoring.
func (r *Registry) ActiveUnits(name string) float64 {
	work := r.active[name]
	if work == nil {
		return 0
	}
	work.unitsMu.Lock()
	defer work.unitsMu.Unlock()
	units, _ := work.units.Float64()
	return units
}

// SetCPU records a sample for a configured backend.
func (r *Registry) SetCPU(name string, utilization float64, received time.Time) {
	if r.active[name] == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cpu[name] = cpuSample{utilization: utilization, received: received}
}

// CPU returns the latest sample and its age for the named backend, if present.
func (r *Registry) CPU(name string) (utilization float64, age time.Duration, ok bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sample, ok := r.cpu[name]
	if !ok {
		return 0, 0, false
	}
	return sample.utilization, time.Since(sample.received), true
}

func (r *Registry) SetEligible(name string, eligible bool) error {
	_, _, err := r.UpdateEligibility(name, eligible)
	return err
}

// UpdateEligibility returns the event time and sequence, or zeros when unchanged.
func (r *Registry) UpdateEligibility(name string, eligible bool) (time.Time, uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	old, exists := r.eligible[name]
	if !exists {
		return time.Time{}, 0, fmt.Errorf("unknown backend %q", name)
	}
	if old == eligible {
		return time.Time{}, 0, nil
	}
	r.eligible[name] = eligible
	return time.Now(), r.eventSeq.Add(1), nil
}

func (r *Registry) Eligible() []*Backend {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.eligibleBackends()
}

// eligibleBackends requires at least a read lock on mu.
func (r *Registry) eligibleBackends() []*Backend {
	eligible := make([]*Backend, 0, len(r.backends))
	for _, backend := range r.backends {
		if r.eligible[backend.Name] {
			eligible = append(eligible, backend)
		}
	}
	return eligible
}

func Choose(reg *Registry, routes Routes, p Policy, path string) (*Backend, Class, error) {
	class, ok := routes.Classify(path)
	if !ok {
		return nil, "", ErrUnmappedRoute
	}
	backend, err := pickEligible(p, class, reg.Eligible())
	return backend, class, err
}

func pickEligible(p Policy, class Class, eligible []*Backend) (*Backend, error) {
	if len(eligible) == 0 {
		return nil, ErrNoEligible
	}
	// Preserve the original membership even if Pick edits its slice.
	backend, err := p.Pick(class, slices.Clone(eligible))
	if err != nil {
		return nil, err
	}
	if !slices.Contains(eligible, backend) {
		return nil, errors.New("policy picked a backend outside the eligible set")
	}
	return backend, nil
}
