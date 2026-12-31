package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"
	"nocobase.local/server/internal/database"
)

type oracleTx struct{ *sql.Tx }

func (oracleTx) IsOracle() bool { return true }

func isOracle(db conn) bool {
	if handle, ok := db.(*sql.DB); ok {
		return database.IsOracle(handle)
	}
	dialect, ok := db.(interface{ IsOracle() bool })
	return ok && dialect.IsOracle()
}

func oracleError(err error, code int) bool {
	var native *network.OracleError
	return errors.As(err, &native) && native.ErrCode == code
}

// Oracle treats an empty VARCHAR2 as NULL. CHR(0) keeps required empty
// strings distinguishable from missing values without changing the stock DDL.
const oracleEmptyString = "\x00"

func oracleValue(f column, value any) (string, any) {
	switch v := value.(type) {
	case string:
		if f.kind == "text" {
			if v == "" {
				return "EMPTY_CLOB()", nil
			}
			return "?", goora.Clob{String: v, Valid: true}
		}
		if v == "" && strings.Contains(f.ddl, "NOT NULL") {
			return "CHR(0)", nil
		}
	case bool:
		return "?", boolNumber(v)
	}
	return "?", value
}

func boolNumber(value bool) int {
	if value {
		return 1
	}
	return 0
}

func sqlBool(db conn, value bool) any {
	if isOracle(db) {
		return boolNumber(value)
	}
	return value
}

func limitRows(db conn, count string) string {
	if isOracle(db) {
		return " FETCH NEXT " + count + " ROWS ONLY"
	}
	return " LIMIT " + count
}

func oracleColumn(f column) string {
	typ, modifiers, _ := strings.Cut(f.ddl, " ")
	check := ""
	switch typ {
	case "@time@":
		typ = "timestamp(3) with time zone"
	case "@uuid@":
		typ = "char(36)"
	case "@json@":
		typ = "varchar2(4000)"
		check = " CHECK (" + quote(f.name) + " IS JSON)"
	case "integer":
		typ = "number(10, 0)"
	case "bigint":
		typ = "number(18, 0)"
	case "boolean":
		typ = "number(1, 0)"
		modifiers = strings.ReplaceAll(modifiers, "DEFAULT false", "DEFAULT 0")
		check = " CHECK (" + quote(f.name) + " IN ('0', '1'))"
	case "text":
		typ = "clob"
	default:
		typ = strings.Replace(typ, "varchar(", "varchar2(", 1)
	}
	if modifiers == "" {
		modifiers = "NULL"
	} else if required, def, ok := strings.Cut(modifiers, " DEFAULT "); ok {
		if def == "0" || def == "1" {
			def = "'" + def + "'"
		}
		modifiers = "DEFAULT " + def + " " + required
	}
	return quote(f.name) + " " + typ + " " + modifiers + check
}

func migrateOracle(ctx context.Context, tx conn, group []collection, indexing bool) error {
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	for _, item := range group {
		if err := createOracleCollection(ctx, tx, item); err != nil {
			return fmt.Errorf("create Oracle knowledge collection %s: %w", item.name, err)
		}
		fields := record{}
		for _, field := range item.fields {
			fields[field.key] = record{"type": field.kind}
		}
		metadata := record{"version": 1, "name": item.name, "fields": fields}
		if ref := item.relation; ref.name != "" {
			metadata["relations"] = record{ref.name: record{"type": "belongsTo", "target": ref.target, "targetKey": "id", "foreignKey": ref.fk}}
		}
		doc, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO "__nocobase_collection_metadata" ("name","document","revision","created_at","updated_at")
			SELECT ?,?,1,?,? FROM dual WHERE NOT EXISTS (SELECT 1 FROM "__nocobase_collection_metadata" WHERE "name"=?)`,
			item.name, string(doc), stamp, stamp, item.name)
		if err != nil {
			return fmt.Errorf("register Oracle knowledge collection %s: %w", item.name, err)
		}
	}
	if indexing {
		_, err := tx.ExecContext(ctx, `INSERT INTO "kb_indexing_settings" ("id","namespace","lock_nonce","created_at","updated_at")
			SELECT 'global',?,?,?,? FROM dual WHERE NOT EXISTS (SELECT 1 FROM "kb_indexing_settings" WHERE "id"='global')`,
			uuid.NewString(), uuid.NewString(), stamp, stamp)
		return err
	}
	return nil
}

func oracleColumns(names []string) string {
	columns := make([]string, len(names))
	for i, name := range names {
		columns[i] = quote(name)
	}
	return "(" + strings.Join(columns, ", ") + ")"
}

func createOracleCollection(ctx context.Context, tx conn, item collection) error {
	ddl := make([]string, 0, len(item.fields)+len(item.unique)+2)
	for _, field := range item.fields {
		ddl = append(ddl, oracleColumn(field))
	}
	primary := item.fields[0].name
	ddl = append(ddl, "CONSTRAINT "+quote("idx_"+item.table+"_"+primary)+" PRIMARY KEY ("+quote(primary)+")")
	for _, columns := range item.unique {
		ddl = append(ddl, "CONSTRAINT "+quote("idx_"+item.table+"_"+strings.Join(columns, "_"))+" UNIQUE "+oracleColumns(columns))
	}
	var foreignKey string
	if ref := item.relation; ref.name != "" {
		for _, field := range item.fields {
			if field.key == ref.fk {
				foreignKey = field.name
				break
			}
		}
		target := collections[ref.target].table
		ddl = append(ddl, "CONSTRAINT "+quote("fk_"+item.table+"_"+foreignKey+"_"+target)+
			" FOREIGN KEY ("+quote(foreignKey)+") REFERENCES "+quote(target)+` ("id") ON DELETE CASCADE`)
	}
	// Oracle commits DDL implicitly. Retry incomplete installs by creating each
	// table and its constraints atomically, then creating missing indexes.
	if _, err := tx.ExecContext(ctx, "CREATE TABLE "+quote(item.table)+" ("+strings.Join(ddl, ", ")+")"); err != nil && !oracleError(err, 955) {
		return err
	}
	foreignKeyIndexed := false
	for _, columns := range item.indexes {
		if err := createOracleIndex(ctx, tx, item.table, columns); err != nil {
			return err
		}
		foreignKeyIndexed = foreignKeyIndexed || len(columns) == 1 && columns[0] == foreignKey
	}
	if foreignKey != "" && !foreignKeyIndexed {
		return createOracleIndex(ctx, tx, item.table, []string{foreignKey})
	}
	return nil
}

func createOracleIndex(ctx context.Context, tx conn, table string, columns []string) error {
	_, err := tx.ExecContext(ctx, "CREATE INDEX "+quote("idx_"+table+"_"+strings.Join(columns, "_"))+" ON "+quote(table)+oracleColumns(columns))
	if oracleError(err, 955) {
		return nil
	}
	return err
}
