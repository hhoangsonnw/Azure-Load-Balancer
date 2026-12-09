package labui

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const window = 10 * time.Second

type state struct {
	Ownership   ownership      `json:"ownership"`
	ReadAt      *time.Time     `json:"read_at"`
	Busy        string         `json:"busy"`
	LastError   string         `json:"last_error"`
	Proxy       proxyState     `json:"proxy"`
	Traffic     trafficState   `json:"traffic"`
	Workers     [3]workerState `json:"workers"`
	Events      []event        `json:"events"`
	Monitoring  monitoring     `json:"monitoring"`
	ResetNeeded *bool          `json:"reset_needed"`
}

type proxyState struct {
	Process        *string  `json:"process"`
	Policy         *string  `json:"policy"`
	Passive        *bool    `json:"passive"`
	Config         *string  `json:"config"`
	MetricsOK      *bool    `json:"metrics_ok"`
	WindowSeconds  *int     `json:"window_s"`
	UnroutedErrors *float64 `json:"unrouted_errors"`
}

type workerState struct {
	Name        string   `json:"name"`
	Process     *string  `json:"process"`
	Readiness   *string  `json:"readiness"`
	NotReadySet *bool    `json:"not_ready_set"`
	Capacity    *string  `json:"capacity"`
	FaultMode   *string  `json:"fault_mode"`
	DelayMS     *int     `json:"delay_ms"`
	FaultActive *bool    `json:"fault_active"`
	Passive     *string  `json:"passive"`
	Gets        *string  `json:"gets"`
	GetsReason  *string  `json:"gets_reason"`
	Routed      *float64 `json:"routed"`
	NewRouted   *float64 `json:"new_routed"`
	Share       *float64 `json:"share"`
	AvgMS       *float64 `json:"avg_ms"`
	Errors      *float64 `json:"errors"`
}

type event struct {
	Time           time.Time `json:"time"`
	Source         string    `json:"source"`
	Text           string    `json:"text"`
	proxyRun       uint64
	seq            uint64
	blockedThrough uint64
}

type monitoring struct {
	Grafana    *bool `json:"grafana"`
	Prometheus *bool `json:"prometheus"`
}

func unread(own ownership) state {
	s := state{Ownership: own, Events: []event{}}
	for i, name := range workers {
		s.Workers[i].Name = name
	}
	return s
}

type tracker struct {
	logs         map[string]logState
	proxyStart   string
	proxyRun     uint64
	proxyLogs    proxyLogs
	passive      [3]passiveWorker
	events       []event
	trimmedProxy event
	window       []scrape
}

func (s *Server) sample(ctx context.Context) {
	inspectCtx, cancel := context.WithTimeout(ctx, sampleInterval)
	containers, monitoring, own := s.lab.inspect(inspectCtx)
	cancel()
	if !own.Held {
		if !s.isClosing() {
			s.lose(own)
		}
		return
	}
	next := s.tracker.observe(ctx, &s.lab, containers, monitoring)
	s.mu.Lock()
	defer s.mu.Unlock()
	next.Busy, next.LastError = s.current.Busy, s.current.LastError
	s.current = next
	s.applyTraffic()
}

func (s *Server) isClosing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing
}

func (t *tracker) observe(ctx context.Context, l *lab, containers map[string]container, monitor monitoring) state {
	next := unread(ownership{Held: true})
	next.Monitoring = monitor
	if t.logs == nil {
		t.logs = make(map[string]logState)
	}
	p := containers["proxy"]
	next.Proxy.Process = p.process()
	if policy := flagValue(p.Cmd, "policy"); slices.Contains(policies, policy) {
		next.Proxy.Policy = new(policy)
	}
	config, passive, cooldown := l.proxySettings(p)
	next.Proxy.Config, next.Proxy.Passive = config, passive
	if start := p.startKey(); start != t.proxyStart {
		t.proxyStart = start
		t.proxyRun++
		t.proxyLogs = proxyLogs{}
		t.passive, t.window = [3]passiveWorker{}, nil
	}

	workersCtx, cancel := context.WithTimeout(ctx, sampleInterval)
	defer cancel()
	for i, name := range workers {
		w, c := &next.Workers[i], containers[name]
		w.Process, w.Capacity = c.process(), capacityOf(c)
		cfg := l.workerSettings(c)
		if cfg.mode != "" {
			w.FaultMode = new(cfg.mode)
		}
		if cfg.mode == "slow" {
			w.DelayMS = new(cfg.delay)
		}
		logs, events, err := l.workerLogs(workersCtx, name, c, t.logs[name])
		if err == nil {
			t.logs[name] = logs
			t.events = append(t.events, events...)
			w.NotReadySet, w.FaultActive = new(logs.notReady), new(logs.active)
			if logs.active && cfg.mode == "none" {
				w.FaultMode = new("errors")
			}
		}
	}
	if p.State.Status == "running" {
		sample, err := l.readMetrics(workersCtx)
		next.Proxy.MetricsOK = new(err == nil)
		if err == nil {
			t.recordMetrics(&next, sample)
		} else {
			t.window = nil
		}
	} else {
		t.window = nil
	}
	if p.State.Status == "running" {
		proxyCtx, cancel := context.WithTimeout(ctx, sampleInterval)
		defer cancel()
		t.observeProxy(proxyCtx, l, p, &next)
	}

	deriveGets(&next, t.passive, time.Now(), cooldown)
	// Keep the latest visible events. The per-process cursors retain their position
	// independently of the timeline.
	t.orderEvents()
	next.Events = append(next.Events, t.events...)
	next.ResetNeeded = resetNeeded(next, p.Cmd)
	return next
}

