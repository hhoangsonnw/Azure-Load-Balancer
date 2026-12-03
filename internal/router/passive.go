package router

import (
	"slices"
	"sync"
	"time"
)

type passiveMode uint8

const (
	passiveClosed passiveMode = iota
	passiveOpen
	passiveHalfOpen
)

type passiveBackend struct {
	mode         passiveMode
	failures     int
	cooldownEnd  time.Time
	generation   uint64
	reserved     bool
	waitingSince time.Time
}

type passiveKind uint8

const (
	passiveNormal passiveKind = iota
	passiveProbe
	passiveFailOpen
)

type passiveTicket struct {
	backend    *Backend
	generation uint64
	kind       passiveKind
}

// PassiveEventKind describes a passive health decision.
type PassiveEventKind string

const (
	PassiveEjected         PassiveEventKind = "ejected"
	PassiveEjectionBlocked PassiveEventKind = "ejection_blocked"
	PassiveProbeStarted    PassiveEventKind = "probe_started"
	PassiveProbeResult     PassiveEventKind = "probe_result"
	PassiveClosed          PassiveEventKind = "closed"
	PassiveIgnored         PassiveEventKind = "ignored"
)

type PassiveEvent struct {
	Kind    PassiveEventKind
	Outcome Outcome
}

type passiveHealth struct {
	mu       sync.Mutex
	config   PassiveHealthConfig
	backends map[*Backend]*passiveBackend
	ejected  int
	observe  func(PassiveEvent)
	// onClose runs under mu, before a successful probe closes the backend.
	onClose func(*Backend)
}

func newPassiveHealth(cfg PassiveHealthConfig, backends []*Backend, observe func(PassiveEvent)) *passiveHealth {
	h := &passiveHealth{
		config:   cfg,
		backends: make(map[*Backend]*passiveBackend, len(backends)),
		observe:  observe,
	}
	for _, backend := range backends {
		h.backends[backend] = new(passiveBackend)
	}
	return h
}

func (h *passiveHealth) choose(reg *Registry, policy Policy, class Class) (passiveTicket, error) {
	probe, candidates, generations, kind := h.selectBackends(reg)
	if probe.backend != nil {
		return probe, nil
	}
	backend, err := pickEligible(policy, class, candidates)
	if err != nil {
		return passiveTicket{}, err
	}
	return passiveTicket{backend, generations[slices.Index(candidates, backend)], kind}, nil
}

func (h *passiveHealth) selectBackends(reg *Registry) (passiveTicket, []*Backend, []uint64, passiveKind) {
	h.mu.Lock()
	defer h.mu.Unlock()

	ready := reg.Eligible()
	if len(ready) == 0 {
		return passiveTicket{}, nil, nil, passiveNormal
	}
	now := time.Now()
	for _, state := range h.backends {
		if state.mode == passiveOpen && !now.Before(state.cooldownEnd) {
			state.mode = passiveHalfOpen
			state.waitingSince = state.cooldownEnd
		}
	}

	var probe *Backend
	var candidates []*Backend
	var generations []uint64
	// The mode values are in policy pool priority order.
	best := passiveHalfOpen
	for _, backend := range ready {
		state := h.backends[backend]
		if state.mode == passiveHalfOpen && !state.reserved {
			if probe == nil || state.waitingSince.Before(h.backends[probe].waitingSince) {
				probe = backend
			}
		}
		if state.mode < best {
			best = state.mode
			candidates = candidates[:0]
			generations = generations[:0]
		}
		if state.mode == best {
			candidates = append(candidates, backend)
			generations = append(generations, state.generation)
		}
	}
	if probe != nil {
		state := h.backends[probe]
		state.reserved = true
		return passiveTicket{probe, state.generation, passiveProbe}, nil, nil, passiveProbe
	}
	kind := passiveNormal
	if best != passiveClosed {
		kind = passiveFailOpen
	}
	return passiveTicket{}, candidates, generations, kind
}

func (h *passiveHealth) finish(ticket passiveTicket, outcome Outcome) {
	event := h.apply(ticket, outcome.Kind)
	if ticket.kind == passiveProbe {
		h.emit(PassiveProbeResult, outcome)
	}
	if event != "" {
		h.emit(event, outcome)
	}
}

func (h *passiveHealth) emit(kind PassiveEventKind, outcome Outcome) {
	if h.observe != nil {
		h.observe(PassiveEvent{Kind: kind, Outcome: outcome})
	}
}

func (h *passiveHealth) apply(ticket passiveTicket, outcome OutcomeKind) PassiveEventKind {
	h.mu.Lock()
	defer h.mu.Unlock()

	state := h.backends[ticket.backend]
	if ticket.generation != state.generation || ticket.kind == passiveFailOpen {
		if outcome == OutcomeSuccess || outcome == OutcomeBackendFailure {
			return PassiveIgnored
		}
		return ""
	}
	if ticket.kind == passiveProbe {
		state.reserved = false
		switch outcome {
		case OutcomeSuccess:
			if h.onClose != nil {
				h.onClose(ticket.backend)
			}
			state.mode = passiveClosed
			state.failures = 0
			state.generation++
			h.ejected--
			return PassiveClosed
		case OutcomeBackendFailure:
			h.open(state)
			return PassiveEjected
		default:
			state.waitingSince = time.Now()
			return ""
		}
	}
	switch outcome {
	case OutcomeSuccess:
		state.failures = 0
	case OutcomeBackendFailure:
		if state.failures < h.config.ConsecutiveFailures {
			state.failures++
		}
		if state.failures == h.config.ConsecutiveFailures {
			if h.ejected == h.config.MaxEjected {
				return PassiveEjectionBlocked
			}
			h.open(state)
			h.ejected++
			return PassiveEjected
		}
	}
	return ""
}

func (h *passiveHealth) open(state *passiveBackend) {
	state.mode = passiveOpen
	state.generation++
	state.cooldownEnd = time.Now().Add(time.Duration(h.config.CooldownMS) * time.Millisecond)
}
