package repo_test

import (
	"fmt"
	"net/http"
	"slices"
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
	largestSendGap, largestSendGapEnd      time.Duration
}

func lightVerdict(requests []*lightResult, t0 time.Time) (lightStats, []error) {
	var stats lightStats
	var problems []error
	var firstWindow, secondWindow int
	sendOffsets := make([]time.Duration, 0, len(requests))
	for _, result := range requests {
		elapsed := result.sent.Sub(t0)
		if elapsed < 0 {
			stats.beforeStop++
		} else {
			sendOffsets = append(sendOffsets, elapsed)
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
	slices.Sort(sendOffsets)
	for i := 1; i < len(sendOffsets); i++ {
		if gap := sendOffsets[i] - sendOffsets[i-1]; gap > stats.largestSendGap {
			stats.largestSendGap = gap
			stats.largestSendGapEnd = sendOffsets[i]
		}
	}
	if stats.stopFailures == 0 {
		problems = append(problems, fmt.Errorf("no request sent at or after t0 failed"))
	}
	const shortfall = "load generator fell short in %s: sent %d requests, need at least %d; run invalid, no routing result; largest send gap %s ending at t0+%s"
	if firstWindow < minWindowRequests {
		problems = append(problems, fmt.Errorf(shortfall, "[0s, 5s)", firstWindow, minWindowRequests, stats.largestSendGap, stats.largestSendGapEnd))
	}
	if secondWindow < minWindowRequests {
		problems = append(problems, fmt.Errorf(shortfall, "[5s, 10s)", secondWindow, minWindowRequests, stats.largestSendGap, stats.largestSendGapEnd))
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
		wantGap        time.Duration
		wantGapEnd     time.Duration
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
			name: "first window shortfall with sends recorded out of order",
			change: func(requests []*lightResult) []*lightResult {
				requests = append(requests[:1], requests[3:]...)
				requests[0], requests[len(requests)-1] = requests[len(requests)-1], requests[0]
				return append(requests, &lightResult{sent: t0.Add(-time.Second), status: http.StatusOK})
			},
			wantProblem: "load generator fell short in [0s, 5s): sent 97 requests, need at least 99; run invalid, no routing result; largest send gap 150ms ending at t0+150ms",
			wantGap:     150 * time.Millisecond,
			wantGapEnd:  150 * time.Millisecond,
		},
		{
			name: "request at ten seconds cannot fill second window",
			change: func(requests []*lightResult) []*lightResult {
				requests[len(requests)-1].sent = t0.Add(observationWindow)
				return requests
			},
			wantProblem: "load generator fell short in [5s, 10s): sent 98 requests, need at least 99; run invalid, no routing result; largest send gap 150ms ending at t0+10s",
			wantGap:     150 * time.Millisecond,
			wantGapEnd:  10 * time.Second,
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
				t.Errorf("got problems %v, want one containing %q", problems, tc.wantProblem)
			}
			if stats.inFlightLosses != tc.inFlightLosses {
				t.Errorf("got %d allowed in-flight losses, want %d", stats.inFlightLosses, tc.inFlightLosses)
			}
			if tc.wantGap != 0 && (stats.largestSendGap != tc.wantGap || stats.largestSendGapEnd != tc.wantGapEnd) {
				t.Errorf("got largest send gap %s ending at t0+%s, want %s ending at t0+%s", stats.largestSendGap, stats.largestSendGapEnd, tc.wantGap, tc.wantGapEnd)
			}
		})
	}
}
