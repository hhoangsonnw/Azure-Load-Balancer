package runrecord

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	MeasureStart  = "measure_start"
	unavailable   = "unavailable"
	notApplicable = "not_applicable"
)

type container struct {
	Name, Status string
	CPUSet       string `json:"cpuset_cpus"`
	NanoCPUs     int64  `json:"nano_cpus"`
	CPUQuota     int64  `json:"cpu_quota"`
	CPUPeriod    int64  `json:"cpu_period"`
}

type environment struct {
	Name, Scenario string
	StartedAt      string `json:"started_at"`
	EndedAt        string `json:"ended_at"`
	GitCommit      string `json:"git_commit"`
	ConfigHash     string `json:"config_hash"`
	K6ExitCode     int    `json:"k6_exit_code"`
	Containers     []container
	Load           struct {
		Policy string
		Seed   json.RawMessage
		Rate   json.Number `json:"rate_per_s"`
		Target string
		Faults string
	}
}

type checks struct {
	Samples      int            `json:"generator_cpu_samples"`
	Mean         any            `json:"generator_cpu_mean_pct"`
	Peak         any            `json:"generator_cpu_peak_pct"`
	Limit        any            `json:"generator_cpu_limit_pct"`
	Dropped      any            `json:"dropped_share"`
	FallbackRate any            `json:"fallback_rate"`
	FallbackFlag bool           `json:"fallback_flag"`
	ClassLatency map[string]any `json:"class_latency"`
	WorkerCPU    map[string]any `json:"worker_cpu_cores"`
	Valid        bool           `json:"run_valid"`
	Reasons      []string       `json:"invalid_reasons"`
}

type recordedChecks struct {
	FallbackRate any      `json:"fallback_rate"`
	Valid        *bool    `json:"run_valid"`
	Reasons      []string `json:"invalid_reasons"`
}

// Rebuild appends a CSV row for an existing run directory without modifying dir.
func Rebuild(dir, csvPath string) (bool, error) {
	env, err := readJSON[environment](filepath.Join(dir, "env.json"))
	if err != nil {
		return false, fmt.Errorf("read env.json: %w", err)
	}
	recorded, err := readJSON[recordedChecks](filepath.Join(dir, "checks.json"))
	if err != nil {
		return false, fmt.Errorf("read checks.json: %w", err)
	}
	if recorded.Valid == nil {
		return false, errors.New("checks.json missing run_valid")
	}
	fallbackRate, err := formatRecordedFallbackRate(recorded.FallbackRate)
	if err != nil {
		return false, err
	}
	reason := notApplicable
	if !*recorded.Valid {
		if len(recorded.Reasons) == 0 {
			return false, errors.New("checks.json invalid run missing invalid_reasons")
		}
		reason = strings.Join(recorded.Reasons, "; ")
	}
	needsSummary := *recorded.Valid || !slices.Contains(recorded.Reasons, "k6 summary missing or unreadable")
	summary, summaryErr := readJSON[struct {
		Metrics metrics
	}](filepath.Join(dir, "summary.json"))
	if summaryErr != nil && needsSummary {
		return false, fmt.Errorf("read summary.json: %w", summaryErr)
	}
	needsMeasured := *recorded.Valid || !slices.Contains(recorded.Reasons, "measured phase never started")
	measured, readable := readK6Log(filepath.Join(dir, "k6.log"))
	if !measured && needsMeasured {
		if !readable {
			return false, errors.New("read k6.log: missing, empty, or unreadable")
		}
		return false, errors.New("k6.log missing measured phase marker")
	}
	row, _ := evaluate(env, summary.Metrics, summaryErr, nil, "", measured, nil)
	if *recorded.Valid {
		cols := []struct {
			idx  int
			name string
		}{
			{9, "attempts"},
			{10, "successes"},
			{11, "dropped"},
			{12, "p50_ms"},
			{13, "p95_ms"},
			{14, "p99_ms"},
		}
		var missingCols []string
		for _, col := range cols {
			if row[col.idx] == unavailable {
				missingCols = append(missingCols, col.name)
			}
		}
		if len(missingCols) > 0 {
			return false, fmt.Errorf("valid run has unavailable metrics: %s", strings.Join(missingCols, ", "))
		}
	}
	detectionS := notApplicable
	if len(KilledServices(env.Load.Faults)) > 0 {
		detectionS = readDetectionS(filepath.Join(dir, "events.jsonl"))
	}
	row[16] = fallbackRate
	row[18] = detectionS
	row[21] = strconv.FormatBool(*recorded.Valid)
	row[22] = reason
	return *recorded.Valid, Append(csvPath, row)
}

