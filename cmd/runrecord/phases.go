package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

func capturePhases(planPath, k6Log, journal, readyFile string) error {
	signaled, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(signaled)
	defer cancel()
	var pilot int
	if value := os.Getenv("CLOUDADAPT_PILOT_PID"); value != "" {
		pid, err := strconv.Atoi(value)
		if err != nil || pid <= 1 {
			return errors.New("invalid pilot PID for fault capture")
		}
		pilot = pid
	}
	pilotGone := func() bool {
		if pilot == 0 || syscall.Getppid() == pilot {
			return false
		}
		cancel()
		return true
	}
	if pilot != 0 {
		// runrecord exec replaces the background subshell, leaving the pilot as our parent.
		go func() {
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for !pilotGone() {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		}()
	}
	plan, err := runrecord.LoadFaultPlan(planPath)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(journal, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	var sources runrecord.WorkerSources
	if len(plan.Windows) != 0 {
		sources = runrecord.FindWorkers(ctx)
	}
	err = runPhasesWithKill(ctx, plan, k6Log, file, pilotGone,
		func() error { return os.WriteFile(readyFile, nil, 0o644) },
		sources.SignalWorker,
		sources.KillWorker)
	return errors.Join(err, file.Close())
}

func runPhases(ctx context.Context, plan runrecord.FaultPlan, k6Log string, journal io.Writer,
	pilotGone func() bool, markReady func() error, signalWorker func(service, signal string) error) error {
	return runPhasesWithKill(ctx, plan, k6Log, journal, pilotGone, markReady, signalWorker, nil)
}

func runPhasesWithKill(ctx context.Context, plan runrecord.FaultPlan, k6Log string, journal io.Writer,
	pilotGone func() bool, markReady func() error, signalWorker func(service, signal string) error,
	killWorker func(service string) (time.Time, error)) (err error) {
	var started, ended time.Time
	active := make(map[string]time.Duration)
	encoder := json.NewEncoder(journal)
	record := func(event runrecord.PhaseEvent) {
		err = errors.Join(err, encoder.Encode(event))
	}
	send := func(service string, on bool, at time.Time) bool {
		event := runrecord.PhaseEvent{Event: "fault_cleared", Time: at.UTC(), Service: service, Signal: "VTALRM"}
		if on {
			event.Event, event.Signal = "fault_injected", "ALRM"
		}
		signalErr := signalWorker(service, event.Signal)
		event.SentTime = time.Now().UTC()
		if signalErr != nil {
			event.Error = signalErr.Error()
			fmt.Fprintf(os.Stderr, "%s %s: %v\n", service, event.Signal, signalErr)
		}
		record(event)
		return signalErr == nil
	}
	defer func() {
		// Signals use a live context even during cancellation of the schedule.
		if !started.IsZero() {
			ended = minTime(time.Now(), started.Add(plan.Duration))
			record(runrecord.PhaseEvent{Event: "run_end", Time: ended.UTC()})
		}
		for _, window := range plan.Windows {
			off, ok := active[window.Service]
			if !ok {
				continue
			}
			requested := ended
			switch {
			case started.IsZero():
				requested = time.Now()
			case off < plan.Duration:
				requested = started.Add(off)
			}
			if !send(window.Service, false, requested) {
				send(window.Service, false, requested)
			}
			delete(active, window.Service)
		}
	}()

	type action struct {
		runrecord.FaultWindow
		offset time.Duration
		on     bool
	}
	var actions []action
	for _, window := range plan.Windows {
		if ctx.Err() != nil || pilotGone() {
			return err
		}
		if window.Kill {
			actions = append(actions, action{window, window.On, true})
			continue
		}
		if window.BeforeLoad {
			active[window.Service] = window.Off
			send(window.Service, true, time.Now())
		} else {
			actions = append(actions, action{window, window.On, true})
		}
		if window.Off < plan.Duration {
			actions = append(actions, action{window, window.Off, false})
		}
	}
	slices.SortStableFunc(actions, func(a, b action) int {
		// A deactivation precedes a new activation at an adjacent boundary.
		if a.offset == b.offset && a.on != b.on {
			if a.on {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.offset, b.offset)
	})
	if markErr := markReady(); markErr != nil {
		return errors.Join(err, markErr)
	}
	if waitErr := waitForMeasure(ctx, k6Log); waitErr != nil {
		if ctx.Err() == nil {
			return errors.Join(err, waitErr)
		}
		return err
	}
	if pilotGone() {
		return err
	}
	started = time.Now()
	record(runrecord.PhaseEvent{Event: "run_start", Time: started.UTC()})
	deadline := started.Add(plan.Duration)
	for _, action := range actions {
		at := started.Add(action.offset)
		if !waitUntil(ctx, at) || pilotGone() || !time.Now().Before(deadline) {
			break
		}
		if action.Kill {
			var origin time.Time
			var killErr error
			if killWorker == nil {
				killErr = errors.New("worker kill handler unavailable")
			} else {
				origin, killErr = killWorker(action.Service)
			}
			ev := runrecord.PhaseEvent{
				Event:      "worker_killed",
				Time:       at.UTC(),
				SentTime:   time.Now().UTC(),
				OriginTime: origin,
				Service:    action.Service,
				Signal:     "KILL",
			}
			if killErr != nil {
				ev.Error = killErr.Error()
				fmt.Fprintf(os.Stderr, "%s KILL: %v\n", action.Service, killErr)
			}
			record(ev)
			continue
		}
		if action.on {
			active[action.Service] = action.Off
			send(action.Service, true, at)
		} else if send(action.Service, false, at) {
			delete(active, action.Service)
		}
	}
	waitUntil(ctx, deadline)
	return err
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func waitUntil(ctx context.Context, at time.Time) bool {
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
