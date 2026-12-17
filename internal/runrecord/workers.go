package runrecord

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const workerRequestTimeout = time.Second

var workerNames = [...]string{"worker1", "worker2", "worker3"}

type workerResult struct {
	GOMAXPROCS       any `json:"gomaxprocs"`
	Periods          any `json:"periods"`
	ThrottledPeriods any `json:"throttled_periods"`
	ThrottledTime    any `json:"throttled_time"`
	CPUCores         any `json:"cpu_cores,omitempty"`
}

type throttling struct {
	Periods          *uint64 `json:"periods"`
	ThrottledPeriods *uint64 `json:"throttled_periods"`
	ThrottledTime    *uint64 `json:"throttled_time"`
}

type workerStats struct {
	throttling
	read  time.Time
	usage *uint64
}

type fallbackSnapshot struct {
	Decisions uint64 `json:"decisions"`
	Fallbacks uint64 `json:"fallbacks"`
}

type fallbackCapture struct {
	Start fallbackSnapshot `json:"start"`
	End   fallbackSnapshot `json:"end"`
	Error string           `json:"error,omitempty"`
}

// WorkerSources holds the container IDs resolved before the measured phase.
type WorkerSources struct {
	engine  *http.Client
	metrics *http.Client
	ids     map[string]string
}

func InitWorkers(path string) error {
	results := make(map[string]workerResult, len(workerNames))
	for _, name := range workerNames {
		results[name] = workerResult{
			GOMAXPROCS: unavailable, Periods: unavailable, ThrottledPeriods: unavailable, ThrottledTime: unavailable,
		}
	}
	return writeWorkers(path, results)
}