func (t *tracker) orderEvents() {
	slices.SortStableFunc(t.events, func(a, b event) int { return a.Time.Compare(b.Time) })
	var proxy []event
	for _, e := range t.events {
		if e.Source == "proxy" {
			proxy = append(proxy, e)
		}
	}
	// Concurrent requests can log out of order, and proxy sequence numbers restart with the process.
	slices.SortStableFunc(proxy, func(a, b event) int {
		if a.proxyRun != b.proxyRun {
			return cmp.Compare(a.proxyRun, b.proxyRun)
		}
		return cmp.Compare(a.seq, b.seq)
	})
	kept := t.events[:0]
	previousProxy := &t.trimmedProxy
	for _, e := range t.events {
		if e.Source != "proxy" {
			kept = append(kept, e)
			continue
		}
		e, proxy = proxy[0], proxy[1:]
		// Gaps can contain a different proxy event, even if it never gets a timeline row.
		if e.blockedThrough != 0 && previousProxy.blockedThrough != 0 &&
			e.proxyRun == previousProxy.proxyRun && e.seq == previousProxy.blockedThrough+1 &&
			e.Text == previousProxy.Text {
			previousProxy.blockedThrough = e.blockedThrough
			continue
		}
		kept = append(kept, e)
		previousProxy = &kept[len(kept)-1]
	}
	t.events = kept
	if len(t.events) > maxRate {
		excess := len(t.events) - maxRate
		// Remember the last trimmed proxy row so later reads can extend its run.
		for _, e := range slices.Backward(t.events[:excess]) {
			if e.Source == "proxy" {
				t.trimmedProxy = e
				break
			}
		}
		t.events = slices.Delete(t.events, 0, excess)
	}
}

