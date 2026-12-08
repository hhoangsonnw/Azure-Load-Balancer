// Package labui serves the local CloudAdapt controls and observations.
package labui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/jsonkeys"
)

const sampleInterval = time.Second

// Listen always binds IPv4 loopback. A zero port selects a free port.
func Listen(port int) (net.Listener, error) {
	return net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
}

type Server struct {
	hostPort string
	assets   *os.Root
	lab      lab
	traffic  *traffic

	// The gate protects ownership, Docker operations and the observation history.
	gate    sync.Mutex
	tracker tracker

	mu             sync.Mutex
	current        state
	pendingTraffic *operation
	closing        bool
}

func New(root string, port int) (*Server, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	dist := filepath.Join(root, "ui", "dist")
	path, err := filepath.EvalSymlinks(dist)
	if err != nil {
		return nil, err
	}
	if path != dist {
		return nil, errors.New("ui/dist must be inside this checkout")
	}
	assets, err := os.OpenRoot(dist)
	if err != nil {
		return nil, err
	}
	return &Server{
		hostPort: strconv.Itoa(port), assets: assets, lab: newLab(root),
		current: unread(ownership{Detail: "Checking lab ownership."}),
		traffic: newTraffic(localClient()),
	}, nil
}

// Run acquires ownership once and samples until ctx is canceled.
func (s *Server) Run(ctx context.Context) {
	s.gate.Lock()
	if ctx.Err() == nil && !s.isClosing() {
		s.acquire(ctx)
	}
	s.gate.Unlock()
	tick := time.NewTicker(sampleInterval)
	defer tick.Stop()
	for ctx.Err() == nil {
		if s.gate.TryLock() {
			if s.lab.lock != nil {
				s.sample(ctx)
			}
			s.gate.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Close stops traffic and drains any operation before releasing ownership.
func (s *Server) Close() {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.traffic.close()
	s.gate.Lock()
	defer s.gate.Unlock()
	s.lose(ownership{Detail: "The helper is shutting down."})
	_ = s.assets.Close()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	if r.Host != "127.0.0.1:"+s.hostPort && r.Host != "localhost:"+s.hostPort {
		replyError(w, http.StatusForbidden, "Invalid Host.")
		return
	}
	switch r.Method {
	case http.MethodGet:
		switch {
		case !strings.HasPrefix(r.RequestURI, "/"):
			replyError(w, http.StatusBadRequest, "Use an origin-form request target.")
		case r.URL.Path == "/api/state":
			s.mu.Lock()
			out := s.current
			if s.traffic != nil {
				out.Traffic = s.traffic.read()
				if out.Ownership.Held && *out.Traffic.Rate > 0 {
					out.ResetNeeded = new(true)
				}
			}
			s.mu.Unlock()
			reply(w, http.StatusOK, out)
		case strings.HasPrefix(r.URL.Path, "/api/"):
			replyError(w, http.StatusMethodNotAllowed, "Use POST for lab operations.")
		default:
			s.serveAsset(w, r)
		}
	case http.MethodPost:
		s.post(w, r)
	default:
		replyError(w, http.StatusMethodNotAllowed, "Only GET and POST are supported.")
	}
}

func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	if s.assets != nil && fs.ValidPath(name) {
		info, err := s.assets.Stat(name)
		if err == nil && info.Mode().IsRegular() {
			file, err := s.assets.Open(name)
			if err == nil {
				defer file.Close()
				http.ServeContent(w, r, info.Name(), info.ModTime(), file)
				return
			}
		}
	}
	http.NotFound(w, r)
}

type operation struct {
	path, worker, action, policy, fault, capacity, mix string
	delay, rate                                        int
	passive, confirm                                   bool
}

func field[T any](m map[string]json.RawMessage, key string, out *T) bool {
	var value *T
	if json.Unmarshal(m[key], &value) != nil || value == nil {
		return false
	}
	*out = *value
	return true
}

// Choose the spelling from the allowlist before it can reach a command.
func choice(m map[string]json.RawMessage, key string, out *string, choices ...string) bool {
	var input string
	if !field(m, key, &input) {
		return false
	}
	i := slices.Index(choices, input)
	if i < 0 {
		return false
	}
	*out = choices[i]
	return true
}

func decodeOperation(path string, body []byte) (operation, bool) {
	op := operation{path: path}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil || m == nil || jsonkeys.Check(body, false) != nil {
		return op, false
	}
	switch path {
	case "/api/retry":
		return op, len(m) == 0
	case "/api/reset":
		valid := len(m) == 1 && field(m, "confirm", &op.confirm)
		return op, valid && op.confirm
	case "/api/traffic":
		valid := len(m) == 2 && field(m, "rate", &op.rate) && op.rate >= 0 && op.rate <= maxRate &&
			choice(m, "mix", &op.mix, "light", "cpu", "io", "mixed")
		return op, valid
	case "/api/proxy":
		valid := len(m) == 2 && choice(m, "policy", &op.policy, policies...) && field(m, "passive", &op.passive)
		return op, valid
	case "/api/worker", "/api/fault", "/api/capacity":
		if !choice(m, "worker", &op.worker, workers[:]...) {
			return op, false
		}
		switch path {
		case "/api/worker":
			valid := len(m) == 2 && choice(m, "action", &op.action, "stop", "start", "not_ready", "ready")
			return op, valid
		case "/api/capacity":
			valid := len(m) == 2 && choice(m, "capacity", &op.capacity, "full", "half", "quarter")
			return op, valid
		default:
			if !choice(m, "fault", &op.fault, "slow", "errors", "off") {
				return op, false
			}
			if op.fault == "slow" {
				valid := len(m) == 3 && field(m, "delay_ms", &op.delay)
				return op, valid && op.delay >= 1 && op.delay <= maxDelay
			}
			return op, len(m) == 2
		}
	default:
		return op, false
	}
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	origins, sites := r.Header.Values("Origin"), r.Header.Values("Sec-Fetch-Site")
	if len(origins) != 1 || origins[0] != "http://"+r.Host ||
		(len(sites) != 0 && (len(sites) != 1 || sites[0] != "same-origin")) {
		replyError(w, http.StatusForbidden, "Invalid request origin.")
		return
	}
	if !strings.HasPrefix(r.RequestURI, "/") {
		replyError(w, http.StatusBadRequest, "Use an origin-form request target.")
		return
	}
	if types := r.Header.Values("Content-Type"); len(types) != 1 || types[0] != "application/json" {
		replyError(w, http.StatusUnsupportedMediaType, "Use application/json.")
		return
	}
	switch r.URL.EscapedPath() {
	case "/api/sandbox":
		postSandbox(w, r)
		return
	case "/api/retry", "/api/reset", "/api/traffic", "/api/proxy", "/api/worker", "/api/fault", "/api/capacity":
	default:
		replyError(w, http.StatusNotFound, "Unknown operation.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	op, valid := decodeOperation(r.URL.Path, body)
	if err != nil || !valid {
		replyError(w, http.StatusBadRequest, "Invalid operation body.")
		return
	}

	s.mu.Lock()
	switch {
	case s.closing:
		err = errors.New("The helper is shutting down.")
	case op.path == "/api/traffic" && op.rate == 0:
		s.pendingTraffic = nil
		s.traffic.set(0, op.mix)
		s.mu.Unlock()
		replyOK(w, "Traffic updated.")
		return
	case s.current.Busy != "":
		err = errors.New("busy")
	case !s.current.Ownership.Held && op.path != "/api/retry":
		err = errors.New(s.current.Ownership.Detail)
	case op.path == "/api/traffic":
		s.pendingTraffic = &op
		s.mu.Unlock()
		if s.gate.TryLock() {
			s.checkTraffic(r.Context())
			s.gate.Unlock()
		}
		s.mu.Lock()
		own := s.current.Ownership
		s.mu.Unlock()
		if !own.Held {
			replyError(w, http.StatusConflict, own.Detail)
		} else {
			replyOK(w, "Traffic updated.")
		}
		return
	default:
		s.current.Busy = strings.TrimPrefix(op.path, "/api/")
		s.current.LastError = ""
	}
	s.mu.Unlock()
	if err != nil {
		replyError(w, http.StatusConflict, err.Error())
		return
	}

	note, status, err := s.operate(op)
	s.mu.Lock()
	s.current.Busy = ""
	if err != nil {
		s.current.LastError = err.Error()
	}
	s.mu.Unlock()
	if err != nil {
		replyError(w, status, err.Error())
		return
	}
	replyOK(w, note)
}

func (s *Server) acquire(ctx context.Context) ownership {
	if s.lab.lock != nil {
		return ownership{Held: true}
	}
	own := s.lab.acquire()
	if own.Held {
		ctx, cancel := context.WithTimeout(ctx, sampleInterval)
		defer cancel()
		_, _, own = s.lab.inspect(ctx)
	}
	if !own.Held {
		s.lose(own)
	} else {
		s.mu.Lock()
		s.current.Ownership = own
		s.mu.Unlock()
	}
	return own
}

// checkTraffic runs under the gate. If a sample holds the gate, that sample
// checks the labels and applies the accepted setting instead.
func (s *Server) checkTraffic(ctx context.Context) {
	if s.lab.lock == nil || s.isClosing() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, sampleInterval)
	defer cancel()
	_, _, own := s.lab.inspect(ctx)
	if !own.Held {
		if ctx.Err() != context.Canceled {
			s.lose(own)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyTraffic()
}

func (s *Server) applyTraffic() {
	if op := s.pendingTraffic; op != nil && !s.closing {
		s.traffic.set(op.rate, op.mix)
		s.pendingTraffic = nil
	}
}

func (s *Server) stopTraffic() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingTraffic = nil
	s.traffic.set(0, "")
	s.traffic.work.Wait()
}

func (s *Server) lose(own ownership) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingTraffic = nil
	s.traffic.set(0, "")
	s.traffic.work.Wait()
	s.lab.release()
	s.tracker = tracker{}
	next := unread(own)
	next.Busy, next.LastError = s.current.Busy, s.current.LastError
	s.current = next
}

func (s *Server) operate(op operation) (string, int, error) {
	s.gate.Lock()
	defer s.gate.Unlock()
	ctx := context.Background() // A browser disconnect must not interrupt a mutation.
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return "", http.StatusConflict, errors.New("The helper is shutting down.")
	}
	if op.path == "/api/retry" {
		if own := s.acquire(ctx); !own.Held {
			return "", http.StatusConflict, errors.New(own.Detail)
		}
		s.sample(ctx)
		s.mu.Lock()
		own := s.current.Ownership
		s.mu.Unlock()
		if !own.Held {
			return "", http.StatusConflict, errors.New(own.Detail)
		}
		return "Lab ownership confirmed.", http.StatusOK, nil
	}
	if s.lab.lock == nil {
		return "", http.StatusConflict, errors.New("Lab ownership was lost.")
	}
	containers, _, own := s.lab.inspect(ctx)
	if !own.Held {
		s.lose(own)
		return "", http.StatusConflict, errors.New(own.Detail)
	}
	if op.path == "/api/reset" {
		s.stopTraffic()
	}
	note, err := s.lab.apply(ctx, op, containers, &s.tracker)
	if op.path == "/api/reset" {
		s.stopTraffic()
	}
	// Refresh the snapshot even if the operation failed after changing the lab.
	s.sample(ctx)
	if err != nil {
		return "", http.StatusConflict, err
	}
	return note, http.StatusOK, nil
}

func replyOK(w http.ResponseWriter, note string) {
	reply(w, http.StatusOK, struct {
		OK   bool   `json:"ok"`
		Note string `json:"note"`
	}{true, note})
}

func replyError(w http.ResponseWriter, status int, message string) {
	reply(w, status, map[string]string{"error": message})
}

func reply(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
