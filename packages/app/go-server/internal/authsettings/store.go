package authsettings

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

const group = "auth.authenticators."

type stored struct {
	plain, sealed string
	draft         bool
}

func (entry stored) value() any {
	var value any
	_ = json.Unmarshal([]byte(entry.plain), &value)
	return value
}

type snapshot struct {
	types    []definition
	revision string
	entries  map[string]stored
}

func (s *service) load(ctx context.Context) (snapshot, error) {
	types, err := s.types(ctx)
	if err != nil {
		return snapshot{}, err
	}
	result := snapshot{types: types, entries: map[string]stored{}}
	if !s.cfg.StoreEnabled() {
		return result, nil
	}
	path, value := "e.path", "CAST(e.value AS TEXT)"
	if database.IsMySQL(s.db) {
		path, value = "CAST(e.path AS BINARY)", "e.value"
	}
	query := `SELECT m.revision,e.path,` + value + `,e.sealed_value FROM config_meta m LEFT JOIN config_entries e ON ` + path + ` LIKE 'auth.%' OR ` + path + ` = 'users.invitations.mailer' WHERE m.id='store'`
	if database.IsOracle(s.db) {
		query = `SELECT m."revision",e."path",e."value",e."sealed_value"
			FROM "config_meta" m LEFT JOIN "config_entries" e
			ON e."path" LIKE 'auth.%' OR e."path" = 'users.invitations.mailer' WHERE m."id" = 'store'`
	}
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var path, plain, sealed sql.NullString
		if err := rows.Scan(&result.revision, &path, &plain, &sealed); err != nil {
			return result, err
		}
		if path.Valid {
			result.entries[path.String] = stored{plain.String, sealed.String, false}
		}
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	if result.revision == "" {
		return result, fmt.Errorf("configuration store revision is missing")
	}
	return result, nil
}

func (s *service) configured(path string) config.Setting {
	setting := s.cfg.Setting(path)
	if setting.Value == nil && strings.HasPrefix(path, "auth.") {
		value := nested(s.cfg.Auth.Settings, strings.TrimPrefix(path, "auth."))
		if name, field, ok := authPath(path); ok {
			value = s.cfg.Auth.Authenticators[name][field]
		}
		setting.Value = value
		setting.BaseValue = value
	}
	return setting
}

func nested(record map[string]any, path string) any {
	var result any = record
	for _, part := range strings.Split(path, ".") {
		current, _ := result.(map[string]any)
		result = current[part]
	}
	return result
}

func authPath(path string) (name, field string, ok bool) {
	if !strings.HasPrefix(path, group) {
		return "", "", false
	}
	return strings.Cut(strings.TrimPrefix(path, group), ".")
}

func (s *service) isSecret(state snapshot, path string) bool {
	name, key, ok := authPath(path)
	if !ok || key == "type" || key == "enabled" {
		return false
	}
	if key == "clientSecret" {
		return true
	}
	kind := s.effective(state, group+name+".type", s.cfg.Auth.Authenticators[name]["type"])
	if f := s.entryDefinition(state, text(kind)).field(key); f != nil {
		return f.secret
	}
	return false
}

func (s *service) effective(state snapshot, path string, fallback any) any {
	origin := s.configured(path)
	if raw, ok := state.entries[path]; ok && !origin.Locked && origin.Source != "env" {
		// Secret values only enter memory from an authenticated envelope.
		var value any
		if s.isSecret(state, path) && !raw.draft {
			if raw.sealed == "" {
				return fallback
			}
			if key, err := secrets.New(s.cfg.SecretKeys, config.EntrySealingPurpose); err == nil {
				if opened, err := key.Open(raw.sealed, path); err == nil && json.Unmarshal([]byte(opened), &value) == nil {
					return value
				}
			}
			return fallback
		}
		if raw.sealed == "" && json.Unmarshal([]byte(raw.plain), &value) == nil {
			return value
		}
	}
	if origin.Value != nil {
		return origin.Value
	}
	return fallback
}

func (s *service) origin(state snapshot, path string) map[string]any {
	setting := s.configured(path)
	result := map[string]any{"path": path, "source": "default"}
	switch {
	case setting.Source == "env":
		result["source"], result["env"] = "env", setting.Variable
	case state.entries[path] != (stored{}) && !setting.Locked:
		result["source"] = "store"
	case setting.Source == "deployment":
		result["source"] = "file"
	case setting.Value != nil:
		result["source"] = "code"
	default:
		for name := range state.entries {
			if strings.HasPrefix(name, path+".") && !s.configured(name).Locked {
				result["source"] = "store"
				break
			}
		}
	}
	return result
}