func formatRecordedFallbackRate(raw any) (string, error) {
	switch v := raw.(type) {
	case string:
		if v == "" {
			return "", errors.New("checks.json empty fallback_rate")
		}
		return v, nil
	case json.Number:
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			return "", fmt.Errorf("checks.json invalid fallback_rate %q", v.String())
		}
		return strconv.FormatFloat(f, 'f', -1, 64), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return "", fmt.Errorf("checks.json invalid fallback_rate %v", v)
		}
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	default:
		return "", errors.New("checks.json missing or invalid fallback_rate")
	}
}

func Write(dir, csvPath, signal string, captureFailed, samplingFailed bool, eventFailures ...string) (bool, error) {
	env, err := readJSON[environment](filepath.Join(dir, "env.json"))
	if err != nil {
		return false, fmt.Errorf("read env.json: %w", err)
	}
	samples, err := readSamples(filepath.Join(dir, "k6_cpu.log"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("read k6_cpu.log: %w", err)
	}
	summary, summaryErr := readJSON[struct {
		Metrics metrics
	}](filepath.Join(dir, "summary.json"))
	failures := eventFailures
	if captureFailed {
		failures = append(failures, "run capture failed")
	}
	if samplingFailed {
		failures = append(failures, "CPU sampling failed")
	}
	measured, readable := readK6Log(filepath.Join(dir, "k6.log"))
	if env.EndedAt != "" && measured {
		if err := checkSampleTimes(dir, len(samples)); err != nil {
			failures = append(failures, err.Error())
		}
	}
	if !readable {
		failures = append(failures, "k6.log missing, empty, or unreadable")
	}
	if info, err := os.Stat(filepath.Join(dir, "services.log")); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		failures = append(failures, "services.log missing or empty")
	}
	var fallback []fallbackCapture
	if env.Load.Policy == "halb" && env.Load.Target == "http://proxy:8080" {
		capture, err := readJSON[fallbackCapture](filepath.Join(dir, "fallback.json"))
		if err != nil {
			capture.Error = err.Error()
		}
		fallback = append(fallback, capture)
	}
	workers, _ := readJSON[map[string]workerResult](filepath.Join(dir, "workers.json"))
	// Capture is complete. The sleep window extends through preparation of the record.
	if env.EndedAt != "" {
		if err := checkSleep(env.StartedAt, env.EndedAt); err != nil {
			failures = append(failures, err.Error())
		}
	}
	detectionS := notApplicable
	killed := KilledServices(env.Load.Faults)
	if len(killed) > 0 {
		detectionS = readDetectionS(filepath.Join(dir, "events.jsonl"))
		if detectionS == unavailable {
			hasDetReason := false
			for _, f := range failures {
				if strings.Contains(f, "detection_s") {
					hasDetReason = true
					break
				}
			}
			if !hasDetReason {
				failures = append(failures, "missing detection_s telemetry")
			}
		}
	}
	row, result := evaluate(env, summary.Metrics, summaryErr, samples, signal, measured, failures, fallback...)
	row[18] = detectionS
	result.WorkerCPU = make(map[string]any, len(workerNames))
	for _, name := range workerNames {
		value := workers[name].CPUCores
		if value == nil {
			value = unavailable
		}
		result.WorkerCPU[name] = value
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return false, err
	}
	file, err := os.OpenFile(filepath.Join(dir, "checks.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return false, err
	}
	_, writeErr := file.Write(append(data, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return false, err
	}
	return result.Valid, Append(csvPath, row)
}

type metrics map[string]map[string]json.RawMessage

func readK6Log(path string) (measured, readable bool) {
	file, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		readable = true
		if strings.TrimSpace(lines.Text()) == MeasureStart {
			return true, true
		}
	}
	return false, readable && lines.Err() == nil
}

func evaluate(env environment, summary metrics, summaryErr error, samples []float64, signal string, measured bool, failures []string, fallbackCaptures ...fallbackCapture) ([]string, checks) {
	result := checks{
		Samples: len(samples), Mean: unavailable, Peak: unavailable, Limit: unavailable, Dropped: unavailable,
		FallbackRate: notApplicable,
		Reasons:      []string{},
	}
	cpuLimits, k6CPUs, labFailures := labSettings(env)
	if k6CPUs > 0 {
		result.Limit = 80 * k6CPUs
	}
	if len(samples) == 0 {
		result.Reasons = append(result.Reasons, "generator CPU unavailable: no samples")
	} else {
		var mean, peak float64
		for i, sample := range samples {
			mean += (sample - mean) / float64(i+1)
			peak = max(peak, sample)
		}
		result.Mean, result.Peak = mean, peak
		if k6CPUs > 0 && peak > float64(80*k6CPUs) {
			result.Reasons = append(result.Reasons, fmt.Sprintf("generator CPU peak %g%% exceeds %d%%", peak, 80*k6CPUs))
		}
	}

	missing := []string{}
	number := func(metric, stat string, count bool) string {
		if summaryErr != nil || !measured {
			return unavailable
		}
		value := string(summary[metric][stat])
		if count {
			if _, err := strconv.ParseUint(value, 10, 64); err == nil {
				return value
			}
		} else if n, err := strconv.ParseFloat(value, 64); err == nil && n >= 0 && !math.IsInf(n, 0) {
			return value
		}
		missing = append(missing, metric+"."+stat)
		return unavailable
	}
	attempts := number("http_reqs{scenario:measure}", "count", true)
	successes := number("measured_successful_requests", "count", true)
	dropped := number("dropped_iterations{scenario:measure}", "count", true)
	p50, p95, p99 := unavailable, unavailable, unavailable
	if successes != "0" {
		p50 = number("measured_success_duration", "p(50)", false)
		p95 = number("measured_success_duration", "p(95)", false)
		p99 = number("measured_success_duration", "p(99)", false)
	}
	result.ClassLatency = make(map[string]any, 3)
	for _, class := range []string{"light", "cpu", "io"} {
		result.ClassLatency[class] = unavailable
		suffix := "{class:" + class + "}"
		countMetric := "measured_successful_requests" + suffix
		if !measured || env.EndedAt == "" && summary[countMetric]["count"] == nil {
			continue
		}
		count := number(countMetric, "count", true)
		if count == "0" || count == unavailable {
			continue
		}
		duration := "measured_success_duration" + suffix
		stats := map[string]json.Number{"count": json.Number(count)}
		for _, stat := range []struct{ field, metric string }{
			{"mean_ms", "avg"}, {"p50_ms", "p(50)"}, {"p95_ms", "p(95)"}, {"p99_ms", "p(99)"},
		} {
			if value := number(duration, stat.metric, false); value != unavailable {
				stats[stat.field] = json.Number(value)
			}
		}
		if len(stats) == 5 {
			result.ClassLatency[class] = stats
		}
	}
	a, attemptErr := strconv.ParseUint(attempts, 10, 64)
	d, dropErr := strconv.ParseUint(dropped, 10, 64)
	if attemptErr == nil && dropErr == nil && (a != 0 || d != 0) {
		result.Dropped = float64(d) / (float64(a) + float64(d))
		// d/(a+d) > 1/100 iff d > floor(a/99).
		if d > a/99 {
			result.Reasons = append(result.Reasons, fmt.Sprintf("dropped share exceeds 1%% (%d dropped, %d attempts)", d, a))
		}
	}
	if env.K6ExitCode != 0 {
		result.Reasons = append(result.Reasons, fmt.Sprintf("k6 exit code %d", env.K6ExitCode))
	}
	if len(labFailures) != 0 {
		result.Reasons = append(result.Reasons, "lab check failed: "+strings.Join(labFailures, ", "))
	}
	if summaryErr != nil {
		result.Reasons = append(result.Reasons, "k6 summary missing or unreadable")
	} else if len(missing) != 0 {
		result.Reasons = append(result.Reasons, "k6 summary missing metrics: "+strings.Join(missing, ", "))
	}
	if strings.HasSuffix(env.GitCommit, "-dirty") {
		result.Reasons = append(result.Reasons, "uncommitted changes in run inputs")
	}
	if signal != "" {
		result.Reasons = append(result.Reasons, "interrupted by "+signal)
	}
	if !measured {
		result.Reasons = append(result.Reasons, "measured phase never started")
	}
	result.Reasons = append(result.Reasons, failures...)

	fallbackRate := notApplicable
	if env.Load.Policy == "halb" && env.Load.Target == "http://proxy:8080" {
		fallbackRate = unavailable
		if len(fallbackCaptures) == 0 {
			result.Reasons = append(result.Reasons, "missing fallback telemetry: no measured-phase snapshots")
		} else {
			capture := fallbackCaptures[0]
			switch {
			case capture.Error != "":
				result.Reasons = append(result.Reasons, "missing fallback telemetry: "+capture.Error)
			case capture.End.Decisions < capture.Start.Decisions:
				result.Reasons = append(result.Reasons, "missing fallback telemetry: routing decisions counter went down")
			case capture.End.Fallbacks < capture.Start.Fallbacks:
				result.Reasons = append(result.Reasons, "missing fallback telemetry: fallback counter went down")
			default:
				decisions := capture.End.Decisions - capture.Start.Decisions
				fallbacks := capture.End.Fallbacks - capture.Start.Fallbacks
				if decisions == 0 {
					result.Reasons = append(result.Reasons, "missing fallback telemetry: zero routing decisions")
				} else if fallbacks > decisions {
					result.Reasons = append(result.Reasons, "missing fallback telemetry: fallbacks exceed routing decisions")
				} else {
					share := float64(fallbacks) / float64(decisions)
					fallbackRate = strconv.FormatFloat(share, 'f', -1, 64)
					result.FallbackRate = share
					result.FallbackFlag = fallbacks > decisions/20
				}
			}
		}
	}
	result.Valid = len(result.Reasons) == 0
	reason := notApplicable
	if !result.Valid {
		reason = strings.Join(result.Reasons, "; ")
	}
	seed := string(env.Load.Seed)
	if len(seed) != 0 && seed[0] == '"' {
		_ = json.Unmarshal(env.Load.Seed, &seed)
	}
	row := []string{env.Name, env.StartedAt, "local", env.Scenario, seed, env.Load.Policy, notApplicable,
		cpuLimits, env.Load.Rate.String(), attempts, successes, dropped, p50, p95, p99,
		unavailable, fallbackRate, notApplicable, notApplicable, notApplicable, notApplicable,
		strconv.FormatBool(result.Valid), reason, env.GitCommit, env.ConfigHash}
	return row, result
}

func readDetectionS(eventsPath string) string {
	val := unavailable
	_ = scanLines(eventsPath, func(line []byte) error {
		var ev struct {
			Event      string `json:"event"`
			DetectionS any    `json:"detection_s"`
		}
		if err := json.Unmarshal(line, &ev); err != nil || ev.Event != "detection_summary" {
			return nil
		}
		if num, ok := ev.DetectionS.(float64); ok && num >= 0 && !math.IsInf(num, 0) {
			val = strconv.FormatFloat(num, 'f', -1, 64)
		}
		return nil
	})
	return val
}

func labSettings(env environment) (string, uint64, []string) {
	killed := KilledServices(env.Load.Faults)
	byName := make(map[string]container)
	for _, c := range env.Containers {
		byName[c.Name] = c
	}
	var limits, failures []string
	var k6CPUs uint64
	for _, service := range []string{"proxy", "worker1", "worker2", "worker3", "k6"} {
		name := service
		if service == "k6" {
			name = "cloudadapt-k6-" + env.Name
		}
		c, ok := byName[name]
		if !ok && service != "k6" {
			// Compose's default name includes the project and replica number.
			c, ok = byName["cloudadapt-"+service+"-1"]
			if !ok {
				c, ok = byName["cloudadapt_"+service+"_1"]
			}
		}
		if !ok {
			failures = append(failures, service+" has no inspectable container")
			continue
		}
		if service != "k6" {
			if killed[service] {
				if c.Status != "exited" {
					failures = append(failures, service+" is "+c.Status)
				}
			} else if c.Status != "running" {
				failures = append(failures, service+" is "+c.Status)
			}
		}
		part := service + "=cpuset:" + c.CPUSet
		if c.NanoCPUs > 0 {
			n := fmt.Sprintf("%d.%09d", c.NanoCPUs/1e9, c.NanoCPUs%1e9)
			part += ",cpus:" + strings.TrimRight(strings.TrimRight(n, "0"), ".")
		}
		if c.CPUQuota > 0 {
			part += fmt.Sprintf(",quota:%d/%d", c.CPUQuota, c.CPUPeriod)
		}
		limits = append(limits, part)
		count := cpuCount(c.CPUSet)
		if count == 0 {
			failures = append(failures, fmt.Sprintf("%s has invalid cpuset %q", service, c.CPUSet))
		}
		if service == "k6" {
			k6CPUs = count
		}
	}
	if len(limits) != 5 {
		return unavailable, k6CPUs, failures
	}
	return strings.Join(limits, ";"), k6CPUs, failures
}

func cpuCount(cpuset string) uint64 {
	type interval struct{ low, high uint64 }
	var ranges []interval
	for _, part := range strings.Split(cpuset, ",") {
		start, end, hasRange := strings.Cut(part, "-")
		if !hasRange {
			end = start
		}
		low, errLow := strconv.ParseUint(start, 10, 32)
		high, errHigh := strconv.ParseUint(end, 10, 32)
		if errLow != nil || errHigh != nil || low > high {
			return 0
		}
		ranges = append(ranges, interval{low, high})
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].low < ranges[j].low })
	var count, next uint64
	for _, r := range ranges {
		if low := max(next, r.low); low <= r.high {
			count += r.high - low + 1
			next = r.high + 1
		}
	}
	return count
}

func readSamples(path string) ([]float64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var samples []float64
	reader := bufio.NewScanner(file)
	for reader.Scan() {
		text, ok := strings.CutSuffix(strings.TrimSpace(reader.Text()), "%")
		if value, err := strconv.ParseFloat(text, 64); ok && err == nil && value >= 0 && !math.IsInf(value, 0) {
			samples = append(samples, value)
		}
	}
	return samples, reader.Err()
}
