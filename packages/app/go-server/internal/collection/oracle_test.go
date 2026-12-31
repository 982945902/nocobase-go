package collection_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/repoinput"
)

// Use a disposable Oracle schema with no managed collection catalog.
func TestOracleCollection(t *testing.T) {
	path := os.Getenv("NOCOBASE_TEST_ORACLE_DSN_FILE")
	if path == "" {
		t.Skip("set NOCOBASE_TEST_ORACLE_DSN_FILE for the live Oracle collection fixture")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(strings.TrimSpace(string(data)))
	if err != nil || dsn.User == nil {
		t.Fatal("invalid Oracle test DSN")
	}
	port, err := strconv.Atoi(dsn.Port())
	if err != nil {
		t.Fatal("invalid Oracle test port")
	}
	password, _ := dsn.User.Password()
	manager, err := database.NewManager(config.Database{Connections: map[string]map[string]any{"main": {
		"dialect": "oracle", "host": dsn.Hostname(), "port": port, "serviceName": strings.TrimPrefix(dsn.Path, "/"),
		"username": dsn.User.Username(), "password": password,
	}}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	create := func(table, ddl string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `CREATE TABLE "`+table+`" `+ddl); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := db.ExecContext(cleanup, `DROP TABLE "`+table+`" PURGE`); err != nil {
				t.Error(err)
			}
		})
	}
	create("__nocobase_collection_metadata", `("name" VARCHAR2(128) PRIMARY KEY, "document" CLOB NOT NULL, "revision" NUMBER(10) NOT NULL)`)
	create("oracle_groups", `("id" NUMBER(10) GENERATED ALWAYS AS IDENTITY PRIMARY KEY, "label" VARCHAR2(40) UNIQUE NOT NULL)`)
	create("oracle_members", `("zone" VARCHAR2(20), "code" VARCHAR2(20), "group_id" NUMBER(10) REFERENCES "oracle_groups"("id"), "score" NUMBER(10) DEFAULT 0 NOT NULL, "rev" NUMBER(10) NOT NULL, "note" CLOB, "label" VARCHAR2(40), "payload" CLOB CHECK ("payload" IS JSON), "status" VARCHAR2(16), "fixed" CHAR(4 CHAR), PRIMARY KEY ("zone", "code")) PARTITION BY HASH ("zone") PARTITIONS 2`)
	create("oracle_defaults", `("id" NUMBER(10) GENERATED ALWAYS AS IDENTITY PRIMARY KEY, "enabled" BOOLEAN DEFAULT TRUE, "day" DATE DEFAULT DATE '2026-12-28')`)
	create("oracle_tags", `("id" NUMBER(10) GENERATED ALWAYS AS IDENTITY PRIMARY KEY)`)
	create("oracle_group_tags", `("group_id" NUMBER(10) REFERENCES "oracle_groups"("id"), "tag_id" NUMBER(10) REFERENCES "oracle_tags"("id"), PRIMARY KEY ("group_id", "tag_id"))`)
	for name, doc := range map[string]string{
		"oracleGroups":    `"relations":{"members":{"type":"hasMany","target":"oracleMembers","sourceKey":"id","foreignKey":"groupId"},"tags":{"type":"belongsToMany","target":"oracleTags","through":"oracleGroupTags","foreignKey":"groupId","otherKey":"tagId"}}`,
		"oracleTags":      `"fields":{}`,
		"oracleGroupTags": `"fields":{"groupId":{"type":"integer"},"tagId":{"type":"integer"}}`,
		"oracleMembers":   `"optimisticLock":{"field":"rev","strategy":"increment"},"fields":{"groupId":{"type":"integer"},"score":{"type":"integer"},"rev":{"type":"integer"},"payload":{"type":"json"},"status":{"type":"enum","values":["paid","paid "]}},"relations":{"group":{"type":"belongsTo","target":"oracleGroups","targetKey":"id","foreignKey":"groupId"}}`,
		"oracleDefaults":  `"fields":{"day":{"type":"date"}}`,
	} {
		_, err := db.ExecContext(ctx, `INSERT INTO "__nocobase_collection_metadata" ("name", "document", "revision") VALUES (?, ?, 1)`, name, fmt.Sprintf(`{"version":1,"name":%q,%s}`, name, doc))
		if err != nil {
			t.Fatal(err)
		}
	}
	catalog, err := collection.LoadDialect(ctx, db, "oracle", "")
	if err != nil {
		t.Fatal(err)
	}
	groups, groupsOK := catalog.Lookup("oracleGroups")
	members, membersOK := catalog.Lookup("oracleMembers")
	defaults, defaultsOK := catalog.Lookup("oracleDefaults")
	if !groupsOK || !membersOK || !defaultsOK || !groups.Fields["id"].Managed || !reflect.DeepEqual(members.PrimaryKey, []string{"zone", "code"}) {
		t.Fatal("unexpected managed collections or keys")
	}
	group := run(t, groups, repoinput.CreateOne, obj{"values": obj{"label": "Blue", "members": obj{"create": []any{
		obj{"zone": "A", "code": "X", "label": "item_%", "note": "memo", "score": 8, "payload": obj{"tags": []any{"match"}}, "status": "paid", "fixed": "sh"},
		obj{"zone": "B", "code": "X", "label": "", "note": "other", "score": 2, "status": "paid "},
	}}}}).(obj)
	if group["id"] == nil {
		t.Fatal(group)
	}
	if row := run(t, defaults, repoinput.CreateOne, obj{"values": obj{}}).(obj); row["id"] == nil || row["enabled"] != true || row["day"] != "2026-12-28" {
		t.Fatal(row)
	}

	t.Run("filters and pagination", func(t *testing.T) {
		query := func(path []string, op string, value any) obj {
			condition := obj{"kind": "condition", "path": path, "operator": op}
			if value != nil {
				condition["value"] = value
			}
			return obj{"kind": "filter", "version": 1, "root": obj{"kind": "group", "logic": "and", "items": []any{condition}}}
		}
		insensitive := query([]string{"note"}, "$eq", "MEMO")
		insensitive["root"].(obj)["items"].([]any)[0].(obj)["mode"] = "insensitive"
		values := make([]any, 1001)
		for i := range values {
			values[i] = "missing"
		}
		values[1000] = "A"
		for _, opts := range []obj{
			{"filter": obj{"label": ""}},
			{"filter": obj{"fixed": "sh"}},
			{"filter": obj{"note": "memo"}},
			{"filter": obj{"status": "paid "}},
			{"filter": insensitive},
			{"filter": query([]string{"label"}, "$includes", "_%")},
			{"filter": query([]string{"label"}, "$notEmpty", nil)},
			{"filter": query([]string{"label"}, "$empty", nil)},
			{"filter": query([]string{"note"}, "$ne", "memo")},
			{"filter": query([]string{"fixed"}, "$in", []any{"sh", "none"})},
			{"filter": query([]string{"zone"}, "$in", values)},
		} {
			if got := run(t, members, repoinput.Count, opts); got != int64(1) {
				t.Fatalf("filter %v matched %v rows", opts, got)
			}
		}
		filter := query([]string{"group", "label"}, "$eq", "Blue")
		if got := run(t, members, repoinput.Count, obj{"filter": filter}); got != int64(2) {
			t.Fatal(got)
		}
		page := run(t, members, repoinput.FindMany, obj{"filter": filter, "sort": sortBy("zone"), "offset": 1, "limit": 1}).([]obj)
		if len(page) != 1 || page[0]["zone"] != "B" || page[0]["rev"] != int64(1) {
			t.Fatal(page)
		}
		row := run(t, members, repoinput.FindOne, obj{"filter": obj{"zone": "A", "code": "X"}}).(obj)
		if !reflect.DeepEqual(row["payload"], obj{"tags": []any{"match"}}) {
			t.Fatal(row)
		}
		if _, err := db.ExecContext(ctx, `UPDATE "oracle_members" SET "note" = EMPTY_CLOB() WHERE "zone" = 'B'`); err != nil {
			t.Fatal(err)
		}
		for _, op := range []string{"$empty", "$notEmpty"} {
			if got := run(t, members, repoinput.Count, obj{"filter": query([]string{"note"}, op, nil)}); got != int64(1) {
				t.Fatalf("CLOB %s matched %v rows", op, got)
			}
		}
	})

	t.Run("group and nested projection", func(t *testing.T) {
		grouped := run(t, members, repoinput.GroupBy, obj{"by": []string{"code"}, "aggregate": obj{"kind": "aggregate", "version": 1, "items": []any{
			obj{"kind": "count", "alias": "n"}, obj{"kind": "sum", "field": "score", "alias": "total"},
		}}, "having": obj{"n": 2}, "sort": sortBy("total")})
		if !reflect.DeepEqual(grouped, []obj{{"code": "X", "n": int64(2), "total": "10"}}) {
			t.Fatal(grouped)
		}
		grouped = run(t, members, repoinput.GroupBy, obj{"by": []string{"status"}, "aggregate": obj{"kind": "aggregate", "version": 1, "items": []any{
			obj{"kind": "count", "alias": "n"},
		}}, "having": obj{"status": "paid "}})
		if !reflect.DeepEqual(grouped, []obj{{"status": "paid ", "n": int64(1)}}) {
			t.Fatal(grouped)
		}
		include := obj{"kind": "include", "relation": "members", "sort": sortBy("score"), "limit": 1, "select": obj{"kind": "selection", "fields": []string{"zone"}, "includes": []any{
			obj{"kind": "include", "relation": "group", "select": obj{"kind": "selection", "fields": []string{"label"}}},
		}}}
		row := run(t, groups, repoinput.FindOne, obj{"filter": obj{"id": group["id"]}, "select": obj{"kind": "select", "version": 1, "root": obj{"kind": "selection", "fields": []string{}, "includes": []any{include}}}})
		if !reflect.DeepEqual(row, obj{"members": []obj{{"zone": "B", "group": obj{"label": "Blue"}}}}) {
			t.Fatal(row)
		}
	})

	t.Run("through relation", func(t *testing.T) {
		tags, ok := catalog.Lookup("oracleTags")
		if !ok {
			t.Fatal("missing tag collection")
		}
		tag := run(t, tags, repoinput.CreateOne, obj{"values": obj{}}).(obj)
		selector := obj{"id": group["id"]}
		tagKey := obj{"id": tag["id"]}
		run(t, groups, repoinput.UpdateOne, obj{"filter": selector, "values": obj{"tags": obj{"connect": []any{tagKey}}}})
		include := obj{"kind": "include", "relation": "tags", "select": obj{"kind": "selection", "fields": []string{"id"}}}
		selectTags := obj{"kind": "select", "version": 1, "root": obj{"kind": "selection", "fields": []string{}, "includes": []any{include}}}
		if row := run(t, groups, repoinput.FindOne, obj{"filter": selector, "select": selectTags}); !reflect.DeepEqual(row, obj{"tags": []obj{tagKey}}) {
			t.Fatal(row)
		}
		run(t, groups, repoinput.UpdateOne, obj{"filter": selector, "values": obj{"tags": obj{"disconnect": []any{tagKey}}}})
		if row := run(t, groups, repoinput.FindOne, obj{"filter": selector, "select": selectTags}); !reflect.DeepEqual(row, obj{"tags": []obj{}}) {
			t.Fatal(row)
		}
	})

	t.Run("optimistic race", func(t *testing.T) {
		selector := obj{"zone": "A", "code": "X"}
		start := make(chan struct{})
		results := make(chan error, 2)
		for range 2 {
			go func() {
				<-start
				_, err := members.Do(ctx, repoinput.UpdateOne, obj{"filter": selector, "ifVersion": 1, "values": obj{"score": obj{"increment": 1}}})
				results <- err
			}()
		}
		close(start)
		wins := 0
		for range 2 {
			if err := <-results; err == nil {
				wins++
			} else {
				code(t, err, "VERSION_CONFLICT")
			}
		}
		row := run(t, members, repoinput.FindOne, obj{"filter": selector}).(obj)
		if wins != 1 || row["score"] != int64(9) || row["rev"] != int64(2) {
			t.Fatalf("wins %d, row %v", wins, row)
		}
	})

	t.Run("composite identity and transactions", func(t *testing.T) {
		selector := obj{"id": group["id"]}
		if _, err := groups.Do(ctx, repoinput.UpdateOne, obj{"filter": selector, "values": obj{"label": "rollback", "members": obj{"create": []any{
			obj{"zone": "C", "code": "Y"}, obj{"zone": "A", "code": "X"},
		}}}}); err == nil {
			t.Fatal("duplicate composite identity accepted")
		}
		if run(t, groups, repoinput.Exists, obj{"filter": obj{"label": "rollback"}}) != false || run(t, members, repoinput.Count, obj{}) != int64(2) {
			t.Fatal("nested writes escaped rollback")
		}
		run(t, groups, repoinput.UpdateOne, obj{"filter": selector, "values": obj{"members": obj{"set": []any{obj{"zone": "A", "code": "X"}}}}})
		if run(t, members, repoinput.Count, obj{"filter": obj{"groupId": group["id"]}}) != int64(1) {
			t.Fatal("composite relation replacement detached the wrong rows")
		}
		for _, commit := range []bool{false, true} {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			req, err := repoinput.Normalize(repoinput.DeleteOne, obj{"filter": obj{"zone": "B", "code": "X"}}, members.Input(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := members.ExecuteTx(ctx, tx, req, collection.MutationScope{}); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM "oracle_members" WHERE "zone" = ?`, "B").Scan(&count); err != nil || count != 0 {
				t.Fatalf("transaction count %d, error %v", count, err)
			}
			if commit {
				err = tx.Commit()
			} else {
				err = tx.Rollback()
			}
			if err != nil && err != sql.ErrTxDone {
				t.Fatal(err)
			}
			if exists := run(t, members, repoinput.Exists, obj{"filter": obj{"zone": "B", "code": "X"}}); exists != !commit {
				t.Fatal(exists)
			}
		}
	})
}