func (s *service) change(ctx context.Context, state snapshot, revision, actor string, values map[string]any) (snapshot, error) {
	if state.revision != revision {
		return state, revisionConflict(state.revision)
	}
	next := snapshot{types: state.types, revision: state.revision, entries: maps.Clone(state.entries)}
	paths := slices.Sorted(maps.Keys(values))
	if err := s.writable(paths...); err != nil {
		return state, err
	}
	changes := make(map[string]config.StoreChange, len(values))
	for path, value := range values {
		if _, key, ok := authPath(path); ok && key == "type" && value != nil {
			raw, _ := json.Marshal(value)
			next.entries[path] = stored{plain: string(raw), draft: true}
		}
	}
	for _, path := range paths {
		value := values[path]
		if value == nil {
			delete(next.entries, path)
			if _, ok := state.entries[path]; ok {
				changes[path] = config.StoreChange{}
			}
			continue
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return state, err
		}
		if s.isSecret(next, path) {
			key, err := secrets.New(s.cfg.SecretKeys, config.EntrySealingPurpose)
			if err != nil {
				return state, err
			}
			sealed, err := key.Seal(string(raw), path)
			if err != nil {
				return state, fault(apierror.FailedPrecondition, "CONFIG_SECRET_REQUIRES_SEALED_STORE", "Configure application secrets before saving an authenticator secret.", nil)
			}
			changes[path] = config.StoreChange{SealedValue: sealed}
			next.entries[path] = stored{sealed: sealed}
		} else {
			changes[path] = config.StoreChange{Value: raw}
			next.entries[path] = stored{plain: string(raw)}
		}
	}
	committed, err := config.UpdateStoreEntries(ctx, s.db, paths, revision, actor, func(config.StoreSnapshot) (map[string]config.StoreChange, error) { return changes, nil })
	if err != nil {
		return state, err
	}
	next.revision = committed.Revision
	return next, nil
}

func revisionConflict(current string) error {
	return apierror.New(apierror.Options{
		Status: apierror.Aborted, Reason: "CONFIG_REVISION_CONFLICT", Domain: "config",
		Message:  "The configuration store revision changed. Read it and retry.",
		Metadata: map[string]any{"current": current, "hint": "Read the configuration again and resubmit against its current store revision."},
	})
}

func draft(state snapshot, values map[string]any) snapshot {
	next := snapshot{types: state.types, revision: state.revision, entries: maps.Clone(state.entries)}
	for path, value := range values {
		if value == nil {
			delete(next.entries, path)
			continue
		}
		raw, _ := json.Marshal(value)
		next.entries[path] = stored{plain: string(raw), draft: true}
	}
	return next
}

func (s *service) configuration(state snapshot, canConfigure bool) map[string]any {
	return map[string]any{"revision": state.revision, "storeEnabled": s.cfg.StoreEnabled(), "canConfigure": canConfigure}
}

func flag(value any, fallback bool) bool {
	if b, ok := value.(bool); ok {
		return b
	}
	return fallback
}
func count(value any, fallback int) int {
	switch v := value.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return fallback
}
func record(value any) map[string]any { v, _ := value.(map[string]any); return v }

func (s *service) names(state snapshot) []string {
	order := s.cfg.AuthenticatorOrder()
	names := make(map[string]bool)
	for path := range state.entries {
		if name, field, ok := authPath(path); ok && field == "type" {
			if _, deployed := s.cfg.Auth.Authenticators[name]; !deployed {
				names[name] = true
			}
		}
	}
	return append(order, slices.Sorted(maps.Keys(names))...)
}

func (s *service) entry(state snapshot, name string) map[string]any {
	deployment := s.cfg.Auth.Authenticators[name]
	values := maps.Clone(deployment)
	if values == nil {
		values = map[string]any{}
	}
	prefix := group + name + "."
	kind := s.effective(state, prefix+"type", deployment["type"])
	if kind == nil {
		return nil
	}
	values["type"] = kind
	values["enabled"] = s.effective(state, prefix+"enabled", true)
	for _, field := range s.entryDefinition(state, text(kind)).fields {
		values[field.path] = s.effective(state, prefix+field.path, field.fallback)
	}
	return values
}
