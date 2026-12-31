package stockdb

import (
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestHistoricalAuthorizationMatchesTypeScript(t *testing.T) {
	db := openHistoricalFixture(t, 1)
	legacy, err := os.ReadFile("testdata/legacy-authorization.sql")
	if err != nil {
		t.Fatal(err)
	}
	execUpgradeFixtureSQL(t, db, string(legacy))
	if changed, err := Install(t.Context(), db); !changed || err != nil {
		t.Fatalf("Install = %v, %v", changed, err)
	}
	// Expected data was captured by the current TypeScript Default CLI upgrading
	// a separate copy of the beta.1 fixture populated with the same SQL.
	expected, err := os.ReadFile("testdata/legacy-authorization.expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(expected, &want); err != nil {
		t.Fatal(err)
	}
	for field, query := range map[string]string{
		"roles": `SELECT json_group_array(json_object('id', id, 'grants', json(json_extract(grants, '$'))))
			FROM (SELECT id, grants FROM authorization_permission_sets WHERE id IN ('legacy-role','actual-role') ORDER BY id)`,
		"key":    `SELECT json_group_array(json_object('permissions', json(permissions), 'metadata', json(metadata))) FROM apikey WHERE id = 'legacy-key'`,
		"digest": `SELECT json_group_array(import_request) FROM api_key_system_keys WHERE identity_id = 'actual'`,
		"rule": `SELECT json_group_array(json_object('resource_type', resource_type, 'resource_id', resource_id, 'actions', json(json_extract(actions, '$'))))
			FROM authorization_default_access_rules WHERE id = 'legacy-rule'`,
		"agent":    `SELECT json_group_array(json_object('revision', revision, 'actions', json(json_extract(actions, '$')))) FROM ag_agents WHERE id = 'legacy-agent'`,
		"usage":    `SELECT json_group_array(day) FROM ag_model_usage WHERE id = 'legacy-usage'`,
		"disabled": `SELECT json_group_array(last_disabled_at) FROM user WHERE email = 'fixture-admin@example.test'`,
	} {
		var result string
		if err := db.QueryRow(query).Scan(&result); err != nil {
			t.Fatalf("read %s: %v", field, err)
		}
		if got := parseUpgradeJSON(t, result); !reflect.DeepEqual(want[field], got) {
			t.Errorf("%s = %s, want %s", field, result, testUpgradeJSON(t, want[field]))
		}
	}
	wantJournals := want["journals"].([]any)
	gotJournals := readUpgradeJournals(t, db)
	if len(gotJournals) != len(wantJournals) {
		t.Fatalf("journal entries = %d, want %d", len(gotJournals), len(wantJournals))
	}
	for i, got := range gotJournals {
		if !reflect.DeepEqual(wantJournals[i], got) {
			t.Errorf("journal %s = %s, want %s", got.(map[string]any)["key"], testUpgradeJSON(t, got), testUpgradeJSON(t, wantJournals[i]))
		}
	}
}

func TestHistoricalMCPKeepsPageGrantForRoleNamedLikeSystemKey(t *testing.T) {
	db := openHistoricalFixture(t, 9)
	execUpgradeFixtureSQL(t, db, `INSERT INTO authorization_permission_sets (id, key, grants, created_at, updated_at)
		VALUES ('lookalike', 'system-key-lookalike', json_quote('[{"resource":{"type":"page","id":"settings.agents"},"actions":[{"action":"access"}]},{"resource":{"type":"settings","id":"agents.mcp"},"actions":[{"action":"use"}]}]'), 'before', 'before')`)
	if changed, err := Install(t.Context(), db); !changed || err != nil {
		t.Fatalf("Install = %v, %v", changed, err)
	}
	var actual string
	if err := db.QueryRow(`SELECT json_extract(grants, '$') FROM authorization_permission_sets WHERE id = 'lookalike'`).Scan(&actual); err != nil {
		t.Fatal(err)
	}
	want := `[{"resource":{"type":"page","id":"settings.agents"},"actions":[{"action":"access"}]},{"resource":{"type":"resource","id":"agents.mcpClient"},"actions":[{"action":"use"}]}]`
	if !reflect.DeepEqual(parseUpgradeJSON(t, actual), parseUpgradeJSON(t, want)) {
		t.Fatalf("role grants = %s, want %s", actual, want)
	}
}

func TestHistoricalAuthorizationRejectsTargetedCreationBeforeCommit(t *testing.T) {
	db := openHistoricalFixture(t, 1)
	execUpgradeFixtureSQL(t, db, `UPDATE authorization_permission_sets SET grants =
		json_quote('[{"resource":{"type":"user","id":"named-user"},"actions":[{"action":"create"}]}]') WHERE key = 'member'`)
	changed, err := Install(t.Context(), db)
	if changed || err == nil || !strings.Contains(err.Error(), "resolve targeted user creation grant") {
		t.Fatalf("Install = %v, %v", changed, err)
	}
	var unchanged bool
	err = db.QueryRow(`SELECT NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE name IN ('web_push_subscriptions','user_authorization_journal'))
		AND NOT EXISTS (SELECT 1 FROM pragma_table_info('ag_model_usage') WHERE name = 'day')
		AND (SELECT count(*) FROM __nocobase_migrations) = 97`).Scan(&unchanged)
	if err != nil || !unchanged {
		t.Fatalf("original database remained unchanged = %v, %v", unchanged, err)
	}
}

func readUpgradeJournals(t *testing.T, db *sql.DB) []any {
	t.Helper()
	var results []any
	for _, table := range []string{"user_authorization_journal", "authorization_rule_journal", "authorization_plugin_grant_journal", "ag_authorization_journal", "authorization_role_grant_journal"} {
		func() {
			rows, err := db.Query(`SELECT key, json_extract(value, '$'), json_type(value) FROM ` + table + ` ORDER BY key`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var key, content, kind string
				if err := rows.Scan(&key, &content, &kind); err != nil {
					t.Fatal(err)
				}
				if kind != "text" {
					t.Fatalf("journal %q must use the original encoded JSON string, got %q", key, kind)
				}
				entry := parseUpgradeJSON(t, content).(map[string]any)
				entry["key"] = key
				if entry["table"] == "apikey" {
					for _, side := range []string{"before", "after"} {
						values := entry[side].(map[string]any)
						for _, field := range []string{"permissions", "metadata"} {
							if encoded, ok := values[field].(string); ok {
								values[field] = parseUpgradeJSON(t, encoded)
							}
						}
					}
				}
				results = append(results, entry)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}()
	}
	return results
}

func parseUpgradeJSON(t *testing.T, text string) any {
	t.Helper()
	var result any
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func testUpgradeJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
