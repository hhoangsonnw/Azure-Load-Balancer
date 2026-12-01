package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// AC-19: each request given to a backend is reported once, with the backend and
// the time, before the backend handles it. Rejected requests are not reported.
func TestAssignmentObserver(t *testing.T) {
	reached := make(chan time.Time, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached <- time.Now()
	}))
	defer upstream.Close()
	cfg := proxyTestConfig(t, upstream.URL)
	cfg.Server.MaxRequestBytes = 4
	reg := NewRegistry(cfg.Backends)

	var got []Assignment
	var paths []string
	proxy := NewProxy(cfg, reg, new(RoundRobin), WithAssignmentObserver(func(r *http.Request, a Assignment) {
		got = append(got, a)
		paths = append(paths, r.URL.Path)
	}))
	serve := func(path, body string, want int) {
		t.Helper()
		res := httptest.NewRecorder()
		proxy.ServeHTTP(res, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		if res.Code != want {
			t.Fatalf("%s: status = %d, want %d", path, res.Code, want)
		}
	}

	serve("/light", "", http.StatusServiceUnavailable) // nothing eligible
	setEligible(t, reg, cfg.Backends[0], true)
	serve("/unmapped", "", http.StatusNotFound)
	serve("/light", "12345", http.StatusRequestEntityTooLarge)
	if len(got) != 0 {
		t.Fatalf("rejected requests reported: %+v", got)
	}

	before := time.Now()
	serve("/light", "", http.StatusOK)
	handled := <-reached
	if len(got) != 1 || got[0].Backend != cfg.Backends[0] || got[0].Class != ClassLight || paths[0] != "/light" {
		t.Fatalf("assignments = %+v, paths = %v", got, paths)
	}
	if got[0].Time.Before(before) || got[0].Time.After(handled) {
		t.Fatalf("assignment time %v is not between the request start %v and the backend %v", got[0].Time, before, handled)
	}
}
