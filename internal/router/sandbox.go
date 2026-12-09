package router

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"
)

// SandboxAction is one step in a synthetic routing replay.
type SandboxAction struct {
	Type   string `json:"type"`
	Class  Class  `json:"class,omitempty"`
	Worker string `json:"worker,omitempty"`
	Value  string `json:"value,omitempty"`
}

// SandboxView holds the final topology and explanations in action order.
type SandboxView struct {
	ClockS  int                  `json:"clock_s"`
	Workers [3]SandboxWorker     `json:"workers"`
	History []SandboxHistoryItem `json:"history"`
}

type SandboxWorker struct {
	Name     string  `json:"name"`
	Weight   int     `json:"weight"`
	InFlight int     `json:"in_flight"`
	Units    float64 `json:"units"`
	Speed    string  `json:"speed"`
	CPU      string  `json:"cpu"`
	Member   bool    `json:"member"`
}

type SandboxHistoryItem struct {
	Step    int          `json:"step"`
	Kind    string       `json:"kind"`
	Class   Class        `json:"class"`
	Picked  string       `json:"picked"`
	Sampled []string     `json:"sampled"`
	Summary string       `json:"summary"`
	Rows    []SandboxRow `json:"rows"`
	Notes   []string     `json:"notes"`
}

type SandboxRow struct {
	Label string    `json:"label"`
	Cells [3]string `json:"cells"`
}

const (
	sandboxSeed    = 1
	sandboxAlpha   = 0.2
	sandboxIdle    = 10 * time.Second
	sandboxAdvance = 6 * time.Second
)

type sandboxRequest struct {
	class   Class
	release func()
}

type sandbox struct {
	registry *Registry
	policy   Policy
	pcg      *rand.PCG
	config   HALBConfig
	now      time.Time
	speed    [3]string
	cpu      [3]string
	pending  [3][]sandboxRequest
}

// Explore replays actions against a fresh real policy and synthetic workers.
func Explore(policy, scenario string, actions []SandboxAction) (SandboxView, error) {
	if len(actions) > 200 {
		return SandboxView{}, fmt.Errorf("Use at most 200 actions.")
	}
	s, err := newSandbox(policy, scenario)
	if err != nil {
		return SandboxView{}, err
	}
	view := SandboxView{History: make([]SandboxHistoryItem, 0, len(actions))}
	for i, action := range actions {
		entry := SandboxHistoryItem{Step: i + 1, Kind: "event", Sampled: []string{}, Rows: []SandboxRow{}, Notes: []string{}}
		if err := s.apply(action, &entry); err != nil {
			return SandboxView{}, fmt.Errorf("Step %d: %w", entry.Step, err)
		}
		view.History = append(view.History, entry)
	}
	view.ClockS = int(s.now.Sub(time.Time{}) / time.Second)
	for i, b := range s.registry.backends {
		view.Workers[i] = SandboxWorker{
			Name: b.Name, Weight: b.Weight, InFlight: s.registry.Active(b.Name), Units: s.registry.ActiveUnits(b.Name),
			Speed: s.speed[i], CPU: s.cpu[i], Member: s.registry.eligible[b.Name],
		}
	}
	return view, nil
}

func newSandbox(policy, scenario string) (*sandbox, error) {
	switch scenario {
	case "equal", "unequal", "busy", "recovery", "mixed":
	default:
		return nil, fmt.Errorf("Unknown scenario.")
	}
	backends := []*Backend{{Name: "worker1", Weight: 1}, {Name: "worker2", Weight: 1}, {Name: "worker3", Weight: 1}}
	if scenario == "unequal" {
		backends[0].Weight = 3
	}
	s := &sandbox{
		registry: NewRegistry(backends),
		speed:    [3]string{"normal", "normal", "normal"},
		cpu:      [3]string{"low", "low", "low"},
		config: HALBConfig{
			ReferenceLatencyMS: ClassValues[float64]{Light: 2, CPU: 7, IO: 25},
			CapacityUnits:      17,
			CostUnits:          ClassValues[int]{Light: 1, CPU: 4, IO: 2},
			ErrorAwareness:     true,
		},
	}
	for _, b := range backends {
		s.registry.eligible[b.Name] = true
	}
	switch policy {
	case "rr":
		s.policy = &RoundRobin{}
	case "wrr":
		s.policy = &SmoothWRR{}
	case "lr":
		s.policy = NewLeastRequests(s.registry)
	case "lrt":
		s.policy = NewLeastResponseTime(s.registry, sandboxAlpha)
	case "lrt-decay":
		p := NewLRTDecay(s.registry, sandboxAlpha, sandboxIdle)
		p.now = func() time.Time { return s.now }
		s.policy = p
	case "p2c":
		p := NewPowerOfTwoChoices(s.registry, sandboxSeed)
		s.pcg = rand.NewPCG(sandboxSeed, sandboxSeed)
		p.sampler.rng = rand.New(s.pcg)
		s.policy = p
	case "halb":
		p := NewHALB(s.registry, sandboxSeed, s.config)
		p.now = func() time.Time { return s.now }
		p.intervalEnd = s.now.Add(halbErrorInterval)
		s.pcg = rand.NewPCG(sandboxSeed, sandboxSeed)
		p.sampler.rng = rand.New(s.pcg)
		s.policy = p
	default:
		return nil, fmt.Errorf("Unknown policy.")
	}

	switch scenario {
	case "unequal":
		s.cpu[1], s.cpu[2] = "high", "high"
	case "busy":
		s.cpu[0] = "high"
		for range 4 {
			s.reserve(backends[0], ClassCPU)
		}
	case "mixed":
		s.cpu[0] = "high"
		for range 4 {
			s.reserve(backends[2], ClassCPU)
		}
	}
	if scenario == "recovery" || scenario == "mixed" {
		s.speed[1] = "slow"
		if o, ok := s.policy.(LatencyObserver); ok {
			for _, b := range backends {
				for _, class := range [...]Class{ClassLight, ClassCPU, ClassIO} {
					o.Observe(class, b, s.latency(class, b))
				}
			}
		}
		if scenario == "recovery" {
			s.speed[1] = "normal"
		}
	}
	return s, nil
}

