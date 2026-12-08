package labui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLabUIAdversarialWireGuards(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	s.traffic.client.Transport = fakeTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	assertOperation(t, s, "retry", "{}", 200, "confirmed")
	server := httptest.NewServer(s)
	defer server.Close()
	const host = "Host: localhost:18090\r\n"
	const origin = "Origin: http://localhost:18090\r\n"
	const foreign = "Origin: http://other.invalid\r\n"
	const jsonContent = "Content-Type: application/json\r\n"
	const workerBody = `{"worker":"worker1","action":"ready"}`
	const trafficBody = `{"rate":200,"mix":"mixed"}`
	for _, tc := range []struct {
		name, request, headers, body string
		status                       int
	}{
		{"cross-origin traffic", "POST /api/traffic", host + foreign + jsonContent, trafficBody, 403},
		{"rebound hostname", "POST /api/worker", "Host: other.invalid:18090\r\nOrigin: http://other.invalid:18090\r\n" + jsonContent, workerBody, 403},
		{"null origin", "POST /api/worker", host + "Origin: null\r\n" + jsonContent, workerBody, 403},
		{"iframe navigation", "GET /", host + "Sec-Fetch-Dest: iframe\r\nSec-Fetch-Site: cross-site\r\n", "", 200},
		{"iframe operation URL", "GET /api/worker", host + "Sec-Fetch-Dest: iframe\r\n", "", 405},
		{"form post", "POST /api/worker", host + foreign + "Content-Type: application/x-www-form-urlencoded\r\n", "worker=worker1&action=ready", 403},
		{"preflight", "OPTIONS /api/worker", host + foreign + "Access-Control-Request-Method: POST\r\nAccess-Control-Request-Headers: content-type\r\n", "", 405},
		{"absolute-form foreign origin", "POST http://localhost:18090/api/worker", host + foreign + jsonContent, workerBody, 403},
		{"absolute-form conflicting authority", "POST http://localhost:18090/api/worker", "Host: other.invalid:18090\r\n" + origin + jsonContent, workerBody, 400},
		{"absolute-form same authority", "POST http://localhost:18090/api/worker", host + origin + jsonContent, workerBody, 400},
		{"absolute-form GET", "GET http://localhost:18090/api/state", host, "", 400},
		{"CONNECT authority-form", "CONNECT localhost:18090", host + origin, "", 405},
		{"duplicate Host", "POST /api/worker", host + "Host: other.invalid:18090\r\n" + origin + jsonContent, workerBody, 400},
		{"duplicate Origin", "POST /api/worker", host + origin + foreign + jsonContent, workerBody, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := filepath.Join(f.home, "calls")
			before := read(t, calls)
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "%s HTTP/1.1\r\n%sConnection: close\r\nContent-Length: %d\r\n\r\n%s", tc.request, tc.headers, len(tc.body), tc.body); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != tc.status {
				t.Errorf("HTTP status = %d, want %d", response.StatusCode, tc.status)
			}
			if response.Header.Get("Access-Control-Allow-Origin") != "" ||
				response.Header.Get("Access-Control-Allow-Methods") != "" {
				t.Error("response grants cross-origin access")
			}
			if tc.name == "iframe navigation" && (response.Header.Get("X-Frame-Options") != "DENY" ||
				!strings.Contains(response.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'")) {
				t.Error("HTML can be framed")
			}
			if after := read(t, calls); after != before {
				t.Errorf("request reached Docker: %q", strings.TrimPrefix(after, before))
			}
			if traffic := s.traffic.read(); *traffic.Rate != 0 || *traffic.Sent != 0 {
				t.Error("request enabled traffic")
				s.traffic.set(0, "")
			}
		})
	}
}

