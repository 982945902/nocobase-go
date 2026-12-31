package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
)

const PackageName = "@nocobase/app-plugin-knowledge"

type column struct{ key, name, kind, ddl string }
type relation struct{ name, target, fk string }
type collection struct {
	name, table     string
	fields          []column
	unique, indexes [][]string
	relation        relation
}
type record map[string]any

type conn = migration.Conn

var collections = func() map[string]collection {
	result := make(map[string]collection)
	for _, group := range [][]collection{coreCollections, indexCollections} {
		for _, item := range group {
			result[item.table] = item
			result[item.name] = item
		}
	}
	return result
}()

func Migrations() []migration.Migration {
	return []migration.Migration{
		schemaMigration("202610030010_kb_create_tables", "a058cdfc791ab425f2b1201c6b4a2276a1dad8f2e3456629ee50b586c49b7e37", coreCollections, false),
		schemaMigration("202610210010_kb_create_indexing", "5a84c952c61ba46c4ba9f9d6ef42f04a3e311a640a8d97ba0dd012599fc9d0a0", indexCollections, true),
	}
}

func mysqlMigration(tx conn) bool {
	dialect, ok := tx.(interface{ IsMySQL() bool })
	return ok && dialect.IsMySQL()
}

func schemaMigration(name, checksum string, group []collection, indexing bool) migration.Migration {
	return migration.Migration{Source: migration.Source{PackageName: PackageName, Name: name, Checksum: checksum},
		Up: func(ctx context.Context, tx conn) error {
			if isOracle(tx) {
				return migrateOracle(ctx, tx, group, indexing)
			}
			mysql := mysqlMigration(tx)
			types := strings.NewReplacer("@time@", "text", "@uuid@", "char(36)", "@json@", "json")
			now := time.Now().UTC().Truncate(time.Millisecond)
			var metadataTime any = now.UnixMilli()
			if mysql {
				types = strings.NewReplacer("@time@", "datetime(3)", "@uuid@", "char(36)", "@json@", "json", "DEFAULT '{}'", "DEFAULT ('{}')", "DEFAULT '[]'", "DEFAULT ('[]')", "text", "longtext")
				metadataTime = now
			} else {
				var truth string
				if err := tx.QueryRowContext(ctx, "SELECT CAST(TRUE AS text)").Scan(&truth); err != nil {
					return err
				}
				if truth == "true" {
					types = strings.NewReplacer("@time@", "timestamptz", "@uuid@", "uuid", "@json@", "jsonb")
					metadataTime = now
				}
			}
			for _, item := range group {
				ddl := make([]string, 0, len(item.fields)+len(item.unique)+2)
				fields := record{}
				for _, field := range item.fields {
					ddl = append(ddl, quote(field.name)+" "+types.Replace(field.ddl))
					fields[field.key] = record{"type": field.kind}
				}
				key := item.fields[0].name
				ddl = append(ddl, fmt.Sprintf("CONSTRAINT idx_%s_%s PRIMARY KEY (%s)", item.table, key, key))
				relations := record{}
				var foreignKey string
				if ref := item.relation; ref.name != "" {
					var fk string
					for _, c := range item.fields {
						if c.key == ref.fk {
							fk = c.name
							break
						}
					}
					target := collections[ref.target].table
					foreignKey = fk
					ddl = append(ddl, fmt.Sprintf("CONSTRAINT fk_%s_%s_%s FOREIGN KEY (%s) REFERENCES %s(id) ON DELETE CASCADE", item.table, fk, target, fk, target))
					relations[ref.name] = record{"type": "belongsTo", "target": ref.target, "targetKey": "id", "foreignKey": ref.fk}
				}
				var indexes []string
				foreignKeyIndexed := false
				for _, group := range []struct {
					indexes [][]string
					kind    string
				}{{item.unique, "UNIQUE "}, {item.indexes, ""}} {
					for _, index := range group.indexes {
						name := "idx_" + item.table + "_" + strings.Join(index, "_")
						cols := "(" + strings.Join(index, ",") + ")"
						if mysql {
							ddl = append(ddl, group.kind+"KEY "+name+cols)
						} else {
							indexes = append(indexes, "CREATE "+group.kind+"INDEX "+name+" ON "+item.table+cols)
						}
						foreignKeyIndexed = foreignKeyIndexed || len(index) == 1 && index[0] == foreignKey
					}
				}
				create, suffix := "CREATE TABLE ", ""
				if mysql {
					// The DDL commits implicitly. Creating all keys with the table makes retries safe.
					create = "CREATE TABLE IF NOT EXISTS "
					suffix = " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin"
				} else if foreignKey != "" && !foreignKeyIndexed {
					indexes = append(indexes, "CREATE INDEX idx_"+item.table+"_"+foreignKey+" ON "+item.table+"("+foreignKey+")")
				}
				query := create + item.table + " (" + strings.Join(ddl, ", ") + ")" + suffix
				if _, err := tx.ExecContext(ctx, query); err != nil {
					return err
				}
				for _, index := range indexes {
					if _, err := tx.ExecContext(ctx, index); err != nil {
						return err
					}
				}
				data, err := json.Marshal(record{"version": 1, "name": item.name, "fields": fields, "relations": relations})
				if err != nil {
					return err
				}
				query = `INSERT INTO __nocobase_collection_metadata(name,document,revision,created_at,updated_at) VALUES (?,?,1,?,?)`
				if mysql {
					query += ` ON DUPLICATE KEY UPDATE name=name`
				}
				if _, err = tx.ExecContext(ctx, query, item.name, string(data), metadataTime, metadataTime); err != nil {
					return err
				}
			}
			if indexing {
				query := `INSERT INTO kb_indexing_settings(id,namespace,lock_nonce,created_at,updated_at) VALUES ('global',?,?,?,?)`
				if mysql {
					query += ` ON DUPLICATE KEY UPDATE id=id`
				}
				stamp := database.UTCDateTime(iso(now))
				_, err := tx.ExecContext(ctx, query, uuid.NewString(), uuid.NewString(), stamp, stamp)
				return err
			}
			return nil
		}, Down: func(ctx context.Context, tx conn) error {
			drop := "DROP TABLE "
			if mysqlMigration(tx) {
				drop += "IF EXISTS "
			}
			for i := len(group) - 1; i >= 0; i-- {
				item := group[i]
				if _, err := tx.ExecContext(ctx, drop+quote(item.table)); err != nil && !(isOracle(tx) && oracleError(err, 942)) {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM "__nocobase_collection_metadata" WHERE "name"=?`, item.name); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
func now() string            { return iso(time.Now()) }
func timeText(value any) string {
	switch t := value.(type) {
	case time.Time:
		return iso(t)
	case string:
		if parsed, err := time.Parse(time.RFC3339Nano, t); err == nil {
			return iso(parsed)
		}
		return t
	case int64:
		return iso(time.UnixMilli(t))
	default:
		return ""
	}
}

func read(ctx context.Context, db conn, table, clause string, args ...any) ([]record, error) {
	return readColumns(ctx, db, table, collections[table].fields, clause, args...)
}

func readColumns(ctx context.Context, db conn, table string, fields []column, clause string, args ...any) ([]record, error) {
	cols := make([]string, len(fields))
	destinations := make([]any, len(fields))
	values := make([]any, len(fields))
	for i, f := range fields {
		cols[i] = quote(f.name)
		destinations[i] = &values[i]
	}
	rows, err := db.QueryContext(ctx, "SELECT "+strings.Join(cols, ",")+" FROM "+quote(table)+" "+clause, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []record{}
	oracle := isOracle(db)
	for rows.Next() {
		if err := rows.Scan(destinations...); err != nil {
			return nil, err
		}
		item := make(record, len(fields))
		for i, f := range fields {
			value := values[i]
			switch v := value.(type) {
			case time.Time:
				value = iso(v)
			case []byte:
				value = string(v)
			}
			if f.kind == "datetimeTz" && value != nil {
				value = timeText(value)
			}
			if oracle {
				if text, ok := value.(string); ok {
					switch f.kind {
					case "string":
						if text == oracleEmptyString {
							value = ""
						}
					case "boolean", "integer", "bigInt":
						number, err := strconv.ParseInt(text, 10, 64)
						if err != nil {
							return nil, fmt.Errorf("decode %s.%s: %w", table, f.name, err)
						}
						value = number
					}
				}
			}
			if f.kind == "boolean" && value != nil {
				if b, ok := value.(bool); ok {
					value = b
				} else {
					value = integer(value) != 0
				}
			}
			if f.kind == "json" && value != nil {
				var decoded any
				if err := json.Unmarshal([]byte(fmt.Sprint(value)), &decoded); err != nil {
					return nil, err
				}
				// Older SQLite writers can serialize a collection's JSON object twice.
				if nested, ok := decoded.(string); ok {
					var parsed any
					if json.Unmarshal([]byte(nested), &parsed) == nil {
						decoded = parsed
					}
				}
				value = decoded
			}
			item[f.key] = value
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func one(ctx context.Context, db conn, table, clause string, args ...any) (record, error) {
	items, err := read(ctx, db, table, clause+limitRows(db, "1"), args...)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return items[0], nil
}

func set(ctx context.Context, db conn, table, clause string, values record, args ...any) (sql.Result, error) {
	var cols, placeholders []string
	data := make([]any, 0, len(values)+len(args))
	for _, f := range collections[table].fields {
		value, exists := values[f.key]
		if !exists {
			continue
		}
		if f.kind == "json" && value != nil {
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			value = string(encoded)
		}
		if stamp, ok := value.(string); f.kind == "datetimeTz" && ok {
			value = database.UTCDateTime(stamp)
		}
		placeholder := "?"
		if isOracle(db) {
			placeholder, value = oracleValue(f, value)
		}
		col := quote(f.name)
		if clause != "" {
			col += "=" + placeholder
		}
		cols = append(cols, col)
		placeholders = append(placeholders, placeholder)
		if placeholder == "?" {
			data = append(data, value)
		}
	}
	if len(cols) == 0 {
		return nil, errors.New("no knowledge columns to write")
	}
	if clause == "" {
		return db.ExecContext(ctx, "INSERT INTO "+quote(table)+" ("+strings.Join(cols, ",")+") VALUES ("+strings.Join(placeholders, ",")+")", data...)
	}
	return db.ExecContext(ctx, "UPDATE "+quote(table)+" SET "+strings.Join(cols, ",")+" "+clause, append(data, args...)...)
}

func keys(m record) []string {
	result := make([]string, 0, len(m))
	for key := range m {
		result = append(result, key)
	}
	sort.Strings(result)
	return result
}

func str(value any) string { text, _ := value.(string); return text }
func integer(value any) int {
	switch n := value.(type) {
	case int:
		return n
	case int32:
		return int(n)
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}
func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
