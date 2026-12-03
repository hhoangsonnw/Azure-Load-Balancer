package router

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"time"
)

type proxyOptions struct {
	consumers []func(Outcome)
	passive   func(PassiveEvent)
	assigned  func(*http.Request, Assignment)
}

type ProxyOption func(*proxyOptions)

// WithOutcomeConsumer registers a callback for requests that contacted upstream.
// Callbacks can run concurrently across requests and must not panic.
func WithOutcomeConsumer(consumer func(Outcome)) ProxyOption {
	return func(options *proxyOptions) {
		if consumer != nil {
			options.consumers = append(options.consumers, consumer)
		}
	}
}

// WithPassiveEvents registers a callback for passive health decisions.
// Callbacks run outside the state lock, can run concurrently across requests, and must not panic.
func WithPassiveEvents(observe func(PassiveEvent)) ProxyOption {
	return func(options *proxyOptions) { options.passive = observe }
}

// Assignment says which backend a request was given to, and when.
type Assignment struct {
	Class   Class
	Backend *Backend
	Time    time.Time
}

// WithAssignmentObserver registers a callback for each request given to a
// backend, called before the request is forwarded. Callbacks run concurrently
// across requests and must not panic.
func WithAssignmentObserver(observe func(*http.Request, Assignment)) ProxyOption {
	return func(options *proxyOptions) { options.assigned = observe }
}

func NewProxy(cfg Config, registry *Registry, policy Policy, options ...ProxyOption) http.Handler {
	var settings proxyOptions
	if observer, ok := policy.(OutcomeObserver); ok {
		settings.consumers = append(settings.consumers, observer.ObserveOutcome)
	}
	for _, option := range options {
		option(&settings)
	}
	var passive *passiveHealth
	if cfg.PassiveHealth != nil {
		passive = newPassiveHealth(*cfg.PassiveHealth, cfg.Backends, &registry.eventSeq, settings.passive)
		if starter, ok := policy.(SlowStarter); ok {
			passive.onClose = starter.StartSlowStart
		}
	}
	observeOutcomes := passive != nil || len(settings.consumers) > 0
	observer, _ := policy.(LatencyObserver)
	deadlineMS := cfg.Transport.ForwardDeadlineMS
	if deadlineMS == 0 {
		deadlineMS = defaultForwardDeadlineMS
	}
	forwardTimeout := time.Duration(deadlineMS) * time.Millisecond
	proxies := make(map[*Backend]*httputil.ReverseProxy, len(cfg.Backends))
	for _, backend := range cfg.Backends {
		var transport http.RoundTripper = newTransport(cfg.Transport)
		if observeOutcomes {
			transport = outcomeTransport{transport}
		}
		proxies[backend] = &httputil.ReverseProxy{
			Transport: transport,
			Rewrite: func(req *httputil.ProxyRequest) {
				req.SetURL(backend.URL)
				req.SetXForwarded()
				req.Out.Header.Del("Upgrade")
				req.Out.Header.Del("Connection")
				// Transport retries replayable or zero-length requests on reused
				// connections. Give empty requests an EOF reader with unknown
				// length, and never give Transport a way to rewind any body.
				req.Out.GetBody = nil
				if req.Out.Body == nil || req.Out.Body == http.NoBody {
					req.Out.Body = io.NopCloser(http.NoBody)
					req.Out.ContentLength = -1
				}
			},
			ModifyResponse: func(resp *http.Response) error {
				if resp.StatusCode == http.StatusSwitchingProtocols {
					return errors.New("upstream protocol upgrades are disabled")
				}
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				log.Printf("proxy forwarding to %s: %q", backend.Name, err)
				writeEmpty(w, http.StatusBadGateway)
			},
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		class, ok := cfg.Routes.Classify(r.URL.Path)
		if !ok {
			writeEmpty(w, http.StatusNotFound)
			return
		}

		limit := cfg.Server.MaxRequestBytes
		if r.ContentLength > limit {
			writeEmpty(w, http.StatusRequestEntityTooLarge)
			return
		}
		if r.ContentLength < 0 {
			// Validate chunked bodies before forwarding so an early upstream
			// response cannot hide an oversized request.
			body := http.MaxBytesReader(innermost(w), r.Body, limit)
			defer body.Close()
			data, err := io.ReadAll(body)
			var tooLarge *http.MaxBytesError
			switch {
			case errors.As(err, &tooLarge):
				writeEmpty(w, http.StatusRequestEntityTooLarge)
				return
			case err != nil:
				writeEmpty(w, http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(data))
		}

		var ticket passiveTicket
		var events []PassiveEvent
		var backend *Backend
		var err error
		if passive == nil {
			backend, err = pickEligible(policy, class, registry.Eligible())
		} else {
			ticket, events, err = passive.chooseWithEvents(registry, policy, class)
			backend = ticket.backend
		}
		if err != nil && passive != nil {
			passive.emit(events...)
		}
		switch {
		case err == ErrUnmappedRoute:
			writeEmpty(w, http.StatusNotFound)
			return
		case err == ErrNoEligible:
			writeEmpty(w, http.StatusServiceUnavailable)
			return
		case err != nil:
			log.Printf("select backend: %q", err)
			writeEmpty(w, http.StatusBadGateway)
			return
		}
		proxy := proxies[backend]
		var observation *forwardingObservation
		var returned bool
		if observeOutcomes {
			defer func() {
				outcome := Outcome{Class: class, Backend: backend}
				cause := "no_upstream_contact"
				if observation != nil {
					outcome.Kind, cause = observation.terminalWithCause(returned)
				}
				if passive != nil {
					passive.finish(ticket, outcome, cause)
				}
				if outcome.Kind != OutcomeNone {
					for _, consume := range settings.consumers {
						consume(outcome)
					}
				}
			}()
		}
		if passive != nil {
			passive.emit(events...)
		}
		if settings.assigned != nil {
			settings.assigned(r, Assignment{Class: class, Backend: backend, Time: time.Now()})
		}
		var copied *responseCopy
		var start time.Time
		if observer != nil {
			copied = &responseCopy{ResponseWriter: w}
			w = copied
			observedProxy := *proxy
			modifyResponse := proxy.ModifyResponse
			observedProxy.ModifyResponse = func(resp *http.Response) error {
				if err := modifyResponse(resp); err != nil {
					return err
				}
				if resp.StatusCode < http.StatusInternalServerError {
					resp.Body = &observedBody{ReadCloser: resp.Body, copied: copied}
				}
				return nil
			}
			proxy = &observedProxy
			start = time.Now()
		}
		deadline := time.Now().Add(forwardTimeout)
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		if observeOutcomes {
			observation = &forwardingObservation{
				client:   r.Context(),
				forward:  ctx,
				deadline: deadline,
				upload:   r.ContentLength != 0,
				unread:   max(r.ContentLength, 0), // Chunked bodies were buffered above.
			}
			ctx = context.WithValue(ctx, observationKey{}, observation)
			w = forwardWriter{ResponseWriter: w, observation: observation}
		}
		forwarded := r.WithContext(ctx)
		if observation != nil && observation.unread > 0 {
			forwarded.Body = forwardBody{ReadCloser: r.Body, observation: observation, operation: clientRead}
		}
		if cfg.HALB != nil {
			defer registry.ReserveUnits(backend.Name, cfg.HALB.CostUnits.forClass(class))()
		} else {
			defer registry.Reserve(backend.Name)()
		}
		proxy.ServeHTTP(w, forwarded)
		returned = true
		if copied != nil && copied.bodyComplete && !copied.writeFailed && r.Context().Err() == nil {
			observer.Observe(class, backend, time.Since(start))
		}
	})
}

// ReverseProxy can return after a copy error when used outside an http.Server.
// Track EOF and downstream writes so those incomplete responses are excluded too.
type responseCopy struct {
	http.ResponseWriter
	bodyComplete bool
	writeFailed  bool
}

func (w *responseCopy) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseCopy) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.writeFailed = w.writeFailed || n != len(p) || err != nil
	return n, err
}

