package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"
)

// OutcomeKind is the proxy's classification of a forwarded request.
type OutcomeKind uint8

const (
	OutcomeNone OutcomeKind = iota
	OutcomeSuccess
	OutcomeBackendFailure
	OutcomeClient
	OutcomeAmbiguous
)

// Outcome identifies an upstream request and its terminal classification.
type Outcome struct {
	Class   Class
	Backend *Backend
	Kind    OutcomeKind
}

// SlowStarter is started for a backend just before a successful passive probe
// returns it to normal traffic. It runs under the passive-health lock, so it
// must be fast and must not call back into the proxy.
type SlowStarter interface{ StartSlowStart(*Backend) }

// OutcomeObserver receives the outcomes classified by the proxy.
type OutcomeObserver interface {
	ObserveOutcome(Outcome)
}

type operation uint8

const (
	clientRead operation = iota
	upstreamRead
	downstreamWrite
)

type observationKey struct{}

type forwardingObservation struct {
	mu                  sync.Mutex // The transport can read an upload while the proxy is copying the reply.
	client              context.Context
	forward             context.Context
	deadline            time.Time
	upload              bool
	unread              int64
	inProgress          [3]int
	contact             bool
	connected           bool
	status              int
	requestErr          OutcomeKind
	deadlineErr         OutcomeKind
	transportErr        OutcomeKind
	transportCause      string
	backendFailureCause string
	writeFailed         bool
	bodyComplete        bool
}

// Check the deadline before each operation changes the recorded phase. This
// captures operations spanning expiry even when the context timer runs late.
func (o *forwardingObservation) checkDeadline() {
	if o.deadlineErr != OutcomeNone || time.Now().Before(o.deadline) {
		return
	}
	if o.client.Err() != nil {
		// If the client is already done, only use the deadline when it won
		// cancellation of the forwarding context.
		parentDeadline, parentHasDeadline := o.client.Deadline()
		if o.forward.Err() != context.DeadlineExceeded ||
			(parentHasDeadline && !o.deadline.Before(parentDeadline)) {
			return
		}
	}
	switch {
	case o.unread > 0 && o.inProgress[clientRead] > 0:
		o.deadlineErr = OutcomeClient
	case o.status == 0:
		o.deadlineErr = OutcomeAmbiguous
	case o.inProgress[upstreamRead] > 0:
		o.deadlineErr = OutcomeBackendFailure
	case o.inProgress[downstreamWrite] > 0:
		o.deadlineErr = OutcomeClient
	default:
		o.deadlineErr = OutcomeAmbiguous
	}
}

func (o *forwardingObservation) begin(op operation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.checkDeadline()
	o.inProgress[op]++
}

func (o *forwardingObservation) end(op operation, n int, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.checkDeadline()
	o.inProgress[op]--

	switch op {
	case clientRead:
		o.unread -= int64(n)
		if err == io.EOF {
			o.unread = 0
		} else if err != nil && o.deadlineErr == OutcomeNone {
			o.requestErr = OutcomeClient
			var timeout net.Error
			if errors.As(err, &timeout) && timeout.Timeout() {
				o.requestErr = OutcomeAmbiguous
			}
		}
	case upstreamRead:
		if err == io.EOF {
			o.bodyComplete = true
		} else if err != nil && o.deadlineErr == OutcomeNone {
			if o.client.Err() != nil || errors.Is(err, context.Canceled) {
				o.transportErr, o.transportCause = OutcomeClient, "client_cancel"
			} else if o.backendFailureCause == "" {
				o.backendFailureCause = "response_body"
			}
		}
	case downstreamWrite:
		o.writeFailed = o.writeFailed || (err != nil && o.deadlineErr == OutcomeNone)
	}
}

type outcomeTransport struct{ http.RoundTripper }

