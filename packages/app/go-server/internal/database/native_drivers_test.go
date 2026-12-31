package database

import (
	"database/sql"
	"database/sql/driver"
	"reflect"
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
	goora "github.com/sijms/go-ora/v2"
)

func TestNativeDialectDetection(t *testing.T) {
	if IsOracle(nil) || IsMSSQL(nil) {
		t.Fatal("nil pool identified as a native dialect")
	}
	for _, dialect := range []string{"oracle", "mssql", "sqlite"} {
		t.Run(dialect, func(t *testing.T) {
			connection, err := configureConnection(map[string]any{
				"dialect": dialect, "database": ":memory:",
			}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			db := sql.OpenDB(protectedConnector{Connector: connection.connector, dialect: dialect})
			defer db.Close()
			if IsOracle(db) != (dialect == "oracle") || IsMSSQL(db) != (dialect == "mssql") {
				t.Fatalf("unexpected detection for %T", db.Driver())
			}
		})
	}
}

func TestNativeBinds(t *testing.T) {
	for _, tt := range []struct {
		name        string
		oracle      bool
		query, want string
	}{
		{
			name: "Oracle lexical constructs and numeric collision", oracle: true,
			query: `select 'a''?', "a""?", q'[it's ? :2]', NQ'!x'? !', :1, ? /* :2 ? */, ? from dual -- ?`,
			want:  `select 'a''?', "a""?", q'[it's ? :2]', NQ'!x'? !', :1, :2 /* :2 ? */, :3 from dual -- ?`,
		},
		{
			name: "SQL Server lexical constructs and case-insensitive collision",
			query: "SELECT N'?' AS [a]]?], \"a\"\"?\", @P1, ?, @@ROWCOUNT /* ? /* @p2 */ ? */, ? -- ?\r\n",
			want:  "SELECT N'?' AS [a]]?], \"a\"\"?\", @P1, @p2, @@ROWCOUNT /* ? /* @p2 */ ? */, @p3 -- ?\r\n",
		},
		{
			name: "Preserve native Oracle query", oracle: true,
			query: `select :1, :native, q'{:2 ?}', '?' from dual`,
			want:  `select :1, :native, q'{:2 ?}', '?' from dual`,
		},
		{
			name: "Preserve native SQL Server query",
			query: `SELECT @p1, @named, [?], N'?'`,
			want:  `SELECT @p1, @named, [?], N'?'`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, _ := nativeBinds(tt.query, tt.oracle); got != tt.want {
				t.Fatalf("rewritten SQL = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNativeBindPlan(t *testing.T) {
	for _, tt := range []struct {
		name   string
		oracle bool
		query  string
		args   []string
		want   []string
	}{
		{"Oracle preserves positional occurrence order", true, "select ?, :1, ? from dual", []string{"", "", ""}, []string{"", "", ""}},
		{"Oracle combines named and portable arguments", true, "select ?, :label, ? from dual", []string{"label", "", ""}, []string{"label", "1", "2"}},
		{"SQL Server uses the driver ordinal for a pure positional query", false, "select ?, ?", []string{"", ""}, []string{"", ""}},
		{"SQL Server local variable does not consume an argument", false, "declare @p1 int; select @p1, ?", []string{""}, []string{"p2"}},
		{"SQL Server preserves native positional arguments", false, "select ?, @p2, ?", []string{"", "", ""}, []string{"p1", "p2", "p3"}},
		{"SQL Server combines named and portable arguments", false, "select ?, @p1, ?", []string{"", "p1", ""}, []string{"p2", "p1", "p3"}},
		{"SQL Server can bind a native ordinal and a native name", false, "select @p1, @p3, ?", []string{"", "P3", ""}, []string{"p1", "P3", "p2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, plan := nativeBinds(tt.query, tt.oracle)
			args := make([]driver.NamedValue, len(tt.args))
			for i, name := range tt.args {
				args[i] = driver.NamedValue{Ordinal: i + 1, Name: name, Value: i}
			}
			if err := plan.apply(args, tt.oracle); err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(args))
			for i, arg := range args {
				got[i] = arg.Name
				if arg.Value != i {
					t.Errorf("argument %d changed value to %v", i, arg.Value)
				}
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("bound names = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNativeUTCDateTime(t *testing.T) {
	stamp := UTCDateTime("2025-03-02T01:02:03.456+02:00")
	want := time.Date(2025, 3, 1, 23, 2, 3, 456000000, time.UTC)
	oracle := nativeConn{nativeDriverConn: &goora.Connection{}, oracle: true}
	sqlServer := nativeConn{nativeDriverConn: &mssql.Conn{}}
	for _, checker := range []driver.NamedValueChecker{
		oracle,
		nativeStmt{Stmt: &goora.Stmt{}, conn: oracle},
		sqlServer,
		nativeStmt{Stmt: &mssql.Stmt{}, conn: sqlServer},
	} {
		arg := driver.NamedValue{Value: &stamp}
		if err := checker.CheckNamedValue(&arg); err != nil || arg.Value != want {
			t.Errorf("%T bound %v (%T), error %v, want %v", checker, arg.Value, arg.Value, err, want)
		}
		var nilStamp *UTCDateTime
		arg.Value = nilStamp
		if err := checker.CheckNamedValue(&arg); err != nil || arg.Value != nil {
			t.Errorf("%T bound nil as %v, error %v", checker, arg.Value, err)
		}
		arg.Value = UTCDateTime("invalid")
		if err := checker.CheckNamedValue(&arg); err == nil {
			t.Errorf("%T accepted an invalid timestamp", checker)
		}
	}
}
