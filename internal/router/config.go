package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/jsonkeys"
)

type Class string

const (
	ClassLight Class = "light"
	ClassCPU   Class = "cpu"
	ClassIO    Class = "io"
)

const defaultForwardDeadlineMS = 15000
const defaultHALBSlowStartMS = 30000

// Backend and its URL are immutable after loading.
type Backend struct {
	Name   string
	URL    *url.URL
	Weight int
}

type Routes map[string]Class

// Classify matches the supplied path exactly.
func (r Routes) Classify(path string) (Class, bool) {
	class, ok := r[path]
	return class, ok
}

type Config struct {
	Listen        string
	Backends      []*Backend
	Routes        Routes
	Server        ServerConfig
	Transport     TransportConfig
	LRTEWMAAlpha  float64
	PassiveHealth *PassiveHealthConfig
	HALB          *HALBConfig
	LRTDecay      *LRTDecayConfig
}

type HALBConfig struct {
	ReferenceLatencyMS ClassValues[float64] `json:"reference_latency_ms"`
	CapacityUnits      int                  `json:"capacity_units"`
	CostUnits          ClassValues[int]     `json:"cost_units"`
	ErrorAwareness     bool                 `json:"error_awareness"`
	SlowStartMS        int                  `json:"slow_start_ms"`
	FixedWeights       bool                 `json:"fixed_weights,omitempty"`
	IgnoreRequestClass bool                 `json:"ignore_request_class,omitempty"`
	ScoreAllWorkers    bool                 `json:"score_all_workers,omitempty"`
}

type LRTDecayConfig struct {
	IdleMS int64 `json:"idle_ms"`
}

func (c LRTDecayConfig) IdleDuration() time.Duration {
	// Keep large valid intervals from overflowing into immediate expiry.
	if c.IdleMS > math.MaxInt64/int64(time.Millisecond) {
		return math.MaxInt64
	}
	return time.Duration(c.IdleMS) * time.Millisecond
}

// ClassValues holds one value per request class.
type ClassValues[T int | float64] struct {
	Light T `json:"light"`
	CPU   T `json:"cpu"`
	IO    T `json:"io"`
}

func (v ClassValues[T]) forClass(class Class) T {
	switch class {
	case ClassCPU:
		return v.CPU
	case ClassIO:
		return v.IO
	default:
		return v.Light
	}
}

type PassiveHealthConfig struct {
	ConsecutiveFailures int   `json:"consecutive_failures"`
	CooldownMS          int64 `json:"cooldown_ms"`
	MaxEjected          int   `json:"max_ejected"`
}

type ServerConfig struct {
	ReadHeaderTimeoutMS int64 `json:"read_header_timeout_ms"`
	ReadTimeoutMS       int64 `json:"read_timeout_ms"`
	WriteTimeoutMS      int64 `json:"write_timeout_ms"`
	IdleTimeoutMS       int64 `json:"idle_timeout_ms"`
	MaxRequestBytes     int64 `json:"max_request_bytes"`
}

type TransportConfig struct {
	DialTimeoutMS           int64 `json:"dial_timeout_ms"`
	ResponseHeaderTimeoutMS int64 `json:"response_header_timeout_ms"`
	ForwardDeadlineMS       int64 `json:"forward_deadline_ms"`
	IdleConnTimeoutMS       int64 `json:"idle_conn_timeout_ms"`
	MaxIdleConnsPerHost     int   `json:"max_idle_conns_per_host"`
}

