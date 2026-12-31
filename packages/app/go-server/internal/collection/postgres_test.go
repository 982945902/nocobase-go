package collection_test

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/sqlsyntax"
)

func TestPostgreSQLCollection(t *testing.T) {
	dsn := os.Getenv("NOCOBASE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("NOCOBASE_TEST_POSTGRES_DSN is not configured")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	schema := "nb_collection_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	schemaName, err := sqlsyntax.PostgreSQL.Identifier(schema)
	if err != nil {
		t.Fatal(err)
	}
	quoted, _ := sqlsyntax.PostgreSQL.Compile(schemaName)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA " + quoted)
	defer func() {
		if _, err := db.ExecContext(ctx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	exec("CREATE TABLE " + quoted + `.__nocobase_collection_metadata (name text PRIMARY KEY, document jsonb NOT NULL, revision integer NOT NULL)`)
	exec("CREATE TABLE " + quoted + `.articles (id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY, title text UNIQUE NOT NULL, active boolean NOT NULL DEFAULT true, score integer NOT NULL DEFAULT 0, rev integer NOT NULL, payload jsonb, published_at timestamptz, published_on date)`)
	exec("INSERT INTO "+quoted+`.__nocobase_collection_metadata VALUES ('articles',$1,1)`, `{"version":1,"name":"articles","fields":{"publishedAt":{},"title":{},"active":{}},"optimisticLock":{"field":"rev","strategy":"increment"}}`)
	catalog, err := collection.LoadDialect(ctx, db, "postgres", schema)
	if err != nil {
		t.Fatal(err)
	}
	articles, ok := catalog.Lookup("articles")
	if !ok || articles.Fields["payload"].Type != "json" || len(articles.Unique) != 2 {
		t.Fatalf("unexpected article metadata: %+v", articles)
	}
	if !slices.Equal(articles.DeclaredFields, []string{"title", "active", "publishedAt"}) {
		t.Fatalf("declared columns in physical order: %v", articles.DeclaredFields)
	}
	first := run(t, articles, repoinput.CreateOne, obj{"values": obj{"title": "first", "payload": obj{"tags": []any{"match"}}, "publishedAt": "2026-12-27T08:00:00+08:00", "publishedOn": "2026-12-27"}}).(obj)
	if first["id"] != int64(1) || first["active"] != true || first["rev"] != int64(1) || first["publishedAt"] != "2026-12-27T00:00:00.000Z" || first["publishedOn"] != "2026-12-27" {
		t.Fatal(first)
	}
	run(t, articles, repoinput.CreateOne, obj{"values": obj{"title": "second", "active": false}})
	filter := obj{"kind": "filter", "version": 1, "root": obj{"kind": "group", "logic": "and", "items": []any{
		obj{"kind": "condition", "path": []string{"payload"}, "jsonPath": []any{"tags"}, "operator": "$jsonHas", "value": "match"},
	}}}
	if exists := run(t, articles, repoinput.Exists, obj{"filter": filter}); exists != true {
		t.Fatal(exists)
	}
	page := run(t, articles, repoinput.FindMany, obj{"sort": sortBy("id"), "limit": 1, "offset": 1}).([]obj)
	if len(page) != 1 || page[0]["title"] != "second" {
		t.Fatal(page)
	}
	target := obj{"id": first["id"]}
	updated := run(t, articles, repoinput.UpdateOne, obj{"filter": target, "ifVersion": 1, "values": obj{"score": obj{"increment": 7}}}).(obj)
	if updated["score"] != int64(7) || updated["rev"] != int64(2) {
		t.Fatal(updated)
	}
	deleted := run(t, articles, repoinput.DeleteOne, obj{"filter": target, "ifVersion": 2}).(obj)
	if deleted["deleted"] != true {
		t.Fatal(deleted)
	}
}
