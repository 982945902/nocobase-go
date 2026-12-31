package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"nocobase.local/server/internal/migration"
)

type grantOperation struct{ typ, id, action string }

var legacyMailGrants = map[grantOperation][]grantOperation{
	{"page", workspace, "access"}:          {{"page", workspace, "access"}, {"resource", workspace, "use"}, {"resource", workspace, "send"}},
	{"mail", "mail.management", "view"}:    {{"page", team, "access"}, {"resource", team, "view"}},
	{"mail", "mail.management", "process"}: {{"resource", team, "process"}},
	{"settings", admin, "read"}:            {{"page", "settings.mail", "access"}, {"resource", admin, "read"}},
	{"settings", admin, "manage"}:          {{"resource", admin, "manage"}},
}
var mailHumanOnly = grantOperation{"resource", admin, "manage"}

func grantTargets(op grantOperation) []grantOperation {
	if next, ok := legacyMailGrants[op]; ok {
		return next
	}
	return []grantOperation{op}
}
func grantAllowed(op grantOperation) bool { return op.typ != "page" && op != mailHumanOnly }

func transformPermissions(input obj, key bool) obj {
	grants, ok := input["grants"].([]any)
	if !ok {
		return input
	}
	changed := false
	for _, value := range grants {
		item := object(value)
		resource := object(item["resource"])
		acts, _ := item["actions"].([]any)
		for _, value := range acts {
			op := grantOperation{text(resource["type"]), text(resource["id"]), text(object(value)["action"])}
			if _, exists := legacyMailGrants[op]; exists || key && !grantAllowed(op) {
				changed = true
				break
			}
		}
		if changed {
			break
		}
	}
	if !changed {
		return input
	}
	groups := []any{}
	byGroup := map[[2]string]obj{}
	rename := map[string][]string{}
	for _, value := range grants {
		item := object(value)
		resource := object(item["resource"])
		acts, _ := item["actions"].([]any)
		for _, value := range acts {
			entry := object(value)
			source := grantOperation{text(resource["type"]), text(resource["id"]), text(entry["action"])}
			if key && source.typ == "page" {
				continue
			}
			for _, target := range grantTargets(source) {
				if key && !grantAllowed(target) {
					continue
				}
				id := [2]string{target.typ, target.id}
				group := byGroup[id]
				if group == nil {
					group = obj{"resource": obj{"type": target.typ, "id": target.id}, "actions": []any{}}
					byGroup[id] = group
					groups = append(groups, group)
				}
				action := obj{"action": target.action}
				if target.typ != "page" {
					for k, v := range entry {
						if k != "action" {
							action[k] = v
						}
					}
				}
				list := group["actions"].([]any)
				if !slices.ContainsFunc(list, func(old any) bool { return reflect.DeepEqual(old, action) }) {
					group["actions"] = append(list, action)
				}
				if !slices.Contains(rename[source.id], target.id) {
					rename[source.id] = append(rename[source.id], target.id)
				}
			}
		}
	}
	result := obj{}
	for k, v := range input {
		result[k] = v
	}
	result["grants"] = groups
	if original := object(input["objects"]); original != nil {
		objects := obj{}
		for id, value := range original {
			targets := rename[id]
			if len(targets) == 0 {
				targets = []string{id}
			}
			for _, target := range targets {
				values, _ := value.([]any)
				old, exists := objects[target].([]any)
				if !exists {
					objects[target] = values
					continue
				}
				next := []any{}
				for _, item := range old {
					if slices.ContainsFunc(values, func(candidate any) bool { return reflect.DeepEqual(candidate, item) }) {
						next = append(next, item)
					}
				}
				objects[target] = next
			}
		}
		result["objects"] = objects
	}
	return result
}

type grantTable struct {
	logical, physical, primary string
	columns                    []string
}

var mailGrantTables = []grantTable{
	{"authorizationPermissionSets", "authorization_permission_sets", "id", []string{"key", "grants"}},
	{"apikey", "apikey", "id", []string{"permissions", "metadata"}},
	{"apiKeySystemKeys", "api_key_system_keys", "identity_id", []string{"key_id", "import_request"}},
	{"authorizationDefaultAccessRules", "authorization_default_access_rules", "id", []string{"resource_type", "resource_id", "actions"}},
	{"authorizationSharingRules", "authorization_sharing_rules", "id", []string{"resource_type", "resource_id", "actions"}},
	{"authorizationRestrictionRules", "authorization_restriction_rules", "id", []string{"resource_type", "resource_id", "actions"}},
	{"agAgents", "ag_agents", "id", []string{"actions", "revision"}},
}
var journalPrefix = "authz-" + hash("202612130002_mail_grants")[:32] + "-"

