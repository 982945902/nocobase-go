package config

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

func (c Config) APILimits(ctx context.Context, db *sql.DB) (any, error) {
	raw := c.Setting("api").Value
	if !c.StoreEnabled() {
		return raw, nil
	}
	values, ok := raw.(map[string]any)
	if raw != nil && !ok {
		return nil, fmt.Errorf("api must be a mapping")
	}
	paths := []string{}
	for _, path := range []string{"api.bodyLimit", "api.timeout", "api.rateLimit.max", "api.rateLimit.window"} {
		if setting := c.Setting(path); !setting.Locked && setting.Source != "env" {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return raw, nil
	}
	store, err := LoadStore(ctx, db, paths)
	if err != nil {
		return nil, err
	}
	if len(store.Entries) == 0 {
		return raw, nil
	}
	result := map[string]any{}
	if ok {
		result = cloneRecords(values)
	}
	for _, path := range paths {
		entry, ok := store.Entries[path]
		if !ok {
			continue
		}
		var v any
		if entry.Sealed || json.Unmarshal(entry.Value, &v) != nil {
			return nil, fmt.Errorf("invalid stored %s", path)
		}
		set(result, path[len("api."):], v)
	}
	return result, nil
}
