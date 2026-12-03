package main

import (
	"encoding/json"
	"log"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

// All proxy loggers use the same log.Logger to serialize writes.
type proxyLogWriter struct{ logger *log.Logger }

func (w proxyLogWriter) Write(line []byte) (int, error) {
	if err := w.logger.Output(2, string(line)); err != nil {
		return 0, err
	}
	return len(line), nil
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
