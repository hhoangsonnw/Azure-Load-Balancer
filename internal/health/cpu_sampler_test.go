package health

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func startCPUSampler(t *testing.T, backends []*router.Backend, transport http.RoundTripper) (*router.Registry, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	reg := router.NewRegistry(backends)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewCPUSampler(backends, reg, transport).Run(ctx)
	}()
	synctest.Wait()
	return reg, cancel, done
}

func cpuMetrics(cpu, uptime, limit, processStart float64) string {
	return fmt.Sprintf("# HELP worker_uptime_seconds Uptime\nprocess_cpu_seconds_total %g\nworker_uptime_seconds %g\nworker_cpu_limit_cores %g\nprocess_start_time_seconds %g\n", cpu, uptime, limit, processStart)
}

func cpuResponse(cpu, uptime, limit float64) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(cpuMetrics(cpu, uptime, limit, 0)))}
}

func assertCPU(t *testing.T, reg *router.Registry, name string, want float64, age time.Duration, ok bool) {
	t.Helper()
	got, elapsed, present := reg.CPU(name)
	if got != want || elapsed != age || present != ok {
		t.Fatalf("CPU(%q) = (%v, %v, %t), want (%v, %v, %t)", name, got, elapsed, present, want, age, ok)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestCPUSamplingScheduleTimeoutAndIndependence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var slow, fast []time.Duration
		timeout := make(chan time.Duration, 1)
		backends := []*router.Backend{testBackend("slow"), testBackend("fast")}
		reg, cancel, done := startCPUSampler(t, backends, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.Path != "/metrics" {
				t.Errorf("request = %s %s, want GET /metrics", req.Method, req.URL.Path)
			}
			elapsed := time.Since(start)
			if req.URL.Host == "fast" {
				fast = append(fast, elapsed)
				if elapsed == 2*time.Second {
					time.Sleep(500 * time.Millisecond)
				}
				return cpuResponse(elapsed.Seconds(), elapsed.Seconds(), 0.5), nil
			}
			slow = append(slow, elapsed)
			resp := cpuResponse(elapsed.Seconds(), elapsed.Seconds(), 1)
			if elapsed == 2*time.Second {
				resp.Body = io.NopCloser(io.MultiReader(resp.Body, readerFunc(func([]byte) (int, error) {
					<-req.Context().Done()
					timeout <- time.Since(start)
					return 0, io.EOF
				})))
			}
			return resp, nil
		}))
		assertCPU(t, reg, "fast", 0, 0, false)
		advance(2*time.Second - time.Nanosecond)
		assertCPU(t, reg, "fast", 0, 0, false)
		advance(time.Nanosecond)
		assertCPU(t, reg, "fast", 0, 0, false)
		advance(500 * time.Millisecond)
		assertCPU(t, reg, "fast", 2, 0, true)
		assertCPU(t, reg, "slow", 0, 0, false)
		advance(500*time.Millisecond - time.Nanosecond)
		select {
		case elapsed := <-timeout:
			t.Fatalf("slow body timed out early at %v", elapsed)
		default:
		}
		advance(time.Nanosecond)
		select {
		case elapsed := <-timeout:
			if elapsed != 3*time.Second {
				t.Fatalf("slow body timed out at %v, want 3s", elapsed)
			}
		default:
			t.Fatal("slow body did not time out at 3s")
		}
		assertCPU(t, reg, "fast", 2, 500*time.Millisecond, true)
		assertCPU(t, reg, "slow", 0, 0, false)
		advance(time.Second)
		assertCPU(t, reg, "slow", 1, 0, true)
		assertCPU(t, reg, "fast", 2, 0, true)
		cancel()
		<-done
		want := []time.Duration{0, 2 * time.Second, 4 * time.Second}
		if !slices.Equal(slow, want) || !slices.Equal(fast, want) {
			t.Errorf("read starts = slow %v, fast %v, want %v each", slow, fast, want)
		}
	})
}