func sandboxIndex(b *Backend) int {
	return int(b.Name[len(b.Name)-1] - '1')
}

func sandboxName(b *Backend) string {
	return "Worker " + strconv.Itoa(sandboxIndex(b)+1)
}

func (s *sandbox) latency(class Class, b *Backend) time.Duration {
	latency := time.Duration(s.config.ReferenceLatencyMS.forClass(class)) * time.Millisecond
	if s.speed[sandboxIndex(b)] == "slow" {
		return 10 * latency
	}
	return latency
}

func (s *sandbox) reserve(b *Backend, class Class) {
	var release func()
	if _, ok := s.policy.(*HALB); ok {
		release = s.registry.ReserveUnits(b.Name, s.config.CostUnits.forClass(class))
	} else {
		release = s.registry.Reserve(b.Name)
	}
	i := sandboxIndex(b)
	s.pending[i] = append(s.pending[i], sandboxRequest{class, release})
}

func (s *sandbox) apply(a SandboxAction, entry *SandboxHistoryItem) error {
	switch a.Type {
	case "next":
		if a.Worker == "" && a.Value == "" && (a.Class == ClassLight || a.Class == ClassCPU || a.Class == ClassIO) {
			entry.Kind, entry.Class = "decision", a.Class
			return s.pick(a.Class, entry)
		}
	case "advance":
		if a.Class == "" && a.Worker == "" && a.Value == "" {
			s.now = s.now.Add(sandboxAdvance)
			entry.Summary = "Advanced the clock by 6 seconds."
			return nil
		}
	case "finish", "fail", "speed", "cpu", "member":
		for i, b := range s.registry.backends {
			if b.Name != a.Worker || a.Class != "" {
				continue
			}
			switch {
			case (a.Type == "finish" || a.Type == "fail") && a.Value == "":
				s.complete(b, a.Type == "fail", entry)
			case a.Type == "speed" && (a.Value == "normal" || a.Value == "slow"):
				s.speed[i] = a.Value
				entry.Summary = fmt.Sprintf("%s speed is %s.", sandboxName(b), a.Value)
			case a.Type == "cpu" && (a.Value == "low" || a.Value == "high" || a.Value == "none"):
				s.cpu[i] = a.Value
				if a.Value == "none" {
					entry.Summary = sandboxName(b) + " has no CPU reading."
				} else {
					entry.Summary = fmt.Sprintf("%s CPU is %s.", sandboxName(b), a.Value)
				}
			case a.Type == "member" && (a.Value == "in" || a.Value == "out"):
				if a.Value == "in" && !s.registry.eligible[b.Name] {
					if p, ok := s.policy.(*HALB); ok {
						p.StartSlowStart(b)
					}
				}
				s.registry.eligible[b.Name] = a.Value == "in"
				entry.Summary = sandboxName(b) + " is out of the pool."
				if a.Value == "in" {
					entry.Summary = sandboxName(b) + " is in the pool."
				}
			default:
				return fmt.Errorf("Invalid action.")
			}
			return nil
		}
	}
	return fmt.Errorf("Invalid action.")
}

func (s *sandbox) complete(b *Backend, fail bool, entry *SandboxHistoryItem) {
	i := sandboxIndex(b)
	entry.Kind = "update"
	if len(s.pending[i]) == 0 {
		entry.Summary = sandboxName(b) + " has no requests in flight."
		return
	}
	request := s.pending[i][0]
	s.pending[i][0] = sandboxRequest{}
	s.pending[i] = s.pending[i][1:]
	request.release()
	entry.Class = request.class
	outcome := OutcomeSuccess
	if fail {
		outcome = OutcomeBackendFailure
		entry.Summary = sandboxName(b) + " failed its oldest request."
	} else {
		entry.Summary = sandboxName(b) + " finished its oldest request."
		if o, ok := s.policy.(LatencyObserver); ok {
			before, _, expired, _ := s.average(request.class, b)
			o.Observe(request.class, b, s.latency(request.class, b))
			after, _, _, _ := s.average(request.class, b)
			if expired {
				entry.Notes = append(entry.Notes, sandboxName(b)+" sample expired, measured again.")
			}
			entry.Summary = fmt.Sprintf("%s %s average %s to %s.", sandboxName(b), request.class, before, after)
		}
	}
	if o, ok := s.policy.(OutcomeObserver); ok {
		o.ObserveOutcome(Outcome{Class: request.class, Backend: b, Kind: outcome})
	}
}
