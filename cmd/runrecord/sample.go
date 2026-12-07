package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

func sampleCPU(logPath, cpuPath, container, durationText string, workersPath ...string) error {
	duration, err := time.ParseDuration(durationText)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	cpuLog, err := os.OpenFile(cpuPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer cpuLog.Close()

	var sources chan runrecord.WorkerSources
	if len(workersPath) != 0 {
		sources = make(chan runrecord.WorkerSources, 1)
		go func() { sources <- runrecord.FindWorkers(ctx) }()
	}
	if err := waitForMeasure(ctx, logPath); err != nil {
		if sources != nil {
			fmt.Fprintln(os.Stderr, "worker capture: measured phase unavailable:", err)
		}
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	measuring, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	var workersDone chan struct{}
	if sources != nil {
		captureFallback := len(workersPath) >= 3 && workersPath[1] == "halb" && workersPath[2] == "http://proxy:8080"
		workersDone = make(chan struct{})
		go func() {
			defer close(workersDone)
			workerSources := <-sources
			if err := workerSources.Capture(measuring, workersPath[0], captureFallback); err != nil {
				fmt.Fprintln(os.Stderr, "worker capture:", err)
			}
		}()
	}
	err = measureCPU(measuring, cpuLog, container)
	if workersDone != nil {
		if err == nil {
			// The timer, signal, or a stopped k6 container ended sampling.
			cancel()
		}
		<-workersDone
	}
	return err
}

func measureCPU(measuring context.Context, cpuLog *os.File, container string) error {
	times, err := os.OpenFile(cpuLog.Name()+".times", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer times.Close()
	running := func() (bool, error) {
		status, err := exec.CommandContext(measuring, "docker", "inspect", "--format", "{{.State.Running}}", container).Output()
		if err != nil {
			return false, fmt.Errorf("inspect k6 for CPU sampling: %w", err)
		}
		return strings.TrimSpace(string(status)) == "true", nil
	}
	for active, err := running(); ; active, err = running() {
		if measuring.Err() != nil {
			break
		}
		if err != nil || !active {
			return err
		}
		sample, err := exec.CommandContext(measuring, "docker", "stats", "--no-stream", "--format", "{{.CPUPerc}}", container).Output()
		stamp := time.Now().UTC()
		if measuring.Err() != nil {
			break
		}
		if err != nil {
			return fmt.Errorf("read k6 CPU stats: %w", err)
		}
		active, err = running()
		if measuring.Err() != nil {
			break
		}
		if err != nil || !active {
			return err
		}
		value, percent := strings.CutSuffix(strings.TrimSpace(string(sample)), "%")
		number, err := strconv.ParseFloat(value, 64)
		if !percent || err != nil || !(number >= 0) || math.IsInf(number, 0) {
			return fmt.Errorf("invalid k6 CPU sample %q", sample)
		}
		if _, err := fmt.Fprintln(cpuLog, value+"%"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(times, stamp.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return nil
}

func waitForMeasure(ctx context.Context, path string) error {
	// Poll the log so the sampler also works with Compose's redirected output.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var file *os.File
	for file == nil {
		var err error
		file, err = os.Open(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if file == nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	var line []byte
	for {
		part, err := reader.ReadBytes('\n')
		line = append(line, part...)
		if err == nil {
			if strings.TrimSpace(string(line)) == runrecord.MeasureStart {
				return nil
			}
			line = line[:0]
			continue
		}
		if !errors.Is(err, io.EOF) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			// Check again for a marker written while the process was exiting.
		case <-ticker.C:
		}
	}
}