func (t outcomeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Undeclared trailers can arrive while buffering the incoming body.
	// Reject forbidden keys before Transport starts acquiring a connection.
	for key := range req.Trailer {
		switch http.CanonicalHeaderKey(key) {
		case "Content-Length", "Transfer-Encoding", "Trailer":
			if req.Body != nil {
				req.Body.Close()
			}
			return nil, fmt.Errorf("invalid Trailer key %q", key)
		}
	}
	o := req.Context().Value(observationKey{}).(*forwardingObservation)
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			o.mu.Lock()
			defer o.mu.Unlock()
			o.contact = true
		},
		GotConn: func(httptrace.GotConnInfo) {
			o.mu.Lock()
			defer o.mu.Unlock()
			o.connected = true
		},
	}
	resp, err := t.RoundTripper.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	o.recordRoundTrip(resp, err)
	if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body = forwardBody{ReadCloser: resp.Body, observation: o, operation: upstreamRead}
	}
	return resp, err
}

func (o *forwardingObservation) recordRoundTrip(resp *http.Response, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.checkDeadline()
	if resp != nil {
		o.status = resp.StatusCode
		if resp.StatusCode >= http.StatusInternalServerError && o.client.Err() == nil && o.deadlineErr == OutcomeNone {
			o.backendFailureCause = "upstream_status"
		}
	}
	if err == nil || !o.contact || o.deadlineErr != OutcomeNone {
		return
	}
	var networkErr *net.OpError
	switch {
	case o.client.Err() != nil || errors.Is(err, context.Canceled):
		o.transportErr, o.transportCause = OutcomeClient, "client_cancel"
	case o.requestErr != OutcomeNone:
		o.transportErr, o.transportCause = o.requestErr, "request_body"
	case o.connected && o.upload && errors.As(err, &networkErr) &&
		(networkErr.Op == "write" || networkErr.Op == "readfrom"):
		// TCPConn.ReadFrom wraps write errors during fixed-length uploads.
		// A failed upload write leaves attribution ambiguous.
		o.transportErr, o.transportCause = OutcomeAmbiguous, "transport_failure"
	default:
		// Connect failure, response-header timeout, or a failed response read.
		o.backendFailureCause = "transport_failure"
	}
}

func (o *forwardingObservation) terminal(returned bool) OutcomeKind {
	kind, _ := o.terminalWithCause(returned)
	return kind
}

func (o *forwardingObservation) terminalWithCause(returned bool) (OutcomeKind, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.checkDeadline()
	switch {
	case !o.contact:
		return OutcomeNone, "no_upstream_contact"
	case o.backendFailureCause != "":
		return OutcomeBackendFailure, o.backendFailureCause
	case o.requestErr != OutcomeNone:
		return o.requestErr, "request_body"
	case o.writeFailed:
		return OutcomeClient, "response_write"
	case o.deadlineErr != OutcomeNone:
		return o.deadlineErr, "deadline"
	case o.client.Err() == context.DeadlineExceeded:
		return OutcomeClient, "deadline"
	case o.client.Err() != nil:
		return OutcomeClient, "client_cancel"
	case o.transportErr != OutcomeNone:
		return o.transportErr, o.transportCause
	case o.status >= 400 && o.status < 500:
		return OutcomeClient, "upstream_status"
	case returned && o.status >= 200 && o.status < 400 && o.bodyComplete:
		return OutcomeSuccess, "upstream_status"
	default:
		return OutcomeAmbiguous, "incomplete_response"
	}
}

type forwardBody struct {
	io.ReadCloser
	observation *forwardingObservation
	operation   operation
}

func (b forwardBody) Read(p []byte) (int, error) {
	b.observation.begin(b.operation)
	n, err := b.ReadCloser.Read(p)
	b.observation.end(b.operation, n, err)
	return n, err
}

type forwardWriter struct {
	http.ResponseWriter
	observation *forwardingObservation
}

func (w forwardWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w forwardWriter) WriteHeader(status int) {
	w.observation.begin(downstreamWrite)
	w.ResponseWriter.WriteHeader(status)
	w.observation.end(downstreamWrite, 0, nil)
}

func (w forwardWriter) Write(p []byte) (int, error) {
	w.observation.begin(downstreamWrite)
	n, err := w.ResponseWriter.Write(p)
	writeErr := err
	if writeErr == nil && n != len(p) {
		writeErr = io.ErrShortWrite
	}
	w.observation.end(downstreamWrite, n, writeErr)
	return n, err
}

func (w forwardWriter) FlushError() error {
	w.observation.begin(downstreamWrite)
	err := http.NewResponseController(w.ResponseWriter).Flush()
	w.observation.end(downstreamWrite, 0, err)
	return err
}
