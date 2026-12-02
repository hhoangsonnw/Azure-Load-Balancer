package router

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	halbAlpha          = 0.2
	halbErrorReference = 0.05
	halbErrorExpiry    = 10 * time.Second
	halbLatencyDecay   = 10 * time.Second
	halbCPUFreshness   = 6 * time.Second
)

// HALB compares two uniformly sampled backends and falls back to Least Requests
// when either candidate lacks fresh CPU data.
type HALB struct {
	registry  *Registry
	config    HALBConfig
	sampler   twoChoiceSampler
	fallback  *LeastRequests
	fallbacks atomic.Uint64

	mu        sync.Mutex
	latencies map[latencyKey]halbLatencySample
	errors    map[*Backend]halbErrorSample
}

type halbLatencySample struct {
	average  float64 // Milliseconds.
	observed time.Time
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
		fallback:  NewLeastRequests(registry),
		latencies: make(map[latencyKey]halbLatencySample),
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
	cpuA, ageA, hasCPUA := p.registry.CPU(first.Name)
	cpuB, ageB, hasCPUB := p.registry.CPU(second.Name)
	if !hasCPUA || !hasCPUB || ageA > halbCPUFreshness || ageB > halbCPUFreshness {
		p.fallbacks.Add(1)
		return p.fallback.Pick(class, eligible)
	}
	// Rescaling the weights can change the score order through rounding.
	a, b := p.scorePairWith(class, first, second, halbClassWeights(class), cpuA, cpuB)
	if b < a {
		return second, nil
	}
	return first, nil
}

// Fallbacks returns the number of choices delegated to Least Requests.
func (p *HALB) Fallbacks() uint64 { return p.fallbacks.Load() }

func (p *HALB) Observe(class Class, backend *Backend, latency time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := latencyKey{class, backend}
	now := time.Now()
	sample := float64(latency) / float64(time.Millisecond)
	if old, ok := p.latencyEstimate(key, now); ok {
		sample = halbEWMA(sample, old)
	}
	p.latencies[key] = halbLatencySample{sample, now}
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

// latencyEstimate requires p.mu to be held.
func (p *HALB) latencyEstimate(key latencyKey, now time.Time) (float64, bool) {
	sample, ok := p.latencies[key]
	if ok {
		steps := int(now.Sub(sample.observed) / halbLatencyDecay)
		if steps > 0 {
			ref := p.config.ReferenceLatencyMS.forClass(key.class)
			return ref + math.Ldexp(sample.average-ref, -steps), true
		}
	}
	return sample.average, ok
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

func (p *HALB) scorePairWith(class Class, a, b *Backend, w halbWeights, cpuA, cpuB float64) (float64, float64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	errA, hasErrA := p.errorEstimate(a, now)
	errB, hasErrB := p.errorEstimate(b, now)
	if !p.config.ErrorAwareness || !hasErrA || !hasErrB {
		w.error = 0
	}
	return p.score(class, a, w, cpuA, errA, now), p.score(class, b, w, cpuB, errB, now)
}

// score uses the weights shared by both candidates while p.mu is held.
func (p *HALB) score(class Class, backend *Backend, w halbWeights, cpu, estimate float64, now time.Time) float64 {
	latency := 0.5
	if sample, ok := p.latencyEstimate(latencyKey{class, backend}, now); ok {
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
