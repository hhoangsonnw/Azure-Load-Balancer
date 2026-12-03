package jsonkeys

import (
	"strings"
	"testing"
)

func TestConfigRepeatedKeysWorkerRoutes(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		key  string
	}{
		{"route paths differing only in case", `{"routes":{"/light":1,"/Light":2}}`, "/Light"},
		{"exact repeated route path", `{"routes":{"/light":1,"/light":2}}`, "/light"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Check([]byte(tc.data), false)
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("Check error = %v, want repeated key %q", err, tc.key)
			}
		})
	}
}