type observedBody struct {
	io.ReadCloser
	copied *responseCopy
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.copied.bodyComplete = err == io.EOF
	return n, err
}

func newDialer(cfg TransportConfig) *net.Dialer {
	return &net.Dialer{Timeout: time.Duration(cfg.DialTimeoutMS) * time.Millisecond}
}

func newTransport(cfg TransportConfig) *http.Transport {
	dialer := newDialer(cfg)
	// HTTP/2 has separate retry behavior. Use HTTP/1.1 for all upstreams.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   dialer.Timeout,
		ResponseHeaderTimeout: time.Duration(cfg.ResponseHeaderTimeoutMS) * time.Millisecond,
		IdleConnTimeout:       time.Duration(cfg.IdleConnTimeoutMS) * time.Millisecond,
		MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
		DisableCompression:    true,
		Protocols:             protocols,
	}
}

func NewServer(cfg Config, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: time.Duration(cfg.Server.ReadHeaderTimeoutMS) * time.Millisecond,
		ReadTimeout:       time.Duration(cfg.Server.ReadTimeoutMS) * time.Millisecond,
		WriteTimeout:      time.Duration(cfg.Server.WriteTimeoutMS) * time.Millisecond,
		IdleTimeout:       time.Duration(cfg.Server.IdleTimeoutMS) * time.Millisecond,
	}
}

// innermost returns the server's own writer under any wrappers. MaxBytesReader
// closes an oversized request's connection only when it is given that writer.
func innermost(w http.ResponseWriter) http.ResponseWriter {
	for {
		wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return w
		}
		w = wrapper.Unwrap()
	}
}

func writeEmpty(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}
