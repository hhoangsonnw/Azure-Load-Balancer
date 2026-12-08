package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func TestPassiveEventsReadiness(t *testing.T) {
	for _, path := range []string{"../../config/proxy.compose.json", "../../config/proxy.passive-sample.json"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, err := parseConfig([]string{"-config", path})
				if err != nil {
					t.Fatal(err)
				}
				cfg.Backends = cfg.Backends[:1]
				backend := cfg.Backends[0]
				reg := router.NewRegistry(cfg.Backends)
				var failing atomic.Bool
				checker := health.NewChecker(cfg.Backends, reg, slowStartProbeTransport(func(*http.Request) (*http.Response, error) {
					status := http.StatusOK
					if failing.Load() {
						status = http.StatusServiceUnavailable
					}
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				}))
				started := time.Now()
				var logs bytes.Buffer
				cfg.events = logPassiveEvents(log.New(&logs, "", 0), started)
				newProxyHandler(cfg, reg, checker, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go checker.Run(ctx)
				synctest.Sleep(32 * time.Second) // Initial join plus transition to Healthy.
				failing.Store(true)
				synctest.Sleep(6 * time.Second)
				failing.Store(false)
				synctest.Sleep(6 * time.Second)
				synctest.Wait()
				line := bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n"))
				if len(line) != 3 {
					t.Fatalf("want join, unready, rejoin, got %s", logs.Bytes())
				}
				for i, want := range []bool{true, false, true} {
					var event struct {
						Event, Backend, Cause, Outcome string
						Time                           time.Time
						Since                          int64 `json:"since_start_ms"`
						Ready                          *bool `json:"ready"`
						Generation                     *uint64
						Seq                            uint64
					}
					wantCause := "probe_success"
					if !want {
						wantCause = "probe_failure"
					}
					if err := json.Unmarshal(line[i], &event); err != nil || event.Event != "readiness_changed" ||
						event.Backend != backend.Name || event.Cause != wantCause || event.Ready == nil || *event.Ready != want ||
						event.Time.Location() != time.UTC || event.Since != event.Time.Sub(started).Milliseconds() ||
						event.Generation != nil || event.Outcome != "" || event.Seq != uint64(i+1) {
						t.Errorf("invalid readiness event %s (%v)", line[i], err)
					}
				}
			})
		})
	}
}

func TestPassiveEventsLogsConcurrent(t *testing.T) {
	var logs bytes.Buffer
	started := time.Now()
	var logMu sync.Mutex
	sink := proxyLogWriter{&logs, &logMu}
	events := logPassiveEvents(log.New(sink, "", 0), started)
	assignments := slog.New(slog.NewJSONHandler(sink, nil))
	var wg sync.WaitGroup
	const lines = 64
	for range lines {
		wg.Go(func() {
			events(router.PassiveEvent{
				Kind: router.PassiveProbeResult, Time: time.Now().UTC(), Cause: "no_upstream_contact",
				Outcome: router.Outcome{Backend: &router.Backend{Name: "worker"}}, Generation: new(uint64),
			})
		})
		wg.Go(func() { assignments.Info("assigned", "backend", "worker") })
	}
	wg.Wait()
	var eventsSeen, assignmentsSeen int
	for line := range bytes.SplitSeq(bytes.TrimSuffix(logs.Bytes(), []byte("\n")), []byte("\n")) {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(line, &fields); err != nil || string(fields["backend"]) != `"worker"` {
			t.Fatalf("malformed line %s (%v)", line, err)
		}
		switch {
		case string(fields["event"]) == `"probe_result"`:
			if !bytes.HasPrefix(line, []byte(`{"event":`)) {
				t.Errorf("probe result must start with the lab helper's event prefix: %q", line)
			}
			if string(fields["outcome"]) != `"rejected"` || string(fields["generation"]) != "0" || fields["since_start_ms"] == nil {
				t.Errorf("incomplete probe result: %s", line)
			}
			eventsSeen++
		case string(fields["msg"]) == `"assigned"`:
			assignmentsSeen++
		default:
			t.Errorf("unexpected line: %s", line)
		}
	}
	if eventsSeen != lines || assignmentsSeen != lines {
		t.Errorf("%d events, %d assignments, want %d each", eventsSeen, assignmentsSeen, lines)
	}
}
