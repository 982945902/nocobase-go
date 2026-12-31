package serverplugins

import (
	"bytes"
	"encoding/json"
	"fmt"
	"nocobase.local/server/internal/tsroutes"
	"os"
	"path/filepath"
)

func mergeDocument(dir string, c tsroutes.Contribution) error {
	path := filepath.Join(dir, "openapi.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err = decoder.Decode(&doc); err != nil {
		return err
	}
	if len(bytes.TrimSpace(data[decoder.InputOffset():])) != 0 {
		return fmt.Errorf("unexpected data after OpenAPI document")
	}
	if doc == nil {
		return fmt.Errorf("missing OpenAPI document")
	}
	paths := section(doc, "paths")
	changed := false
	for path, ops := range c.Paths {
		item := section(paths, path)
		for method, payload := range ops {
			if old, exists := item[method]; exists {
				var op struct{ OperationID string }
				if err = json.Unmarshal(payload, &op); err != nil {
					return err
				}
				original, _ := old.(map[string]any)
				if op.OperationID != "" && original["operationId"] != op.OperationID {
					return fmt.Errorf("conflicting operation at %s %s", method, path)
				}
				continue
			}
			item[method] = payload
			changed = true
		}
	}
	if !changed {
		return nil
	}
	schemas := section(section(doc, "components"), "schemas")
	for name, value := range c.Schemas {
		if _, ok := schemas[name]; !ok {
			schemas[name] = value
		}
	}
	data, err = json.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}
func section(doc map[string]any, key string) map[string]any {
	if part, ok := doc[key].(map[string]any); ok {
		return part
	}
	part := map[string]any{}
	doc[key] = part
	return part
}
