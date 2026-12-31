package demomode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"unicode/utf16"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

// ConfigurationCall is the storage capability for an already authorized demo route.
func (s *Service) ConfigurationCall(ctx context.Context, op, method string, payload json.RawMessage) (any, error) {
	var section string
	switch op {
	case "configureCollections":
		section = "collections"
	case "configureMocks":
		section = "mocks"
	case "configureChat":
		section = "chat"
	case "read", "collections", "model", "data":
	default:
		return nil, configurationCallDenied()
	}
	switch method {
	case "configuration.row":
	case "configuration.collections":
		if op != "collections" {
			return nil, configurationCallDenied()
		}
	case "configuration.collection":
		if op != "configureCollections" {
			return nil, configurationCallDenied()
		}
	case "configuration.save":
		if section == "" {
			return nil, configurationCallDenied()
		}
	default:
		return nil, configurationCallDenied()
	}
	if !s.Enabled() {
		return nil, demoError(apierror.NotFoundStatus, "DEMO_MODE_REQUIRED", "Demo management is unavailable in this deployment.")
	}
	if s.db == nil || s.catalog == nil || !database.IsPostgres(s.db) {
		return nil, fmt.Errorf("demo configuration binding requires a probed PostgreSQL database")
	}
	if len(payload) > 64<<10 {
		return nil, invalidConfiguration("Invalid demo configuration.")
	}
	fields, err := configurationFields(payload)
	if err != nil {
		return nil, err
	}
	if method == "configuration.save" {
		return nil, s.saveConfigurationSection(ctx, section, fields)
	}
	if method == "configuration.collection" {
		var name string
		if len(fields) != 1 || json.Unmarshal(fields["name"], &name) != nil || utf16Length(name) > 128 || !configurationCollectionName.MatchString(name) {
			return nil, invalidConfiguration("Invalid demo configuration.")
		}
		entry, ok := s.catalog.Lookup(name)
		if !ok || entry.ReadOnly {
			return nil, nil
		}
		return map[string]string{"connection": s.defaultConnection, "table": entry.Table}, nil
	}
	if len(fields) != 0 {
		return nil, invalidConfiguration("Invalid demo configuration.")
	}
	if method == "configuration.collections" {
		return s.configurationCollections(), nil
	}
	p, err := s.readPolicy(ctx)
	if err != nil {
		return nil, err
	}
	var lastDay any
	if p.LastDay.Valid {
		lastDay = p.LastDay.String
	}
	return map[string]any{
		"revision": p.Revision, "lastDay": lastDay,
		"value": map[string]any{
			"collections": p.Collections, "mocks": p.Mocks,
			"chat": map[string]any{"enabled": p.Chat.Enabled, "tools": p.Chat.Tools},
		},
	}, nil
}

func configurationCallDenied() error {
	return demoError(apierror.PermissionDenied, "DEMO_CONFIGURATION_ACCESS_REQUIRED", "This configuration operation is unavailable to the current route.")
}

func (s *Service) saveConfigurationSection(ctx context.Context, section string, fields map[string]json.RawMessage) error {
	invalid := invalidConfiguration("Invalid demo configuration.")
	var requested string
	if len(fields) != 3 || json.Unmarshal(fields["section"], &requested) != nil || fields["value"] == nil {
		return invalid
	}
	if requested != section {
		return configurationCallDenied()
	}
	var revision *int64
	if json.Unmarshal(fields["expectedRevision"], &revision) != nil || revision == nil || *revision < 0 || *revision >= math.MaxInt32 {
		return invalid
	}
	value := fields["value"]
	var update func(*policy) error
	switch section {
	case "collections":
		var names []string
		if json.Unmarshal(value, &names) != nil || names == nil || len(names) > 100 {
			return invalid
		}
		update = func(p *policy) error {
			return s.updateCollections(p, names)
		}
	case "mocks":
		mocks, err := configurationFields(value)
		if err != nil {
			return err
		}
		enabled := make(map[string]bool, len(mocks))
		for id, raw := range mocks {
			if _, ok := s.adapters[id]; !ok {
				return invalidConfiguration("Unknown mock adapter.")
			}
			var flag *bool
			if json.Unmarshal(raw, &flag) != nil || flag == nil {
				return invalid
			}
			enabled[id] = *flag
		}
		update = func(p *policy) error {
			for id, flag := range enabled {
				p.Mocks[id] = flag
			}
			return nil
		}
	case "chat":
		chat, err := configurationFields(value)
		if err != nil {
			return err
		}
		var enabled *bool
		if len(chat) != 2 || json.Unmarshal(chat["enabled"], &enabled) != nil || enabled == nil {
			return invalid
		}
		rules, err := configurationFields(chat["tools"])
		if err != nil {
			return err
		}
		tools := make(map[string]string, len(rules))
		for id, raw := range rules {
			var rule string
			if id == "" || utf16Length(id) > 128 || strings.ContainsRune(id, 0) || json.Unmarshal(raw, &rule) != nil || rule != "read" && rule != "mock" && rule != "deny" {
				return invalidConfiguration("Invalid demo chat tool policy.")
			}
			tools[id] = rule
		}
		update = func(p *policy) error {
			p.Chat = chatPolicy{Enabled: *enabled, Tools: tools}
			return nil
		}
	}
	_, err := s.updatePolicy(ctx, *revision, update)
	return err
}

func configurationFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	invalid := invalidConfiguration("Invalid demo configuration.")
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, invalid
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] != nil {
			return nil, invalid
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, invalid
		}
		fields[key] = value
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		return nil, invalid
	}
	return fields, nil
}

func utf16Length(value string) int {
	count := 0
	for _, char := range value {
		count += utf16.RuneLen(char)
	}
	return count
}