func flagValue(cmd []string, name string) string {
	var value string
	for i, arg := range cmd {
		flag, inline, ok := strings.Cut(strings.TrimPrefix(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") || strings.TrimPrefix(flag, "-") != name {
			continue
		}
		if ok {
			value = inline
		} else if name == "assignment-log" {
			value = "true"
		} else if i+1 < len(cmd) {
			value = cmd[i+1]
		}
	}
	return value
}

func (l *lab) proxySettings(c container) (*string, *bool, time.Duration) {
	source := c.mounted(proxyConfig)
	if source == "" {
		return nil, nil, 0
	}
	relative := strings.TrimPrefix(source, l.root+string(os.PathSeparator))
	kind := "unknown"
	switch relative {
	case "config/proxy.compose.json":
		kind = "lab"
	case frozenConfig("rr", true), frozenConfig("rr", false), frozenConfig("lrt-decay", true), frozenConfig("lrt-decay", false):
		kind = "frozen"
	}
	if kind == "unknown" {
		return new(kind), nil, 0
	}
	data, err := os.ReadFile(filepath.Join(l.root, relative))
	if err != nil {
		return new(kind), nil, 0
	}
	var cfg struct {
		Passive *struct {
			CooldownMS int `json:"cooldown_ms"`
		} `json:"passive_health"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return new(kind), nil, 0
	}
	if cfg.Passive == nil {
		return new(kind), new(false), 0
	}
	if cfg.Passive.CooldownMS <= 0 {
		return new(kind), nil, 0
	}
	return new(kind), new(true), time.Duration(cfg.Passive.CooldownMS) * time.Millisecond
}

func resetNeeded(s state, cmd []string) *bool {
	unknown := false
	changed := func(observed, want *string) bool {
		if observed == nil {
			unknown = true
			return false
		}
		return *observed != *want
	}
	boolean := func(value *bool) bool {
		if value == nil {
			unknown = true
			return false
		}
		return *value
	}
	p := s.Proxy
	if changed(p.Process, new("running")) || changed(p.Policy, new("rr")) ||
		changed(p.Config, new("lab")) || boolean(p.Passive) {
		return new(true)
	}
	if len(cmd) == 0 {
		unknown = true
	} else if flagValue(cmd, "assignment-log") != "true" || flagValue(cmd, "seed") != "1" {
		return new(true)
	}
	for _, w := range s.Workers {
		if changed(w.Process, new("running")) || changed(w.Capacity, new("full")) ||
			changed(w.FaultMode, new("none")) || boolean(w.FaultActive) || boolean(w.NotReadySet) {
			return new(true)
		}
	}
	if unknown {
		return nil
	}
	return new(false)
}

func (c container) startKey() string {
	return c.ID + "/" + c.State.StartedAt.Format(time.RFC3339Nano)
}

type logState struct {
	start    string
	since    time.Time
	lines    int
	notReady bool
	active   bool
}

type logLine struct {
	time time.Time
	text string
}

func (l *lab) readLogs(ctx context.Context, service string, c container, old logState) (logState, []logLine, error) {
	start := c.startKey()
	if c.State.StartedAt.IsZero() {
		return old, nil, fmt.Errorf("Docker did not report the start time of %s", service)
	}
	if old.start != start {
		old = logState{start: start, since: c.State.StartedAt}
	}
	data, err := l.dockerCommand(ctx, false, true, "logs", "--timestamps", "--since", old.since.Format(time.RFC3339Nano), dockerName(service))
	if err != nil {
		return old, nil, err
	}
	var lines []logLine
	next := old
	seen := 0
	for raw := range strings.Lines(string(data)) {
		ts, text, ok := strings.Cut(strings.TrimSuffix(raw, "\n"), " ")
		when, err := time.Parse(time.RFC3339Nano, ts)
		if !ok || err != nil {
			return old, nil, fmt.Errorf("Docker returned a log line without a valid timestamp for %s", service)
		}
		if when.Before(old.since) {
			continue
		}
		if when.Equal(old.since) {
			seen++
			if seen <= old.lines {
				continue
			}
		}
		lines = append(lines, logLine{when, text})
		if when.After(next.since) {
			next.since, next.lines = when, 0
		}
		if when.Equal(next.since) {
			next.lines++
		}
	}
	return next, lines, nil
}

func (l *lab) workerLogs(ctx context.Context, name string, c container, old logState) (logState, []event, error) {
	next, lines, err := l.readLogs(ctx, name, c, old)
	if err != nil {
		return next, nil, err
	}
	var events []event
	for _, line := range lines {
		var text string
		switch line.text {
		case "readiness fault set=true":
			next.notReady, text = true, "Readiness fault set"
		case "readiness fault set=false":
			next.notReady, text = false, "Readiness fault cleared"
		default:
			if strings.HasPrefix(line.text, "readiness fault set=") {
				return old, nil, fmt.Errorf("Docker returned an unreadable readiness log for %s", name)
			}
			if !strings.HasPrefix(strings.TrimSpace(line.text), "{") {
				continue
			}
			var entry struct{ Event string }
			if err := json.Unmarshal([]byte(line.text), &entry); err != nil {
				return old, nil, fmt.Errorf("Docker returned an unreadable structured log for %s: %w", name, err)
			}
			switch entry.Event {
			case "workload_fault_activate":
				next.active, text = true, "Workload fault activated"
			case "workload_fault_deactivate":
				next.active, text = false, "Workload fault deactivated"
			case "workload_fault_burst_used_up":
				text = "Workload fault burst used up"
			}
		}
		if text != "" {
			events = append(events, event{Time: line.time.UTC(), Source: name, Text: text})
		}
	}
	return next, events, nil
}

type passiveWorker struct {
	mode  string
	since time.Time
	seq   uint64
}

type passiveEvent struct {
	Event, Backend, Outcome string
	Time                    time.Time
	Seq                     uint64
	Ready                   *bool
}

func (t *tracker) trackPassive(entries []passiveEvent) {
	slices.SortStableFunc(entries, func(a, b passiveEvent) int { return cmp.Compare(a.Seq, b.Seq) })
	for _, e := range entries {
		i := slices.Index(workers[:], e.Backend)
		if e.Seq == 0 || e.Time.IsZero() {
			continue
		}
		var text, mode string
		var blockedThrough uint64
		switch e.Event {
		case "ejected":
			text, mode = "set aside", "set_aside"
		case "half_open":
			mode = "being_tried"
		case "probe_start":
			text, mode = "being tried", "being_tried"
		case "probe_result":
			if e.Outcome == "backend_failure" {
				text, mode = "test request failed, set aside again", "set_aside"
			} else if e.Outcome != "success" {
				text, mode = "test request incomplete", "being_tried"
			}
		case "closed":
			text, mode = "returned to normal", "normal"
		case "ejection_blocked":
			text = "was not set aside because the limit of set-aside workers was already reached"
			if i >= 0 {
				blockedThrough = e.Seq
			}
		case "readiness_changed":
			text = "readiness changed"
			if e.Ready != nil {
				if *e.Ready {
					text = "passed its readiness check"
				} else {
					text = "failed its readiness check"
				}
			}
		case "fail_open_start":
			text = "fail-open routing started"
		case "fail_open_end":
			text = "fail-open routing ended"
		}
		if i >= 0 && mode != "" && e.Seq > t.passive[i].seq {
			t.passive[i] = passiveWorker{mode: mode, since: e.Time, seq: e.Seq}
		}
		if text != "" {
			if i >= 0 {
				text = e.Backend + " " + text
			}
			t.events = append(t.events, event{
				Time: e.Time.UTC(), Source: "proxy", Text: text,
				proxyRun: t.proxyRun, seq: e.Seq, blockedThrough: blockedThrough,
			})
		}
	}
}

type proxyCursor struct {
	since time.Time
	lines int // Number of records from the since anchor through the last read record.
}

type proxyLogs struct {
	cursor           proxyCursor
	tail, recovering bool
	gap              bool
}

type proxyBatch struct {
	old, next proxyCursor
	line      []byte
	entries   []passiveEvent
	count     int
	replay    int
}

const proxyEventPrefix = `{"event":`

func (b *proxyBatch) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) != 0 {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		// The timestamp and first JSON key distinguish events from assignments.
		prefix := min(len(part), max(0, len(time.RFC3339Nano)+1+len(proxyEventPrefix)-len(b.line)))
		b.line = append(b.line, part[:prefix]...)
		if _, body, ok := bytes.Cut(b.line, []byte{' '}); ok && bytes.HasPrefix(body, []byte(proxyEventPrefix)) {
			b.line = append(b.line, part[prefix:min(len(part), prefix+bufio.MaxScanTokenSize-len(b.line))]...)
		}
		if complete {
			if err := b.finishLine(); err != nil {
				return n - len(p), err
			}
		}
		p = rest
	}
	return n, nil
}

func (b *proxyBatch) finishLine() error {
	stamp, body, ok := bytes.Cut(b.line, []byte{' '})
	when, err := time.Parse(time.RFC3339Nano, string(stamp))
	if !ok || err != nil {
		return errors.New("Docker returned a proxy log line without a valid timestamp")
	}
	b.line = b.line[:0]
	if b.count == 0 {
		if when.Before(b.old.since) {
			return nil
		}
		if when.Equal(b.old.since) {
			b.replay = b.old.lines
		}
	}
	b.count++
	if when.After(b.next.since) {
		b.next = proxyCursor{since: when}
	}
	b.next.lines++
	if b.count > b.replay && bytes.HasPrefix(body, []byte(proxyEventPrefix)) {
		var e passiveEvent
		if err := json.Unmarshal(body, &e); err != nil {
			return fmt.Errorf("Docker returned an unreadable proxy event: %w", err)
		}
		b.entries = append(b.entries, e)
	}
	return nil
}

func (p *proxyLogs) read(ctx context.Context, l *lab, c container) ([]passiveEvent, bool, error) {
	if c.State.StartedAt.IsZero() {
		return nil, false, errors.New("Docker did not report the start time of the proxy")
	}
	if p.cursor.since.IsZero() {
		p.cursor.since = c.State.StartedAt
	}
	args := []string{"logs", "--timestamps", "--since", p.cursor.since.Format(time.RFC3339Nano)}
	limit := 0
	if p.tail {
		limit = maxRate
	}
	for {
		batch := proxyBatch{old: p.cursor, next: proxyCursor{since: p.cursor.since}}
		readArgs := args
		if limit != 0 {
			readArgs = append(readArgs, "--tail", strconv.Itoa(limit))
		}
		// Docker returns a suffix starting at the first timestamp at or after
		// --since. Sharing one pipe preserves that order even when timestamps
		// from the two streams interleave.
		err := l.runDocker(ctx, false, &batch, &batch, append(readArgs, dockerName("proxy"))...)
		if err == nil && len(batch.line) != 0 {
			err = batch.finishLine()
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && flagValue(c.Cmd, "assignment-log") == "true" {
				p.tail, p.recovering = true, true
			}
			return nil, false, err
		}
		lostAnchor := p.cursor.lines != 0 && (batch.replay == 0 || batch.count < batch.replay)
		possiblyTruncated := lostAnchor || (limit != 0 && batch.count >= limit)
		if limit != 0 && possiblyTruncated && !p.recovering {
			// The default Docker log driver scans from the beginning for an
			// uncapped read. Grow the tail until it covers the cursor so a
			// normal batch still has no line limit.
			if batch.count >= limit {
				limit *= 2
			} else {
				// The anchor may have rotated out of the logfile.
				limit = 0
			}
			continue
		}
		p.recovering = false
		if batch.count != 0 {
			p.cursor = batch.next
		}
		return batch.entries, possiblyTruncated, nil
	}
}

func (t *tracker) observeProxy(ctx context.Context, l *lab, c container, next *state) {
	if next.Proxy.Passive == nil {
		return
	}
	if !*next.Proxy.Passive {
		for i := range next.Workers {
			next.Workers[i].Passive = new("off")
		}
	}
	entries, gap, err := t.proxyLogs.read(ctx, l, c)
	if err != nil {
		return
	}
	if gap {
		t.proxyLogs.gap = true
		t.passive = [3]passiveWorker{}
	}
	t.trackPassive(entries)
	if *next.Proxy.Passive {
		for i, p := range t.passive {
			mode := p.mode
			if mode == "" {
				if t.proxyLogs.gap {
					continue
				}
				mode = "normal" // No passive transition in the log since this process started.
			}
			next.Workers[i].Passive = new(mode)
		}
	}
}

func deriveGets(s *state, passive [3]passiveWorker, now time.Time, cooldown time.Duration) {
	var modes [3]string
	var closed, open, unknown bool
	for i, w := range s.Workers {
		if w.Readiness == nil {
			unknown = true
			continue
		}
		if *w.Readiness == "unhealthy" {
			continue
		}
		if w.Passive == nil {
			unknown = true
			continue
		}
		modes[i] = *w.Passive
		if modes[i] == "set_aside" && cooldown > 0 && !now.Before(passive[i].since.Add(cooldown)) {
			// The router will promote the worker on the next eligible request.
			modes[i] = "being_tried"
		}
		closed = closed || modes[i] == "normal"
		open = open || modes[i] == "set_aside"
	}
	for i := range s.Workers {
		w := &s.Workers[i]
		switch {
		case w.Readiness == nil:
		case *w.Readiness == "unhealthy":
			w.Gets, w.GetsReason = new("no"), new("Not ready: the proxy's readiness check fails.")
		case modes[i] == "off" || modes[i] == "normal":
			w.Gets, w.GetsReason = new("yes"), new("")
		case modes[i] == "being_tried" && (closed || open):
			w.Gets, w.GetsReason = new("test_only"), new("The proxy sends one passive health test request at a time.")
		case modes[i] == "set_aside" && closed:
			w.Gets, w.GetsReason = new("no"), new("Passive health set this worker aside.")
		case modes[i] != "" && !unknown:
			w.Gets, w.GetsReason = new("fail_open"), new("No ready worker is available for normal routing.")
		}
		if w.Process != nil && *w.Process == "stopped" {
			w.GetsReason = new("Stopped.")
		}
	}
}

type counters struct {
	routed, errors, duration, completed float64
}

type scrape struct {
	at        time.Time
	start     *float64
	readiness [3]*string
	workers   [3]counters
	unrouted  float64
}

var (
	backendLabel = regexp.MustCompile(`(?:^|,)backend="(worker[123]|none)"(?:,|$)`)
	statusLabel  = regexp.MustCompile(`(?:^|,)code="([0-9]{3}|aborted)"(?:,|$)`)
)

func parseMetrics(body io.Reader) (scrape, error) {
	var s scrape
	lines := bufio.NewScanner(body)
	for lines.Scan() {
		if value, ok := strings.CutPrefix(lines.Text(), "process_start_time_seconds "); ok {
			start, err := strconv.ParseFloat(value, 64)
			if err == nil && start > 0 && !math.IsInf(start, 0) {
				s.start = new(start)
			}
			continue
		}
		name, rest, ok := strings.Cut(lines.Text(), "{")
		switch name {
		case "proxy_backend_state", "proxy_routing_decisions_total", "proxy_request_duration_seconds_sum",
			"proxy_request_duration_seconds_count", "proxy_requests_total":
		default:
			continue
		}
		labels, number, end := strings.Cut(rest, "} ")
		match := backendLabel.FindStringSubmatch(labels)
		if !ok || !end || match == nil {
			return s, fmt.Errorf("invalid %s sample", name)
		}
		value, err := strconv.ParseFloat(number, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return s, fmt.Errorf("invalid %s value", name)
		}
		worker := slices.Index(workers[:], match[1])
		if worker < 0 && name != "proxy_requests_total" {
			continue
		}
		switch name {
		case "proxy_backend_state":
			if value > 2 || math.Trunc(value) != value || s.readiness[worker] != nil {
				return s, fmt.Errorf("invalid %s readiness", match[1])
			}
			s.readiness[worker] = new([...]string{"unhealthy", "recovering", "healthy"}[int(value)])
		case "proxy_routing_decisions_total":
			s.workers[worker].routed += value
		case "proxy_request_duration_seconds_sum":
			s.workers[worker].duration += value
		case "proxy_request_duration_seconds_count":
			s.workers[worker].completed += value
		case "proxy_requests_total":
			code := statusLabel.FindStringSubmatch(labels)
			if code == nil {
				return s, fmt.Errorf("request counter missing status code")
			}
			if code[1] == "aborted" || code[1] >= "400" {
				if worker < 0 {
					s.unrouted += value
				} else {
					s.workers[worker].errors += value
				}
			}
		}
	}
	if err := lines.Err(); err != nil {
		return s, err
	}
	if slices.Contains(s.readiness[:], nil) {
		return s, fmt.Errorf("proxy scrape is missing worker readiness")
	}
	return s, nil
}

func (l *lab) readMetrics(ctx context.Context) (scrape, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyURL+"/metrics", nil)
	if err != nil {
		return scrape{}, err
	}
	res, err := l.client.Do(req)
	if err != nil {
		return scrape{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return scrape{}, fmt.Errorf("proxy metrics returned %d", res.StatusCode)
	}
	s, err := parseMetrics(res.Body)
	s.at = time.Now().UTC()
	return s, err
}

func delta(after, before float64) *float64 {
	if after < before {
		return nil
	}
	return new(after - before)
}

func (t *tracker) recordMetrics(next *state, current scrape) {
	next.ReadAt = new(current.at)
	next.Proxy.WindowSeconds = new(int(window / time.Second))
	for i, r := range current.readiness {
		next.Workers[i].Readiness = r
	}
	// A change in the process start reading, including its presence, starts a new window.
	if len(t.window) > 0 {
		previous := t.window[len(t.window)-1].start
		if previous != current.start && (previous == nil || current.start == nil || *previous != *current.start) {
			t.window = nil
		}
	}
	// Retain only reads within this proxy process and the rolling window.
	first := 0
	for first < len(t.window) && t.window[first].at.Before(current.at.Add(-window)) {
		first++
	}
	t.window = append(slices.Delete(t.window, 0, first), current)
	if len(t.window) < 2 {
		return
	}
	before, previous := t.window[0], t.window[len(t.window)-2]
	next.Proxy.UnroutedErrors = delta(current.unrouted, before.unrouted)
	var total float64
	allRouted := true
	for i, after := range current.workers {
		old := before.workers[i]
		w := &next.Workers[i]
		w.Routed, w.Errors = delta(after.routed, old.routed), delta(after.errors, old.errors)
		w.NewRouted = delta(after.routed, previous.workers[i].routed)
		if w.Routed != nil {
			total += *w.Routed
		} else {
			allRouted = false
		}
		if sum, count := delta(after.duration, old.duration), delta(after.completed, old.completed); sum != nil && count != nil && *count > 0 {
			w.AvgMS = new(*sum * 1000 / *count)
		}
	}
	if allRouted && total > 0 {
		for i := range next.Workers {
			w := &next.Workers[i]
			w.Share = new(*w.Routed / total)
		}
	}
}
