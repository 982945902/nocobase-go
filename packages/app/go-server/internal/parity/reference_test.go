package parity

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// Generate the document with the original built template CLI: openapi export --output <file>.
func TestReferenceOperations(t *testing.T) {
	path := os.Getenv("NOCOBASE_REFERENCE_OPENAPI")
	if path == "" {
		t.Skip("requires original openapi export")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct{ OperationID string }
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var ops []string
	for path, methods := range doc.Paths {
		for method, op := range methods {
			if op.OperationID == "" {
				t.Fatalf("unidentified %s %s", method, path)
			}
			ops = append(ops, strings.Join([]string{strings.ToUpper(method), path, op.OperationID}, "\t"))
		}
	}
	slices.Sort(ops)
	fixture, err := os.ReadFile("testdata/default.tsv")
	if err != nil {
		t.Fatal(err)
	}
	if string(fixture) != strings.Join(ops, "\n")+"\n" {
		t.Fatal("default API reference differs from exported document")
	}
	t.Logf("%d paths, %d operations", len(doc.Paths), len(ops))
}
