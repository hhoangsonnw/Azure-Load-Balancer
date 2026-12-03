package main

import (
	"encoding/json"
	"io"
	"log"
	"sync"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

// Share a lock across the streams in case stderr is redirected into stdout.
type proxyLogWriter struct {
	writer io.Writer
	mu     *sync.Mutex
}

func (w proxyLogWriter) Write(line []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(line)
}

func logPassiveEvents(logger *log.Logger, started time.Time) func(router.PassiveEvent) {
	return func(event router.PassiveEvent) {
		line := struct {
			router.PassiveEvent
			SinceStartMS int64  `json:"since_start_ms"`
			Backend      string `json:"backend,omitempty"`
			Outcome      string `json:"outcome,omitempty"`
		}{PassiveEvent: event, SinceStartMS: event.Time.Sub(started).Milliseconds()}
		line.Time = event.Time.UTC()
		if event.Outcome.Backend != nil {
			line.Backend = event.Outcome.Backend.Name
		}
		switch event.Outcome.Kind {
		case router.OutcomeSuccess:
			line.Outcome = "success"
		case router.OutcomeBackendFailure:
			line.Outcome = "backend_failure"
		case router.OutcomeClient:
			line.Outcome = "client"
		case router.OutcomeAmbiguous:
			line.Outcome = "ambiguous"
		case router.OutcomeNone:
			if event.Kind == router.PassiveProbeResult {
				line.Outcome = "rejected"
			}
		}
		data, err := json.Marshal(line)
		if err != nil {
			logger.Printf("encode proxy event: %v", err)
			return
		}
		logger.Print(string(data))
	}
}
