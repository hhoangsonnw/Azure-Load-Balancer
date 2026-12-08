package labui

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLabUITraffic(t *testing.T) {
	listener, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if got := listener.Addr().String(); !strings.HasPrefix(got, "127.0.0.1:") {
		t.Fatalf("listener is %s", got)
	}

	client := localClient()
	if client.Timeout != 20*time.Second {
		t.Fatalf("timeout is %v", client.Timeout)
	}
	var mu sync.Mutex
	urls := make(map[string]int)
	client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		urls[r.URL.String()]++
		mu.Unlock()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	tr := newTraffic(client)
	defer tr.close()
	if got := tr.read(); *got.Rate != 0 || *got.Sent != 0 || *got.Mix != "mixed" {
		t.Fatalf("startup traffic = %+v", got)
	}
	if _, valid := decodeOperation("/api/traffic", []byte(`{"rate":201,"mix":"mixed"}`)); valid {
		t.Fatal("rate above 200 accepted")
	}
	if _, valid := decodeOperation("/api/traffic", []byte(`{"rate":200,"mix":"mixed"}`)); !valid {
		t.Fatal("rate of 200 refused")
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	start := time.Now()
	tr.set(maxRate, "mixed")
	for *tr.read().Skipped == 0 {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("traffic did not fill and skip at the in-flight cap")
		}
	}
	if elapsed := time.Since(start); elapsed < maxInFlight*time.Second/maxRate {
		t.Fatalf("sent above rate cap in %v", elapsed)
	}
	tr.close()
	state := tr.read()
	mu.Lock()
	defer mu.Unlock()
	// The first 60 scheduled requests contain six complete mix cycles.
	if *state.Rate != 0 || *state.Sent != maxInFlight || *state.Failed != maxInFlight ||
		urls[proxyURL+"/light"] != 45 || urls[proxyURL+"/cpu"] != 13 || urls[proxyURL+"/io"] != 6 ||
		len(urls) != 3 {
		t.Fatalf("shutdown counters rate=%d sent=%d failed=%d, requests=%v", *state.Rate, *state.Sent, *state.Failed, urls)
	}
}

func TestLabUITrafficRedirect(t *testing.T) {
	client := localClient()
	var calls int
	client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != proxyURL+"/light" {
			return nil, fmt.Errorf("unexpected URL %s", r.URL)
		}
		return &http.Response{
			StatusCode: 302, Body: io.NopCloser(strings.NewReader("")),
			Header: http.Header{"Location": []string{"http://example.invalid/"}},
		}, nil
	})
	tr := newTraffic(client)
	defer tr.close()
	tr.slots <- struct{}{}
	tr.work.Add(1)
	tr.send(t.Context(), "light")
	if state := tr.read(); *state.Failed != 1 || *state.OK != 0 || calls != 1 {
		t.Fatalf("redirect was not counted as a single failure")
	}
}