func TestLabUIAdversarialRejectsUnlistedArgumentsAndPaths(t *testing.T) {
	f := newFakeLab(t)
	s := f.server
	assertOperation(t, s, "retry", "{}", 200, "confirmed")
	calls := filepath.Join(f.home, "calls")
	before := read(t, calls)
	for _, tc := range []struct{ name, path, body string }{
		{"service traversal", "worker", `{"worker":"../canary","action":"start"}`},
		{"action argument", "worker", `{"worker":"worker1","action":"start --canary"}`},
		{"policy path", "proxy", `{"policy":"rr/../../canary","passive":false}`},
		{"override key", "proxy", `{"policy":"rr","passive":false,"override":"../canary"}`},
		{"fault profile", "fault", `{"worker":"worker1","fault":"../canary"}`},
		{"unbounded delay", "fault", `{"worker":"worker1","fault":"slow","delay_ms":5001}`},
		{"non-integer delay", "fault", `{"worker":"worker1","fault":"slow","delay_ms":1e1}`},
		{"capacity option", "capacity", `{"worker":"worker1","capacity":"half --canary"}`},
		{"traffic target", "traffic", `{"rate":200,"mix":"http://other.invalid/canary"}`},
		{"traffic rate", "traffic", `{"rate":201,"mix":"cpu"}`},
		{"reset argument", "reset", `{"confirm":true,"services":["canary"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertOperation(t, s, tc.path, tc.body, 400, "Invalid operation body")
		})
	}
	assertOperation(t, s, "%77orker", `{"worker":"worker1","action":"ready"}`, 404, "Unknown operation")
	if after := read(t, calls); after != before {
		t.Errorf("invalid requests called Docker: %q", strings.TrimPrefix(after, before))
	}
	if _, err := os.Stat(filepath.Join(f.root, ".labui")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("invalid requests created generated files: %v", err)
	}
	assertOperation(t, s, "worker?unused=../canary", `{"worker":"worker1","action":"ready"}`, 200, "note")
	if after := read(t, calls); !strings.Contains(after, "|kill|-s|SIGUSR2|worker1|unset") || strings.Contains(after, "canary") {
		t.Fatalf("valid operation with unused query did not use the expected arguments: %s", after)
	}
}

func TestLabUIAdversarialConcurrentRequests(t *testing.T) {
	for _, action := range []string{"reset", "retry", "worker"} {
		t.Run(action, func(t *testing.T) {
			f := newFakeLab(t)
			s := f.server
			assertOperation(t, s, "retry", "{}", 200, "confirmed")
			ready, release := make(chan struct{}), make(chan struct{})
			body := "{}"
			if action == "retry" {
				s.lab.client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
					close(ready)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(metricFixture))}, nil
				})
			} else {
				if action == "reset" {
					body = `{"confirm":true}`
				} else {
					body = `{"worker":"worker1","action":"stop"}`
				}
				put(t, filepath.Join(f.home, "block"), "")
			}
			s.traffic.client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
			})
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- post(s, action, body) }()
			defer func() {
				_ = os.Remove(filepath.Join(f.home, "block"))
				close(release)
				if w := <-done; w.Code != 200 {
					t.Errorf("first %s returned %d: %s", action, w.Code, w.Body)
				}
				if got := s.traffic.read(); *got.Rate != 0 || *got.Sent != 0 {
					t.Error("traffic ran after the active operation finished")
				}
			}()
			if action != "retry" {
				awaitFile(t, filepath.Join(f.home, "blocked"))
			} else {
				select {
				case <-ready:
				case <-time.After(3 * time.Second):
					t.Fatal("retry did not reach its observation")
				}
			}
			assertOperation(t, s, action, body, 409, "busy")
			assertOperation(t, s, "worker", `{"worker":"worker1","action":"stop"}`, 409, "busy")
			assertOperation(t, s, "traffic", `{"rate":200,"mix":"light"}`, 409, "busy")
			s.mu.Lock()
			pending := s.pendingTraffic
			s.mu.Unlock()
			if pending != nil {
				t.Error("the refused traffic change was queued")
			}
			assertOperation(t, s, "traffic", `{"rate":0,"mix":"io"}`, 200, "updated")
		})
	}
}
