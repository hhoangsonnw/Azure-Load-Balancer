package labui

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	proxyURL       = "http://127.0.0.1:18080"
	maxRate        = 200
	maxInFlight    = 64
	requestTimeout = 20 * time.Second
)

func localClient() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{},
		Timeout:       requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type trafficState struct {
	Rate    *int    `json:"rate"`
	Mix     *string `json:"mix"`
	Sent    *uint64 `json:"sent"`
	OK      *uint64 `json:"ok"`
	Failed  *uint64 `json:"failed"`
	Skipped *uint64 `json:"skipped"`
}

type traffic struct {
	client *http.Client

	mu                        sync.Mutex
	rate                      int
	mix                       string
	sent, ok, failed, skipped uint64
	slots                     chan struct{}
	work                      sync.WaitGroup
	ticks                     sync.WaitGroup
	closed                    bool
	run                       context.Context
	cancelRun, cancelTick     context.CancelFunc
}

func newTraffic(client *http.Client) *traffic {
	return &traffic{client: client, mix: "mixed", slots: make(chan struct{}, maxInFlight)}
}

func (t *traffic) read() trafficState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return trafficState{new(t.rate), new(t.mix), new(t.sent), new(t.ok), new(t.failed), new(t.skipped)}
}

func (t *traffic) set(rate int, mix string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	if mix == "" {
		mix = t.mix
	}
	if rate == t.rate && mix == t.mix {
		return
	}
	if t.cancelTick != nil {
		t.cancelTick()
		t.cancelTick = nil
	}
	t.rate, t.mix = rate, mix
	if rate == 0 {
		if t.cancelRun != nil {
			t.cancelRun()
			t.cancelRun = nil
		}
		return
	}
	if t.cancelRun == nil {
		t.run, t.cancelRun = context.WithCancel(context.Background())
	}
	tickCtx, cancel := context.WithCancel(t.run)
	t.cancelTick = cancel
	t.ticks.Add(1)
	go t.generate(tickCtx, rate, mix)
}

func (t *traffic) close() {
	t.set(0, "")
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.ticks.Wait()
	t.work.Wait()
	t.client.CloseIdleConnections()
}

func (t *traffic) generate(tickCtx context.Context, rate int, mix string) {
	defer t.ticks.Done()
	interval := time.Second / time.Duration(rate)
	tick := time.NewTimer(interval)
	defer tick.Stop()
	mixed := [...]string{"light", "cpu", "light", "light", "io", "light", "light", "cpu", "light", "light"}
	for i := 0; ; {
		select {
		case <-tickCtx.Done():
			return
		case <-tick.C:
			class := mix
			if mix == "mixed" {
				class = mixed[i]
				i = (i + 1) % len(mixed)
			}
			t.dispatch(tickCtx, class)
			tick.Reset(interval)
		}
	}
}

func (t *traffic) dispatch(tickCtx context.Context, class string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if tickCtx.Err() != nil {
		return
	}
	select {
	case t.slots <- struct{}{}:
		t.sent++
		t.work.Add(1)
		go t.send(t.run, class)
	default:
		t.skipped++
	}
}

func (t *traffic) send(ctx context.Context, class string) {
	defer t.work.Done()
	defer func() { <-t.slots }()
	url := proxyURL + "/light"
	switch class {
	case "cpu":
		url = proxyURL + "/cpu"
	case "io":
		url = proxyURL + "/io"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		panic(err) // The method and URL are constants.
	}
	res, err := t.client.Do(request)
	success := false
	if err == nil {
		_, err = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		success = err == nil && res.StatusCode >= 200 && res.StatusCode < 300
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if success {
		t.ok++
	} else {
		t.failed++
	}
}
