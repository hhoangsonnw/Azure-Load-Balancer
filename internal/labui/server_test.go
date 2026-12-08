package labui

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLabUIGuards(t *testing.T) {
	h := &Server{hostPort: "18090"}
	for _, tc := range []struct {
		name, method, path, host, origin, site, contentType, body string
		status                                                    int
	}{
		{"foreign host", "GET", "/api/state", "rebinding.example:18090", "", "", "", "", 403},
		{"wrong port", "GET", "/api/state", "localhost:80", "", "", "", "", 403},
		{"method", "PUT", "/api/state", "localhost:18090", "", "", "", "", 405},
		{"get cannot retry", "GET", "/api/retry", "localhost:18090", "", "", "", "", 405},
		{"missing origin", "POST", "/api/retry", "localhost:18090", "", "", "application/json", "{}", 403},
		{"cross origin", "POST", "/api/retry", "localhost:18090", "http://127.0.0.1:18090", "", "application/json", "{}", 403},
		{"cross site", "POST", "/api/retry", "localhost:18090", "http://localhost:18090", "same-site", "application/json", "{}", 403},
		{"form", "POST", "/api/retry", "localhost:18090", "http://localhost:18090", "", "text/plain", "{}", 415},
		{"oversized", "POST", "/api/retry", "localhost:18090", "http://localhost:18090", "", "application/json", "{" + strings.Repeat(" ", 1023) + "}", 400},
		{"null object", "POST", "/api/retry", "localhost:18090", "http://localhost:18090", "", "application/json", "null", 400},
		{"trailing value", "POST", "/api/retry", "localhost:18090", "http://localhost:18090", "", "application/json", "{}{}", 400},
		{"unknown key", "POST", "/api/retry", "localhost:18090", "http://localhost:18090", "", "application/json", "{\"extra\":0}", 400},
		{"missing key", "POST", "/api/reset", "localhost:18090", "http://localhost:18090", "", "application/json", "{}", 400},
		{"wrong case", "POST", "/api/reset", "localhost:18090", "http://localhost:18090", "", "application/json", "{\"Confirm\":true}", 400},
		{"duplicate key", "POST", "/api/reset", "localhost:18090", "http://localhost:18090", "", "application/json", "{\"confirm\":false,\"confirm\":true}", 400},
		{"wrong type", "POST", "/api/reset", "localhost:18090", "http://localhost:18090", "", "application/json", "{\"confirm\":\"true\"}", 400},
		{"null field", "POST", "/api/proxy", "localhost:18090", "http://localhost:18090", "", "application/json", "{\"policy\":\"rr\",\"passive\":null}", 400},
		{"unexpected delay", "POST", "/api/fault", "localhost:18090", "http://localhost:18090", "", "application/json", "{\"worker\":\"worker1\",\"fault\":\"off\",\"delay_ms\":200}", 400},
		{"unlisted service", "POST", "/api/worker", "localhost:18090", "http://localhost:18090", "", "application/json", "{\"worker\":\"k6\",\"action\":\"stop\"}", 400},
		{"valid without lock", "POST", "/api/reset", "127.0.0.1:18090", "http://127.0.0.1:18090", "same-origin", "application/json", "{\"confirm\":true}", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Host = tc.host
			for k, v := range map[string]string{"Origin": tc.origin, "Sec-Fetch-Site": tc.site, "Content-Type": tc.contentType} {
				if v != "" {
					r.Header.Set(k, v)
				}
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			if w.Header().Get("Access-Control-Allow-Origin") != "" ||
				w.Header().Get("Content-Security-Policy") != "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'" ||
				w.Header().Get("X-Frame-Options") != "DENY" ||
				w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("unexpected headers %v", w.Header())
			}
		})
	}
}

func TestLabUIGuardsStaticFiles(t *testing.T) {
	f := newFakeLab(t)
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/", 200}, {"/assets/", 404}, {"/config/worker.json", 404},
		{"/%2e%2e/%2e%2e/config/worker.json", 404},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", tc.path, nil)
			r.Host = "localhost:18090"
			f.server.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("%s: %s, want %d", tc.path, w.Body, tc.code)
			}
		})
	}
	if read(t, f.home+"/calls") != "" {
		t.Fatal("serving assets called Docker")
	}
}