func TestCPUSamplingBaselines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		previousOutput := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(previousOutput)
		steps := []struct {
			cpu, uptime float64
			failed      bool
			want        float64
			age         time.Duration
		}{
			{cpu: 10, uptime: 10},
			{cpu: 12, uptime: 12, want: 2},
			{cpu: 1, uptime: 1, want: 2, age: 2 * time.Second},
			{cpu: 2, uptime: 3, want: 1},
			{cpu: 1, uptime: 5, want: 1, age: 2 * time.Second},
			{cpu: 3, uptime: 7, want: 2},
			{cpu: 4, uptime: 7, want: 2, age: 2 * time.Second},
			{cpu: 5, uptime: 9, want: 1},
			{failed: true, want: 1, age: 2 * time.Second},
			{failed: true, want: 1, age: 4 * time.Second},
			{cpu: 11, uptime: 12, want: 4}, // Exactly 6s between reads is allowed.
			{failed: true, want: 4, age: 2 * time.Second},
			{failed: true, want: 4, age: 4 * time.Second},
			{failed: true, want: 4, age: 6 * time.Second},
			{cpu: 105, uptime: 17, want: 4, age: 8 * time.Second},
			{cpu: 106, uptime: 19, want: 1},
			{cpu: 106, uptime: 21, want: 0},
		}
		start := time.Now()
		backends := []*router.Backend{testBackend("worker")}
		reg, cancel, done := startCPUSampler(t, backends, roundTripFunc(func(*http.Request) (*http.Response, error) {
			step := steps[time.Since(start)/(2*time.Second)]
			if step.failed {
				return response(http.StatusServiceUnavailable), nil
			}
			return cpuResponse(step.cpu, step.uptime, 0.5), nil
		}))
		for i, step := range steps {
			if i > 0 {
				advance(2 * time.Second)
			}
			assertCPU(t, reg, "worker", step.want, step.age, i > 0)
		}
		cancel()
		<-done
		if failed, recovered := strings.Count(logs.String(), "CPU metrics read failed"), strings.Count(logs.String(), "CPU metrics reads recovered"); failed != 2 || recovered != 2 {
			t.Errorf("logs = %q, want two failures and two recoveries", logs.String())
		}
	})
}

func TestCPUSamplingSkipsUnusableDeltas(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reads [3]string
	}{
		{"large_cpu_delta", [3]string{
			cpuMetrics(0, 1, 0.1, 0),
			cpuMetrics(1e308, 3, 0.1, 0),
			cpuMetrics(1e308, 5, 0.1, 0),
		}},
		{"tiny_cpu_limit", [3]string{
			cpuMetrics(0, 1, 1e-320, 0),
			cpuMetrics(1, 3, 1e-320, 0),
			cpuMetrics(1, 5, 1e-320, 0),
		}},
		{"restart_with_increasing_counters", [3]string{
			cpuMetrics(0.02, 0.500, 0.5, 0),
			cpuMetrics(0.03, 0.501, 0.5, 2),
			cpuMetrics(0.03, 2.501, 0.5, 2),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				backends := []*router.Backend{testBackend("worker")}
				reg, cancel, done := startCPUSampler(t, backends, roundTripFunc(func(*http.Request) (*http.Response, error) {
					body := tc.reads[time.Since(start)/(2*time.Second)]
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}))
				advance(2 * time.Second)
				assertCPU(t, reg, "worker", 0, 0, false)
				advance(2 * time.Second)
				assertCPU(t, reg, "worker", 0, 0, true)
				cancel()
				<-done
			})
		})
	}
}

