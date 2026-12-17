package runrecord

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// PhaseEvent records a host timestamp for a measured boundary or worker signal.
// For signals, Time is the requested time and SentTime is the command return time.
type PhaseEvent struct {
	Event      string    `json:"event"`
	Time       time.Time `json:"time"`
	SentTime   time.Time `json:"sent_time,omitzero"`
	OriginTime time.Time `json:"origin_time,omitzero"`
	Service    string    `json:"service,omitempty"`
	Signal     string    `json:"signal,omitempty"`
	Error      string    `json:"error,omitempty"`
}

type serviceEvent struct {
	Event    string    `json:"event"`
	Time     time.Time `json:"time"`
	Seq      uint64    `json:"seq"`
	Backend  string    `json:"backend"`
	Ready    *bool     `json:"ready"`
	Changed  *bool     `json:"changed"`
	Received *int      `json:"received"`
	Failed   *int      `json:"failed"`
}

type eventLine struct {
	time time.Time
	json json.RawMessage
	seq  uint64
}

type proxyEventRecord struct {
	line    eventLine
	kind    string
	backend string
	ready   *bool
}

type faultObservation struct {
	requested PhaseEvent
	observed  time.Time
}

// BuildEvents combines the services' observed timestamps with the host journal.
// Retain the evidence that was available even when the run must be invalidated.
func BuildEvents(dir, journal string, plan FaultPlan) []string {
	var reasons []string
	var events []eventLine
	var proxyEvents []proxyEventRecord
	workerEvents := make(map[string][]serviceEvent)
	var readiness bool
	add := func(stamp time.Time, value any) {
		data, err := json.Marshal(value)
		if err != nil {
			reasons = append(reasons, "encode run event: "+err.Error())
			return
		}
		events = append(events, eventLine{time: stamp, json: data})
	}
	err := scanLines(filepath.Join(dir, "services.log"), func(line []byte) error {
		name, fields, found := bytes.Cut(line, []byte("|"))
		if !found {
			return nil
		}
		service := strings.TrimSpace(string(name))
		service = strings.TrimPrefix(strings.TrimPrefix(service, "cloudadapt-"), "cloudadapt_")
		service = strings.TrimSuffix(strings.TrimSuffix(service, "-1"), "_1")
		_, data, found := bytes.Cut(bytes.TrimSpace(fields), []byte(" "))
		data = bytes.TrimSpace(data)
		if !found || !bytes.HasPrefix(data, []byte("{")) {
			return nil
		}
		var event serviceEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("%s event JSON: %w", service, err)
		}
		if event.Event == "" {
			return nil
		}
		if event.Time.IsZero() {
			return fmt.Errorf("%s event %s is missing time", service, event.Event)
		}
		switch {
		case service == "proxy":
			readiness = readiness || event.Event == "readiness_changed"
			proxyEvents = append(proxyEvents, proxyEventRecord{
				line:    eventLine{event.Time, bytes.Clone(data), event.Seq},
				kind:    event.Event,
				backend: event.Backend,
				ready:   event.Ready,
			})
		case event.Event == "workload_fault_activate" || event.Event == "workload_fault_deactivate":
			workerEvents[service] = append(workerEvents[service], event)
		case event.Event == "workload_fault_burst_used_up":
			backend := plan.Backends[service]
			if backend == "" {
				return fmt.Errorf("no configured backend for %s burst event", service)
			}
			add(event.Time, struct {
				Event   string    `json:"event"`
				Time    time.Time `json:"time"`
				Backend string    `json:"backend"`
			}{"fault_burst_used_up", event.Time, backend})
		}
		return nil
	})
	if err != nil {
		reasons = append(reasons, "read events from services.log: "+err.Error())
	}
	if !readiness {
		reasons = append(reasons, "proxy log has no readiness_changed event")
	}
	boundaries := make(map[string]time.Time)
	faults := make(map[string][]faultObservation)
	kills := make(map[string][]faultObservation)
	err = scanLines(journal, func(line []byte) error {
		var request PhaseEvent
		if err := json.Unmarshal(line, &request); err != nil {
			return err
		}
		if request.Service == "" {
			boundaries[request.Event] = request.Time
			add(request.Time, request)
			return nil
		}
		if request.Error != "" {
			reasons = append(reasons, fmt.Sprintf("signal %s for %s failed: %s", request.Signal, request.Service, request.Error))
		}
		if request.Event == "worker_killed" {
			if request.Signal != "KILL" || request.Time.IsZero() || request.OriginTime.IsZero() || plan.Backends[request.Service] == "" {
				reasons = append(reasons, fmt.Sprintf("invalid fault request %s for %s", request.Event, request.Service))
				return nil
			}
			kills[request.Service] = append(kills[request.Service], faultObservation{request, request.OriginTime})
			add(request.OriginTime, struct {
				Event         string    `json:"event"`
				Time          time.Time `json:"time"`
				Backend       string    `json:"backend"`
				RequestedTime time.Time `json:"requested_time"`
				DifferenceMS  float64   `json:"difference_ms"`
				Cause         string    `json:"cause"`
			}{
				Event:         "fault_injected",
				Time:          request.OriginTime,
				Backend:       plan.Backends[request.Service],
				RequestedTime: request.Time,
				DifferenceMS:  float64(request.OriginTime.Sub(request.Time)) / float64(time.Millisecond),
				Cause:         "worker_killed",
			})
			return nil
		}
		var want, signal string
		switch request.Event {
		case "fault_injected":
			want, signal = "workload_fault_activate", "ALRM"
		case "fault_cleared":
			want, signal = "workload_fault_deactivate", "VTALRM"
		}
		if want == "" || request.Signal != signal || request.Time.IsZero() {
			reasons = append(reasons, fmt.Sprintf("invalid fault request %s for %s", request.Event, request.Service))
			return nil
		}
		observed := workerEvents[request.Service]
		if len(observed) == 0 || observed[0].Event != want {
			reasons = append(reasons, fmt.Sprintf("no matching %s for %s", want, request.Service))
			return nil
		}
		event := observed[0]
		workerEvents[request.Service] = observed[1:]
		if event.Changed == nil || !*event.Changed ||
			(request.Event == "fault_cleared" && (event.Received == nil || event.Failed == nil)) {
			reasons = append(reasons, fmt.Sprintf("incomplete or unchanged %s for %s", want, request.Service))
			return nil
		}
		faults[request.Service] = append(faults[request.Service], faultObservation{request, event.Time})
		add(event.Time, struct {
			Event         string    `json:"event"`
			Time          time.Time `json:"time"`
			Backend       string    `json:"backend"`
			RequestedTime time.Time `json:"requested_time"`
			DifferenceMS  float64   `json:"difference_ms"`
			Received      *int      `json:"received,omitempty"`
			Failed        *int      `json:"failed,omitempty"`
		}{request.Event, event.Time, plan.Backends[request.Service], request.Time,
			float64(event.Time.Sub(request.Time)) / float64(time.Millisecond), event.Received, event.Failed})
		return nil
	})
	if err != nil {
		reasons = append(reasons, "read measured phase and fault journal: "+err.Error())
	}
	slices.SortStableFunc(proxyEvents, func(a, b proxyEventRecord) int { return cmp.Compare(a.line.seq, b.line.seq) })

	start, end := boundaries["run_start"], boundaries["run_end"]
	if start.IsZero() || end.IsZero() || end.Before(start) {
		reasons = append(reasons, "events.jsonl missing measured phase boundaries")
	} else {
		reasons = append(reasons, checkFaultWindows(plan, start, end, faults, kills)...)
		for _, window := range plan.Windows {
			if !window.Kill {
				continue
			}
			backend := plan.Backends[window.Service]
			var origin time.Time
			if obs := kills[window.Service]; len(obs) > 0 {
				origin = obs[0].observed
			}
			summary, missReason := computeDetectionSummary(backend, origin, end, plan.PassiveEnabled, proxyEvents)
			if missReason != "" {
				reasons = append(reasons, missReason)
			}
			stamp := origin
			if stamp.IsZero() {
				stamp = end
			}
			add(stamp, summary)
		}
	}
	for service, pending := range workerEvents {
		for _, event := range pending {
			reasons = append(reasons, fmt.Sprintf("unrequested %s for %s", event.Event, service))
		}
	}

	// Advance the merge time monotonically. The archived JSON keeps the
	// original timestamp, even if the proxy's wall clock moved backwards.
	var mergeTime time.Time
	for _, event := range proxyEvents {
		line := event.line
		if line.time.After(mergeTime) {
			mergeTime = line.time
		}
		line.time = mergeTime
		events = append(events, line)
	}
	slices.SortStableFunc(events, func(a, b eventLine) int { return a.time.Compare(b.time) })
	if err := writeEvents(filepath.Join(dir, "events.jsonl"), events); err != nil {
		reasons = append(reasons, "write events.jsonl: "+err.Error())
	}
	return slices.Compact(reasons)
}

