package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
)

type Class string

const (
	ClassLight Class = "light"
	ClassCPU   Class = "cpu"
	ClassIO    Class = "io"
)

// Backend and its URL are immutable after loading.
type Backend struct {
	Name string
	URL  *url.URL
}

type Routes map[string]Class

// Classify matches the supplied path exactly.
func (r Routes) Classify(path string) (Class, bool) {
	class, ok := r[path]
	return class, ok
}

type Config struct {
	Backends []*Backend
	Routes   Routes
}

func LoadConfig(r io.Reader) (Config, error) {
	var fields *struct {
		Backends []*struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"backends"`
		Routes Routes `json:"routes"`
	}
	decoder := json.NewDecoder(r)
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
		names[backend.Name] = struct{}{}
		backends = append(backends, &Backend{Name: backend.Name, URL: target})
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
	return Config{Backends: backends, Routes: fields.Routes}, nil
}
