package router

import (
	"math/rand/v2"
	"sync"
)

// PowerOfTwoChoices picks the less busy of two uniformly sampled backends.
type PowerOfTwoChoices struct {
	registry *Registry
	sampler  twoChoiceSampler
}

func NewPowerOfTwoChoices(registry *Registry, seed uint64) *PowerOfTwoChoices {
	return &PowerOfTwoChoices{registry: registry, sampler: newTwoChoiceSampler(seed)}
}

func (p *PowerOfTwoChoices) Pick(_ Class, eligible []*Backend) (*Backend, error) {
	switch len(eligible) {
	case 0:
		return nil, ErrNoEligible
	case 1:
		return eligible[0], nil
	}
	a, b := p.sampler.draw(eligible)
	if p.registry.Active(b.Name) < p.registry.Active(a.Name) {
		return b, nil
	}
	return a, nil
}

type twoChoiceSampler struct {
	mu  sync.Mutex
	rng *rand.Rand
}

func newTwoChoiceSampler(seed uint64) twoChoiceSampler {
	return twoChoiceSampler{rng: rand.New(rand.NewPCG(seed, seed))}
}

func (s *twoChoiceSampler) float64() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rng.Float64()
}

func (s *twoChoiceSampler) draw(eligible []*Backend) (*Backend, *Backend) {
	s.mu.Lock()
	first := s.rng.IntN(len(eligible))
	second := s.rng.IntN(len(eligible) - 1)
	s.mu.Unlock()
	// Map the second draw onto the indices remaining after the first draw.
	if second >= first {
		second++
	}
	return eligible[first], eligible[second]
}
