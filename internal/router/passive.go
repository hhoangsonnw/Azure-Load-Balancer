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
	failureRun   int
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
	PassiveHalfOpen        PassiveEventKind = "half_open"
	PassiveProbeStarted    PassiveEventKind = "probe_start"
	PassiveProbeResult     PassiveEventKind = "probe_result"
	PassiveClosed          PassiveEventKind = "closed"
	PassiveStreakReset     PassiveEventKind = "streak_reset"
	PassiveIgnored         PassiveEventKind = "outcome_ignored"
	PassiveFailOpenStart   PassiveEventKind = "fail_open_start"
	PassiveFailOpenEnd     PassiveEventKind = "fail_open_end"
	ReadinessChanged       PassiveEventKind = "readiness_changed"
)

type PassiveEvent struct {
	Kind        PassiveEventKind `json:"event"`
	Outcome     Outcome          `json:"-"`
	Time        time.Time        `json:"time"`
	Generation  *uint64          `json:"generation,omitempty"`
	Cause       string           `json:"cause"`
	Failures    int              `json:"failures,omitempty"`
	CooldownEnd *time.Time       `json:"cooldown_end,omitempty"`
	Ready       *bool            `json:"ready,omitempty"`
}

func passiveEvent(kind PassiveEventKind, outcome Outcome, generation uint64, cause string) PassiveEvent {
	return PassiveEvent{Kind: kind, Time: time.Now(), Outcome: outcome, Generation: &generation, Cause: cause}
}

type passiveHealth struct {
	mu       sync.Mutex
	config   PassiveHealthConfig
	backends map[*Backend]*passiveBackend
	ejected  int
	failOpen bool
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

func (h *passiveHealth) chooseWithEvents(reg *Registry, policy Policy, class Class) (passiveTicket, []PassiveEvent, error) {
	probe, candidates, generations, kind, events := h.selectBackends(reg, class)
	if probe.backend != nil {
		return probe, events, nil
	}
	backend, err := pickEligible(policy, class, candidates)
	if err != nil {
		return passiveTicket{}, events, err
	}
	generation := generations[slices.Index(candidates, backend)]
	if kind == passiveFailOpen {
		if event, ok := h.startFailOpen(backend, generation); ok {
			events = append(events, event)
		}
	}
	for i := range events {
		if events[i].Outcome.Backend == nil {
			events[i].Outcome.Backend = backend
			events[i].Generation = &generation
		}
	}
	return passiveTicket{backend, generation, kind}, events, nil
}

// A policy rejection leaves the interval unchanged. Publish the start only
// when the selection actually has a destination, after the unlocked pick.
func (h *passiveHealth) startFailOpen(backend *Backend, generation uint64) (PassiveEvent, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failOpen {
		return PassiveEvent{}, false
	}
	h.failOpen = true
	return passiveEvent(PassiveFailOpenStart, Outcome{Backend: backend}, generation, "none_closed"), true
}

func (h *passiveHealth) selectBackends(reg *Registry, class Class) (passiveTicket, []*Backend, []uint64, passiveKind, []PassiveEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()

	var events []PassiveEvent
	ready := reg.Eligible()
	if len(ready) == 0 {
		if h.failOpen {
			h.failOpen = false
			events = append(events, PassiveEvent{Kind: PassiveFailOpenEnd, Time: time.Now(), Cause: "none_ready"})
		}
		return passiveTicket{}, nil, nil, passiveNormal, events
	}
	now := time.Now()
	for backend, state := range h.backends {
		if state.mode == passiveOpen && !now.Before(state.cooldownEnd) {
			state.mode = passiveHalfOpen
			state.waitingSince = state.cooldownEnd
			cooldownEnd := state.cooldownEnd.UTC()
			event := passiveEvent(PassiveHalfOpen, Outcome{Backend: backend}, state.generation, "cooldown_elapsed")
			event.CooldownEnd = &cooldownEnd
			events = append(events, event)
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
		events = append(events, passiveEvent(PassiveProbeStarted, Outcome{Class: class, Backend: probe}, state.generation, "recovery_reserved"))
		return passiveTicket{probe, state.generation, passiveProbe}, nil, nil, passiveProbe, events
	}

	kind := passiveNormal
	if best != passiveClosed {
		kind = passiveFailOpen
	}
	if kind == passiveNormal && h.failOpen {
		h.failOpen = false
		events = append(events, PassiveEvent{Kind: PassiveFailOpenEnd, Time: time.Now(), Cause: "closed_available"})
	}
	return passiveTicket{}, candidates, generations, kind, events
}

func (h *passiveHealth) finish(ticket passiveTicket, outcome Outcome, causes ...string) {
	var cause string
	if len(causes) != 0 {
		cause = causes[0]
	}
	h.emit(h.apply(ticket, outcome, cause)...)
}

func (h *passiveHealth) emit(events ...PassiveEvent) {
	if h.observe != nil {
		for _, event := range events {
			h.observe(event)
		}
	}
}

func (h *passiveHealth) apply(ticket passiveTicket, outcome Outcome, cause string) []PassiveEvent {
	h.mu.Lock()
	defer h.mu.Unlock()

	state := h.backends[ticket.backend]
	if ticket.generation != state.generation || ticket.kind == passiveFailOpen {
		if outcome.Kind == OutcomeSuccess || outcome.Kind == OutcomeBackendFailure {
			ignored := "fail_open"
			if ticket.generation != state.generation {
				ignored = "stale_generation"
			}
			return []PassiveEvent{passiveEvent(PassiveIgnored, outcome, ticket.generation, ignored)}
		}
		return nil
	}
	if ticket.kind == passiveProbe {
		state.reserved = false
		now := time.Now()
		result := PassiveEvent{Kind: PassiveProbeResult, Time: now, Outcome: outcome, Generation: new(state.generation), Cause: cause}
		events := []PassiveEvent{result}
		switch outcome.Kind {
		case OutcomeSuccess:
			if h.onClose != nil {
				h.onClose(ticket.backend)
			}
			state.mode = passiveClosed
			state.failures, state.failureRun = 0, 0
			state.generation++
			h.ejected--
			events = append(events, passiveEvent(PassiveClosed, outcome, state.generation, cause))
		case OutcomeBackendFailure:
			h.open(state, now)
		default:
			state.waitingSince = now
		}
		return events
	}
	switch outcome.Kind {
	case OutcomeSuccess:
		run := state.failureRun
		state.failures, state.failureRun = 0, 0
		if run > 0 {
			event := passiveEvent(PassiveStreakReset, outcome, state.generation, cause)
			event.Failures = run
			return []PassiveEvent{event}
		}
	case OutcomeBackendFailure:
		state.failureRun++
		if state.failures < h.config.ConsecutiveFailures {
			state.failures++
		}
		if state.failures == h.config.ConsecutiveFailures {
			if h.ejected == h.config.MaxEjected {
				return []PassiveEvent{passiveEvent(PassiveEjectionBlocked, outcome, state.generation, cause)}
			}
			now := time.Now()
			h.open(state, now)
			h.ejected++
			event := PassiveEvent{Kind: PassiveEjected, Time: now, Outcome: outcome, Generation: new(state.generation), Cause: cause, Failures: state.failureRun}
			return []PassiveEvent{event}
		}
	}
	return nil
}

func (h *passiveHealth) open(state *passiveBackend, now time.Time) {
	state.mode = passiveOpen
	state.generation++
	state.cooldownEnd = now.Add(time.Duration(h.config.CooldownMS) * time.Millisecond)
}
