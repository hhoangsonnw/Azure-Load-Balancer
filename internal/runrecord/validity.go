package runrecord

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func checkSleep(startedAt, endedAt string) error {
	start, startErr := time.Parse(time.RFC3339, startedAt)
	end, endErr := time.Parse(time.RFC3339, endedAt)
	if startErr != nil || endErr != nil || end.Before(start) {
		return fmt.Errorf("sleep check unavailable: invalid run boundaries")
	}
	log, err := exec.Command("pmset", "-g", "log").Output()
	if err != nil {
		return fmt.Errorf("sleep check unavailable: could not read pmset -g log: %w", err)
	}
	return checkSleepLog(bytes.NewReader(log), start, end)
}

func checkSleepLog(log io.Reader, start, end time.Time) error {
	lines := bufio.NewScanner(log)
	var sawRecord bool
	for lines.Scan() {
		line := lines.Text()
		// The other lines in pmset output are headings and multiline event details.
		if line == "" || (line[0] < '0' || line[0] > '9') && !strings.Contains(line, "Entering Sleep state") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return fmt.Errorf("sleep check unavailable: malformed pmset record")
		}
		stamp, err := time.Parse("2006-01-02 15:04:05 -0700", strings.Join(fields[:3], " "))
		if err != nil {
			return fmt.Errorf("sleep check unavailable: malformed pmset timestamp: %w", err)
		}
		sawRecord = true
		if fields[3] == "Sleep" && !stamp.Before(start) && !stamp.After(end) {
			return fmt.Errorf("system entered sleep at %s", stamp.UTC().Format(time.RFC3339))
		}
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("sleep check unavailable: read pmset record: %w", err)
	}
	if !sawRecord {
		return fmt.Errorf("sleep check unavailable: no dated pmset records")
	}
	return nil
}

func checkSampleTimes(dir string, sampleCount int) error {
	var start, end time.Time
	err := scanLines(filepath.Join(dir, "events.jsonl"), func(line []byte) error {
		var event PhaseEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return err
		}
		switch event.Event {
		case "run_start":
			start = event.Time
		case "run_end":
			end = event.Time
		}
		return nil
	})
	if err != nil || start.IsZero() || end.IsZero() || end.Before(start) {
		return fmt.Errorf("generator CPU gap unavailable: invalid measured phase boundaries")
	}
	var samples []time.Time
	err = scanLines(filepath.Join(dir, "k6_cpu.log.times"), func(line []byte) error {
		stamp, err := time.Parse(time.RFC3339Nano, string(line))
		if err == nil {
			samples = append(samples, stamp)
		}
		return err
	})
	if err != nil || len(samples) != sampleCount {
		return fmt.Errorf("generator CPU gap unavailable: missing or invalid sample timestamps")
	}
	return checkSampleGaps(start, end, samples)
}

func checkSampleGaps(start, end time.Time, samples []time.Time) error {
	previous := start
	var longest time.Duration
	for _, stamp := range samples {
		// The sampler and phase recorder observe the k6 marker independently.
		if stamp.Before(start) || stamp.After(end) {
			continue
		}
		if stamp.Before(previous) {
			return fmt.Errorf("generator CPU gap unavailable: sample timestamps went backwards")
		}
		longest = max(longest, stamp.Sub(previous))
		previous = stamp
	}
	longest = max(longest, end.Sub(previous))
	if longest > 10*time.Second {
		return fmt.Errorf("generator CPU sample gap %s exceeds 10s", longest)
	}
	return nil
}
