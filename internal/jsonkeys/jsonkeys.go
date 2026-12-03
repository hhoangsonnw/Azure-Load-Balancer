// Package jsonkeys checks JSON documents for keys that encoding/json would
// treat as the same struct field.
package jsonkeys

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Check returns an error naming a repeated key in data. When routesCaseSensitive
// is true, keys directly inside the top-level routes object are compared exactly.
// Invalid JSON is left to the caller's decoder.
func Check(data []byte, routesCaseSensitive bool) error {
	if !json.Valid(data) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := scanValue(decoder, true, false, routesCaseSensitive); err != nil {
		return err
	}
	return nil
}

func scanValue(decoder *json.Decoder, topLevel, routesObject, routesCaseSensitive bool) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make([]string, 0)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key := keyToken.(string)
			for _, previous := range seen {
				matches := strings.EqualFold(previous, key)
				if routesObject && routesCaseSensitive {
					matches = previous == key
				}
				if matches {
					return fmt.Errorf("repeated JSON key %q", key)
				}
			}
			seen = append(seen, key)
			isRoutesObject := topLevel && strings.EqualFold(key, "routes") && routesCaseSensitive
			if err := scanValue(decoder, false, isRoutesObject, routesCaseSensitive); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	case '[':
		for decoder.More() {
			if err := scanValue(decoder, false, false, routesCaseSensitive); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	default:
		return nil
	}
}