type grantJournal struct {
	Table  string `json:"table"`
	ID     string `json:"id"`
	Before obj    `json:"before"`
	After  obj    `json:"after"`
}

func migrateGrants(ctx context.Context, c migration.Conn, pg, mysql, up bool) error {
	if !up {
		return restoreGrants(ctx, c)
	}
	for _, table := range mailGrantTables {
		var exists bool
		_, oracle := c.(oracleMailConn)
		query := `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`
		if pg {
			query = `SELECT to_regclass(?) IS NOT NULL`
		} else if mysql {
			query = `SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?)`
		}
		if oracle {
			var count int
			err := c.QueryRowContext(ctx, `SELECT count(*) FROM user_tables WHERE table_name=?`, table.physical).Scan(&count)
			if err != nil {
				return err
			}
			exists = count != 0
		} else if err := c.QueryRowContext(ctx, query, table.physical).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		var after string
		for {
			query := `SELECT ` + table.primary + `,` + `"` + strings.Join(table.columns, `","`) + `"` + ` FROM ` + table.physical
			var args []any
			if after != "" || !oracle {
				query += ` WHERE ` + table.primary + `>?`
				args = append(args, after)
			}
			rows, err := readRows(ctx, c, query+` ORDER BY `+table.primary+` LIMIT 100`, args...)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			for _, row := range rows {
				after = text(row[table.primary])
				patch, err := transformGrantTable(table, row)
				if err != nil {
					return err
				}
				change := grantJournal{Table: table.logical, ID: after, Before: obj{}, After: obj{}}
				for field, value := range patch {
					prev := grantValue(row, field)
					if !reflect.DeepEqual(prev, value) {
						change.Before[camel(field)], change.After[camel(field)] = prev, value
					}
				}
				if len(change.After) == 0 {
					continue
				}
				if _, err := c.ExecContext(ctx, `INSERT INTO mail_authorization_journal ("key",value,updated_at) VALUES (?,?,?)`, grantJournalKey(table.logical, after), encode(change), now()); err != nil {
					return err
				}
				if err := writeGrants(ctx, c, table, after, row, change.After); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func transformGrantTable(table grantTable, row obj) (obj, error) {
	patch := obj{}
	switch table.logical {
	case "authorizationPermissionSets":
		original := grantValue(row, "grants")
		transformed := transformPermissions(obj{"grants": original}, strings.HasPrefix(text(row["key"]), "system-key-"))
		patch["grants"] = transformed["grants"]
	case "apikey":
		if input := object(jsonValue(row["permissions"], nil)); input["$v"] == "2" {
			next := transformPermissions(input, true)
			if !reflect.DeepEqual(next, input) {
				patch["permissions"] = encode(next)
			}
		}
		if input := object(jsonValue(row["metadata"], nil)); input != nil {
			permissions := object(input["permissions"])
			next := transformPermissions(permissions, true)
			if !reflect.DeepEqual(next, permissions) {
				input["permissions"] = next
				patch["metadata"] = encode(input)
			}
		}
	case "apiKeySystemKeys":
		raw := text(row["import_request"])
		if raw == "" || raw == "held" {
			break
		}
		incoming := object(jsonValue(raw, nil))
		list, _ := incoming["grants"].([]any)
		if incoming == nil || list == nil {
			return nil, fmt.Errorf("invalid system key import permissions")
		}
		grants := make([]any, 0, len(list))
		for _, entry := range list {
			values, _ := jsonValue(entry, nil).([]any)
			if len(values) != 4 {
				return nil, fmt.Errorf("invalid system key import grant")
			}
			grants = append(grants, obj{"resource": obj{"type": values[0], "id": values[1]}, "actions": []any{obj{"action": values[2], "policy": values[3]}}})
		}
		doc := obj{"grants": grants, "objects": incoming["objects"]}
		next := transformPermissions(doc, true)
		if !reflect.DeepEqual(next, doc) {
			entries := []string{}
			for _, value := range next["grants"].([]any) {
				item := object(value)
				resource := object(item["resource"])
				for _, value := range item["actions"].([]any) {
					act := object(value)
					entries = append(entries, encode([]any{resource["type"], resource["id"], act["action"], act["policy"]}))
				}
			}
			slices.Sort(entries)
			entries = slices.Compact(entries)
			objects := next["objects"]
			if objects == nil {
				objects = obj{}
			}
			// The imported identity's digest is compared as an exact JSON string.
			patch["import_request"] = encode(struct {
				Grants  []string `json:"grants"`
				Objects any      `json:"objects"`
			}{entries, objects})
		}
	case "agAgents":
		original, _ := grantValue(row, "actions").([]any)
		transformed := make([]any, 0, len(original))
		seen := map[string]bool{}
		for _, value := range original {
			key := text(value)
			next := []string{key}
			if key == admin+"/manage" {
				next = nil
			} else if key == "mail.management/view" {
				next = []string{team + "/view"}
			} else if key == "mail.management/process" {
				next = []string{team + "/process"}
			} else if key == workspace+"/access" {
				next = nil
			}
			for _, entry := range next {
				if !seen[entry] {
					transformed = append(transformed, entry)
					seen[entry] = true
				}
			}
		}
		patch["actions"] = transformed
	default:
		typ, id := text(row["resource_type"]), text(row["resource_id"])
		acts, _ := grantValue(row, "actions").([]any)
		result := make([]any, 0, len(acts))
		var dest grantOperation
		seen := map[string]bool{}
		for _, value := range acts {
			entry := object(value)
			source := grantOperation{typ, id, text(entry["action"])}
			targets := grantTargets(source)
			added := false
			for _, target := range targets {
				if target.typ == "page" {
					continue
				}
				if dest.typ != "" && (dest.typ != target.typ || dest.id != target.id) {
					return nil, fmt.Errorf("split the mail access rule before migrating its resource")
				}
				dest = target
				added = true
				key := encode([]any{target.action, entry["scopeKey"]})
				if seen[key] {
					return nil, fmt.Errorf("resolve overlapping mail access rule actions")
				}
				seen[key] = true
				changed := obj{}
				for k, v := range entry {
					changed[k] = v
				}
				changed["action"] = target.action
				result = append(result, changed)
			}
			if !added {
				return nil, fmt.Errorf("mail data access rule has no operation")
			}
		}
		if dest.typ != "" {
			patch["resource_type"], patch["resource_id"], patch["actions"] = dest.typ, dest.id, result
		}
	}
	return patch, nil
}
func grantValue(row obj, field string) any {
	if field == "actions" || field == "grants" {
		return jsonValue(row[field], nil)
	}
	return row[field]
}
func grantJournalKey(table, id string) string {
	return journalPrefix + hash(encode([]string{table, id}))
}
func writeGrants(ctx context.Context, c migration.Conn, table grantTable, id string, row, patch obj) error {
	sets := []string{"updated_at=?"}
	args := []any{now()}
	for _, field := range table.columns {
		value, exists := patch[camel(field)]
		if !exists {
			continue
		}
		if field == "actions" || field == "grants" {
			value = encode(value)
		}
		sets = append(sets, field+"=?")
		args = append(args, value)
	}
	if table.logical == "authorizationPermissionSets" {
		sets = append(sets, "revision=?")
		args = append(args, newID())
	}
	if table.logical == "agAgents" {
		sets = append(sets, "revision=?")
		args = append(args, number(row["revision"])+1)
	}
	args = append(args, id)
	_, err := c.ExecContext(ctx, `UPDATE `+table.physical+` SET `+strings.Join(sets, ",")+` WHERE `+table.primary+`=?`, args...)
	return err
}
func restoreGrants(ctx context.Context, c migration.Conn) error {
	for {
		rows, err := readRows(ctx, c, `SELECT "key",value FROM mail_authorization_journal WHERE "key" LIKE ? ORDER BY "key" LIMIT 100`, journalPrefix+"%")
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			var change grantJournal
			if err := json.Unmarshal([]byte(text(row["value"])), &change); err != nil {
				return err
			}
			key := text(row["key"])
			if key != grantJournalKey(change.Table, change.ID) {
				return fmt.Errorf("invalid mail authorization journal entry")
			}
			index := slices.IndexFunc(mailGrantTables, func(table grantTable) bool { return table.logical == change.Table })
			if index < 0 {
				return fmt.Errorf("unknown mail authorization journal table")
			}
			table := mailGrantTables[index]
			current, err := readOne(ctx, c, `SELECT `+`"`+strings.Join(table.columns, `","`)+`"`+` FROM `+table.physical+` WHERE `+table.primary+`=?`, change.ID)
			if err != nil {
				return err
			}
			if current == nil {
				return sql.ErrNoRows
			}
			for field := range change.Before {
				if !slices.ContainsFunc(table.columns, func(c string) bool { return camel(c) == field }) {
					return fmt.Errorf("invalid mail authorization journal field")
				}
			}
			for _, field := range table.columns {
				if expected, ok := change.After[camel(field)]; ok && !reflect.DeepEqual(expected, grantValue(current, field)) {
					return fmt.Errorf("mail authorization data changed after migration")
				}
			}
			if err := writeGrants(ctx, c, table, change.ID, current, change.Before); err != nil {
				return err
			}
			if _, err := c.ExecContext(ctx, `DELETE FROM mail_authorization_journal WHERE "key"=?`, key); err != nil {
				return err
			}
		}
	}
}