func TestCPUSamplingRejectsFailedAndInvalidReads(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		requestErr error
		bodyErr    error
	}{
		{name: "non_200", status: http.StatusCreated, body: cpuMetrics(4, 4, 1, 0)},
		{name: "upgrade", status: http.StatusSwitchingProtocols},
		{name: "request_failed", requestErr: errors.New("transport failed")},
		{name: "incomplete_body", body: cpuMetrics(4, 4, 1, 0), bodyErr: io.ErrUnexpectedEOF},
		{name: "missing_cpu", body: "worker_uptime_seconds 4\nworker_cpu_limit_cores 1\nprocess_start_time_seconds 0\n"},
		{name: "missing_uptime", body: "process_cpu_seconds_total 4\nworker_cpu_limit_cores 1\nprocess_start_time_seconds 0\n"},
		{name: "missing_limit", body: "process_cpu_seconds_total 4\nworker_uptime_seconds 4\nprocess_start_time_seconds 0\n"},
		{name: "bad_number", body: "process_cpu_seconds_total xxx\nworker_uptime_seconds 4\nworker_cpu_limit_cores 1\nprocess_start_time_seconds 0\n"},
		{name: "no_value", body: "process_cpu_seconds_total\nworker_uptime_seconds 4\nworker_cpu_limit_cores 1\nprocess_start_time_seconds 0\n"},
		{name: "duplicate", body: cpuMetrics(4, 4, 1, 0) + "worker_cpu_limit_cores 2\n"},
		{name: "negative_cpu", body: cpuMetrics(-1, 4, 1, 0)},
		{name: "negative_uptime", body: cpuMetrics(4, -1, 1, 0)},
		{name: "zero_limit", body: cpuMetrics(4, 4, 0, 0)},
		{name: "nan", body: cpuMetrics(math.NaN(), 4, 1, 0)},
		{name: "infinity", body: cpuMetrics(4, 4, math.Inf(1), 0)},
		{name: "missing_start", body: "process_cpu_seconds_total 4\nworker_uptime_seconds 4\nworker_cpu_limit_cores 1\n"},
		{name: "negative_start", body: cpuMetrics(4, 4, 1, -1)},
		{name: "nan_start", body: cpuMetrics(4, 4, 1, math.NaN())},
		{name: "infinite_start", body: cpuMetrics(4, 4, 1, math.Inf(1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				backends := []*router.Backend{testBackend("worker")}
				reg, cancel, done := startCPUSampler(t, backends, roundTripFunc(func(*http.Request) (*http.Response, error) {
					switch time.Since(start) {
					case 4 * time.Second:
						if tc.requestErr != nil {
							return nil, tc.requestErr
						}
						reader := io.Reader(strings.NewReader(tc.body))
						if tc.bodyErr != nil {
							reader = io.MultiReader(reader, readerFunc(func([]byte) (int, error) { return 0, tc.bodyErr }))
						}
						if tc.status == http.StatusSwitchingProtocols {
							reader = readerFunc(func([]byte) (int, error) {
								t.Error("read from an upgraded connection")
								return 0, io.EOF
							})
						}
						status := tc.status
						if status == 0 {
							status = http.StatusOK
						}
						return &http.Response{StatusCode: status, Body: io.NopCloser(reader)}, nil
					case 6 * time.Second:
						return cpuResponse(5, 6, 0.5), nil
					default:
						elapsed := time.Since(start).Seconds()
						return cpuResponse(elapsed/2, elapsed, 0.5), nil
					}
				}))
				advance(2 * time.Second)
				assertCPU(t, reg, "worker", 1, 0, true)
				advance(2 * time.Second)
				assertCPU(t, reg, "worker", 1, 2*time.Second, true)
				advance(2 * time.Second)
				assertCPU(t, reg, "worker", 2, 0, true)
				cancel()
				<-done
			})
		})
	}
}

func TestCPUSamplingCancellationWaitsForRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cancelled, release := make(chan struct{}), make(chan struct{})
		backends := []*router.Backend{testBackend("worker")}
		reg, cancel, done := startCPUSampler(t, backends, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			elapsed := time.Since(start)
			if elapsed == 4*time.Second {
				<-req.Context().Done()
				close(cancelled)
				<-release
			}
			return cpuResponse(elapsed.Seconds(), elapsed.Seconds(), 1), nil
		}))
		advance(4 * time.Second)
		cancel()
		<-cancelled
		synctest.Wait()
		select {
		case <-done:
			t.Error("Run returned with a read in flight")
		default:
		}
		close(release)
		<-done
		assertCPU(t, reg, "worker", 1, 2*time.Second, true)
		advance(2 * time.Second)
		assertCPU(t, reg, "worker", 1, 4*time.Second, true)
	})
}
