package sqlmetadata

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/microsoft/go-mssqldb"
	_ "github.com/sijms/go-ora/v2"
	_ "modernc.org/sqlite"
)

func TestSQLiteMetadata(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	execute(t, ctx, tx,
		`CREATE TABLE "a(parent)" (a INTEGER, b TEXT, PRIMARY KEY (b, a)) WITHOUT ROWID`,
		`CREATE TABLE "Child" (
			id INTEGER PRIMARY KEY,
			b TEXT NOT NULL DEFAULT 'a''b', a INTEGER,
			calc INTEGER GENERATED ALWAYS AS (length(b)) STORED,
			CONSTRAINT check_a CHECK (a >= 0), UNIQUE (a, b),
			FOREIGN KEY (b, a) REFERENCES "a(parent)" ON UPDATE CASCADE ON DELETE RESTRICT
		) STRICT`,
		`CREATE INDEX "child(select)" ON "Child" (substr(b, 1, 2) DESC, a) WHERE a IS NOT NULL`,
		`CREATE VIEW "v(as)" ("c(heck)") AS SELECT b FROM "Child"`,
		`CREATE TABLE desc_key (id INTEGER PRIMARY KEY DESC)`,
	)
	tables, err := ListTables(ctx, tx, "sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 4 || tables[0].TableName != "Child" || tables[3] != (TableRef{Schema: "main", TableName: "v(as)", Kind: "view"}) {
		t.Fatalf("unexpected tables: %+v", tables)
	}
	table, err := Inspect(ctx, tx, "sqlite", "main", "Child")
	if err != nil {
		t.Fatal(err)
	}
	assertKeyColumns(t, table.PrimaryKey, "id")
	if table.Strict == nil || !*table.Strict || len(table.Columns) != 4 || !table.Columns[0].AutoIncrement || table.Columns[1].Nullable ||
		table.Columns[1].Default == nil || table.Columns[1].Default.Value != "a'b" || table.Columns[3].Generated == nil || !*table.Columns[3].Generated.Stored {
		t.Fatalf("unexpected columns: %+v", table.Columns)
	}
	if len(table.UniqueConstraints) != 1 || !slices.Equal(table.UniqueConstraints[0].Columns, []string{"a", "b"}) {
		t.Fatalf("unexpected unique constraints: %+v", table.UniqueConstraints)
	}
	if len(table.CheckConstraints) != 1 || table.CheckConstraints[0].Expression != "a >= 0" {
		t.Fatalf("unexpected checks: %+v", table.CheckConstraints)
	}
	index := findIndex(t, table, "child(select)")
	if !index.Partial || index.Predicate != "a IS NOT NULL" || len(index.Keys) != 2 || index.Keys[0].Expression != "substr(b, 1, 2)" || index.Keys[0].Order != "desc" || index.Keys[1].ColumnName != "a" {
		t.Fatalf("unexpected expression index: %+v", index)
	}
	fk := onlyForeignKey(t, table)
	if fk.ReferencedCollection != (CollectionIdentity{Schema: "main", TableName: "a(parent)"}) || !slices.Equal(fk.Columns, []string{"b", "a"}) ||
		!slices.Equal(fk.ReferencedColumns, []string{"b", "a"}) || fk.OnUpdate != "cascade" || fk.OnDelete != "restrict" {
		t.Fatalf("unexpected implicit foreign key: %+v", fk)
	}
	parent, err := Inspect(ctx, tx, "sqlite", "", "a(parent)")
	if err != nil {
		t.Fatal(err)
	}
	assertKeyColumns(t, parent.PrimaryKey, "b", "a")
	desc, err := Inspect(ctx, tx, "sqlite", "", "desc_key")
	if err != nil || len(desc.Columns) != 1 || desc.Columns[0].AutoIncrement {
		t.Fatalf("unexpected DESC key: %+v, %v", desc, err)
	}
	view, err := Inspect(ctx, tx, "sqlite", "", "v(as)")
	if err != nil || view.Kind != "view" || view.ViewDefinition != `SELECT b FROM "Child"` {
		t.Fatalf("unexpected view: %+v, %v", view, err)
	}
	if _, err := Inspect(ctx, tx, "sqlite", "", `Child'; DROP TABLE "Child";--`); !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("quoted table probe: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE "Child" ADD COLUMN later TEXT`); err != nil {
		t.Fatal(err)
	}
	table, err = Inspect(ctx, tx, "sqlite", "", "Child")
	if err != nil || len(table.Columns) != 5 || table.Columns[4].ColumnName != "later" {
		t.Fatalf("unexpected altered metadata: %+v, %v", table.Columns, err)
	}
}

