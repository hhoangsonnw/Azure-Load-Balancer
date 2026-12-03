package runrecord

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// PhaseEvent records a measured boundary or a requested worker signal.
type PhaseEvent struct {
	Event   string    `json:"event"`
	Time    time.Time `json:"time"`
	Service string    `json:"service,omitempty"`
	Signal  string    `json:"signal,omitempty"`
	Error   string    `json:"error,omitempty"`
}

type serviceEvent struct {
	Event    string    `json:"event"`
	Time     time.Time `json:"time"`
	Changed  *bool     `json:"changed"`
	Received *int      `json:"received"`
	Failed   *int      `json:"failed"`
}

type eventLine struct {
	time time.Time
	json json.RawMessage
}

// BuildEvents combines the services' observed timestamps with the host journal.
// Retain the evidence that was available even when the run must be invalidated.
func BuildEvents(dir, journal string, plan FaultPlan) []string {
	var reasons []string
	var events []eventLine
	workerEvents := make(map[string][]serviceEvent)
	var readiness bool
	add := func(stamp time.Time, value any) {
		data, err := json.Marshal(value)
		if err != nil {
			reasons = append(reasons, "encode run event: "+err.Error())
			return
		}
		events = append(events, eventLine{stamp, data})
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
			events = append(events, eventLine{event.Time, bytes.Clone(data)})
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
		want := "workload_fault_activate"
		if request.Event == "fault_cleared" {
			want = "workload_fault_deactivate"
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
	if boundaries["run_start"].IsZero() || boundaries["run_end"].IsZero() {
		reasons = append(reasons, "events.jsonl missing measured phase boundaries")
	}
	slices.SortStableFunc(events, func(a, b eventLine) int { return a.time.Compare(b.time) })
	if err := writeEvents(filepath.Join(dir, "events.jsonl"), events); err != nil {
		reasons = append(reasons, "write events.jsonl: "+err.Error())
	}
	return slices.Compact(reasons)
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
