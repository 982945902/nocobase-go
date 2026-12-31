package collection_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
)

func fixture(t *testing.T) (*collection.Catalog, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "repository.sqlite")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`
  CREATE TABLE __nocobase_collection_metadata (name TEXT PRIMARY KEY, document TEXT NOT NULL, revision INTEGER NOT NULL);
  CREATE TABLE article_groups (id INTEGER PRIMARY KEY AUTOINCREMENT, label TEXT NOT NULL UNIQUE);
  CREATE TABLE article_items (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL UNIQUE, group_id INTEGER REFERENCES article_groups(id), score INTEGER NOT NULL DEFAULT 0, rev INTEGER NOT NULL, payload TEXT);
  CREATE UNIQUE INDEX partial_article_score ON article_items(score) WHERE score > 10;
  CREATE UNIQUE INDEX expression_article_title ON article_items(lower(title));
  CREATE TABLE unmanaged (value TEXT);
  CREATE VIEW article_view AS SELECT id,title FROM article_items;
  CREATE TABLE "odd""Name" ("primary""Key" INTEGER PRIMARY KEY AUTOINCREMENT,"select" TEXT NOT NULL);
  INSERT INTO __nocobase_collection_metadata VALUES
  ('articleGroups','{"version":1,"name":"articleGroups","relations":{"articles":{"type":"hasMany","target":"articleItems","sourceKey":"id","foreignKey":"groupId"}}}',1),
  ('articleItems','{"version":1,"name":"articleItems","fields":{"payload":{"type":"json"}},"optimisticLock":{"field":"rev","strategy":"increment"},"relations":{"group":{"type":"belongsTo","target":"articleGroups","targetKey":"id","foreignKey":"groupId"}}}',2),
  ('articleView','{"version":1,"name":"articleView"}',1),
  ('odd"Name','{"version":1,"name":"odd\"Name","naming":{"underscored":false}}',1);
 `)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := collection.Load(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	return catalog, db
}

func run(t *testing.T, c *collection.Collection, a repoinput.Action, o repoinput.Object) any {
	t.Helper()
	value, err := c.Do(context.Background(), a, o)
	if err != nil {
		t.Fatalf("%s failed: %v (%v)", a, err, errors.Unwrap(err))
	}
	return value
}

func code(t *testing.T, err error, want string) {
	t.Helper()
	var problem *repoinput.RepositoryError
	if !errors.As(err, &problem) || problem.Code != want {
		t.Fatalf("expected %s, got %v", want, err)
	}
}

type obj = repoinput.Object