func LoadConfig(r io.Reader) (Config, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if err := jsonkeys.Check(data, true); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	var fields *struct {
		Listen   json.RawMessage `json:"listen"`
		Backends []*struct {
			Name   string `json:"name"`
			URL    string `json:"url"`
			Weight *int   `json:"weight"`
		} `json:"backends"`
		Routes    Routes        `json:"routes"`
		Server    *ServerConfig `json:"server"`
		Transport *struct {
			TransportConfig
			ForwardDeadlineMS *int64 `json:"forward_deadline_ms"`
		} `json:"transport"`
		LRTEWMAAlpha  *float64        `json:"lrt_ewma_alpha"`
		PassiveHealth json.RawMessage `json:"passive_health"`
		HALB          json.RawMessage `json:"halb"`
		LRTDecay      json.RawMessage `json:"lrt_decay"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	var extra json.RawMessage
	if fields == nil || decoder.Decode(&extra) != io.EOF {
		return Config{}, errors.New("config: expected a single JSON object")
	}
	if len(fields.Backends) == 0 {
		return Config{}, errors.New("backends must contain at least one backend")
	}

	backends := make([]*Backend, 0, len(fields.Backends))
	names := make(map[string]struct{}, len(fields.Backends))
	totalWeight := 0
	for i, backend := range fields.Backends {
		if backend == nil {
			return Config{}, fmt.Errorf("backends[%d] must be an object", i)
		}
		if backend.Name == "" {
			return Config{}, fmt.Errorf("backends[%d].name must be nonempty", i)
		}
		if _, exists := names[backend.Name]; exists {
			return Config{}, fmt.Errorf("backends[%d].name %q is duplicated", i, backend.Name)
		}
		target, err := url.Parse(backend.URL)
		if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
			return Config{}, fmt.Errorf("backends[%d].url must be an absolute HTTP or HTTPS URL with a host", i)
		}
		path := target.EscapedPath()
		if (path != "" && path != "/") || target.User != nil || target.ForceQuery || target.RawQuery != "" || strings.Contains(backend.URL, "#") {
			return Config{}, fmt.Errorf("backends[%d].url must have an empty or root path and no userinfo, query or fragment", i)
		}
		weight := 1
		if backend.Weight != nil {
			weight = *backend.Weight
		}
		if weight < 1 {
			return Config{}, fmt.Errorf("backends[%d].weight must be at least 1", i)
		}
		if weight > math.MaxInt-totalWeight {
			return Config{}, errors.New("sum of backend weights must fit in an int")
		}
		totalWeight += weight
		names[backend.Name] = struct{}{}
		backends = append(backends, &Backend{Name: backend.Name, URL: target, Weight: weight})
	}

	if len(fields.Routes) == 0 {
		return Config{}, errors.New("routes must contain at least one route")
	}
	for path, class := range fields.Routes {
		if !strings.HasPrefix(path, "/") {
			return Config{}, fmt.Errorf("routes[%q] must start with /", path)
		}
		switch class {
		case ClassLight, ClassCPU, ClassIO:
		default:
			return Config{}, fmt.Errorf("routes[%q] has invalid class %q", path, class)
		}
	}
	var listen string
	if fields.Listen != nil {
		if err := json.Unmarshal(fields.Listen, &listen); err != nil || listen == "" {
			return Config{}, errors.New("listen must be a nonempty string when supplied")
		}
	}
	if fields.Server == nil {
		return Config{}, errors.New("server must be an object")
	}
	if fields.Transport == nil {
		return Config{}, errors.New("transport must be an object")
	}
	server, transport := *fields.Server, fields.Transport.TransportConfig
	transport.ForwardDeadlineMS = defaultForwardDeadlineMS
	if fields.Transport.ForwardDeadlineMS != nil {
		transport.ForwardDeadlineMS = *fields.Transport.ForwardDeadlineMS
	}
	for _, field := range []struct {
		name string
		ms   int64
	}{
		{"server.read_header_timeout_ms", server.ReadHeaderTimeoutMS},
		{"server.read_timeout_ms", server.ReadTimeoutMS},
		{"server.write_timeout_ms", server.WriteTimeoutMS},
		{"server.idle_timeout_ms", server.IdleTimeoutMS},
		{"transport.dial_timeout_ms", transport.DialTimeoutMS},
		{"transport.response_header_timeout_ms", transport.ResponseHeaderTimeoutMS},
		{"transport.forward_deadline_ms", transport.ForwardDeadlineMS},
		{"transport.idle_conn_timeout_ms", transport.IdleConnTimeoutMS},
	} {
		if field.ms <= 0 || field.ms > math.MaxInt64/int64(time.Millisecond) {
			return Config{}, fmt.Errorf("%s must be positive and fit in a duration", field.name)
		}
	}
	if transport.ResponseHeaderTimeoutMS >= transport.ForwardDeadlineMS {
		return Config{}, errors.New("transport.response_header_timeout_ms must be less than transport.forward_deadline_ms")
	}
	if server.ReadTimeoutMS >= server.WriteTimeoutMS-transport.ForwardDeadlineMS {
		return Config{}, errors.New("server.read_timeout_ms + transport.forward_deadline_ms must be less than server.write_timeout_ms")
	}
	if server.MaxRequestBytes <= 0 {
		return Config{}, errors.New("server.max_request_bytes must be positive")
	}
	if transport.MaxIdleConnsPerHost <= 0 {
		return Config{}, errors.New("transport.max_idle_conns_per_host must be positive")
	}
	alpha := 0.2
	if fields.LRTEWMAAlpha != nil {
		alpha = *fields.LRTEWMAAlpha
		if alpha <= 0 || alpha > 1 {
			return Config{}, errors.New("lrt_ewma_alpha must be greater than 0 and at most 1")
		}
	}
	var passive *PassiveHealthConfig
	if fields.PassiveHealth != nil {
		decoder := json.NewDecoder(bytes.NewReader(fields.PassiveHealth))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&passive); err != nil {
			return Config{}, fmt.Errorf("passive_health: %w", err)
		}
		switch {
		case passive == nil:
			return Config{}, errors.New("passive_health must be an object")
		case passive.ConsecutiveFailures <= 0:
			return Config{}, errors.New("passive_health.consecutive_failures must be positive")
		case passive.CooldownMS <= 0 || passive.CooldownMS > math.MaxInt64/int64(time.Millisecond):
			return Config{}, errors.New("passive_health.cooldown_ms must be positive and fit in a duration")
		case passive.MaxEjected <= 0:
			return Config{}, errors.New("passive_health.max_ejected must be positive")
		}
	}
	var halb *HALBConfig
	if fields.HALB != nil {
		var err error
		halb, err = loadHALBConfig(fields.HALB)
		if err != nil {
			return Config{}, fmt.Errorf("halb: %w", err)
		}
	}
	var decay *LRTDecayConfig
	if fields.LRTDecay != nil {
		decoder := json.NewDecoder(bytes.NewReader(fields.LRTDecay))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&decay); err != nil {
			return Config{}, fmt.Errorf("lrt_decay: %w", err)
		}
		switch {
		case decay == nil:
			return Config{}, errors.New("lrt_decay must be an object")
		case decay.IdleMS <= 0:
			return Config{}, errors.New("lrt_decay.idle_ms must be a positive integer")
		}
	}
	return Config{Listen: listen, Backends: backends, Routes: fields.Routes, Server: server, Transport: transport, LRTEWMAAlpha: alpha, PassiveHealth: passive, HALB: halb, LRTDecay: decay}, nil
}

func loadHALBConfig(raw json.RawMessage) (*HALBConfig, error) {
	enabled := true
	slowStart := defaultHALBSlowStartMS
	var fixedWeights, ignoreRequestClass, scoreAllWorkers bool
	fields := &struct {
		ReferenceLatencyMS ClassValues[float64] `json:"reference_latency_ms"`
		CapacityUnits      int                  `json:"capacity_units"`
		CostUnits          json.RawMessage      `json:"cost_units"`
		ErrorAwareness     *bool                `json:"error_awareness"`
		SlowStartMS        *int                 `json:"slow_start_ms"`
		FixedWeights       *bool                `json:"fixed_weights"`
		IgnoreRequestClass *bool                `json:"ignore_request_class"`
		ScoreAllWorkers    *bool                `json:"score_all_workers"`
	}{
		ErrorAwareness:     &enabled,
		SlowStartMS:        &slowStart,
		FixedWeights:       &fixedWeights,
		IgnoreRequestClass: &ignoreRequestClass,
		ScoreAllWorkers:    &scoreAllWorkers,
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("expected an object")
	}
	if fields.CapacityUnits <= 0 {
		return nil, errors.New("capacity_units must be a positive integer")
	}
	if fields.ErrorAwareness == nil {
		return nil, errors.New("error_awareness must be a boolean")
	}
	switch {
	case fields.FixedWeights == nil:
		return nil, errors.New("fixed_weights must be a boolean")
	case fields.IgnoreRequestClass == nil:
		return nil, errors.New("ignore_request_class must be a boolean")
	case fields.ScoreAllWorkers == nil:
		return nil, errors.New("score_all_workers must be a boolean")
	case fixedWeights && (ignoreRequestClass || scoreAllWorkers), ignoreRequestClass && scoreAllWorkers:
		return nil, errors.New("at most one of fixed_weights, ignore_request_class, and score_all_workers may be true")
	}
	if fields.SlowStartMS == nil || *fields.SlowStartMS <= 0 {
		return nil, errors.New("slow_start_ms must be a positive integer")
	}
	cost := ClassValues[int]{Light: 1, CPU: 4, IO: 2}
	if fields.CostUnits != nil {
		cost = ClassValues[int]{}
		decoder = json.NewDecoder(bytes.NewReader(fields.CostUnits))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&cost); err != nil {
			return nil, fmt.Errorf("cost_units: %w", err)
		}
	}
	for _, class := range [...]Class{ClassLight, ClassCPU, ClassIO} {
		reference := fields.ReferenceLatencyMS.forClass(class)
		if !(reference > 0) || math.IsInf(reference, 0) {
			return nil, fmt.Errorf("reference_latency_ms.%s must be finite and positive", class)
		}
		if cost.forClass(class) <= 0 {
			return nil, fmt.Errorf("cost_units.%s must be a positive integer", class)
		}
	}
	if ignoreRequestClass {
		if cost.Light != cost.CPU || cost.Light != cost.IO {
			return nil, errors.New("ignore_request_class requires equal cost_units for all classes")
		}
		ref := fields.ReferenceLatencyMS
		if ref.Light != ref.CPU || ref.Light != ref.IO {
			return nil, errors.New("ignore_request_class requires equal reference_latency_ms for all classes")
		}
	}
	return &HALBConfig{
		ReferenceLatencyMS: fields.ReferenceLatencyMS,
		CapacityUnits:      fields.CapacityUnits,
		CostUnits:          cost,
		ErrorAwareness:     *fields.ErrorAwareness,
		SlowStartMS:        *fields.SlowStartMS,
		FixedWeights:       fixedWeights,
		IgnoreRequestClass: ignoreRequestClass,
		ScoreAllWorkers:    scoreAllWorkers,
	}, nil
}
