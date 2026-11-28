package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

type Config struct {
	Listen     string
	LightBytes int
	CPUBytes   int
	CPURounds  int
	IOBytes    int
	IOWaitMS   int
}

func defaultConfig() Config {
	return Config{LightBytes: 256, CPUBytes: 1024, CPURounds: 20000, IOBytes: 512, IOWaitMS: 20}
}

func decodeConfig(r io.Reader, cfg *Config) error {
	// Pointers distinguish explicit nulls from omitted fields with startup defaults.
	fields := &struct {
		Listen     *string `json:"listen"`
		LightBytes *int    `json:"light_bytes"`
		CPUBytes   *int    `json:"cpu_bytes"`
		CPURounds  *int    `json:"cpu_rounds"`
		IOBytes    *int    `json:"io_bytes"`
		IOWaitMS   *int    `json:"io_wait_ms"`
	}{&cfg.Listen, &cfg.LightBytes, &cfg.CPUBytes, &cfg.CPURounds, &cfg.IOBytes, &cfg.IOWaitMS}

	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return err
	}
	var extra json.RawMessage
	if fields == nil || decoder.Decode(&extra) != io.EOF {
		return errors.New("expected a single JSON object")
	}
	if fields.Listen == nil {
		return errors.New("listen must be a string")
	}
	for _, field := range []struct {
		name  string
		value *int
	}{
		{"light_bytes", fields.LightBytes},
		{"cpu_bytes", fields.CPUBytes},
		{"cpu_rounds", fields.CPURounds},
		{"io_bytes", fields.IOBytes},
		{"io_wait_ms", fields.IOWaitMS},
	} {
		if field.value == nil || *field.value <= 0 {
			return fmt.Errorf("%s must be > 0", field.name)
		}
	}
	if int64(*fields.IOWaitMS) > math.MaxInt64/int64(time.Millisecond) {
		return errors.New("io_wait_ms exceeds the maximum timer duration")
	}
	*cfg = Config{
		Listen:     *fields.Listen,
		LightBytes: *fields.LightBytes,
		CPUBytes:   *fields.CPUBytes,
		CPURounds:  *fields.CPURounds,
		IOBytes:    *fields.IOBytes,
		IOWaitMS:   *fields.IOWaitMS,
	}
	return nil
}

const cpuSeed = "CloudAdapt"

var validRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func newMux(cfg Config) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID.MatchString(id) {
			var random [16]byte
			rand.Read(random[:])
			id = hex.EncodeToString(random[:])
		}
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("Content-Length", "0")

		path := r.URL.Path
		if path != "/light" && path != "/cpu" && path != "/io" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var body []byte
		switch path {
		case "/light":
			body = make([]byte, cfg.LightBytes)
		case "/cpu":
			digest := sha256.Sum256([]byte(cpuSeed))
			for round := 1; round < cfg.CPURounds; round++ {
				digest = sha256.Sum256(digest[:])
			}
			body = bytes.Repeat(digest[:], 1+(cfg.CPUBytes-1)/len(digest))[:cfg.CPUBytes]
		case "/io":
			timer := time.NewTimer(time.Duration(cfg.IOWaitMS) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				return
			case <-timer.C:
				if r.Context().Err() != nil {
					return
				}
			}
			body = make([]byte, cfg.IOBytes)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	})
}
