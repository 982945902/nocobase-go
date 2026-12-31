package apikeys

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestPostgresRulesCallStoreBoundary(t *testing.T) {
	host, template := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_TEMPLATE")
	if host == "" || template == "" {
		t.Skip("requires a PostgreSQL cluster and reference database")
	}
	for index, value := range []string{"true", "0", "90", "0"} {
		t.Setenv(ruleEnv[index], value)
	}
	ctx := t.Context()
	conf := config.Database{Dialect: "postgres", Database: "postgres", Host: host, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME")}
	open := func(conf config.Database) *sql.DB {
		t.Helper()
		manager, err := database.NewManager(conf, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		db, err := manager.Open(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	admin := open(conf)
	suffix, err := randomHex(8)
	if err != nil {
		t.Fatal(err)
	}
	name := "nb_apikeys_rules_" + suffix
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+ident(name)+` TEMPLATE `+ident(template)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), `DROP DATABASE `+ident(name)); err != nil {
			t.Error(err)
		}
	})
	conf.Database = name
	db := open(conf)
	const unrelated = "auth.privateToken"
	const secret = "value-outside-api-key-rules"
	initial, err := config.LoadStore(ctx, db, []string{unrelated})
	if err != nil {
		t.Fatal(err)
	}
	initial, err = config.UpdateStore(ctx, db, []string{unrelated}, initial.Revision, "setup", func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
		return map[string]json.RawMessage{unrelated: json.RawMessage(`"` + secret + `"`)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	const actor = "authenticated-user"
	service := New(db, nil)
	call := func(method, payload string, target any) {
		t.Helper()
		result, err := service.RulesCall(ctx, actor, "apiKeys.settings."+method, json.RawMessage(payload))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(result), secret) || strings.Contains(string(result), unrelated) || strings.Contains(string(result), actor) {
			t.Fatal("unrelated configuration or actor escaped the host")
		}
		if err := json.Unmarshal(result, target); err != nil {
			t.Fatal(err)
		}
	}
	var before struct{ Revision string }
	call("read", `{}`, &before)
	if before.Revision != initial.Revision {
		t.Fatalf("read revision = %s, want %s", before.Revision, initial.Revision)
	}

	const path = "apiKeys.allowSameAsMe"
	payload := `{"changes":[{"op":"set","path":"` + path + `","value":false}],"expectedRevision":"` + before.Revision + `"}`
	var saved struct {
		Revision    string
		TakesEffect string
		Snapshot    ruleConfigSnapshot
	}
	call("update", payload, &saved)
	if saved.Revision == "" || saved.Revision == before.Revision || saved.TakesEffect != "shadowed" {
		t.Fatalf("unexpected save result: %+v", saved)
	}
	if len(saved.Snapshot.Items) != len(rulePaths) {
		t.Fatalf("unexpected projected settings: %+v", saved.Snapshot.Items)
	}
	item := saved.Snapshot.Items[0]
	if item.Path != path || item.Value != true || !item.Stored || item.StoreValue != false || item.Source != "env" {
		t.Fatalf("stored override did not preserve the environment rule: %+v", item)
	}
	var updatedBy string
	if err := db.QueryRowContext(ctx, `SELECT updated_by FROM config_entries WHERE path = ?`, path).Scan(&updatedBy); err != nil || updatedBy != actor {
		t.Fatalf("updated_by = %q, error = %v", updatedBy, err)
	}

	var conflict apierror.Body
	call("update", payload, &conflict)
	if conflict.Error.Code != 409 || conflict.Error.Reason != "CONFIG_REVISION_CONFLICT" || conflict.Error.Metadata["current"] != saved.Revision {
		t.Fatalf("unexpected conflict: %+v", conflict)
	}
	for _, injected := range []string{
		`{"expectedRevision":"` + saved.Revision + `","changes":[],"actor":"forged"}`,
		`{"expectedRevision":"` + saved.Revision + `","changes":[{"op":"unset","path":"` + unrelated + `"}]}`,
		`{"expectedRevision":"` + saved.Revision + `","changes":[{"op":"unset","path":"` + path + `","actor":"forged"}]}`,
	} {
		if _, err := service.RulesCall(ctx, actor, "apiKeys.settings.update", json.RawMessage(injected)); err == nil {
			t.Fatal("accepted an unapproved configuration mutation")
		}
	}
}