func TestCatalogAndScalars(t *testing.T) {
	catalog, _ := fixture(t)
	if got := catalog.Names(); !reflect.DeepEqual(got, []string{"articleGroups", "articleItems", "articleView", `odd"Name`}) {
		t.Fatal(got)
	}
	items, _ := catalog.Lookup("articleItems")
	if items.Table != "article_items" || items.Fields["groupId"].Column != "group_id" || items.Fields["payload"].Type != "json" || len(items.Unique) != 2 || items.OptimisticLock != "rev" {
		t.Fatalf("unexpected catalog entry: %+v", items)
	}
	view, _ := catalog.Lookup("articleView")
	_, err := view.Do(context.Background(), repoinput.CreateOne, obj{"values": obj{"title": "x"}})
	code(t, err, "READ_ONLY_COLLECTION")
	odd, _ := catalog.Lookup(`odd"Name`)
	special := `literal' ; DROP TABLE article_items; --`
	row := run(t, odd, repoinput.CreateOne, obj{"values": obj{"select": special}}).(obj)
	if row["select"] != special || row[`primary"Key`] != int64(1) {
		t.Fatal(row)
	}
	if count := run(t, odd, repoinput.Count, obj{"filter": obj{"select": special}}); count != int64(1) {
		t.Fatal(count)
	}
	for _, test := range []struct {
		value string
		want  int64
	}{{"drop table", 1}, {"%", 0}, {"_items", 1}, {"_table", 0}} {
		filter := obj{"kind": "filter", "version": 1, "root": obj{"kind": "group", "logic": "and", "items": []any{
			obj{"kind": "condition", "path": []string{"select"}, "operator": "$includes", "mode": "insensitive", "value": test.value},
		}}}
		if count := run(t, odd, repoinput.Count, obj{"filter": filter}); count != test.want {
			t.Fatalf("includes %q: got %v, want %d", test.value, count, test.want)
		}
	}
	payload := obj{"key": []any{"first", true}}
	first := run(t, items, repoinput.CreateOne, obj{"values": obj{"title": special, "score": json.Number("4"), "payload": payload}}).(obj)
	if first["rev"] != int64(1) || !reflect.DeepEqual(first["payload"], payload) {
		t.Fatal(first)
	}
	update := obj{"filter": obj{"id": first["id"]}, "ifVersion": 1, "values": obj{"score": obj{"increment": 3}}}
	result := run(t, items, repoinput.UpdateOne, update).(obj)
	if result["score"] != int64(7) || result["rev"] != int64(2) {
		t.Fatal(result)
	}
	_, err = items.Do(context.Background(), repoinput.UpdateOne, update)
	code(t, err, "VERSION_CONFLICT")
	deleted := run(t, items, repoinput.DeleteOne, obj{"ifVersion": 2, "filter": obj{"id": first["id"]}, "select": selection("title")}).(obj)
	if !reflect.DeepEqual(deleted, obj{"deleted": true, "record": obj{"title": special}}) {
		t.Fatal(deleted)
	}
}

func selection(fields ...string) obj {
	return obj{"version": 1, "kind": "select", "root": obj{"kind": "selection", "fields": fields}}
}
func sortBy(names ...string) obj {
	items := make([]any, 0, len(names))
	for _, name := range names {
		items = append(items, obj{"kind": "field", "path": []string{name}, "direction": "asc"})
	}
	return obj{"kind": "sort", "version": 1, "items": items}
}

func TestRelationExecutionAndRollback(t *testing.T) {
	catalog, _ := fixture(t)
	groups, _ := catalog.Lookup("articleGroups")
	items, _ := catalog.Lookup("articleItems")
	group := run(t, groups, repoinput.CreateOne, obj{"values": obj{"label": "group", "articles": obj{"create": []any{obj{"title": "a", "score": 3}, obj{"title": "b", "score": 8}}}}}).(obj)
	include := obj{"kind": "include", "relation": "articles", "select": obj{"kind": "selection", "fields": []string{"title"}}, "sort": sortBy("score"), "limit": 1}
	read := run(t, groups, repoinput.FindOne, obj{"filter": obj{"id": group["id"]}, "select": obj{"kind": "select", "version": 1, "root": obj{"kind": "selection", "fields": []string{}, "includes": []any{include}}}}).(obj)
	if !reflect.DeepEqual(read, obj{"articles": []obj{{"title": "a"}}}) {
		t.Fatal(read)
	}
	filter := obj{"kind": "filter", "version": 1, "root": obj{"kind": "group", "logic": "and", "items": []any{obj{"kind": "condition", "path": []string{"group", "label"}, "operator": "$eq", "value": "group"}}}}
	if count := run(t, items, repoinput.Count, obj{"filter": filter}); count != int64(2) {
		t.Fatal(count)
	}
	_, err := groups.Do(context.Background(), repoinput.UpdateOne, obj{"filter": obj{"id": group["id"]}, "values": obj{"label": "must roll back", "articles": obj{"create": []any{obj{"title": "new"}, obj{"title": "a"}}}}})
	code(t, err, "DATABASE_ERROR")
	if found := run(t, items, repoinput.Exists, obj{"filter": obj{"title": "new"}}); found != false {
		t.Fatal(found)
	}
	if found := run(t, groups, repoinput.Exists, obj{"filter": obj{"label": "group"}}); found != true {
		t.Fatal(found)
	}
	_, err = items.Do(context.Background(), repoinput.DeleteOne, obj{"filter": obj{"groupId": group["id"]}})
	code(t, err, "MULTIPLE_RECORDS_MATCHED")
}