type detectionSummaryEvent struct {
	Event               string    `json:"event"`
	Time                time.Time `json:"time"`
	Backend             string    `json:"backend"`
	OriginTime          time.Time `json:"origin_time,omitzero"`
	DetectionS          any       `json:"detection_s"`
	PassiveEjectionS    any       `json:"passive_ejection_s"`
	EffectiveExclusionS any       `json:"effective_exclusion_s"`
}

func computeDetectionSummary(backend string, origin, end time.Time, passiveEnabled bool, proxyEvents []proxyEventRecord) (detectionSummaryEvent, string) {
	summary := detectionSummaryEvent{
		Event:               "detection_summary",
		Time:                origin,
		Backend:             backend,
		OriginTime:          origin,
		DetectionS:          unavailable,
		PassiveEjectionS:    notApplicable,
		EffectiveExclusionS: unavailable,
	}
	if summary.Time.IsZero() {
		summary.Time = end
	}
	if passiveEnabled {
		summary.PassiveEjectionS = unavailable
	}
	if origin.IsZero() || backend == "" {
		return summary, fmt.Sprintf("missing detection_s telemetry for %s", backend)
	}

	ready := true
	ejected := false
	failOpen := false
	var detSet, pasSet, effSet bool
	readyChecked := false

	applyEvent := func(ev proxyEventRecord) {
		switch ev.kind {
		case "readiness_changed":
			if ev.backend == backend && ev.ready != nil {
				ready = *ev.ready
			}
		case "ejected":
			if ev.backend == backend {
				ejected = true
			}
		case "closed":
			if ev.backend == backend {
				ejected = false
			}
		case "fail_open_start":
			failOpen = true
		case "fail_open_end":
			failOpen = false
		}
	}

	for _, ev := range proxyEvents {
		t := ev.line.time
		if t.Before(origin) {
			applyEvent(ev)
			continue
		}
		if !readyChecked {
			readyChecked = true
			if !ready || (ejected && !failOpen) {
				summary.EffectiveExclusionS = 0.0
				effSet = true
			}
		}
		if t.After(end) {
			break
		}
		applyEvent(ev)
		if !detSet && ev.kind == "readiness_changed" && ev.backend == backend && ev.ready != nil && !*ev.ready {
			summary.DetectionS = t.Sub(origin).Seconds()
			detSet = true
		}
		if passiveEnabled && !pasSet && ev.kind == "ejected" && ev.backend == backend {
			summary.PassiveEjectionS = t.Sub(origin).Seconds()
			pasSet = true
		}
		if !effSet && (!ready || (ejected && !failOpen)) {
			summary.EffectiveExclusionS = t.Sub(origin).Seconds()
			effSet = true
		}
	}
	if !readyChecked && (!ready || (ejected && !failOpen)) {
		summary.EffectiveExclusionS = 0.0
	}
	if !detSet {
		return summary, fmt.Sprintf("missing detection_s telemetry for %s", backend)
	}
	return summary, ""
}

