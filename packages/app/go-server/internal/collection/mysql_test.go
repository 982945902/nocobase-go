package collection_test

import (
	"database/sql"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
)

// NOCOBASE_TEST_MYSQL_DSN must select a dedicated MySQL or MariaDB test database.
func TestMySQLCollection(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("NOCOBASE_TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("NOCOBASE_TEST_MYSQL_DSN is not configured")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		t.Fatal("NOCOBASE_TEST_MYSQL_DSN must select a dedicated test database")
	}
	cfg.ParseTime = true
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	cfg.Params["time_zone"] = "'+00:00'"
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	create := func(name, definition string) {
		t.Helper()
		exec("CREATE TABLE " + name + " (" + definition + ") ENGINE=InnoDB")
		t.Cleanup(func() {
			if _, err := db.Exec("DROP TABLE " + name); err != nil {
				t.Error(err)
			}
		})
	}
	create("__nocobase_collection_metadata", "name VARCHAR(191) PRIMARY KEY, document JSON NOT NULL, revision INT NOT NULL")
	create("groups_fixture", "id BIGINT AUTO_INCREMENT PRIMARY KEY, label VARCHAR(100) NOT NULL UNIQUE")
	create("articles_fixture", `id INT AUTO_INCREMENT PRIMARY KEY, title VARCHAR(100) NOT NULL UNIQUE,
		group_id BIGINT, score INT NOT NULL DEFAULT 0, rev INT NOT NULL, active BOOLEAN NOT NULL DEFAULT TRUE,
		payload JSON, published_at TIMESTAMP(3) NULL, doubled INT AS (score * 2) STORED,
		FOREIGN KEY (group_id) REFERENCES groups_fixture (id)`)
	create("tags_fixture", "id INT AUTO_INCREMENT PRIMARY KEY, label VARCHAR(100) NOT NULL UNIQUE")
	create("article_tags_fixture", `article_id INT, tag_id INT, PRIMARY KEY (article_id, tag_id),
		FOREIGN KEY (article_id) REFERENCES articles_fixture (id), FOREIGN KEY (tag_id) REFERENCES tags_fixture (id)`)
	create("defaults_fixture", "id INT AUTO_INCREMENT PRIMARY KEY, `select` VARCHAR(100) NOT NULL DEFAULT 'default'")
	for _, fixture := range []struct{ name, document string }{
		{"groupsFixture", `{"version":1,"name":"groupsFixture","relations":{"articles":{"type":"hasMany","target":"articlesFixture","foreignKey":"groupId"}}}`},
		{"articlesFixture", `{"version":1,"name":"articlesFixture","fields":{"payload":{"type":"json"}},"optimisticLock":{"field":"rev","strategy":"increment"},"relations":{"group":{"type":"belongsTo","target":"groupsFixture","foreignKey":"groupId"},"tags":{"type":"belongsToMany","target":"tagsFixture","through":"articleTagsFixture","foreignKey":"articleId","otherKey":"tagId"}}}`},
		{"tagsFixture", `{"version":1,"name":"tagsFixture"}`},
		{"articleTagsFixture", `{"version":1,"name":"articleTagsFixture"}`},
		{"defaultsFixture", `{"version":1,"name":"defaultsFixture"}`},
	} {
		exec("INSERT INTO __nocobase_collection_metadata (name, document, revision) VALUES (?, ?, 1)", fixture.name, fixture.document)
	}
	catalog, err := collection.LoadDialect(ctx, db, "mysql", "")
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(name string) *collection.Collection {
		t.Helper()
		c, ok := catalog.Lookup(name)
		if !ok {
			t.Fatalf("missing collection %s", name)
		}
		return c
	}
	assert := func(got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %#v, want %#v", got, want)
		}
	}
	groups, articles := lookup("groupsFixture"), lookup("articlesFixture")
	assert(articles.PrimaryKey, []string{"id"})
	assert(articles.Unique, [][]string{{"id"}, {"title"}})
	assert(articles.Fields["doubled"].Managed, true)
	defaults := lookup("defaultsFixture")
	defaultRow := obj{"id": int64(1), "select": "default"}
	assert(run(t, defaults, repoinput.CreateOne, obj{"values": obj{}}), defaultRow)
	assert(run(t, defaults, repoinput.UpdateOne, obj{"filter": obj{"id": int64(1)}, "values": obj{"select": "default"}}), defaultRow)
	group := run(t, groups, repoinput.CreateOne, obj{"values": obj{"label": "group", "articles": obj{"create": []any{
		obj{"title": "first", "score": 3, "payload": obj{"tags": []any{"match"}}, "publishedAt": "2026-12-27T08:00:00.123+08:00", "tags": obj{"create": []any{obj{"label": "tag"}}}},
		obj{"title": "second", "score": 8},
	}}}}).(obj)
	assert(group["id"], int64(1))
	first := run(t, articles, repoinput.FindOne, obj{"filter": obj{"title": "first"}}).(obj)
	assert(first["id"], int64(1))
	assert(first["groupId"], "1")
	assert(first["doubled"], int64(6))
	assert(first["active"], true)
	assert(first["rev"], int64(1))
	assert(first["publishedAt"], "2026-12-27T00:00:00.123Z")
	assert(first["payload"], obj{"tags": []any{"match"}})
	condition := func(path []string, operator string, value any, jsonPath ...any) obj {
		item := obj{"kind": "condition", "path": path, "operator": operator, "value": value}
		if len(jsonPath) != 0 {
			item["jsonPath"] = jsonPath
		}
		return obj{"kind": "filter", "version": 1, "root": obj{"kind": "group", "logic": "and", "items": []any{item}}}
	}
	assert(run(t, articles, repoinput.Exists, obj{"filter": condition([]string{"payload"}, "$jsonHas", "match", "tags")}), true)
	assert(run(t, articles, repoinput.Exists, obj{"filter": condition([]string{"payload"}, "$jsonHas", "other", "tags")}), false)
	assert(run(t, articles, repoinput.Count, obj{"filter": condition([]string{"group", "label"}, "$eq", "group")}), int64(2))
	assert(run(t, articles, repoinput.FindMany, obj{"sort": sortBy("id"), "offset": 1, "select": selection("title")}), []obj{{"title": "second"}})
	include := obj{"kind": "include", "relation": "tags", "select": obj{"kind": "selection", "fields": []string{"label"}}}
	selectTags := obj{"kind": "select", "version": 1, "root": obj{"kind": "selection", "fields": []string{"title"}, "includes": []any{include}}}
	assert(run(t, articles, repoinput.FindOne, obj{"filter": obj{"id": first["id"]}, "select": selectTags}), obj{"title": "first", "tags": []obj{{"label": "tag"}}})
	aggregate := obj{"kind": "aggregate", "version": 1, "items": []any{obj{"kind": "sum", "field": "score", "alias": "total"}}}
	assert(run(t, articles, repoinput.Aggregate, obj{"aggregate": aggregate}), obj{"total": "11"})
	assert(run(t, articles, repoinput.GroupBy, obj{"by": []string{"groupId"}, "aggregate": aggregate, "having": obj{"total": "11"}, "sort": sortBy("total")}), []obj{{"groupId": "1", "total": "11"}})
	assert(run(t, groups, repoinput.UpdateOne, obj{"filter": obj{"id": group["id"]}, "values": obj{"articles": obj{"connect": []any{obj{"id": first["id"]}}}}, "select": selection("id")}), obj{"id": group["id"]})
	filter := obj{"id": first["id"]}
	update := obj{"filter": filter, "ifVersion": 1, "values": obj{"score": obj{"increment": 2}}}
	stale, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Rollback()
	var version int64
	if err := stale.QueryRowContext(ctx, "SELECT rev FROM articles_fixture WHERE id = ?", first["id"]).Scan(&version); err != nil {
		t.Fatal(err)
	}
	assert(version, int64(1))
	updated := run(t, articles, repoinput.UpdateOne, update).(obj)
	request, err := repoinput.Normalize(repoinput.UpdateOne, update, articles.Input(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = articles.ExecuteTx(ctx, stale, request, collection.MutationScope{})
	code(t, err, "VERSION_CONFLICT")
	if err := stale.Rollback(); err != nil {
		t.Fatal(err)
	}
	assert(updated["score"], int64(5))
	assert(updated["doubled"], int64(10))
	assert(updated["rev"], int64(2))
	_, err = groups.Do(ctx, repoinput.UpdateOne, obj{"filter": obj{"id": group["id"]}, "values": obj{"label": "rollback", "articles": obj{"create": []any{obj{"title": "new"}, obj{"title": "first"}}}}})
	code(t, err, "DATABASE_ERROR")
	assert(run(t, groups, repoinput.Exists, obj{"filter": obj{"label": "group"}}), true)
	assert(run(t, articles, repoinput.Exists, obj{"filter": obj{"title": "new"}}), false)
	_, err = articles.Do(ctx, repoinput.DeleteOne, obj{"filter": filter, "ifVersion": 1})
	code(t, err, "VERSION_CONFLICT")
	assert(run(t, articles, repoinput.UpdateOne, obj{"filter": filter, "values": obj{"tags": obj{"disconnect": []any{obj{"id": int64(1)}}}}, "select": selectTags}), obj{"title": "first", "tags": []obj{}})
	assert(run(t, articles, repoinput.DeleteOne, obj{"filter": filter, "ifVersion": 3, "select": selection("title")}), obj{"deleted": true, "record": obj{"title": "first"}})
}
