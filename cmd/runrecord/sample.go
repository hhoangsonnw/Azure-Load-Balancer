package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/runrecord"
)

func sampleCPU(logPath, cpuPath, container, durationText string) error {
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
	if err := waitForMeasure(ctx, logPath); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	measuring, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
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
		if _, err := cpuLog.Write(sample); err != nil {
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
	for ctx.Err() == nil {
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
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return ctx.Err()
}