func checkFaultWindows(plan FaultPlan, start, end time.Time, faults, kills map[string][]faultObservation) []string {
	var reasons []string
	faultIdx := make(map[string]int)
	killIdx := make(map[string]int)
	for _, window := range plan.Windows {
		if window.Kill {
			on := start.Add(window.On)
			if on.After(end) {
				reasons = append(reasons, fmt.Sprintf("planned kill window for %s extends after run_end", window.Service))
			}
			obs := kills[window.Service]
			idx := killIdx[window.Service]
			if idx >= len(obs) {
				reasons = append(reasons, fmt.Sprintf("missing kill observation for %s", window.Service))
				continue
			}
			killIdx[window.Service] = idx + 1
			req := obs[idx].requested
			if req.Event != "worker_killed" || !req.Time.Equal(on) || req.SentTime.After(end) || req.SentTime.Before(req.Time) {
				reasons = append(reasons, fmt.Sprintf("worker kill for %s does not match the planned window", window.Service))
			}
			continue
		}
		on, off := start.Add(window.On), start.Add(window.Off)
		if on.After(end) || off.After(end) {
			reasons = append(reasons, fmt.Sprintf("planned fault window for %s extends after run_end", window.Service))
		}
		all := faults[window.Service]
		idx := faultIdx[window.Service]
		if idx+1 >= len(all) {
			reasons = append(reasons, fmt.Sprintf("missing requested and observed fault window for %s", window.Service))
			continue
		}
		activate, clear := all[idx], all[idx+1]
		faultIdx[window.Service] = idx + 2
		onRequest, offRequest := activate.requested, clear.requested
		onMatches := onRequest.Time.Equal(on) && !onRequest.SentTime.After(end)
		if window.BeforeLoad {
			onMatches = onRequest.SentTime.Before(start)
		}
		offMatches := !offRequest.SentTime.After(end)
		if window.Off == plan.Duration {
			offMatches = offRequest.SentTime.After(end)
		}
		if onRequest.Event != "fault_injected" || !onMatches || onRequest.SentTime.Before(onRequest.Time) ||
			offRequest.Event != "fault_cleared" || !offRequest.Time.Equal(off) || !offMatches ||
			offRequest.SentTime.Before(offRequest.Time) || offRequest.SentTime.Before(onRequest.SentTime) ||
			clear.observed.Before(activate.observed) {
			reasons = append(reasons, fmt.Sprintf("fault activation and clear for %s do not match the planned window", window.Service))
		}
	}
	for service, obs := range faults {
		if faultIdx[service] < len(obs) {
			reasons = append(reasons, fmt.Sprintf("fault requests for %s outside the plan", service))
		}
	}
	for service, obs := range kills {
		if killIdx[service] < len(obs) {
			reasons = append(reasons, fmt.Sprintf("kill requests for %s outside the plan", service))
		}
	}
	return reasons
}

func scanLines(path string, visit func([]byte) error) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		if err := visit(lines.Bytes()); err != nil {
			return err
		}
	}
	return lines.Err()
}

func writeEvents(path string, events []eventLine) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	writer := bufio.NewWriter(file)
	for _, event := range events {
		if _, err := writer.Write(event.json); err != nil {
			return errors.Join(err, file.Close())
		}
		if err := writer.WriteByte('\n'); err != nil {
			return errors.Join(err, file.Close())
		}
	}
	return errors.Join(writer.Flush(), file.Close())
}
