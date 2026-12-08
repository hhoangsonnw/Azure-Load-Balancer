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
		CapacityUnits:      29,
		CostUnits:          router.ClassValues[int]{Light: 1, CPU: 14, IO: 1},
		ErrorAwareness:     true,
		SlowStartMS:        30000,
	}
	fixed := halb
	fixed.FixedWeights = true
	ignore := halb
	ignore.ReferenceLatencyMS = router.ClassValues[float64]{Light: 4.5, CPU: 4.5, IO: 4.5}
	ignore.CapacityUnits = 80
	ignore.CostUnits = router.ClassValues[int]{Light: 10, CPU: 10, IO: 10}
	ignore.IgnoreRequestClass = true
	scoreAll := halb
	scoreAll.ScoreAllWorkers = true
	errorOff := halb
	errorOff.ErrorAwareness = false
	passive := &router.PassiveHealthConfig{ConsecutiveFailures: 5, CooldownMS: 2000, MaxEjected: 1}
	weakWeights := []int{8, 17, 17}

	cases := []struct {
		name, configHash, fileHash string
		passive                    *router.PassiveHealthConfig
		halb                       *router.HALBConfig
		weights                    []int
	}{
		{
			name: "proxy.json", passive: passive, halb: &halb,
			configHash: "35a64a4a8d2e56c9d54977c3769cf3463368c01b13841c2cd38e8ca5d1b981f3",
			fileHash:   "309b849c87973ca45350e49c658e046d45386a0a418065826449c7f7d016a52b",
		},
		{
			name: "proxy-lrt-decay.json", passive: passive, halb: &halb,
			configHash: "35a64a4a8d2e56c9d54977c3769cf3463368c01b13841c2cd38e8ca5d1b981f3",
			fileHash:   "309b849c87973ca45350e49c658e046d45386a0a418065826449c7f7d016a52b",
		},
		{
			name: "proxy-passive-off.json", passive: nil, halb: &halb,
			configHash: "abb1e122ddebf236efc229d17a2d3e4f7b996cf8a3bc6b94f9fd90033ace353b",
			fileHash:   "bc0629a827deac942657db6fa227eca6263b5dc1173b3822ad8c492a02705fff",
		},
		{
			name: "proxy-lrt-decay-passive-off.json", passive: nil, halb: &halb,
			configHash: "abb1e122ddebf236efc229d17a2d3e4f7b996cf8a3bc6b94f9fd90033ace353b",
			fileHash:   "bc0629a827deac942657db6fa227eca6263b5dc1173b3822ad8c492a02705fff",
		},
		{
			name: "proxy-halb-fixed-weights.json", passive: passive, halb: &fixed,
			configHash: "071bd35fe1aa1aa89c88d9c7f546d4b76e9ba1ada8861ea31bb596e3fed8c496",
			fileHash:   "f97883fab12ac5cb30f5f188e5d8e6f68b7501ea759670afe3ceb72ddb7239b2",
		},
		{
			name: "proxy-halb-ignore-class.json", passive: passive, halb: &ignore,
			configHash: "841b59e8bb9546c50a45a9757490663005e3cab341e54eb86d79eb05af149f36",
			fileHash:   "cfec835a80ef216c5234c680d2127cd67c78098829bfb28ba8c77875d47c2096",
		},
		{
			name: "proxy-halb-score-all.json", passive: passive, halb: &scoreAll,
			configHash: "0170d8a0f9a4f0ff66a884f99a327fedff82ca8b6e64bf2c1c524e3349dd9147",
			fileHash:   "ba23ed0397691d17482b3c2674f8ee430efd9e07734a9d75a05ffcc46237e907",
		},
		{
			name: "proxy-halb-error-off.json", passive: passive, halb: &errorOff,
			configHash: "a9fe1019f8f63a1ecb9ab58f35e6e5737017830ef1644b47f3344727212c4dc6",
			fileHash:   "500db1d1beaf08d4b15c91988c2c1062fa970cd1b758e0dce661e1af468278ce",
		},
		{
			name: "proxy-halb-error-off-passive-off.json", passive: nil, halb: &errorOff,
			configHash: "b1d731298de3a1b28d3eada1e83d085141138d0965b2f495434b844a26893332",
			fileHash:   "e29f8db55f5639934965edfcd72066378b6ae71bf75ac181768587a9fc9a33ca",
		},
		{
			name: "proxy-weak-a.json", passive: passive, halb: &halb, weights: weakWeights,
			configHash: "0779810b75b1760fb4428a6e680192f24835563e0d2673975b1e328f8d97f7e3",
			fileHash:   "243f81f4076dcfae43853492c5fa5cf5f2339ec7ff79fc5fa8426b892cd1c5e5",
		},
		{
			name: "proxy-weak-a-passive-off.json", passive: nil, halb: &halb, weights: weakWeights,
			configHash: "c7a2d1307a4ae397b276fd15a6eaff07cd0188db2cb1fa2c4d343fbbba808d8b",
			fileHash:   "3845399af1a8ac23962b3a71bc6a0428a031676deea5dc99210c1cb0cbf31397",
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
			want.LRTEWMAAlpha = 0.2
			want.PassiveHealth = tc.passive
			want.HALB = tc.halb
			want.LRTDecay = &router.LRTDecayConfig{IdleMS: 10000}
			want.Backends = slices.Clone(primary.Backends)
			for i, weight := range tc.weights {
				backend := *want.Backends[i]
				backend.Weight = weight
				want.Backends[i] = &backend
			}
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