// Set the corresponding NOCOBASE_SQLMETADATA_*_DSN to run against a dedicated
// live database. The fixtures create uniquely named relations and remove them.
func TestLiveMetadata(t *testing.T) {
	for _, spec := range []struct{ dialect, driver, env string }{
		{"postgres", "pgx", "NOCOBASE_SQLMETADATA_POSTGRES_DSN"},
		{"mysql", "mysql", "NOCOBASE_SQLMETADATA_MYSQL_DSN"},
		{"mssql", "sqlserver", "NOCOBASE_SQLMETADATA_MSSQL_DSN"},
		{"oracle", "oracle", "NOCOBASE_SQLMETADATA_ORACLE_DSN"},
	} {
		t.Run(spec.dialect, func(t *testing.T) {
			dsn := os.Getenv(spec.env)
			if dsn == "" {
				t.Skipf("set %s to exercise the live catalog", spec.env)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			db, err := sql.Open(spec.driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			testLiveDatabase(t, ctx, db, spec.dialect)
		})
	}
}

func testLiveDatabase(t *testing.T, ctx context.Context, db *sql.DB, dialect string) {
	t.Helper()
	var random [5]byte
	rand.Read(random[:])
	prefix := "nbm_" + hex.EncodeToString(random[:])
	parent, child, view, index := prefix+"_par", prefix+"_chi", prefix+"_v", prefix+"_idx"
	schema, qualifier := "", ""
	dataType := "VARCHAR(30)"
	if dialect == "oracle" {
		dataType = "VARCHAR2(30 BYTE)"
	}
	if dialect == "postgres" {
		schema, qualifier = prefix, prefix+"."
		execute(t, ctx, db, "CREATE SCHEMA "+schema)
		removeRelation(t, db, "SCHEMA", schema)
	}
	execute(t, ctx, db, fmt.Sprintf("CREATE TABLE %s%s (a INTEGER NOT NULL, b INTEGER NOT NULL, PRIMARY KEY (b, a))", qualifier, parent))
	removeRelation(t, db, "TABLE", qualifier+parent)
	execute(t, ctx, db, fmt.Sprintf(`CREATE TABLE %s%s (
		a INTEGER NOT NULL, b INTEGER NOT NULL, note %s DEFAULT 'hello',
		PRIMARY KEY (b, a), UNIQUE (note), CHECK (a >= 0),
		FOREIGN KEY (a, b) REFERENCES %s%s (b, a) ON DELETE CASCADE
	)`, qualifier, child, dataType, qualifier, parent))
	removeRelation(t, db, "TABLE", qualifier+child)
	indexDDL := fmt.Sprintf("CREATE INDEX %s ON %s%s (note DESC, a)", index, qualifier, child)
	if dialect == "postgres" {
		indexDDL = fmt.Sprintf("CREATE INDEX %s ON %s%s (lower(note) DESC NULLS LAST) INCLUDE (a) WHERE b > 0", index, qualifier, child)
		execute(t, ctx, db, fmt.Sprintf("COMMENT ON COLUMN %s%s.note IS 'test comment'", qualifier, child))
	}
	if dialect == "mssql" {
		indexDDL = fmt.Sprintf("CREATE UNIQUE INDEX %s ON %s (note DESC) INCLUDE (a) WHERE note IS NOT NULL", index, child)
	}
	execute(t, ctx, db, indexDDL)
	execute(t, ctx, db, fmt.Sprintf("CREATE VIEW %s%s AS SELECT a FROM %s%s", qualifier, view, qualifier, child))
	removeRelation(t, db, "VIEW", qualifier+view)
	if dialect == "oracle" {
		parent, child, view, index = strings.ToUpper(parent), strings.ToUpper(child), strings.ToUpper(view), strings.ToUpper(index)
	}
	if dialect == "postgres" {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		execute(t, ctx, tx, "SET TRANSACTION READ ONLY", "SET LOCAL search_path TO "+schema)
		visible, err := Inspect(ctx, tx, dialect, "", child)
		if err != nil || visible.Schema != schema {
			t.Fatalf("PostgreSQL default schema: %+v, %v", visible, err)
		}
	}
	tables, err := ListTables(ctx, db, dialect, schema)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(tables, func(table TableRef) bool { return table.TableName == child && table.Kind == "table" }) ||
		!slices.ContainsFunc(tables, func(table TableRef) bool { return table.TableName == view && table.Kind == "view" }) {
		t.Fatalf("live fixtures missing from list: %+v", tables)
	}
	table, err := Inspect(ctx, db, dialect, schema, child)
	if err != nil {
		t.Fatal(err)
	}
	columnA, columnB, note := "a", "b", "note"
	if dialect == "oracle" {
		columnA, columnB, note = "A", "B", "NOTE"
	}
	assertKeyColumns(t, table.PrimaryKey, columnB, columnA)
	if len(table.Columns) != 3 || table.Columns[0].Nullable || table.Columns[2].ColumnName != note || table.Columns[2].Default == nil || table.Columns[2].Default.Value != "hello" {
		t.Fatalf("unexpected live columns: %+v", table.Columns)
	}
	if len(table.UniqueConstraints) != 1 || !slices.Equal(table.UniqueConstraints[0].Columns, []string{note}) {
		t.Fatalf("unexpected live unique constraints: %+v", table.UniqueConstraints)
	}
	key := onlyForeignKey(t, table)
	if key.ReferencedCollection != (CollectionIdentity{Schema: table.Schema, TableName: parent}) || key.OnDelete != "cascade" || !slices.Equal(key.Columns, []string{columnA, columnB}) ||
		!slices.Equal(key.ReferencedColumns, []string{columnB, columnA}) {
		t.Fatalf("unexpected live foreign key: %+v", key)
	}
	if (dialect == "mysql" || dialect == "oracle") && (len(table.CheckConstraints) != 1 || table.CheckConstraints[0].Expression == "") {
		t.Fatalf("unexpected %s checks: %+v", dialect, table.CheckConstraints)
	}
	inspectedIndex := findIndex(t, table, index)
	if len(inspectedIndex.Keys) == 0 {
		t.Fatalf("index lacks keys: %+v", inspectedIndex)
	}
	if dialect == "oracle" && (inspectedIndex.Keys[0].Order != "desc" || table.Columns[2].NativeType != "VARCHAR2(30 BYTE)") {
		t.Fatalf("unexpected Oracle index or native type: %+v, %+v", inspectedIndex, table.Columns[2])
	}
	if dialect == "postgres" {
		if !inspectedIndex.Partial || inspectedIndex.Predicate == "" || !slices.Equal(inspectedIndex.IncludeColumns, []string{"a"}) ||
			inspectedIndex.Keys[0].Expression == "" || inspectedIndex.Keys[0].Order != "desc" || inspectedIndex.Keys[0].Nulls != "last" || table.Columns[2].Comment != "test comment" {
			t.Fatalf("unexpected PostgreSQL index or comment: %+v, %+v", inspectedIndex, table.Columns[2])
		}
	}
	if dialect == "mssql" && (inspectedIndex.PredicateSatisfiedByNonNullKeys == nil || !*inspectedIndex.PredicateSatisfiedByNonNullKeys ||
		!slices.Equal(inspectedIndex.IncludeColumns, []string{"a"}) || inspectedIndex.Keys[0].Order != "desc") {
		t.Fatalf("unexpected SQL Server filtered index: %+v", inspectedIndex)
	}
	viewMetadata, err := Inspect(ctx, db, dialect, schema, view)
	if err != nil || viewMetadata.Kind != "view" || viewMetadata.ViewDefinition == "" {
		t.Fatalf("live view: %+v, %v", viewMetadata, err)
	}
	if _, err := Inspect(ctx, db, dialect, schema, child+"_missing"); !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("missing live table: %v", err)
	}
	if dialect == "oracle" {
		batch, err := InspectOracleCollectionTables(ctx, db, schema, []string{child, view, child + "_missing"})
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) != 2 {
			t.Fatalf("batched Oracle relation count: %d", len(batch))
		}
		for _, full := range []Table{table, viewMetadata} {
			loaded := batch[full.TableName]
			if loaded == nil || loaded.TableRef != full.TableRef || !reflect.DeepEqual(loaded.Columns, full.Columns) ||
				!reflect.DeepEqual(loaded.PrimaryKey, full.PrimaryKey) || !slices.EqualFunc(loaded.UniqueConstraints, full.UniqueConstraints, func(a, b KeyConstraint) bool { return reflect.DeepEqual(a, b) }) {
				t.Fatalf("batched Oracle collection metadata differs for %s", full.TableName)
			}
			var unique []Index
			for _, index := range full.Indexes {
				if index.Unique {
					index.BacksConstraint = nil
					index.BacksConstraints = nil
					unique = append(unique, index)
				}
			}
			if !slices.EqualFunc(loaded.Indexes, unique, func(a, b Index) bool { return reflect.DeepEqual(a, b) }) {
				t.Fatalf("batched Oracle unique indexes differ for %s", full.TableName)
			}
		}
	}
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func execute(t *testing.T, ctx context.Context, db executor, statements ...string) {
	t.Helper()
	for _, stmt := range statements {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func removeRelation(t *testing.T, db *sql.DB, kind, name string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		execute(t, ctx, db, "DROP "+kind+" "+name)
	})
}

func assertKeyColumns(t *testing.T, key *KeyConstraint, want ...string) {
	t.Helper()
	if key == nil || !slices.Equal(key.Columns, want) {
		t.Fatalf("expected key %v, got %+v", want, key)
	}
}

func onlyForeignKey(t *testing.T, table Table) ForeignKey {
	t.Helper()
	if len(table.ForeignKeys) != 1 {
		t.Fatalf("expected one foreign key, got %+v", table.ForeignKeys)
	}
	return table.ForeignKeys[0]
}

func findIndex(t *testing.T, table Table, name string) Index {
	t.Helper()
	for _, index := range table.Indexes {
		if index.Name == name {
			return index
		}
	}
	t.Fatalf("index %q missing from %+v", name, table.Indexes)
	return Index{}
}
