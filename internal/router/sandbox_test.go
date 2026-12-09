package router

import (
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSandboxMatchesDirectPolicies(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"rr", "wrr", "lr", "lrt", "lrt-decay", "p2c", "halb"} {
		for _, scenario := range []string{"equal", "unequal", "busy", "recovery", "mixed"} {
			t.Run(policy+"/"+scenario, func(t *testing.T) {
				t.Parallel()
				for _, seed := range []uint64{1, 2, 3} {
					actions := sandboxRandomActions(seed)
					got := sandboxExplore(t, policy, scenario, actions)
					picks, workers, elapsed := sandboxDirectReplay(t, policy, scenario, actions)
					for i, entry := range got.History {
						if entry.Step != i+1 || entry.Picked != picks[i] {
							t.Fatalf("seed %d step %d: got %+v, want pick %q", seed, i+1, entry, picks[i])
						}
					}
					if got.Workers != workers || got.ClockS != elapsed {
						t.Fatalf("seed %d final view = %+v at %d s, want %+v at %d s", seed, got.Workers, got.ClockS, workers, elapsed)
					}
					again := sandboxExplore(t, policy, scenario, actions)
					if !reflect.DeepEqual(got, again) {
						t.Fatalf("seed %d replay changed", seed)
					}
					prefix := sandboxExplore(t, policy, scenario, actions[:100])
					if !reflect.DeepEqual(prefix.History, got.History[:100]) {
						t.Fatalf("seed %d history changed after later actions", seed)
					}
				}
			})
		}
	}
}

func sandboxRandomActions(seed uint64) []SandboxAction {
	rng := rand.New(rand.NewPCG(seed, seed))
	actions := make([]SandboxAction, 200)
	for i := range actions {
		worker := "worker" + strconv.Itoa(rng.IntN(3)+1)
		class := []Class{ClassLight, ClassCPU, ClassIO}[rng.IntN(3)]
		candidates := []SandboxAction{
			{Type: "next", Class: class}, {Type: "next", Class: class}, {Type: "next", Class: class},
			{Type: "finish", Worker: worker}, {Type: "fail", Worker: worker}, {Type: "advance"},
			{Type: "speed", Worker: worker, Value: []string{"normal", "slow"}[rng.IntN(2)]},
			{Type: "cpu", Worker: worker, Value: []string{"low", "high", "none"}[rng.IntN(3)]},
			{Type: "member", Worker: worker, Value: []string{"in", "out"}[rng.IntN(2)]},
		}
		actions[i] = candidates[rng.IntN(len(candidates))]
	}
	return actions
}

