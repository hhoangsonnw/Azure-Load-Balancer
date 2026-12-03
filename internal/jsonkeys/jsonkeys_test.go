package jsonkeys

import (
	"strings"
	"testing"
)

func TestConfigRepeatedKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		key  string
	}{
		{"top level", `{"name":1,"name":2}`, "name"},
		{"case variant", `{"Name":1,"name":2}`, "name"},
		{"nested", `{"nested":{"key":1,"KEY":2}}`, "KEY"},
		{"in array", `{"items":[{"key":1,"key":2}]}`, "key"},
		{"long s case fold", `{"s":1,"ſ":2}`, "ſ"},
		{"escaped spelling", `{"key":1,"\u006bey":2}`, "key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Check([]byte(tc.data), false)
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("Check error = %v, want repeated key %q", err, tc.key)
			}
		})
	}
}

func TestConfigRepeatedKeysRoutesException(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"route case differs", `{"ROUTES":{"/light":1,"/Light":2}}`, ""},
		{"exact route repeats", `{"routes":{"/light":1,"/light":2}}`, "/light"},
		{"top level routes key folds", `{"routes":{},"ROUTES":{}}`, "ROUTES"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Check([]byte(tc.data), true)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Check error = %v, want nil", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Check error = %v, want repeated key %q", err, tc.want)
			}
		})
	}
}

func TestConfigRepeatedKeysInvalidJSON(t *testing.T) {
	if err := Check([]byte(`{"key":1,"key":`), false); err != nil {
		t.Fatalf("Check error = %v, want nil for invalid JSON", err)
	}
}
