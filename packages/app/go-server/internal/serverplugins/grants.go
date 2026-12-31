package serverplugins

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/tsquery"
)

func agentSubjectGrants(value any, names []string) (map[string][]string, error) {
	if value == nil {
		return nil, nil
	}
	packages, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("pluginAgentSubjectGrants must map plugins to subject kinds")
	}
	grants := make(map[string][]string, len(packages))
	for name, raw := range packages {
		kinds, ok := raw.([]any)
		if !ok || len(kinds) == 0 || !slices.Contains(names, name) {
			return nil, fmt.Errorf("invalid pluginAgentSubjectGrants for %q", name)
		}
		for _, v := range kinds {
			kind, ok := v.(string)
			if !ok || strings.TrimSpace(kind) == "" || strings.Contains(kind, "*") || kind == "conversation" || slices.Contains(grants[name], kind) {
				return nil, fmt.Errorf("invalid agent subject kind for %q", name)
			}
			grants[name] = append(grants[name], kind)
		}
	}
	return grants, nil
}

type notificationAccess struct {
	kinds     map[string][]string
	transient map[string]string
	send      map[string]string
}

func notificationGrants(value any, names []string) (map[string]*notificationAccess, error) {
	if value == nil {
		return nil, nil
	}
	plugins, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("pluginNotificationGrants must map server plugins to notification kinds")
	}
	result := make(map[string]*notificationAccess, len(plugins))
	for owner, raw := range plugins {
		kinds, ok := raw.(map[string]any)
		if !ok || len(kinds) == 0 || !slices.Contains(names, owner) {
			return nil, fmt.Errorf("invalid pluginNotificationGrants for %q", owner)
		}
		access := &notificationAccess{kinds: make(map[string][]string, len(kinds))}
		result[owner] = access
		for id, raw := range kinds {
			if id == "$transient" || id == "$send" {
				channels, ok := raw.(map[string]any)
				if !ok || len(channels) == 0 {
					return nil, fmt.Errorf("invalid %s notification channels for %s", id, owner)
				}
				allowed := make(map[string]string, len(channels))
				for name, rawType := range channels {
					typeID, ok := rawType.(string)
					if !ok || name == "" || typeID == "" || strings.TrimSpace(name) != name || strings.TrimSpace(typeID) != typeID || strings.Contains(name, "*") || strings.Contains(typeID, "*") {
						return nil, fmt.Errorf("invalid %s notification channel grant for %s on %q", id, owner, name)
					}
					allowed[name] = typeID
				}
				if id == "$send" {
					access.send = allowed
				} else {
					access.transient = allowed
				}
				continue
			}
			channels, ok := raw.([]any)
			if !ok || len(channels) == 0 || id == "" || strings.Contains(id, "*") {
				return nil, fmt.Errorf("invalid notification grant for %s on %q", owner, id)
			}
			for _, entry := range channels {
				channel, ok := entry.(string)
				if !ok || channel == "" || strings.TrimSpace(channel) != channel || strings.Contains(channel, "*") || slices.Contains(access.kinds[id], channel) {
					return nil, fmt.Errorf("invalid notification channel grant for %s on %q", owner, id)
				}
				access.kinds[id] = append(access.kinds[id], channel)
			}
		}
	}
	return result, nil
}

func pluginGrants(value any, names []string) (map[string]tsquery.Grants, error) {
	if value == nil {
		return nil, nil
	}
	plugins, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("pluginQueryGrants must map registered server plugins to collections")
	}
	result := make(map[string]tsquery.Grants, len(plugins))
	for name, raw := range plugins {
		tables, ok := raw.(map[string]any)
		if !ok || !slices.Contains(names, name) {
			return nil, fmt.Errorf("invalid pluginQueryGrants for server plugin %q", name)
		}
		grants := make(tsquery.Grants, len(tables))
		for table, raw := range tables {
			operations, ok := raw.(map[string]any)
			if !ok || len(operations) == 0 {
				return nil, fmt.Errorf("missing operations in pluginQueryGrants for %s on %s", name, table)
			}
			var grant tsquery.Grant
			for operation, raw := range operations {
				fields, ok := raw.([]any)
				if !ok || len(fields) == 0 {
					return nil, fmt.Errorf("expected a field list for %s %s on %s", name, operation, table)
				}
				columns := make([]string, 0, len(fields))
				for _, field := range fields {
					column, ok := field.(string)
					if !ok || column == "" || slices.Contains(columns, column) {
						return nil, fmt.Errorf("invalid or duplicate field for %s %s on %s", name, operation, table)
					}
					columns = append(columns, column)
				}
				switch operation {
				case "select":
					grant.Select = columns
				case "insert":
					grant.Insert = columns
				case "update":
					grant.Update = columns
				case "delete":
					grant.Delete = columns
				default:
					return nil, fmt.Errorf("unknown pluginQueryGrants operation %q", operation)
				}
			}
			grants[table] = grant
		}
		result[name] = grants
	}
	return result, nil
}

func nativePluginTable(table string) bool {
	switch table {
	case "user_phones", "table_views", "table_view_settings_marked", "approval_flows":
		return true
	}
	for _, prefix := range []string{"verification_", "mail_", "kb_", "approval_flow_", "demo_mode_", "organization_"} {
		if strings.HasPrefix(table, prefix) {
			return true
		}
	}
	return false
}

func validateGrants(grants tsquery.Grants, resolve func(string, string) (*collection.Collection, error)) error {
	for table, grant := range grants {
		item, err := resolve("", table)
		if err != nil {
			return err
		}
		stock, err := stockpg.OwnsTable(item.Table)
		if err != nil {
			return err
		}
		if stock || nativePluginTable(item.Table) {
			return fmt.Errorf("collection %q belongs to the application", table)
		}
		if item.ReadOnly && (grant.Insert != nil || grant.Update != nil || grant.Delete != nil) {
			return fmt.Errorf("collection %q is read-only", table)
		}
		for _, columns := range [][]string{grant.Select, grant.Insert, grant.Update, grant.Delete} {
			for _, column := range columns {
				if !slices.Contains(item.DeclaredFields, column) {
					return fmt.Errorf("undeclared field %s.%s", table, column)
				}
			}
		}
	}
	return nil
}
