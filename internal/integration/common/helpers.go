package common

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"testing"
)

// ParseExport decompresses the provided gzip data and decodes the exported items.
func ParseExport(t testing.TB, data []byte) []map[string]any {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	dec := json.NewDecoder(gz)
	var meta map[string]any
	if err := dec.Decode(&meta); err != nil {
		t.Fatalf("meta: %v", err)
	}
	var items []map[string]any
	for {
		var item map[string]any
		if err := dec.Decode(&item); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("decode: %v", err)
		}
		items = append(items, item)
	}
	return items
}
