package router

import (
	"math"
	"sync"
	"time"
)

const (
	halbAlpha          = 0.2
	halbErrorReference = 0.05
	halbErrorExpiry    = 10 * time.Second
)

// HALB picks the lower score of two uniformly sampled eligible backends.
type HALB struct {
	registry *Registry
	config   HALBConfig
	sampler  twoChoiceSampler

	mu        sync.Mutex
	latencies map[latencyKey]float64 // Milliseconds.
	errors    map[*Backend]halbErrorSample
}

type halbErrorSample struct {
	estimate float64
	observed time.Time
}

type halbWeights struct {
	cpu, latency, active, error float64
}

func NewHALB(registry *Registry, seed uint64, config HALBConfig) *HALB {
	return &HALB{
		registry:  registry,
		config:    config,
		sampler:   newTwoChoiceSampler(seed),
		latencies: make(map[latencyKey]float64),
		errors:    make(map[*Backend]halbErrorSample),
	}
}

func (p *HALB) Pick(class Class, eligible []*Backend) (*Backend, error) {
	switch len(eligible) {
	case 0:
		return nil, ErrNoEligible
	case 1:
		return eligible[0], nil
	}
	first, second := p.sampler.draw(eligible)
	// Rescaling the weights can change the score order through rounding.
	a, b := p.scorePairWith(class, first, second, halbClassWeights(class))
	if b < a {
		return second, nil
	}
	return first, nil
}

func (p *HALB) Observe(class Class, backend *Backend, latency time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := latencyKey{class, backend}
	sample := float64(latency) / float64(time.Millisecond)
	if old, ok := p.latencies[key]; ok {
		sample = halbEWMA(sample, old)
	}
	p.latencies[key] = sample
}

func (p *HALB) ObserveOutcome(outcome Outcome) {
	var sample float64
	switch outcome.Kind {
	case OutcomeSuccess:
		sample = 0
	case OutcomeBackendFailure:
		sample = 1
	default:
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	if old, ok := p.errorEstimate(outcome.Backend, now); ok {
		sample = halbEWMA(sample, old)
	}
	p.errors[outcome.Backend] = halbErrorSample{sample, now}
}

func halbEWMA(sample, old float64) float64 {
	return halbAlpha*sample + (1-halbAlpha)*old
}

// errorEstimate requires p.mu to be held.
func (p *HALB) errorEstimate(backend *Backend, now time.Time) (float64, bool) {
	sample, ok := p.errors[backend]
	if !ok || now.Sub(sample.observed) >= halbErrorExpiry {
		return 0, false
	}
	return sample.estimate, true
}

func halbClassWeights(class Class) halbWeights {
	switch class {
	case ClassCPU:
		return halbWeights{cpu: .55, latency: .15, active: .20, error: .10}
	case ClassIO:
		return halbWeights{cpu: .10, latency: .45, active: .30, error: .15}
	default:
		return halbWeights{cpu: .20, latency: .40, active: .25, error: .15}
	}
}

func (p *HALB) weights(class Class) halbWeights {
	w := halbClassWeights(class)
	if !p.config.ErrorAwareness {
		remaining := 1 - w.error
		w = halbWeights{cpu: w.cpu / remaining, latency: w.latency / remaining, active: w.active / remaining}
	}
	return w
}

func (p *HALB) scorePair(class Class, a, b *Backend) (float64, float64) {
	return p.scorePairWith(class, a, b, p.weights(class))
}

func (p *HALB) scorePairWith(class Class, a, b *Backend, w halbWeights) (float64, float64) {
	cpuA, _, hasCPUA := p.registry.CPU(a.Name)
	cpuB, _, hasCPUB := p.registry.CPU(b.Name)
	if !hasCPUA || !hasCPUB {
		w.cpu = 0
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	errA, hasErrA := p.errorEstimate(a, now)
	errB, hasErrB := p.errorEstimate(b, now)
	if !p.config.ErrorAwareness || !hasErrA || !hasErrB {
		w.error = 0
	}
	return p.score(class, a, w, cpuA, errA), p.score(class, b, w, cpuB, errB)
}

// score uses the weights shared by both candidates while p.mu is held.
func (p *HALB) score(class Class, backend *Backend, w halbWeights, cpu, estimate float64) float64 {
	latency := 0.5
	if sample, ok := p.latencies[latencyKey{class, backend}]; ok {
		latency = halbFraction(sample / p.config.ReferenceLatencyMS.forClass(class))
	}
	active := p.registry.ActiveUnits(backend.Name) / float64(p.config.CapacityUnits)
	return w.cpu*halbCap(cpu) + w.latency*latency + w.active*halbFraction(active) +
		w.error*halbFraction(estimate/halbErrorReference)
}

func halbFraction(value float64) float64 {
	if !(value > 0) {
		return 0
	}
	if math.IsInf(value, 1) {
		return halbCap(value)
	}
	return halbCap(value / (1 + value))
}

func halbCap(value float64) float64 {
	if !(value > 0) { // Includes NaN.
		return 0
	}
	return min(value, math.Nextafter(1, 0))
}