// Build and drive the public policies without the explorer's replay or explanation code.
func sandboxDirectReplay(t *testing.T, method, scenario string, actions []SandboxAction) ([]string, [3]SandboxWorker, int) {
	t.Helper()
	var workers [3]SandboxWorker
	var backends []*Backend
	for i := range workers {
		weight := 1
		if scenario == "unequal" && i == 0 {
			weight = 3
		}
		name := "worker" + strconv.Itoa(i+1)
		backends = append(backends, &Backend{Name: name, Weight: weight})
		workers[i] = SandboxWorker{Name: name, Weight: weight, Speed: "normal", CPU: "low", Member: true}
	}
	reg := NewRegistry(backends)
	for _, b := range backends {
		if err := reg.SetEligible(b.Name, true); err != nil {
			t.Fatal(err)
		}
	}
	var clock time.Time
	var policy Policy
	switch method {
	case "rr":
		policy = &RoundRobin{}
	case "wrr":
		policy = &SmoothWRR{}
	case "lr":
		policy = NewLeastRequests(reg)
	case "lrt":
		policy = NewLeastResponseTime(reg, .2)
	case "lrt-decay":
		p := NewLRTDecay(reg, .2, 10*time.Second)
		p.now = func() time.Time { return clock }
		policy = p
	case "p2c":
		policy = NewPowerOfTwoChoices(reg, 1)
	case "halb":
		p := NewHALB(reg, 1, HALBConfig{
			ReferenceLatencyMS: ClassValues[float64]{2, 7, 25}, CapacityUnits: 17,
			CostUnits: ClassValues[int]{1, 4, 2}, ErrorAwareness: true,
		})
		p.now = func() time.Time { return clock }
		p.intervalEnd = clock.Add(5 * time.Second)
		policy = p
	default:
		t.Fatalf("No direct driver for %q", method)
	}

	type pending struct {
		class Class
		done  func()
	}
	var queued [3][]pending
	costs := map[Class]int{ClassLight: 1, ClassCPU: 4, ClassIO: 2}
	latencies := map[Class]time.Duration{ClassLight: 2 * time.Millisecond, ClassCPU: 7 * time.Millisecond, ClassIO: 25 * time.Millisecond}
	reserve := func(i int, class Class) {
		var done func()
		if method == "halb" {
			done = reg.ReserveUnits(backends[i].Name, costs[class])
		} else {
			done = reg.Reserve(backends[i].Name)
		}
		queued[i] = append(queued[i], pending{class, done})
	}
	switch scenario {
	case "unequal":
		workers[1].CPU, workers[2].CPU = "high", "high"
	case "busy":
		workers[0].CPU = "high"
		for range 4 {
			reserve(0, ClassCPU)
		}
	case "mixed":
		workers[0].CPU, workers[1].Speed = "high", "slow"
		for range 4 {
			reserve(2, ClassCPU)
		}
	}
	if scenario == "mixed" || scenario == "recovery" {
		if observer, ok := policy.(LatencyObserver); ok {
			for i, b := range backends {
				for class, d := range latencies {
					if i == 1 {
						d *= 10
					}
					observer.Observe(class, b, d)
				}
			}
		}
	}

	picks := make([]string, len(actions))
	for step, a := range actions {
		i := slices.IndexFunc(backends, func(b *Backend) bool { return b.Name == a.Worker })
		switch a.Type {
		case "next":
			for j, w := range workers {
				if w.CPU == "none" {
					delete(reg.cpu, w.Name)
				} else {
					reg.SetCPU(w.Name, map[string]float64{"low": .2, "high": .9}[workers[j].CPU], time.Now())
				}
			}
			b, err := pickEligible(policy, a.Class, reg.Eligible())
			if err == ErrNoEligible {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			picks[step] = b.Name
			reserve(slices.Index(backends, b), a.Class)
		case "advance":
			clock = clock.Add(6 * time.Second)
		case "finish", "fail":
			if len(queued[i]) == 0 {
				continue
			}
			req := queued[i][0]
			queued[i] = queued[i][1:]
			req.done()
			result := OutcomeBackendFailure
			if a.Type == "finish" {
				result = OutcomeSuccess
				if o, ok := policy.(LatencyObserver); ok {
					d := latencies[req.class]
					if workers[i].Speed == "slow" {
						d *= 10
					}
					o.Observe(req.class, backends[i], d)
				}
			}
			if o, ok := policy.(OutcomeObserver); ok {
				o.ObserveOutcome(Outcome{req.class, backends[i], result})
			}
		case "speed":
			workers[i].Speed = a.Value
		case "cpu":
			workers[i].CPU = a.Value
		case "member":
			member := a.Value == "in"
			if o, ok := policy.(SlowStarter); ok && member && !workers[i].Member {
				o.StartSlowStart(backends[i])
			}
			workers[i].Member = member
			if err := reg.SetEligible(a.Worker, member); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, w := range workers {
		workers[i].InFlight, workers[i].Units = reg.Active(w.Name), reg.ActiveUnits(w.Name)
	}
	return picks, workers, int(clock.Sub(time.Time{}) / time.Second)
}

func sandboxExplore(t *testing.T, policy, scenario string, actions []SandboxAction) SandboxView {
	t.Helper()
	view, err := Explore(policy, scenario, actions)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func sandboxCells(t *testing.T, entry SandboxHistoryItem, label string) [3]string {
	t.Helper()
	for _, row := range entry.Rows {
		if row.Label == label {
			return row.Cells
		}
	}
	t.Fatalf("No %q row in %+v", label, entry)
	return [3]string{}
}

func TestSandboxDecisionTime(t *testing.T) {
	t.Parallel()
	next := SandboxAction{Type: "next", Class: ClassCPU}
	actions := []SandboxAction{
		next, {Type: "speed", Worker: "worker1", Value: "slow"},
		{Type: "finish", Worker: "worker1"}, next,
	}
	view := sandboxExplore(t, "lrt", "recovery", actions)
	first, update, last := view.History[0], view.History[2], view.History[3]
	if first.Picked != "worker1" || sandboxCells(t, first, "In flight") != [3]string{"0", "0", "0"} ||
		sandboxCells(t, first, "Average") != [3]string{"7 ms", "70 ms", "7 ms"} ||
		!strings.Contains(strings.Join(first.Notes, " "), "wins the tie") {
		t.Fatalf("initial decision = %+v", first)
	}
	if update.Kind != "update" || update.Class != ClassCPU || !strings.Contains(update.Summary, "7 ms to 19.6 ms") {
		t.Fatalf("finish = %+v", update)
	}
	if sandboxCells(t, last, "Average")[0] != "19.6 ms" || last.Picked != "worker3" {
		t.Fatalf("decision after finish = %+v", last)
	}
	wrr := sandboxExplore(t, "wrr", "unequal", []SandboxAction{next, next}).History
	if sandboxCells(t, wrr[0], "Weight") != [3]string{"3", "1", "1"} ||
		sandboxCells(t, wrr[0], "Score before") != [3]string{"0", "0", "0"} ||
		sandboxCells(t, wrr[0], "Score after") != [3]string{"-2", "1", "1"} ||
		sandboxCells(t, wrr[1], "Score before") != [3]string{"-2", "1", "1"} ||
		wrr[0].Picked != "worker1" || wrr[1].Picked != "worker2" {
		t.Fatalf("SWRR score progression = %+v", wrr)
	}
	if !strings.Contains(wrr[0].Summary, "Worker 1 leads") ||
		!strings.Contains(wrr[1].Summary, "Worker 2 ties with Worker 3 after adding each weight. Worker 2 wins by worker order.") {
		t.Fatalf("SWRR summaries = %q, %q", wrr[0].Summary, wrr[1].Summary)
	}
}

func TestSandboxWRRExplainsScoresAfterMembershipReset(t *testing.T) {
	next := SandboxAction{Type: "next", Class: ClassLight}
	out := SandboxAction{Type: "member", Worker: "worker3", Value: "out"}
	withPriorPick := sandboxExplore(t, "wrr", "unequal", []SandboxAction{next, out, next}).History[2]
	freshPick := sandboxExplore(t, "wrr", "unequal", []SandboxAction{out, next}).History[1]
	if got, want := sandboxCells(t, withPriorPick, "Score before"), sandboxCells(t, freshPick, "Score before"); got != want {
		t.Fatalf("score inputs after membership reset = %q, want fresh scores %q (%v)", got, want, withPriorPick.Notes)
	}

	replaced := sandboxExplore(t, "wrr", "unequal", []SandboxAction{
		out, next,
		{Type: "member", Worker: "worker2", Value: "out"},
		{Type: "member", Worker: "worker3", Value: "in"},
		next,
	}).History[4]
	if got := sandboxCells(t, replaced, "Score before"); got != [3]string{"0", "", "0"} ||
		!slices.Contains(replaced.Notes, "The eligible set changed. Scores start again at zero.") {
		t.Fatalf("score inputs after worker replacement = %q (%v)", got, replaced.Notes)
	}
}

func TestSandboxWRRResetsScoresWhenWorkerJoinsEligibleSet(t *testing.T) {
	entry := sandboxExplore(t, "wrr", "equal", []SandboxAction{
		{Type: "member", Worker: "worker3", Value: "out"},
		{Type: "next", Class: ClassLight},
		{Type: "member", Worker: "worker3", Value: "in"},
		{Type: "next", Class: ClassLight},
	}).History[3]
	if got := sandboxCells(t, entry, "Score before"); got != [3]string{"0", "0", "0"} ||
		!slices.Contains(entry.Notes, "The eligible set changed. Scores start again at zero.") {
		t.Fatalf("score inputs after worker joined = %q (%v)", got, entry.Notes)
	}
}

func sandboxAllOutAndBack(whileOut ...SandboxAction) []SandboxAction {
	actions := []SandboxAction{
		{Type: "member", Worker: "worker1", Value: "out"},
		{Type: "member", Worker: "worker2", Value: "out"},
		{Type: "member", Worker: "worker3", Value: "out"},
	}
	return append(append(actions, whileOut...),
		SandboxAction{Type: "member", Worker: "worker1", Value: "in"},
		SandboxAction{Type: "member", Worker: "worker2", Value: "in"},
		SandboxAction{Type: "member", Worker: "worker3", Value: "in"},
	)
}

func TestSandboxWRRKeepsScoresWhenNoWorkersAreEligible(t *testing.T) {
	t.Parallel()
	next := SandboxAction{Type: "next", Class: ClassLight}
	actions := append([]SandboxAction{next}, sandboxAllOutAndBack(next)...)
	actions = append(actions, next)
	for _, scenario := range []string{"equal", "unequal"} {
		t.Run(scenario, func(t *testing.T) {
			view := sandboxExplore(t, "wrr", scenario, actions)
			oracle, _, _ := sandboxDirectReplay(t, "wrr", scenario, actions)
			want := [3]string{"worker1", "", "worker2"}
			got := [3]string{view.History[0].Picked, view.History[4].Picked, view.History[8].Picked}
			direct := [3]string{oracle[0], oracle[4], oracle[8]}
			if got != want || direct != want {
				t.Fatalf("sandbox picks = %q, direct picks = %q, want %q", got, direct, want)
			}
		})
	}
}

func TestSandboxLRTCloseAverages(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"lrt", "lrt-decay"} {
		t.Run(method, func(t *testing.T) {
			s, err := newSandbox(method, "recovery")
			if err != nil {
				t.Fatal(err)
			}
			s.policy.(LatencyObserver).Observe(ClassLight, s.registry.backends[0], 2*time.Millisecond+time.Nanosecond)
			entry := SandboxHistoryItem{}
			if err := s.pick(ClassLight, &entry); err != nil {
				t.Fatal(err)
			}
			if entry.Picked != "worker3" || sandboxCells(t, entry, "Average") != [3]string{"2 ms", "20 ms", "2 ms"} ||
				len(entry.Notes) != 0 {
				t.Fatalf("rounded averages = %+v", entry)
			}
		})
	}
}

func TestSandboxHALBExplanations(t *testing.T) {
	t.Parallel()
	next := SandboxAction{Type: "next", Class: ClassLight}
	advance := SandboxAction{Type: "advance"}
	set := func(worker, membership string) SandboxAction {
		return SandboxAction{Type: "member", Worker: worker, Value: membership}
	}
	t.Run("fallback picks an unsampled worker", func(t *testing.T) {
		view := sandboxExplore(t, "halb", "mixed", []SandboxAction{
			{Type: "cpu", Worker: "worker3", Value: "none"},
			{Type: "next", Class: ClassCPU},
		})
		entry := view.History[1]
		if entry.Picked != "worker1" || !slices.Equal(entry.Sampled, []string{"worker3", "worker2"}) ||
			entry.Summary != "Fallback: Worker 3 was sampled but has no CPU reading, so Least Requests chooses among every admitted worker, sampled or not. It picks Worker 1." ||
			!slices.Contains(entry.Notes, "Worker 1 wins the tie in rotation order.") {
			t.Fatalf("fallback = %+v", entry)
		}
	})
	t.Run("fallback ignores an equal count on a skipped worker", func(t *testing.T) {
		view := sandboxExplore(t, "halb", "mixed", []SandboxAction{
			set("worker1", "out"), set("worker1", "in"),
			{Type: "cpu", Worker: "worker3", Value: "none"}, next,
		})
		entry := view.History[3]
		if entry.Picked != "worker2" || sandboxCells(t, entry, "In flight") != [3]string{"", "0", "4"} ||
			strings.Contains(strings.Join(entry.Notes, " "), "wins the tie") {
			t.Fatalf("fallback = %+v", entry)
		}
	})
	t.Run("missing CPU and one worker", func(t *testing.T) {
		view := sandboxExplore(t, "halb", "equal", []SandboxAction{
			{Type: "cpu", Worker: "worker1", Value: "none"},
			{Type: "cpu", Worker: "worker2", Value: "none"},
			{Type: "cpu", Worker: "worker3", Value: "none"},
			next, set("worker1", "out"), set("worker2", "out"), next,
		})
		fallback, single := view.History[3], view.History[6]
		if fallback.Picked != "worker1" ||
			fallback.Summary != "Fallback: Worker 3 and Worker 2 were sampled but have no CPU readings, so Least Requests chooses among every admitted worker, sampled or not. It picks Worker 1." ||
			len(fallback.Sampled) != 2 || sandboxCells(t, fallback, "In flight") != [3]string{"0", "0", "0"} {
			t.Fatalf("fallback = %+v", fallback)
		}
		if single.Picked != "worker3" || !reflect.DeepEqual(single.Sampled, []string{}) ||
			!strings.Contains(single.Summary, "only admitted worker") {
			t.Fatalf("single = %+v", single)
		}
	})
	t.Run("slow start", func(t *testing.T) {
		view := sandboxExplore(t, "halb", "equal", []SandboxAction{
			set("worker1", "out"), set("worker3", "out"), set("worker1", "in"), next,
			advance, advance, advance, advance, advance, next,
		})
		ramp, recovered := view.History[3], view.History[9]
		if ramp.Picked != "worker2" || slices.Contains(ramp.Sampled, "worker1") ||
			!strings.Contains(strings.Join(ramp.Notes, " "), "Slow start: Worker 1 was skipped at a 0% ramp.") {
			t.Fatalf("slow start = %+v", ramp)
		}
		if !slices.Contains(recovered.Sampled, "worker1") || strings.Contains(strings.Join(recovered.Notes, " "), "Slow start") {
			t.Fatalf("recovered = %+v", recovered)
		}
	})
	t.Run("all workers skipped by slow start", func(t *testing.T) {
		actions := append(sandboxAllOutAndBack(), next, next, advance, next)
		view := sandboxExplore(t, "halb", "equal", actions)
		oracle, _, _ := sandboxDirectReplay(t, "halb", "equal", actions)
		for i, entry := range view.History {
			if entry.Picked != oracle[i] {
				t.Errorf("step %d picked %q, want %q", entry.Step, entry.Picked, oracle[i])
			}
		}
		entry := view.History[6]
		if !slices.Contains(entry.Notes, "Slow start: No worker passed its ramp, so HALB uses all eligible workers for this pick.") ||
			strings.Contains(strings.Join(entry.Notes, " "), "was admitted") {
			t.Fatalf("slow start notes = %q", entry.Notes)
		}
	})
	t.Run("all workers pass slow start", func(t *testing.T) {
		baseline := []SandboxAction{next, next, next, next}
		actions := append(baseline, sandboxAllOutAndBack()...)
		actions = append(actions, advance, advance, advance, next)
		view := sandboxExplore(t, "halb", "equal", actions)
		entry := view.History[len(view.History)-1]
		notes := strings.Join(entry.Notes, " ")
		if strings.Count(notes, "was admitted at a 60% ramp") != 3 || strings.Contains(notes, "No worker passed") {
			t.Fatalf("slow start notes = %q", entry.Notes)
		}
	})
	t.Run("points and degraded mode", func(t *testing.T) {
		fail := SandboxAction{Type: "fail", Worker: "worker1"}
		view := sandboxExplore(t, "halb", "busy", []SandboxAction{
			set("worker3", "out"), fail, advance, fail, advance, next,
			{Type: "finish", Worker: "worker2"}, next, advance, advance, next,
		})
		omitted, scored, expired := view.History[5], view.History[7], view.History[10]
		if !strings.Contains(strings.Join(omitted.Notes, " "), "Error term omitted: Worker 2") ||
			!slices.Contains(omitted.Notes, "HALB leaves out the degraded multiplier because a sampled worker has no recent outcome.") ||
			sandboxCells(t, omitted, "Error weight") != [3]string{"0", "0", ""} ||
			sandboxCells(t, omitted, "Active work raw") != [3]string{"8 units", "0 units", ""} {
			t.Fatalf("missing outcome explanation = %+v", omitted)
		}
		// Each product and the degraded total round independently from full precision.
		for _, row := range []SandboxRow{
			{"CPU raw", [3]string{"0.9", "0.2", ""}},
			{"CPU normalized", [3]string{"0.9", "0.2", ""}},
			{"CPU weight", [3]string{"0.2", "0.2", ""}},
			{"CPU points", [3]string{"0.18", "0.04", ""}},
			{"Latency raw", [3]string{"Unmeasured", "2 ms", ""}},
			{"Latency normalized", [3]string{"0.5", "0.5", ""}},
			{"Latency weight", [3]string{"0.4", "0.4", ""}},
			{"Latency points", [3]string{"0.2", "0.2", ""}},
			{"Active work raw", [3]string{"8 units", "0 units", ""}},
			{"Active work normalized", [3]string{"0.32", "0", ""}},
			{"Active work weight", [3]string{"0.25", "0.25", ""}},
			{"Active work points", [3]string{"0.08", "0", ""}},
			{"Error raw", [3]string{"1", "0", ""}},
			{"Error normalized", [3]string{"0.952", "0", ""}},
			{"Error weight", [3]string{"0.15", "0.15", ""}},
			{"Error points", [3]string{"0.143", "0", ""}},
			{"Degraded multiplier", [3]string{"2.905", "1", ""}},
			{"Total score", [3]string{"1.751", "0.24", ""}},
		} {
			if got := sandboxCells(t, scored, row.Label); got != row.Cells {
				t.Errorf("%s cells = %q, want %q", row.Label, got, row.Cells)
			}
		}
		if scored.Picked != "worker2" || scored.Summary != "Worker 2 has the lower score: 0.24 against 1.751 for Worker 1. Lower wins." ||
			!strings.Contains(strings.Join(scored.Notes, " "), "Degraded mode is on") {
			t.Fatalf("scored entry = %+v", scored)
		}
		for _, row := range expired.Rows {
			if row.Label == "Degraded multiplier" {
				t.Fatalf("expired error still has a multiplier: %+v", expired)
			}
		}
		if sandboxCells(t, expired, "Error weight") != [3]string{"0", "0", ""} {
			t.Fatalf("expired error still carries weight: %+v", expired)
		}
	})
	t.Run("different scores with the same display", func(t *testing.T) {
		s, err := newSandbox("halb", "equal")
		if err != nil {
			t.Fatal(err)
		}
		shadow := s.samplerCopy()
		first, second := shadow.draw(s.registry.Eligible())
		p := s.policy.(*HALB)
		p.Observe(ClassLight, first, 2*time.Millisecond+time.Nanosecond)
		p.Observe(ClassLight, second, 2*time.Millisecond)
		entry := SandboxHistoryItem{}
		if err := s.pick(ClassLight, &entry); err != nil {
			t.Fatal(err)
		}
		totals := sandboxCells(t, entry, "Total score")
		if entry.Picked != second.Name || totals[sandboxIndex(first)] != "0.24" || totals[sandboxIndex(second)] != "0.24" ||
			entry.Summary != sandboxName(second)+" has the lower score: 0.24 against 0.24 for "+sandboxName(first)+". Lower wins. The scores differ beyond 3 decimals." {
			t.Fatalf("different totals = %+v", entry)
		}
	})
}

func TestSandboxHALBScoreBreakdownArithmetic(t *testing.T) {
	s, err := newSandbox("halb", "busy")
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []SandboxAction{
		{Type: "member", Worker: "worker3", Value: "out"},
		{Type: "fail", Worker: "worker1"}, {Type: "advance"},
		{Type: "fail", Worker: "worker1"}, {Type: "advance"},
		{Type: "next", Class: ClassLight}, {Type: "finish", Worker: "worker2"},
	} {
		if err := s.apply(action, &SandboxHistoryItem{}); err != nil {
			t.Fatal(err)
		}
	}
	entry := SandboxHistoryItem{}
	picked := s.explainHALB(s.policy.(*HALB), ClassLight, s.registry.Eligible(), &entry)
	if picked == nil || len(entry.Sampled) != 2 {
		t.Fatalf("expected a scored sampled decision, got %+v", entry)
	}

	p := s.policy.(*HALB)
	workers := [2]*Backend{}
	for i, name := range entry.Sampled {
		for _, backend := range s.registry.backends {
			if backend.Name == name {
				workers[i] = backend
			}
		}
	}
	w := p.pickWeights(ClassLight)
	var components [2][4]float64
	var totals, bases [2]float64
	var estimates [2]float64
	var hasErrors [2]bool
	var cpus [2]float64
	labels := [...]string{"CPU", "Latency", "Active work", "Error"}
	for i, backend := range workers {
		if backend == nil {
			t.Fatalf("sampled backend missing: %+v", entry.Sampled)
		}
		cpus[i], _ = s.cpuReading(backend)
	}
	p.mu.Lock()
	now := p.now()
	for i, backend := range workers {
		estimates[i], hasErrors[i] = p.errorEstimate(backend, now)
	}
	if !hasErrors[0] || !hasErrors[1] {
		w.error = 0
	}
	termWeights := [...]halbWeights{{cpu: 1}, {latency: 1}, {active: 1}, {error: 1}}
	weights := [...]float64{w.cpu, w.latency, w.active, w.error}
	for i, backend := range workers {
		for j, term := range termWeights {
			term.cpu *= weights[j]
			term.latency *= weights[j]
			term.active *= weights[j]
			term.error *= weights[j]
			components[i][j] = p.score(ClassLight, backend, term, cpus[i], estimates[i], now)
		}
	}
	p.mu.Unlock()
	// scoreCandidates supplies the same full-precision total and degraded multiplier as Pick.
	bases[0], bases[1] = p.scoreCandidates(ClassLight, workers[0], workers[1], w, cpus[0], cpus[1], false)
	totals[0], totals[1] = p.scoreCandidates(ClassLight, workers[0], workers[1], w, cpus[0], cpus[1], true)
	for i := range workers {
		var points float64
		for j, label := range labels {
			points += components[i][j]
			if got := sandboxCells(t, entry, label+" points")[sandboxIndex(workers[i])]; got != sandboxNumber(components[i][j]) {
				t.Errorf("worker %d %s points = %q, want %q", i, label, got, sandboxNumber(components[i][j]))
			}
		}
		if math.Abs(points-bases[i]) > 1e-12 {
			t.Errorf("worker %d points sum = %.15g, base score = %.15g", i, points, bases[i])
		}
		if p.degraded && w.error != 0 {
			multiplier := totals[i] / bases[i]
			if math.Abs(points*multiplier-totals[i]) > 1e-12 {
				t.Errorf("worker %d degraded points sum = %.15g, total = %.15g", i, points*multiplier, totals[i])
			}
			if got := sandboxCells(t, entry, "Degraded multiplier")[sandboxIndex(workers[i])]; got != sandboxNumber(multiplier) {
				t.Errorf("worker %d displayed multiplier = %q, want %q", i, got, sandboxNumber(multiplier))
			}
		}
		if got := sandboxCells(t, entry, "Total score")[sandboxIndex(workers[i])]; got != sandboxNumber(totals[i]) {
			t.Errorf("worker %d displayed total = %q, want %q", i, got, sandboxNumber(totals[i]))
		}
	}
}

func TestSandboxP2CDoesNotSampleSoleWorker(t *testing.T) {
	entry := sandboxExplore(t, "p2c", "equal", []SandboxAction{
		{Type: "member", Worker: "worker1", Value: "out"},
		{Type: "member", Worker: "worker2", Value: "out"},
		{Type: "next", Class: ClassLight},
	}).History[2]
	if entry.Picked != "worker3" || !reflect.DeepEqual(entry.Sampled, []string{}) ||
		!strings.Contains(entry.Summary, "only eligible worker") {
		t.Fatalf("sole eligible worker = %+v", entry)
	}
}

func TestSandboxTiesAndEligibility(t *testing.T) {
	t.Parallel()
	next := SandboxAction{Type: "next", Class: ClassLight}
	for _, policy := range []string{"rr", "wrr", "lr", "lrt", "lrt-decay", "p2c", "halb"} {
		t.Run(policy, func(t *testing.T) {
			view := sandboxExplore(t, policy, "equal", []SandboxAction{
				next,
				{Type: "member", Worker: "worker1", Value: "out"},
				{Type: "member", Worker: "worker2", Value: "out"},
				{Type: "member", Worker: "worker3", Value: "out"},
				next, {Type: "finish", Worker: "worker3"}, {Type: "fail", Worker: "worker3"},
			})
			first, allOut := view.History[0], view.History[4]
			if allOut.Kind != "decision" || allOut.Picked != "" || allOut.Summary != "No workers are eligible." {
				t.Fatalf("no eligible worker = %+v", allOut)
			}
			switch policy {
			case "rr":
				if first.Picked != "worker1" || sandboxCells(t, first, "Rotation position") != [3]string{"1", "2", "3"} {
					t.Fatalf("rotation = %+v", first)
				}
			case "lr":
				if first.Picked != "worker1" || !strings.Contains(strings.Join(first.Notes, " "), "wins the tie") {
					t.Fatalf("LR tie = %+v", first)
				}
			case "p2c", "halb":
				if len(first.Sampled) != 2 || first.Picked != first.Sampled[0] ||
					!strings.Contains(first.Summary+strings.Join(first.Notes, " "), "wins the tie") {
					t.Fatalf("sampled tie = %+v", first)
				}
				if policy == "halb" && !strings.Contains(first.Summary, "both score 0.24. Lower wins.") {
					t.Fatalf("HALB tie totals = %+v", first)
				}
			case "lrt", "lrt-decay":
				if first.Picked != "worker1" || sandboxCells(t, first, "Average") != [3]string{"Unmeasured", "Unmeasured", "Unmeasured"} {
					t.Fatalf("unmeasured decision = %+v", first)
				}
				explored := sandboxExplore(t, policy, "equal", []SandboxAction{next, {Type: "finish", Worker: "worker1"}, next})
				if entry := explored.History[2]; entry.Picked != "worker2" || sandboxCells(t, entry, "Average")[0] != "2 ms" {
					t.Fatalf("sampled worker preceded unsampled worker: %+v", entry)
				}
			}
		})
	}
}

func TestSandboxLRTDecayExpiryBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		time time.Duration
		avg  string
	}{
		{"exactly ten seconds", 10 * time.Second, "2 ms"},
		{"past ten seconds", 10*time.Second + time.Nanosecond, "Expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := newSandbox("lrt-decay", "recovery")
			if err != nil {
				t.Fatal(err)
			}
			s.now = s.now.Add(tc.time)
			entry := SandboxHistoryItem{}
			if err := s.pick(ClassLight, &entry); err != nil {
				t.Fatal(err)
			}
			if sandboxCells(t, entry, "Average")[0] != tc.avg || sandboxCells(t, entry, "Sample age")[0] != tc.time.String() ||
				strings.Contains(strings.Join(entry.Notes, " "), "sample expired") != (tc.avg == "Expired") {
				t.Fatalf("expiry decision = %+v", entry)
			}
		})
	}
	view := sandboxExplore(t, "lrt-decay", "recovery", []SandboxAction{
		{Type: "next", Class: ClassLight},
		{Type: "speed", Worker: "worker1", Value: "slow"}, {Type: "advance"}, {Type: "advance"},
		{Type: "finish", Worker: "worker1"},
	})
	if got := view.History[4]; !strings.Contains(got.Summary, "Expired to 20 ms") || len(got.Notes) != 1 {
		t.Fatalf("expired finish = %+v", got)
	}
}
