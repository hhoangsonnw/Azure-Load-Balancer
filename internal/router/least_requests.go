package router

import "sync"

// LeastRequests picks the backend with the fewest in-flight requests.
type LeastRequests struct {
	registry *Registry
	order    map[*Backend]int
	mu       sync.Mutex
	next     int
}

func NewLeastRequests(registry *Registry) *LeastRequests {
	order := make(map[*Backend]int, len(registry.backends))
	for i, backend := range registry.backends {
		order[backend] = i
	}
	return &LeastRequests{registry: registry, order: order}
}

func (p *LeastRequests) Pick(_ Class, eligible []*Backend) (*Backend, error) {
	if len(eligible) == 0 {
		return nil, ErrNoEligible
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	var best *Backend
	var fewest, bestDistance int
	for _, backend := range eligible {
		distance := p.order[backend] - p.next
		if distance < 0 {
			distance += len(p.order)
		}
		active := p.registry.Active(backend.Name)
		if best == nil || active < fewest || (active == fewest && distance < bestDistance) {
			best, fewest, bestDistance = backend, active, distance
		}
	}
	p.next = (p.order[best] + 1) % len(p.order)
	return best, nil
}
