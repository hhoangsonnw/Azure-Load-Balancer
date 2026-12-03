package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkloadFaultConfig(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		valid       bool
	}{
		{"sample", "", true},
		{"maximums", `{"light_bytes":1048576,"cpu_bytes":1048576,"cpu_rounds":1000000,"io_bytes":1048576,"io_wait_ms":5000,"workload_fault":{"profile":"slowdown","delay_ms":5000}}`, true},
		{"light too large", `{"light_bytes":1048577}`, false},
		{"cpu bytes too large", `{"cpu_bytes":1048577}`, false},
		{"cpu rounds too large", `{"cpu_rounds":1000001}`, false},
		{"io bytes too large", `{"io_bytes":1048577}`, false},
		{"io wait too large", `{"io_wait_ms":5001}`, false},
		{"null block", `{"workload_fault":null}`, false},
		{"missing profile", `{"workload_fault":{}}`, false},
		{"null profile", `{"workload_fault":{"profile":null}}`, false},
		{"unknown profile", `{"workload_fault":{"profile":"other"}}`, false},
		{"unknown key", `{"workload_fault":{"profile":"error","extra":1}}`, false},
		{"repeated key", `{"workload_fault":{"profile":"error","Profile":"error"}}`, false},
		{"error with delay", `{"workload_fault":{"profile":"error","delay_ms":1}}`, false},
		{"error with maximum count", `{"workload_fault":{"profile":"error","error_count":1000}}`, true},
		{"error with null count", `{"workload_fault":{"profile":"error","error_count":null}}`, false},
		{"error with zero count", `{"workload_fault":{"profile":"error","error_count":0}}`, false},
		{"error with excessive count", `{"workload_fault":{"profile":"error","error_count":1001}}`, false},
		{"slowdown missing delay", `{"workload_fault":{"profile":"slowdown"}}`, false},
		{"slowdown null delay", `{"workload_fault":{"profile":"slowdown","delay_ms":null}}`, false},
		{"slowdown excessive delay", `{"workload_fault":{"profile":"slowdown","delay_ms":5001}}`, false},
		{"slowdown with count", `{"workload_fault":{"profile":"slowdown","delay_ms":1,"error_count":1}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "../../config/worker.fault-sample.json"
			if tc.input != "" {
				path = writeConfig(t, tc.input)
			}
			if _, err := parseConfig([]string{"-config", path, "-listen", "worker"}); (err == nil) != tc.valid {
				t.Fatalf("valid=%t, got %v", tc.valid, err)
			}
		})
	}
}

type faultLog chan []byte

func (l faultLog) Write(data []byte) (int, error) {
	l <- append([]byte(nil), data...)
	return len(data), nil
}

func TestWorkloadFaultSignals(t *testing.T) {
	for _, count := range []int{0, 3} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			lines := make(faultLog, 12)
			fault := workloadFault{config: faultConfig{ErrorCount: count}, log: log.New(lines, "", 0)}
			var readiness atomic.Bool
			t.Cleanup(consumeFaultSignals(registerFaultSignals(), &readiness, &fault))
			handler := newMux(defaultConfig(), &readiness, 1, &fault)
			read := func(name string) faultEvent {
				t.Helper()
				select {
				case data := <-lines:
					var event faultEvent
					if err := json.Unmarshal(data, &event); err != nil || event.Event != name || event.Time.IsZero() || event.Time.Location() != time.UTC {
						t.Fatalf("want UTC %s, got %s (%v)", name, data, err)
					}
					return event
				case <-time.After(time.Second):
					t.Fatalf("missing %s", name)
					return faultEvent{}
				}
			}
			signal := func(sig syscall.Signal, event string, changed bool, received, failed int) {
				t.Helper()
				if err := syscall.Kill(os.Getpid(), sig); err != nil {
					t.Fatal(err)
				}
				got := read("workload_fault_" + event)
				if got.Changed == nil || *got.Changed != changed {
					t.Fatalf("signal %v changed=%v, want %v", sig, got.Changed, changed)
				}
				if event == "deactivate" && (got.Received == nil || *got.Received != received || got.Failed == nil || *got.Failed != failed) {
					t.Fatalf("signal %v counts = %+v, want %d received and %d failed", sig, got, received, failed)
				}
			}
			signal(syscall.SIGALRM, "activate", true, 0, 0)
			signal(syscall.SIGALRM, "activate", false, 0, 0)
			for _, tc := range []struct {
				method, path string
				status       int
			}{
				{"GET", "/healthz", 200}, {"GET", "/readyz", 200}, {"GET", "/metrics", 200},
				{"GET", "/missing", 404}, {"POST", "/light", 405},
			} {
				if got := request(handler, tc.method, tc.path, "", false).Code; got != tc.status {
					t.Errorf("%s %s = %d, want %d", tc.method, tc.path, got, tc.status)
				}
			}
			const requests = 15
			var wg sync.WaitGroup
			var failed atomic.Int32
			for i := range requests {
				wg.Go(func() {
					path := []string{"/light", "/cpu", "/io"}[i%3]
					got := request(handler, "GET", path, "fault-test", false)
					switch got.Code {
					case 500:
						failed.Add(1)
						if got.Body.Len() != 0 || got.Header().Get("X-Request-ID") != "fault-test" {
							t.Errorf("failed workload response = %+v", got)
						}
					case 200:
					default:
						t.Errorf("workload status = %d", got.Code)
					}
				})
			}
			wg.Wait()
			wantFailed := requests
			if count > 0 {
				wantFailed = count
				read("workload_fault_burst_used_up")
			}
			if got := int(failed.Load()); got != wantFailed {
				t.Errorf("concurrent failures = %d, want %d", got, wantFailed)
			}
			metrics := request(handler, "GET", "/metrics", "", false).Body.String()
			if !strings.Contains(metrics, `worker_http_requests_total{code="500",path="`) {
				t.Error("500s missing from metrics")
			}
			if count > 0 {
				signal(syscall.SIGALRM, "activate", false, 0, 0)
				if got := request(handler, "GET", "/light", "", false).Code; got != 200 {
					t.Errorf("exhausted and activated again = %d, want 200", got)
				}
			}
			received := requests
			if count > 0 {
				received++
			}
			signal(syscall.SIGVTALRM, "deactivate", true, received, wantFailed)
			signal(syscall.SIGVTALRM, "deactivate", false, 0, 0)
			if got := request(handler, "GET", "/light", "", false).Code; got != 200 {
				t.Errorf("deactivated = %d, want 200", got)
			}
			signal(syscall.SIGALRM, "activate", true, 0, 0)
			if got := request(handler, "GET", "/light", "", false).Code; got != 500 {
				t.Errorf("rearmed = %d, want 500", got)
			}
			signal(syscall.SIGVTALRM, "deactivate", true, 1, 1)
		})
	}
}

func TestWorkloadFaultSlowdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines := make(faultLog, 4)
		fault := workloadFault{config: faultConfig{DelayMS: 5000}, log: log.New(lines, "", 0)}
		handler := newMux(defaultConfig(), new(atomic.Bool), 1, &fault)

		fault.set(true, time.Now())
		start := time.Now()
		var res *httptest.ResponseRecorder
		go func() { res = request(handler, "GET", "/light", "", false) }()
		synctest.Wait()
		fault.set(false, time.Now())
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if res == nil || res.Code != http.StatusOK || res.Body.Len() != defaultConfig().LightBytes || time.Since(start) != 5*time.Second {
			t.Fatalf("in-flight slowdown ended incorrectly: %v after %v", res, time.Since(start))
		}

		fault.set(true, time.Now())
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start = time.Now()
		res = httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest("GET", "/light", nil).WithContext(ctx))
		if res.Body.Len() != 0 || time.Since(start) != time.Second {
			t.Fatalf("cancelled request returned %d bytes after %v", res.Body.Len(), time.Since(start))
		}
		fault.set(false, time.Now())
		for range 3 {
			<-lines
		}
		var cleared faultEvent
		if err := json.Unmarshal(<-lines, &cleared); err != nil || cleared.Received == nil || *cleared.Received != 1 || cleared.Failed == nil || *cleared.Failed != 0 {
			t.Fatalf("slowdown deactivation counts %+v (%v)", cleared, err)
		}
	})
}
