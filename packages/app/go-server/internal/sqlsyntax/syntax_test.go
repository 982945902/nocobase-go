package sqlsyntax

import (
	"database/sql"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

func TestCompileDialect(t *testing.T) {
	for _, test := range []struct {
		dialect   Dialect
		part      string
		wantQuote string
		wantBind  string
	}{
		{SQLite, `a".b`, `"schema"."a"".b"`, `?, '?'`},
		{PostgreSQL, `a".b`, `"schema"."a"".b"`, `$2, '?'`},
		{MySQL, "a`.b", "`schema`.`a``.b`", `?, '?'`},
		{SQLServer, `a].b`, `[schema].[a]].b]`, `@p2, '?'`},
		{Oracle, `a.b`, `"schema"."a.b"`, `:2, '?'`},
	} {
		name, err := test.dialect.Identifier("schema", test.part)
		if err != nil {
			t.Fatal(err)
		}
		query := Join(" ", Bind("start"), name, Join(", ", Bind(3), Raw("'?'")))
		text, args := test.dialect.Compile(query)
		if !strings.HasSuffix(text, " "+test.wantQuote+" "+test.wantBind) || !reflect.DeepEqual(args, []any{"start", 3}) {
			t.Fatalf("dialect %d: %q with %v", test.dialect, text, args)
		}
	}
	for _, component := range []string{"", "a\x00b", "\xff"} {
		if _, err := PostgreSQL.Identifier(component); err == nil {
			t.Fatalf("invalid identifier %q accepted", component)
		}
	}
	if _, err := Oracle.Identifier(`a"b`); err == nil {
		t.Fatal("Oracle accepted a double quote in an identifier")
	}
}

func TestPagination(t *testing.T) {
	var limit, offset, zero int64 = 4, 2, 0
	for _, test := range []struct {
		dialect Dialect
		limit   *int64
		offset  *int64
		want    string
		args    []any
	}{
		{SQLite, nil, nil, "SELECT x FROM t ORDER BY x", nil},
		{SQLite, nil, &offset, "SELECT x FROM t ORDER BY x LIMIT -1 OFFSET ?", []any{offset}},
		{PostgreSQL, nil, &offset, "SELECT x FROM t ORDER BY x OFFSET $1", []any{offset}},
		{PostgreSQL, &limit, &offset, "SELECT x FROM t ORDER BY x LIMIT $1 OFFSET $2", []any{limit, offset}},
		{MySQL, nil, &offset, "SELECT x FROM t ORDER BY x LIMIT 18446744073709551615 OFFSET ?", []any{offset}},
		{SQLServer, &limit, nil, "SELECT TOP (@p1) x FROM t ORDER BY x", []any{limit}},
		{SQLServer, &limit, &offset, "SELECT x FROM t ORDER BY x OFFSET @p1 ROWS FETCH NEXT @p2 ROWS ONLY", []any{offset, limit}},
		{SQLServer, &zero, &offset, "SELECT TOP (0) x FROM t ORDER BY x", nil},
		{Oracle, &limit, &offset, "SELECT x FROM t ORDER BY x OFFSET :1 ROWS FETCH NEXT :2 ROWS ONLY", []any{offset, limit}},
	} {
		page, err := test.dialect.Pagination(test.limit, test.offset, true)
		if err != nil {
			t.Fatal(err)
		}
		statement(t, test.dialect, Join("", Raw("SELECT "), page.Prefix, Raw("x FROM t ORDER BY x"), page.Suffix), test.want, test.args)
	}
	if _, err := SQLServer.Pagination(&limit, &offset, false); err == nil {
		t.Fatal("SQL Server offset accepted without ORDER BY")
	}
}

func TestDMLReturning(t *testing.T) {
	var id int
	out := sql.Out{Dest: &id}
	columns := []string{"returned"}
	for _, test := range []struct {
		dialect Dialect
		mode    ReturnMode
		outputs []any
		want    string
		args    []any
	}{
		{SQLite, ReturnRows, nil, `INSERT INTO t(x) VALUES (?) RETURNING "returned"`, []any{42}},
		{PostgreSQL, ReturnRows, nil, `INSERT INTO t(x) VALUES ($1) RETURNING "returned"`, []any{42}},
		{MySQL, ReturnReload, nil, `INSERT INTO t(x) VALUES (?)`, []any{42}},
		{SQLServer, ReturnRows, nil, `INSERT INTO t(x) OUTPUT inserted.[returned] VALUES (@p1)`, []any{42}},
		{Oracle, ReturnInto, []any{out}, `INSERT INTO t(x) VALUES (:1) RETURNING "returned" INTO :2`, []any{42, out}},
	} {
		if mode := test.dialect.ReturningMode(); mode != test.mode {
			t.Fatalf("dialect %d: got mode %v, want %v", test.dialect, mode, test.mode)
		}
		ret, err := test.dialect.Returning(Insert, columns, test.outputs...)
		if err != nil {
			t.Fatal(err)
		}
		statement(t, test.dialect, Join("", Raw("INSERT INTO t(x)"), ret.Output, Raw(" VALUES "), Wrap(Bind(42)), ret.Suffix), test.want, test.args)
	}
	for _, test := range []struct {
		op   DML
		want string
	}{{Update, ` OUTPUT inserted.[returned]`}, {Delete, ` OUTPUT deleted.[returned]`}} {
		ret, err := SQLServer.Returning(test.op, columns)
		if err != nil {
			t.Fatal(err)
		}
		statement(t, SQLServer, ret.Output, test.want, nil)
	}
	if _, err := Oracle.Returning(Update, columns); err == nil {
		t.Fatal("Oracle accepted mismatched returning columns and bind count")
	}
}

func TestJSONDialectContracts(t *testing.T) {
	col := Raw("document")
	filter, err := PostgreSQL.JSONFilter(col, "$jsonHas", []any{"a,b", float64(1)}, true)
	if err != nil {
		t.Fatal(err)
	}
	statement(t, PostgreSQL, filter, `(jsonb_typeof(((document)::jsonb #> $1::text[])) = 'array' AND (((document)::jsonb #> $2::text[]) @> $3::jsonb))`, []any{[]string{"a,b", "1"}, []string{"a,b", "1"}, "[true]"})
	filter, err = MySQL.JSONFilter(col, "$jsonEq", []any{"a.b"}, true)
	if err != nil {
		t.Fatal(err)
	}
	path := `$."a.b"`
	statement(t, MySQL, filter, `(lower(json_type(json_extract(document, ?))) IS NOT NULL AND (json_overlaps(json_array(json_extract(document, ?)), ?) AND json_overlaps(?, json_array(json_extract(document, ?)))))`, []any{path, path, "[true]", "[true]", path})
	for _, dialect := range []Dialect{SQLServer, Oracle} {
		if _, err := dialect.JSONFilter(col, "$jsonEq", nil, true); !errors.Is(err, ErrJSONFilteringUnsupported) {
			t.Fatalf("dialect %d: got %v, want JSON capability error", dialect, err)
		}
		filter, err := dialect.JSONFilter(col, "$jsonDbNull", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		statement(t, dialect, filter, "document IS NULL", nil)
	}
}

func TestSQLiteExecution(t *testing.T) {
	testExecution(t, SQLite, "sqlite", ":memory:", "id INTEGER PRIMARY KEY", "TEXT")
}

func TestPostgreSQLExecution(t *testing.T) {
	dsn := os.Getenv("NOCOBASE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set NOCOBASE_TEST_POSTGRES_DSN to run the live PostgreSQL test")
	}
	testExecution(t, PostgreSQL, "pgx", dsn, "id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY", "JSONB")
}

func TestMySQLExecution(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("NOCOBASE_TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("set NOCOBASE_TEST_MYSQL_DSN to run the live MySQL or MariaDB test")
	}
	testExecution(t, MySQL, "mysql", dsn, "id BIGINT AUTO_INCREMENT PRIMARY KEY", "JSON")
}

func testExecution(t *testing.T, dialect Dialect, driver, dsn, idDDL, jsonType string) {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // All statements must see the same temporary table.
	t.Cleanup(func() { _ = db.Close() })
	col, err := dialect.Identifier(`obj?."value`)
	if err != nil {
		t.Fatal(err)
	}
	create, _ := dialect.Compile(Join("", Raw("CREATE TEMPORARY TABLE items ("+idDDL+", "), col, Raw(" "+jsonType+")")))
	if _, err := db.Exec(create); err != nil {
		t.Fatal(err)
	}
	ret, err := dialect.Returning(Insert, []string{"id"})
	if err != nil {
		t.Fatal(err)
	}
	for i, doc := range []any{
		`{"array":[1,"1",true,null],"a.b":{"nested":[1,2]},"empty":[],"key<&":3}`,
		`{"array":[false,2],"a.b":{"nested":[2,1]},"empty":[1]}`,
		`{"array":1,"a.b":null,"empty":{}}`, `null`, nil, `{"array":[1],"key<&":4}`,
	} {
		q, args := dialect.Compile(Join("", Raw("INSERT INTO items"), Wrap(col), Raw(" VALUES "), Wrap(Bind(doc)), ret.Suffix))
		var id int64
		if dialect.ReturningMode() == ReturnReload {
			result, err := db.Exec(q, args...)
			if err != nil {
				t.Fatal(err)
			}
			id, err = result.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
		} else if err := db.QueryRow(q, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if id != int64(i+1) {
			t.Fatalf("inserted row %d: returned id %d", i+1, id)
		}
	}
	for _, test := range []struct {
		op    string
		path  []any
		value any
		want  []int
	}{
		{"$jsonDbNull", nil, nil, []int{5}},
		{"$jsonNull", nil, nil, []int{4}},
		{"$jsonAnyNull", []any{"a.b"}, nil, []int{3, 5}},
		{"$jsonEq", []any{"a.b"}, map[string]any{"nested": []any{1.0, 2}}, []int{1}},
		{"$jsonEq", []any{"a.b", "nested"}, []any{1}, nil},
		{"$jsonEq", []any{"a.b", "nested"}, []any{1, 2}, []int{1}},
		{"$jsonEq", []any{"a.b", float64(0), "nested"}, []any{1, 2}, nil},
		{"$jsonNe", []any{"a.b"}, map[string]any{"nested": []any{1, 2}}, []int{2, 3}},
		{"$jsonEmpty", []any{"empty"}, nil, []int{1}},
		{"$jsonNotEmpty", []any{"empty"}, nil, []int{2}},
		{"$jsonHas", []any{"array"}, "1", []int{1}},
		{"$jsonHasSome", []any{"array"}, []any{false, nil}, []int{1, 2}},
		{"$jsonHasEvery", []any{"array"}, []any{1, true}, []int{1}},
		{"$jsonHasSome", []any{"array"}, []any{}, nil},
		{"$jsonHasEvery", []any{"array"}, []any{}, []int{1, 2, 6}},
		{"$jsonEq", []any{"array", float64(0)}, 1, []int{1, 6}},
		{"$jsonEq", []any{"key<&"}, 3, []int{1}},
	} {
		filter, err := dialect.JSONFilter(col, test.op, test.path, test.value)
		if err != nil {
			t.Fatal(err)
		}
		q, args := dialect.Compile(Join("", Raw("SELECT id FROM items WHERE "), filter, Raw(" ORDER BY id")))
		got := readIDs(t, db, q, args)
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s %v %v: got %v, want %v", test.op, test.path, test.value, got, test.want)
		}
	}
	var limit, offset int64 = 2, 1
	page, err := dialect.Pagination(&limit, &offset, true)
	if err != nil {
		t.Fatal(err)
	}
	q, args := dialect.Compile(Join("", Raw("SELECT id FROM items ORDER BY id"), page.Suffix))
	if got := readIDs(t, db, q, args); !reflect.DeepEqual(got, []int{2, 3}) {
		t.Fatalf("page ids = %v, want [2 3]", got)
	}
}

func readIDs(t *testing.T, db *sql.DB, query string, args []any) []int {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func statement(t *testing.T, d Dialect, f Fragment, want string, wantArgs []any) {
	t.Helper()
	text, args := d.Compile(f)
	if text != want || !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("got %q %v, want %q %v", text, args, want, wantArgs)
	}
}
