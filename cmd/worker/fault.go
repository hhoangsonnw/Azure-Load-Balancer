package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"
)

type faultConfig struct {
	DelayMS    int
	ErrorCount int
}

func decodeFault(data json.RawMessage) (faultConfig, error) {
	if data == nil {
		return faultConfig{}, nil
	}
	var fields struct {
		Profile    string          `json:"profile"`
		DelayMS    json.RawMessage `json:"delay_ms"`
		ErrorCount json.RawMessage `json:"error_count"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return faultConfig{}, err
	}
	var cfg faultConfig
	switch fields.Profile {
	case "error":
		if fields.DelayMS != nil {
			return cfg, errors.New("error profile does not accept delay_ms")
		}
		if fields.ErrorCount != nil &&
			(json.Unmarshal(fields.ErrorCount, &cfg.ErrorCount) != nil || cfg.ErrorCount < 1 || cfg.ErrorCount > 1000) {
			return cfg, errors.New("error_count must be an integer from 1 to 1000")
		}
	case "slowdown":
		if fields.ErrorCount != nil {
			return cfg, errors.New("slowdown profile does not accept error_count")
		}
		if json.Unmarshal(fields.DelayMS, &cfg.DelayMS) != nil || cfg.DelayMS < 1 || cfg.DelayMS > 5000 {
			return cfg, errors.New("delay_ms must be an integer from 1 to 5000")
		}
	default:
		return cfg, errors.New("profile must be error or slowdown")
	}
	return cfg, nil
}

type faultEvent struct {
	Time     time.Time `json:"time"`
	Event    string    `json:"event"`
	Changed  *bool     `json:"changed,omitempty"`
	Received *int      `json:"received,omitempty"`
	Failed   *int      `json:"failed,omitempty"`
}

type workloadFault struct {
	config   faultConfig
	log      *log.Logger
	mu       sync.Mutex
	active   bool
	received int
	failed   int
}

func (f *workloadFault) set(active bool, receivedAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	changed := f.active != active
	event := faultEvent{Time: receivedAt.UTC(), Changed: &changed}
	if active {
		event.Event = "workload_fault_activate"
		if changed {
			f.received, f.failed = 0, 0
		}
	} else {
		event.Event = "workload_fault_deactivate"
		var received, failed int
		if changed {
			received, failed = f.received, f.failed
		}
		event.Received, event.Failed = &received, &failed
	}
	f.active = active
	f.emit(event)
}

// arrive takes a snapshot of the fault before the handler starts work.
func (f *workloadFault) arrive() (delay time.Duration, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.active {
		return 0, false
	}
	f.received++
	if f.config.DelayMS != 0 {
		return time.Duration(f.config.DelayMS) * time.Millisecond, false
	}
	if f.config.ErrorCount != 0 && f.failed >= f.config.ErrorCount {
		return 0, false
	}
	f.failed++
	if f.failed == f.config.ErrorCount {
		f.emit(faultEvent{Time: time.Now().UTC(), Event: "workload_fault_burst_used_up"})
	}
	return 0, true
}

func (f *workloadFault) emit(event faultEvent) {
	line, _ := json.Marshal(event)
	f.log.Print(string(line))
}
