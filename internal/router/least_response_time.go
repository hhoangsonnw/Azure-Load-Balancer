package router

import (
	"math"
	"sync"
	"time"
)

type latencyKey struct {
	class   Class
	backend *Backend
}

// LeastResponseTime picks the backend with the lowest observed EWMA for a class.
type LeastResponseTime struct {
	registry *Registry
	alpha    float64
	order    map[*Backend]int

	mu       sync.Mutex
	averages map[latencyKey]float64
	next     map[Class]int
}

func NewLeastResponseTime(registry *Registry, alpha float64) *LeastResponseTime {
	order := make(map[*Backend]int, len(registry.backends))
	for i, backend := range registry.backends {
		order[backend] = i
	}
	return &LeastResponseTime{
		registry: registry,
		alpha:    alpha,
		order:    order,
		averages: make(map[latencyKey]float64),
		next:     make(map[Class]int),
	}
}

func (p *LeastResponseTime) Observe(class Class, backend *Backend, latency time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := latencyKey{class, backend}
	sample := float64(latency)
	if old, ok := p.averages[key]; ok {
		sample = p.alpha*sample + (1-p.alpha)*old
	}
	p.averages[key] = sample
}

func (p *LeastResponseTime) Pick(class Class, eligible []*Backend) (*Backend, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.pickLocked(class, eligible)
}

func (p *LeastResponseTime) pickLocked(class Class, eligible []*Backend) (*Backend, error) {
	if len(eligible) == 0 {
		return nil, ErrNoEligible
	}
	var best *Backend
	var bestAverage float64
	var fewest, bestDistance int
	next := p.next[class]
	for _, backend := range eligible {
		average, sampled := p.averages[latencyKey{class, backend}]
		if !sampled {
			average = math.Inf(-1)
		}
		distance := p.order[backend] - next
		if distance < 0 {
			distance += len(p.order)
		}
		active := p.registry.Active(backend.Name)
		if best == nil || average < bestAverage ||
			(average == bestAverage && (active < fewest || (active == fewest && distance < bestDistance))) {
			best, bestAverage, fewest, bestDistance = backend, average, active, distance
		}
	}
	p.next[class] = (p.order[best] + 1) % len(p.order)
	return best, nil
}
