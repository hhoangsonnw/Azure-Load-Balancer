package repo_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	lightInterval     = 50 * time.Millisecond
	exclusionLimit    = 5 * time.Second
	observationWindow = 10 * time.Second
	minWindowRequests = int(exclusionLimit/lightInterval) - 1
)

type lightResult struct {
	sent      time.Time
	completed time.Time
	status    int
	err       error
}

func (r lightResult) succeeded() bool {
	return r.err == nil && r.status == http.StatusOK
}

type lightStats struct {
	beforeStop, afterStop, afterLimit      int
	failures, stopFailures, inFlightLosses int
	lastFailure                            time.Duration
}

func lightVerdict(requests []*lightResult, t0 time.Time) (lightStats, []error) {
	var stats lightStats
	var problems []error
	var firstWindow, secondWindow int
	for _, result := range requests {
		elapsed := result.sent.Sub(t0)
		if elapsed < 0 {
			stats.beforeStop++
		} else {
			stats.afterStop++
			switch {
			case elapsed < exclusionLimit:
				firstWindow++
			case elapsed < observationWindow:
				secondWindow++
			}
		}
		if elapsed >= exclusionLimit {
			stats.afterLimit++
		}
		if result.succeeded() {
			continue
		}
		stats.failures++
		switch {
		case elapsed >= 0:
			stats.stopFailures++
			stats.lastFailure = max(stats.lastFailure, elapsed)
		case !result.completed.Before(t0):
			stats.inFlightLosses++
			continue
		}
		if elapsed < 0 || elapsed >= exclusionLimit {
			problems = append(problems, fmt.Errorf("/light sent at t0%+.3fs failed: HTTP %d, error %v", elapsed.Seconds(), result.status, result.err))
		}
	}
	if stats.stopFailures == 0 {
		problems = append(problems, fmt.Errorf("no request sent at or after t0 failed"))
	}
	if firstWindow < minWindowRequests {
		problems = append(problems, fmt.Errorf("only %d requests sent in [0s, 5s); need at least %d", firstWindow, minWindowRequests))
	}
	if secondWindow < minWindowRequests {
		problems = append(problems, fmt.Errorf("only %d requests sent in [5s, 10s); need at least %d", secondWindow, minWindowRequests))
	}
	return stats, problems
}

func TestLightVerdict(t *testing.T) {
	t0 := time.Unix(0, 0)
	for _, tc := range []struct {
		name           string
		change         func([]*lightResult) []*lightResult
		wantProblem    string
		inFlightLosses int
	}{
		{name: "exactly enough load in both windows"},
		{
			name: "pre-stop loss completed at t0",
			change: func(requests []*lightResult) []*lightResult {
				return append(requests, &lightResult{sent: t0.Add(-time.Nanosecond), completed: t0})
			},
			inFlightLosses: 1,
		},
		{
			name: "pre-stop loss completed after t0",
			change: func(requests []*lightResult) []*lightResult {
				return append(requests, &lightResult{sent: t0.Add(-time.Nanosecond), completed: t0.Add(time.Nanosecond)})
			},
			inFlightLosses: 1,
		},
		{
			name: "pre-stop loss completed before t0",
			change: func(requests []*lightResult) []*lightResult {
				return append(requests, &lightResult{sent: t0.Add(-lightInterval), completed: t0.Add(-time.Nanosecond)})
			},
			wantProblem: "t0-0.050s failed",
		},
		{
			name: "failure at exclusion limit",
			change: func(requests []*lightResult) []*lightResult {
				requests[minWindowRequests].status = http.StatusBadGateway
				return requests
			},
			wantProblem: "t0+5.000s failed",
		},
		{
			name: "failure after observation window",
			change: func(requests []*lightResult) []*lightResult {
				return append(requests, &lightResult{sent: t0.Add(observationWindow), completed: t0.Add(observationWindow)})
			},
			wantProblem: "t0+10.000s failed",
		},
		{
			name: "no loss at or after t0",
			change: func(requests []*lightResult) []*lightResult {
				requests[0].status = http.StatusOK
				return append(requests, &lightResult{sent: t0.Add(-time.Nanosecond), completed: t0})
			},
			wantProblem:    "no request sent at or after t0 failed",
			inFlightLosses: 1,
		},
		{
			name: "too few requests in first window",
			change: func(requests []*lightResult) []*lightResult {
				return append(requests[:1], requests[2:]...)
			},
			wantProblem: "requests sent in [0s, 5s)",
		},
		{
			name: "request at ten seconds cannot fill second window",
			change: func(requests []*lightResult) []*lightResult {
				requests[len(requests)-1].sent = t0.Add(observationWindow)
				return requests
			},
			wantProblem: "requests sent in [5s, 10s)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []*lightResult
			for _, offset := range []time.Duration{0, exclusionLimit} {
				for i := range 99 {
					sent := t0.Add(offset + time.Duration(i)*lightInterval)
					requests = append(requests, &lightResult{sent: sent, completed: sent, status: http.StatusOK})
				}
			}
			requests[0].status = http.StatusBadGateway
			if tc.change != nil {
				requests = tc.change(requests)
			}
			stats, problems := lightVerdict(requests, t0)
			if tc.wantProblem == "" {
				if len(problems) != 0 {
					t.Fatalf("unexpected problems: %v", problems)
				}
			} else if len(problems) != 1 || !strings.Contains(problems[0].Error(), tc.wantProblem) {
				t.Fatalf("got problems %v, want one containing %q", problems, tc.wantProblem)
			}
			if stats.inFlightLosses != tc.inFlightLosses {
				t.Errorf("got %d allowed in-flight losses, want %d", stats.inFlightLosses, tc.inFlightLosses)
			}
		})
	}
}
