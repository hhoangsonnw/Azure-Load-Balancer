//go:build integration

package repo_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

const (
	lightURL        = "http://127.0.0.1:18080/light"
	rotationTimeout = 30 * time.Second // The health recovery window.
)

func TestStoppedWorkerExcluded(t *testing.T) {
	ctx := t.Context()
	checkout, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	path, err := lablock.Path()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lablock.Acquire(path, lablock.Info{
		Kind: "integration test", PID: os.Getpid(), Checkout: checkout, Started: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := checkLabMonitoring(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := compose(ctx, lock, "up", "-d", "--build"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := compose(context.Background(), lock, "start", "worker2"); err != nil {
			t.Error(err)
		}
	})

	client := &http.Client{
		Timeout: observationWindow,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()

	before := warmUpLab(t, client)
	loadCtx, stopLoad := context.WithCancel(ctx)
	results := sendLightLoad(loadCtx, client)
	defer func() {
		stopLoad()
		<-results
	}()

	preStopCtx, cancelPreStop := context.WithTimeout(ctx, rotationTimeout)
	after, err := waitForWorkerCounts(preStopCtx, client, &before)
	cancelPreStop()
	if err != nil {
		t.Fatalf("verify every worker received pre-stop load: %v", err)
	}
	t.Logf("pre-stop /light counters for workers 1–3: %v -> %v", before, after)

	t0 := time.Now()
	endLoad := time.AfterFunc(time.Until(t0.Add(observationWindow)), stopLoad)
	defer endLoad.Stop()
	_, stopErr := compose(ctx, lock, "stop", "worker2")
	stopDuration := time.Since(t0)

	requests := <-results
	stats, problems := lightVerdict(requests, t0)
	t.Logf("last post-stop failure sent %.3fs after t0 (if any); stop command %.3fs; requests=%d (before stop=%d, after stop=%d, at/after 5s=%d); failures=%d (after stop=%d); allowed in-flight losses=%d; largest send gap %s ending at t0+%s",
		stats.lastFailure.Seconds(), stopDuration.Seconds(), len(requests), stats.beforeStop, stats.afterStop, stats.afterLimit, stats.failures, stats.stopFailures, stats.inFlightLosses, stats.largestSendGap, stats.largestSendGapEnd)
	for _, problem := range problems {
		t.Error(problem)
	}
	if stopErr != nil {
		t.Fatal(stopErr)
	}
	exited, err := compose(ctx, lock, "ps", "--all", "--status", "exited", "--quiet", "worker2")
	if err != nil {
		t.Fatal(err)
	}
	if exited == "" {
		t.Error("worker2 is not in the exited state after stop")
	}
}

func checkLabMonitoring(ctx context.Context) error {
	const format = `{{.Image}}{{if eq (.Label "com.docker.compose.project") "cloudadapt"}} {{.Label "com.docker.compose.service"}}{{end}}`
	out, err := exec.CommandContext(ctx, "docker", "ps", "--format", format).Output()
	if err != nil {
		return fmt.Errorf("could not determine whether Prometheus or Grafana is running: %w", err)
	}
	monitoringImage := regexp.MustCompile(`^(grafana(-oss|-enterprise)?|prometheus)(:[^/]+)?$`)
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) > 1 && (fields[1] == "prometheus" || fields[1] == "grafana") {
			return fmt.Errorf("stop the lab's %s container before starting an integration test", fields[1])
		}
		image, _, _ := strings.Cut(fields[0], "@")
		if monitoringImage.MatchString(image[strings.LastIndexByte(image, '/')+1:]) {
			return fmt.Errorf("stop the running %s container before starting an integration test", fields[0])
		}
	}
	return nil
}

func compose(ctx context.Context, lock *os.File, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", append([]string{"compose", "-f", "deploy/compose.yaml"}, args...)...)
	cmd.ExtraFiles = []*os.File{lock}
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker compose %s: %w\n%s%s", strings.Join(args, " "), err, output, &stderr)
	}
	return strings.TrimSpace(string(output)), nil
}

func warmUpLab(t *testing.T, client *http.Client) [3]float64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), rotationTimeout)
	defer cancel()

	baseline, err := waitForWorkerCounts(ctx, client, nil)
	if err != nil {
		t.Fatalf("wait for worker metrics: %v", err)
	}

	results := sendLightLoad(ctx, client)
	_, err = waitForWorkerCounts(ctx, client, &baseline)
	cancel()
	requests := <-results
	if err != nil {
		t.Fatalf("wait for all workers to enter rotation: %v", err)
	}
	if !slices.ContainsFunc(requests, (*lightResult).succeeded) {
		t.Fatal("no successful proxy /light request during startup")
	}
	// Take the measured phase's baseline after all warmup requests finish.
	baseline, err = workerCounts(t.Context(), client)
	if err != nil {
		t.Fatalf("read pre-load baseline: %v", err)
	}
	return baseline
}

func waitForWorkerCounts(ctx context.Context, client *http.Client, baseline *[3]float64) ([3]float64, error) {
	ticker := time.NewTicker(lightInterval)
	defer ticker.Stop()
	for {
		counts, err := workerCounts(ctx, client)
		if err == nil {
			if baseline == nil || counts[0] > baseline[0] && counts[1] > baseline[1] && counts[2] > baseline[2] {
				return counts, nil
			}
			err = fmt.Errorf("counters %v did not all rise from %v", counts, *baseline)
		}
		select {
		case <-ctx.Done():
			return counts, fmt.Errorf("%w (last observation: %v)", ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

func workerCounts(ctx context.Context, client *http.Client) ([3]float64, error) {
	var counts [3]float64
	for i, endpoint := range [...]string{
		"http://127.0.0.1:18081/metrics",
		"http://127.0.0.1:18082/metrics",
		"http://127.0.0.1:18083/metrics",
	} {
		count, err := lightCounter(ctx, client, endpoint)
		if err != nil {
			return counts, fmt.Errorf("worker%d metrics: %w", i+1, err)
		}
		counts[i] = count
	}
	return counts, nil
}

func lightCounter(ctx context.Context, client *http.Client, endpoint string) (float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	const sample = `worker_http_requests_total{code="200",path="/light"} `
	scanner := bufio.NewScanner(resp.Body)
	var count float64
	for scanner.Scan() {
		if value, ok := strings.CutPrefix(scanner.Text(), sample); ok {
			count, err = strconv.ParseFloat(value, 64)
			if err != nil {
				return 0, fmt.Errorf("parse counter %q: %w", value, err)
			}
		}
	}
	// The counter is absent until the worker serves its first successful /light.
	return count, scanner.Err()
}

func sendLightLoad(ctx context.Context, client *http.Client) <-chan []*lightResult {
	done := make(chan []*lightResult, 1)
	go func() {
		var requests []*lightResult
		var inFlight sync.WaitGroup
		ticker := time.NewTicker(lightInterval)
		defer ticker.Stop()
		defer func() {
			inFlight.Wait()
			done <- requests
			close(done)
		}()

		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				result := &lightResult{}
				requests = append(requests, result)
				inFlight.Go(func() {
					result.sent = time.Now()
					defer func() { result.completed = time.Now() }()
					resp, err := client.Get(lightURL)
					if err != nil {
						result.err = err
						return
					}
					defer resp.Body.Close()
					result.status = resp.StatusCode
					_, result.err = io.Copy(io.Discard, resp.Body)
				})
			}
		}
	}()
	return done
}