func TestPaginationDistinctAndGroupedAggregate(t *testing.T) {
	catalog, _ := fixture(t)
	items, _ := catalog.Lookup("articleItems")
	for i, title := range []string{"a", "b", "c", "d"} {
		run(t, items, repoinput.CreateOne, obj{"values": obj{"title": title, "score": i / 2}})
	}
	distinct := run(t, items, repoinput.FindMany, obj{"sort": sortBy("score", "id"), "distinct": []string{"score"}, "select": selection("title")})
	if !reflect.DeepEqual(distinct, []obj{{"title": "a"}, {"title": "c"}}) {
		t.Fatal(distinct)
	}
	page := run(t, items, repoinput.FindMany, obj{"sort": sortBy("score", "id"), "cursor": obj{"score": 1, "id": 4}, "direction": "backward", "limit": 2, "select": selection("title")})
	if !reflect.DeepEqual(page, []obj{{"title": "b"}, {"title": "c"}}) {
		t.Fatal(page)
	}
	grouped := run(t, items, repoinput.GroupBy, obj{"by": []string{"score"}, "aggregate": obj{"kind": "aggregate", "version": 1, "items": []any{obj{"kind": "count", "alias": "count"}}}, "having": obj{"count": 2}, "sort": sortBy("score")})
	if !reflect.DeepEqual(grouped, []obj{{"score": int64(0), "count": int64(2)}, {"score": int64(1), "count": int64(2)}}) {
		t.Fatal(grouped)
	}
}

func TestExactSQLiteArithmetic(t *testing.T) {
	catalog, db := fixture(t)
	items, _ := catalog.Lookup("articleItems")
	_, err := db.Exec(`INSERT INTO article_items (title,score,rev) VALUES
		('large',9223372036854775807,1),('almost',9223372036854775806,1),('small',9,1)`)
	if err != nil {
		t.Fatal(err)
	}
	aggregate := obj{"kind": "aggregate", "version": 1, "items": []any{
		obj{"kind": "sum", "field": "score", "alias": "total"},
		obj{"kind": "avg", "field": "score", "alias": "mean"},
	}}
	greaterThan := func(field string, value any) obj {
		return obj{"kind": "filter", "version": 1, "root": obj{"kind": "group", "logic": "and", "items": []any{
			obj{"kind": "condition", "path": []string{field}, "operator": "$gt", "value": value},
		}}}
	}
	got := run(t, items, repoinput.Aggregate, obj{"filter": greaterThan("score", 10), "aggregate": aggregate})
	want := obj{"total": "18446744073709551613", "mean": "9223372036854775806.5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("aggregate: got %v, want %v", got, want)
	}
	groups := run(t, items, repoinput.GroupBy, obj{"by": []string{"score"}, "aggregate": aggregate, "having": greaterThan("total", "8.9"), "sort": sortBy("total")})
	if rows := groups.([]obj); len(rows) != 3 || rows[0]["score"] != int64(9) || rows[2]["score"] != int64(9223372036854775807) {
		t.Fatalf("grouped numeric ordering: %v", groups)
	}
	_, err = items.Do(context.Background(), repoinput.UpdateOne, obj{"filter": obj{"title": "large"}, "values": obj{"score": obj{"increment": 1}}})
	if err == nil {
		t.Fatal("expected integer overflow to reject the update")
	}
	row := run(t, items, repoinput.FindOne, obj{"filter": obj{"title": "large"}, "select": selection("score", "rev")})
	if !reflect.DeepEqual(row, obj{"score": int64(9223372036854775807), "rev": int64(1)}) {
		t.Fatalf("overflow should preserve the record: %v", row)
	}
}
