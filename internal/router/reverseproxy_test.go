package router

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"
	"time"
)

// AC-03 / NFR-14: ReverseProxy.ServeHTTP returns only after the full response
// body is copied (go1.27.4 reverseproxy.go:605 copyResponse, :727 copyBuffer).
func TestServeHTTPReturnsAfterBody(t *testing.T) {
	const first, rest = "first-half|", "second-half"
	release := make(chan struct{}) // test closes it to let the backend finish
	unblock := sync.OnceFunc(func() { close(release) })

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(first))
		w.(http.Flusher).Flush() // proxy gets headers + first half now
		<-release
		w.Write([]byte(rest))
	}))
	defer backend.Close()
	defer unblock() // runs before backend.Close, so a failed check cannot hang the test

	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	done := make(chan struct{})
	go func() {
		proxy.ServeHTTP(rec, req)
		close(done)
	}()

	// While the backend is blocked mid-body, ServeHTTP must not return.
	select {
	case <-done:
		t.Fatal("ServeHTTP returned before the body finished")
	case <-time.After(200 * time.Millisecond):
	}

	unblock()

	// Once the backend finishes, ServeHTTP must return.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeHTTP did not return after the body finished")
	}

	// Read rec only after done: earlier would race with ServeHTTP's writes.
	if got := rec.Body.String(); got != first+rest {
		t.Fatalf("body = %q, want %q", got, first+rest)
	}
}