// SignalWorker addresses the discovered Compose container and lets its
// command finish even when the measured phase is interrupted.
func (s WorkerSources) SignalWorker(service, signal string) error {
	id := s.ids[service]
	if id == "" {
		return fmt.Errorf("no lab container for %s", service)
	}
	ctx, cancel := context.WithTimeout(context.Background(), workerRequestTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, "docker", "kill", "-s", signal, id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// KillWorker kills the Compose container for service and returns the UTC
// timestamp of the Docker Engine `kill` event (ADR-11 §8 origin).
func (s WorkerSources) KillWorker(service string) (time.Time, error) {
	id := s.ids[service]
	if id == "" {
		return time.Time{}, fmt.Errorf("no lab container for %s", service)
	}
	if s.engine == nil {
		return time.Time{}, errors.New("docker engine socket unavailable")
	}
	since := time.Now().UTC().Add(-5 * time.Second).Unix()
	killCtx, killCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer killCancel()
	output, err := exec.CommandContext(killCtx, "docker", "kill", id).CombinedOutput()
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	eventCtx, eventCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer eventCancel()
	until := time.Now().UTC().Add(5 * time.Second).Unix()
	return readKillEventTime(eventCtx, s.engine, "http://docker", id, since, until)
}

func readKillEventTime(ctx context.Context, client *http.Client, baseURL, containerID string, since, until int64) (time.Time, error) {
	filterJSON, err := json.Marshal(map[string][]string{
		"container": {containerID},
		"event":     {"kill"},
	})
	if err != nil {
		return time.Time{}, err
	}
	query := url.Values{
		"since":   {strconv.FormatInt(since, 10)},
		"until":   {strconv.FormatInt(until, 10)},
		"filters": {string(filterJSON)},
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/events?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return time.Time{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("docker events HTTP %s", resp.Status)
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var ev struct {
			Action   string `json:"Action"`
			Status   string `json:"status"`
			TimeNano int64  `json:"timeNano"`
		}
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return time.Time{}, err
		}
		action := ev.Action
		if action == "" {
			action = ev.Status
		}
		if action == "kill" && ev.TimeNano > 0 {
			return time.Unix(0, ev.TimeNano).UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("no kill event found for container %s", containerID)
}

func FindWorkers(ctx context.Context) WorkerSources {
	sources := WorkerSources{metrics: &http.Client{Timeout: workerRequestTimeout}}
	host := os.Getenv("DOCKER_HOST")
	if host == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		ctx, cancel := context.WithTimeout(ctx, workerRequestTimeout)
		defer cancel()
		command := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		command.WaitDelay = workerRequestTimeout
		output, err := command.Output()
		if err != nil {
			fmt.Fprintln(os.Stderr, "worker capture: resolve Docker socket:", err)
			return sources
		}
		host = strings.TrimSpace(string(output))
	}
	socket, unix := strings.CutPrefix(host, "unix://")
	if !unix || socket == "" {
		fmt.Fprintln(os.Stderr, "worker capture: Docker requires a local Unix socket")
		return sources
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	sources.engine = &http.Client{Transport: transport, Timeout: workerRequestTimeout}
	query := url.Values{"filters": {`{"label":["com.docker.compose.project=cloudadapt"]}`}}
	var containers []struct {
		ID     string
		Labels map[string]string
	}
	err := readCapture(ctx, sources.engine, "http://docker/containers/json?"+query.Encode(), func(body io.Reader) error {
		return json.NewDecoder(body).Decode(&containers)
	})
	if err != nil {
		transport.CloseIdleConnections()
		fmt.Fprintln(os.Stderr, "worker capture: find Compose containers:", err)
		return sources
	}
	sources.ids = make(map[string]string)
	for _, container := range containers {
		if !strings.EqualFold(container.Labels["com.docker.compose.oneoff"], "true") {
			sources.ids[container.Labels["com.docker.compose.service"]] = container.ID
		}
	}
	return sources
}

// Capture starts a baseline for each worker and takes the second snapshot when
// measuring ends. Each request has its own timeout so the end snapshot can run
// after the measurement context expires.
func (sources WorkerSources) Capture(measuring context.Context, path string, captureFallback ...bool) error {
	if sources.engine != nil {
		defer sources.engine.CloseIdleConnections()
	}
	var results [len(workerNames)]workerResult
	var fallback fallbackCapture
	if len(captureFallback) != 0 && captureFallback[0] {
		start, err := sources.fallbackMetrics(measuring)
		if err != nil {
			fallback.Error = "start: " + err.Error()
		} else {
			fallback.Start = start
		}
	}
	var fallbackEnd chan struct {
		snapshot fallbackSnapshot
		err      error
	}
	if len(captureFallback) != 0 && captureFallback[0] {
		fallbackEnd = make(chan struct {
			snapshot fallbackSnapshot
			err      error
		}, 1)
		go func() {
			<-measuring.Done()
			snapshot, err := sources.fallbackMetrics(context.Background())
			fallbackEnd <- struct {
				snapshot fallbackSnapshot
				err      error
			}{snapshot, err}
		}()
	}
	var pending sync.WaitGroup
	for i, name := range workerNames {
		pending.Go(func() {
			start := make(chan workerStats, 1)
			go func() { start <- sources.stats(measuring, name, "start") }()
			<-measuring.Done()
			var before workerStats
			select {
			case before = <-start:
			default:
				// The baseline must be ready before an end sample can be compared.
				fmt.Fprintf(os.Stderr, "worker capture: %s baseline did not finish before measurement ended\n", name)
				defer func() { <-start }()
			}
			gomaxprocs := make(chan any, 1)
			go func() { gomaxprocs <- sources.gomaxprocs(i) }()
			after := sources.stats(context.Background(), name, "end")
			results[i] = workerResult{
				GOMAXPROCS:       <-gomaxprocs,
				Periods:          workerDelta(name, "periods", before.Periods, after.Periods),
				ThrottledPeriods: workerDelta(name, "throttled_periods", before.ThrottledPeriods, after.ThrottledPeriods),
				ThrottledTime:    workerDelta(name, "throttled_time", before.ThrottledTime, after.ThrottledTime),
				CPUCores:         cpuCores(name, before, after),
			}
		})
	}
	pending.Wait()
	if fallbackEnd != nil {
		end := <-fallbackEnd
		if end.err != nil {
			if fallback.Error != "" {
				fallback.Error += "; "
			}
			fallback.Error += "end: " + end.err.Error()
		} else {
			fallback.End = end.snapshot
		}
		if err := writeJSON(filepath.Join(filepath.Dir(path), "fallback.json"), fallback); err != nil {
			return err
		}
	}
	output := make(map[string]workerResult, len(workerNames))
	for i, name := range workerNames {
		output[name] = results[i]
	}
	return writeWorkers(path, output)
}

func (sources WorkerSources) fallbackMetrics(ctx context.Context) (fallbackSnapshot, error) {
	var snapshot fallbackSnapshot
	err := readCapture(ctx, sources.metrics, "http://127.0.0.1:18080/metrics", func(body io.Reader) error {
		decisionsFound, fallbacksFound := false, false
		scanner := bufio.NewScanner(body)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) != 2 {
				continue
			}
			name, raw := fields[0], fields[1]
			if name == "proxy_halb_fallback_total" {
				value, err := parseMetricCounter(raw)
				if err != nil {
					return fmt.Errorf("invalid proxy_halb_fallback_total: %w", err)
				}
				snapshot.Fallbacks, fallbacksFound = value, true
				continue
			}
			const prefix = "proxy_routing_decisions_total{"
			if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, "}") {
				continue
			}
			labels := strings.TrimSuffix(strings.TrimPrefix(name, prefix), "}")
			halbPolicy := false
			for _, label := range strings.Split(labels, ",") {
				key, value, ok := strings.Cut(strings.TrimSpace(label), "=")
				if ok && key == "policy" && value == `"halb"` {
					halbPolicy = true
					break
				}
			}
			if !halbPolicy {
				continue
			}
			value, err := parseMetricCounter(raw)
			if err != nil {
				return fmt.Errorf("invalid HALB routing decision counter: %w", err)
			}
			if ^uint64(0)-snapshot.Decisions < value {
				return errors.New("HALB routing decision counter overflow")
			}
			snapshot.Decisions += value
			decisionsFound = true
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		if !decisionsFound {
			return errors.New("missing proxy_routing_decisions_total{policy=\"halb\"}")
		}
		if !fallbacksFound {
			return errors.New("missing proxy_halb_fallback_total")
		}
		return nil
	})
	return snapshot, err
}

func parseMetricCounter(raw string) (uint64, error) {
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || math.Signbit(value) || math.Trunc(value) != value || value >= math.Exp2(64) {
		return 0, fmt.Errorf("counter is not a non-negative whole uint64 value: %q", raw)
	}
	return uint64(value), nil
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func (sources WorkerSources) stats(ctx context.Context, name, phase string) workerStats {
	id := sources.ids[name]
	if id == "" {
		fmt.Fprintf(os.Stderr, "worker capture: %s %s: container unavailable\n", name, phase)
		return workerStats{}
	}
	var stats struct {
		Read *time.Time `json:"read"`
		CPU  struct {
			Throttling throttling `json:"throttling_data"`
			Usage      struct {
				Total *uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
		} `json:"cpu_stats"`
	}
	endpoint := "http://docker/containers/" + url.PathEscape(id) + "/stats?stream=false&one-shot=true"
	err := readCapture(ctx, sources.engine, endpoint, func(body io.Reader) error {
		return json.NewDecoder(body).Decode(&stats)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "worker capture: %s %s stats: %v\n", name, phase, err)
		return workerStats{}
	}
	// Older Docker engines return a zero timestamp and zero counters for stopped containers.
	if stats.Read != nil && stats.Read.IsZero() {
		fmt.Fprintf(os.Stderr, "worker capture: %s %s: no stats sample\n", name, phase)
		return workerStats{}
	}
	data := stats.CPU.Throttling
	if data.Periods == nil || data.ThrottledPeriods == nil || data.ThrottledTime == nil {
		fmt.Fprintf(os.Stderr, "worker capture: %s %s: missing throttling counters\n", name, phase)
	}
	result := workerStats{throttling: data, usage: stats.CPU.Usage.Total}
	if stats.Read != nil {
		result.read = *stats.Read
	}
	return result
}

func cpuCores(name string, before, after workerStats) any {
	elapsed := after.read.Sub(before.read)
	if before.read.IsZero() || elapsed <= 0 {
		return nil
	}
	delta, ok := workerDelta(name, "cpu_usage", before.usage, after.usage).(uint64)
	if !ok {
		return nil
	}
	return float64(delta) / float64(elapsed)
}

func (sources WorkerSources) gomaxprocs(i int) any {
	var value uint64
	endpoint := fmt.Sprintf("http://127.0.0.1:1808%d/metrics", i+1)
	err := readCapture(context.Background(), sources.metrics, endpoint, func(body io.Reader) error {
		scanner := bufio.NewScanner(body)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) == 2 && fields[0] == "go_sched_gomaxprocs_threads" {
				var err error
				value, err = strconv.ParseUint(fields[1], 10, 64)
				return err
			}
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		return fmt.Errorf("missing go_sched_gomaxprocs_threads")
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "worker capture: %s metrics: %v\n", workerNames[i], err)
		return unavailable
	}
	return value
}

func readCapture(ctx context.Context, client *http.Client, endpoint string, read func(io.Reader) error) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", response.Status)
	}
	return read(response.Body)
}

func workerDelta(name, counter string, before, after *uint64) any {
	if before == nil || after == nil {
		return unavailable
	}
	if *after < *before {
		fmt.Fprintf(os.Stderr, "worker capture: %s %s counter decreased\n", name, counter)
		return unavailable
	}
	return *after - *before
}

func writeWorkers(path string, results map[string]workerResult) error {
	data, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".workers-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(append(data, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
