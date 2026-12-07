package runrecord

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

func TestFrozenConfig(t *testing.T) {
	const (
		root   = "../.."
		dir    = "config/frozen"
		worker = "config/worker.json"
	)
	read := func(t *testing.T, path string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	load := func(t *testing.T, path string, data []byte) router.Config {
		t.Helper()
		cfg, err := router.LoadConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("load %s: %v", path, err)
		}
		return cfg
	}

	halb := router.HALBConfig{
		ReferenceLatencyMS: router.ClassValues[float64]{Light: 1.4, CPU: 5.5, IO: 23.8},
		CapacityUnits:      7,
		CostUnits:          router.ClassValues[int]{Light: 1, CPU: 14, IO: 1},
		ErrorAwareness:     true,
		SlowStartMS:        30000,
	}
	fixed := halb
	fixed.FixedWeights = true
	ignore := halb
	ignore.ReferenceLatencyMS = router.ClassValues[float64]{Light: 4.5, CPU: 4.5, IO: 4.5}
	ignore.CapacityUnits = 16
	ignore.CostUnits = router.ClassValues[int]{Light: 10, CPU: 10, IO: 10}
	ignore.IgnoreRequestClass = true
	scoreAll := halb
	scoreAll.ScoreAllWorkers = true
	passive := &router.PassiveHealthConfig{ConsecutiveFailures: 5, CooldownMS: 2000, MaxEjected: 1}

	cases := []struct {
		name, configHash, fileHash string
		alpha                      float64
		passive                    *router.PassiveHealthConfig
		halb                       *router.HALBConfig
	}{
		{
			name: "proxy.json", alpha: 0.1, passive: passive, halb: &halb,
			configHash: "cd00191a844bff19be6ddd5b5ea4e687ad67885a370f4aaca7bb0ff7cdab599c",
			fileHash:   "8407f63811cbff179764abc04522f05a50c12f9e18ec999b73f962f525e74daf",
		},
		{
			name: "proxy-lrt-decay.json", alpha: 0.2, passive: passive, halb: &halb,
			configHash: "da46360625388688e07c8bd890f1b219a50d46e896e5204dd3b933f3c480b8b0",
			fileHash:   "cb5b601ad2b204a445afc4489e94ed408bde3fd5f3ef3686775ee6b6e5db4687",
		},
		{
			name: "proxy-passive-off.json", alpha: 0.1, passive: nil, halb: &halb,
			configHash: "99be04c3b4bf9eb8cded6cc30ff61b13fca9c8b66ecf542bef8e162f1b7f4fde",
			fileHash:   "2f3951a81a2601f7217d06d9441c526124721e5ac4ca9e285f8cc2358941c9de",
		},
		{
			name: "proxy-lrt-decay-passive-off.json", alpha: 0.2, passive: nil, halb: &halb,
			configHash: "1ea641942122f75d1fa0586c832ecc031ed13c2ae53091c7893edd5f583654ef",
			fileHash:   "f8fbbe26c0a7da63a4ad57265f5489946b2357b8979af77e3596800f2903ee89",
		},
		{
			name: "proxy-halb-fixed-weights.json", alpha: 0.1, passive: passive, halb: &fixed,
			configHash: "2c56a7ebdc8054391d16dff9c8834329fb5a7f9b6e18ce0ad9f23ecb1dddb5cf",
			fileHash:   "7aabd2f0f302f961bb0bb15dd9d8c0d4b4895f4409ec792133f7b80891e59b5e",
		},
		{
			name: "proxy-halb-ignore-class.json", alpha: 0.1, passive: passive, halb: &ignore,
			configHash: "f1339b4d5c0dcc9ed877c65e76dbc9f6fa3241c24b1e0b696c67bb2b9331d6b9",
			fileHash:   "f999c35dfb25836c6c3e9ef8fc3a59e078f35fe3507616115a99e01e3bb9544b",
		},
		{
			name: "proxy-halb-score-all.json", alpha: 0.1, passive: passive, halb: &scoreAll,
			configHash: "3cd1a869a83042fab834ec060d7270fee04b0ea3ff2f4720e4a05ca9d6a3e4f4",
			fileHash:   "720939574e934b0ed988c77e0a5b6a855a49fb7a32e16a07d36e400f9f123d9b",
		},
	}

	entries, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		t.Fatal(err)
	}
	var gotNames, wantNames []string
	for _, entry := range entries {
		gotNames = append(gotNames, entry.Name())
	}
	for _, tc := range cases {
		wantNames = append(wantNames, tc.name)
	}
	slices.Sort(wantNames)
	if !slices.Equal(gotNames, wantNames) {
		t.Errorf("%s contains %v, want %v", dir, gotNames, wantNames)
	}

	// ConfigHash ignores whitespace and key order. Pin the file bytes as well.
	const workerFileHash = "55964f26eae99fca30b10c8e6a363097d33718f5f8e53cd242a8452b689e54e2"
	if got := fmt.Sprintf("%x", sha256.Sum256(read(t, worker))); got != workerFileHash {
		t.Errorf("%s SHA-256 = %s, want %s", worker, got, workerFileHash)
	}
	primaryPath := filepath.Join(dir, "proxy.json")
	primary := load(t, primaryPath, read(t, primaryPath))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name)
			data := read(t, path)
			got := load(t, path, data)
			want := primary
			want.LRTEWMAAlpha = tc.alpha
			want.PassiveHealth = tc.passive
			want.HALB = tc.halb
			want.LRTDecay = &router.LRTDecayConfig{IdleMS: 10000}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s parsed config differs from primary with the expected settings", path)
			}
			if hash, err := ConfigHash(root, path, worker); err != nil || hash != tc.configHash {
				t.Errorf("ConfigHash(%s, %s) = %q, %v, want %q", path, worker, hash, err, tc.configHash)
			}
			if hash := fmt.Sprintf("%x", sha256.Sum256(data)); hash != tc.fileHash {
				t.Errorf("%s SHA-256 = %s, want %s", path, hash, tc.fileHash)
			}
		})
	}
}
