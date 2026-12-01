package router

import (
	"errors"
	"fmt"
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
	mu       sync.RWMutex
	eligible map[string]bool
	active   map[string]*atomic.Int64 // Entries are fixed at construction.
	cpu      map[string]cpuSample
}

type cpuSample struct {
	utilization float64
	received    time.Time
}

func NewRegistry(backends []*Backend) *Registry {
	reg := &Registry{
		backends: slices.Clone(backends),
		eligible: make(map[string]bool, len(backends)),
		active:   make(map[string]*atomic.Int64, len(backends)),
		cpu:      make(map[string]cpuSample, len(backends)),
	}
	for _, backend := range backends {
		reg.eligible[backend.Name] = false
		reg.active[backend.Name] = new(atomic.Int64)
	}
	return reg
}

// Reserve counts one request for a configured backend until release is called.
func (r *Registry) Reserve(name string) (release func()) {
	count := r.active[name]
	count.Add(1)
	return func() { count.Add(-1) }
}

// Active returns the number of requests in flight for the named backend.
func (r *Registry) Active(name string) int {
	if count := r.active[name]; count != nil {
		return int(count.Load())
	}
	return 0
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
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.eligible[name]; !exists {
		return fmt.Errorf("unknown backend %q", name)
	}
	r.eligible[name] = eligible
	return nil
}

func (r *Registry) Eligible() []*Backend {
	r.mu.RLock()
	defer r.mu.RUnlock()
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
