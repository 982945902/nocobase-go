package tsrepository

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
)

func TestExecutePolicyPostgres(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("STOCKPG_TEST_ADMIN_DSN is unset")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	schema := "tsrepository_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+quotedSchema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+quotedSchema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	cfg.RuntimeParams["search_path"] = quotedSchema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE __nocobase_collection_metadata (name text PRIMARY KEY, document text NOT NULL, revision integer NOT NULL);
		CREATE TABLE sales_orders (id text PRIMARY KEY, tenant text NOT NULL, status text NOT NULL);
		CREATE TABLE carriers (id text PRIMARY KEY, title text NOT NULL, active boolean NOT NULL);
		CREATE TABLE order_collaborators (order_id text REFERENCES sales_orders, carrier_id text REFERENCES carriers, note text, PRIMARY KEY (order_id, carrier_id));
		INSERT INTO __nocobase_collection_metadata VALUES
			('carriers', '{"version":1,"name":"carriers"}', 1),
			('salesOrders', '{"version":1,"name":"salesOrders","relations":{"collaborators":{"type":"belongsToMany","target":"carriers","through":"orderCollaborators","foreignKey":"orderId","otherKey":"carrierId"}}}', 1),
			('orderCollaborators', '{"version":1,"name":"orderCollaborators","fields":{"orderId":{"type":"string"},"carrierId":{"type":"string"}}}', 1);
		INSERT INTO sales_orders VALUES ('a', 'west', 'draft'), ('b', 'east', 'draft');
		INSERT INTO carriers VALUES ('active', 'Active Carrier', true), ('inactive', 'Inactive Carrier', false);
		INSERT INTO order_collaborators VALUES ('a', 'inactive', 'old');
	`)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := collection.LoadDialect(t.Context(), db, "postgres", schema)
	if err != nil {
		t.Fatal(err)
	}
	orders, ok := catalog.Lookup("salesOrders")
	if !ok {
		t.Fatal("salesOrders collection is missing")
	}
	run := func(action repoinput.Action, policy, input, want string) {
		t.Helper()
		result, err := ExecutePolicy(t.Context(), orders, action, json.RawMessage(policy), json.RawMessage(input))
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(result)
		if err != nil || string(body) != want {
			t.Fatalf("%s = %s, %v, want %s", action, body, err, want)
		}
	}
	refuse := func(action repoinput.Action, policy, input, code string) {
		t.Helper()
		_, err := ExecutePolicy(t.Context(), orders, action, json.RawMessage(policy), json.RawMessage(input))
		var repoErr *repoinput.RepositoryError
		if !errors.As(err, &repoErr) || repoErr.Code != code {
			t.Fatalf("%s returned %v, want %s", action, err, code)
		}
	}
	const westAST = `{"kind":"filter","version":1,"collection":"salesOrders","root":{"kind":"group","logic":"and","items":[{"kind":"condition","path":["tenant"],"operator":"$eq","value":"west"}]}}`
	const policy = `{
		"read":{"scope":` + westAST + `,"fields":["id","status"],"relations":{
			"collaborators":{"scope":{"active":true},"fields":["id","title"],"relations":false}}},
		"create":false,
		"update":{"scope":{"tenant":"west"},"fields":["status"],"relations":{
			"collaborators":{"scope":{"active":true},"connect":{"through":{"fields":["note"]}},"disconnect":{}}}},
		"delete":false
	}`
	const include = `{"kind":"select","version":1,"root":{"kind":"selection","includes":[{"kind":"include","relation":"collaborators","select":{"kind":"selection"}}]}}`
	run(repoinput.FindMany, policy, `{ "select":`+include+`}`, `[{"collaborators":[],"id":"a","status":"draft"}]`)
	run(repoinput.FindOne, policy, `{"filter":{"id":"b"}}`, `null`)
	run(repoinput.Count, policy, `{}`, `1`)
	refuse(repoinput.Count, `{}`, `{}`, "READ_FORBIDDEN")
	refuse(repoinput.DeleteOne, policy, `{"filter":{"id":"a"}}`, "WRITE_FORBIDDEN")
	refuse(repoinput.FindMany, policy, `{"filter":{"tenant":"west"}}`, "FIELD_READ_FORBIDDEN")
	refuse(repoinput.UpdateOne, policy, `{"filter":{"id":"a"},"values":{"tenant":"east"}}`, "FIELD_WRITE_FORBIDDEN")
	refuse(repoinput.UpdateOne, policy, `{"filter":{"id":"b"},"values":{"status":"submitted"}}`, "RECORD_NOT_FOUND")
	refuse(repoinput.UpdateOne, policy, `{"filter":{"id":"a"},"values":{"status":"submitted","collaborators":{"connect":[{"where":{"id":"inactive"},"through":{"note":"rejected"}}]}}}`, "RELATION_TARGET_NOT_FOUND")
	run(repoinput.FindOne, policy, `{"filter":{"id":"a"}}`, `{"id":"a","status":"draft"}`)
	run(repoinput.UpdateOne, policy, `{"filter":{"id":"a"},"select":`+include+`,"values":{"status":"submitted","collaborators":{"connect":[{"where":{"id":"active"},"through":{"note":"dispatch"}}]}}}`, `{"createdTargets":[],"record":{"collaborators":[{"id":"active","title":"Active Carrier"}],"id":"a","status":"submitted"}}`)
	var note string
	if err := db.QueryRowContext(t.Context(), `SELECT note FROM order_collaborators WHERE order_id = 'a' AND carrier_id = 'active'`).Scan(&note); err != nil || note != "dispatch" {
		t.Fatalf("through note = %q, %v", note, err)
	}
}

func TestParsePolicyNarrowing(t *testing.T) {
	policy, err := ParsePolicy(json.RawMessage(`{"read":{"fields":false,"relations":false},"create":false,"update":{"relations":{"collaborators":{"connect":{"through":false},"set":{"through":{"fields":false}}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if policy.Delete != nil || !policy.Create.Deny || policy.Read.Scope != nil || policy.Read.Fields == nil || len(policy.Read.Fields) != 0 || policy.Read.Relations == nil || len(policy.Read.Relations) != 0 {
		t.Fatalf("narrow policy did not preserve explicit restrictions: %#v", policy)
	}
	operations := policy.Update.Shape.Relations["collaborators"].Operations
	connect, ok := operations["connect"]
	if !ok || connect.Through != nil || operations["set"].Through == nil || len(operations["set"].Through) != 0 {
		t.Fatalf("narrow policy did not preserve operation restrictions: %#v", operations)
	}
	for _, invalid := range []string{`{"read":{"unknown":true}}`, `{"read":{"fields":["id","id"]}}`, `{"delete":{"fields":["id"]}}`, `{"read":{"scope":false}}`, `{} {}`} {
		if _, err := ParsePolicy(json.RawMessage(invalid)); err == nil {
			t.Fatalf("invalid policy accepted: %s", invalid)
		}
	}
}
