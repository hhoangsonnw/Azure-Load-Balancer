package router

import (
	"math/rand/v2"
	"sync"
)

// PowerOfTwoChoices picks the less busy of two uniformly sampled backends.
type PowerOfTwoChoices struct {
	registry *Registry
	mu       sync.Mutex
	rng      *rand.Rand
}

func NewPowerOfTwoChoices(registry *Registry, seed uint64) *PowerOfTwoChoices {
	return &PowerOfTwoChoices{registry: registry, rng: rand.New(rand.NewPCG(seed, seed))}
}

func (p *PowerOfTwoChoices) Pick(_ Class, eligible []*Backend) (*Backend, error) {
	switch len(eligible) {
	case 0:
		return nil, ErrNoEligible
	case 1:
		return eligible[0], nil
	}
	p.mu.Lock()
	first := p.rng.IntN(len(eligible))
	second := p.rng.IntN(len(eligible) - 1)
	p.mu.Unlock()
	// Map the second draw onto the indices remaining after the first draw.
	if second >= first {
		second++
	}
	a, b := eligible[first], eligible[second]
	if p.registry.Active(b.Name) < p.registry.Active(a.Name) {
		return b, nil
	}
	return a, nil
}
