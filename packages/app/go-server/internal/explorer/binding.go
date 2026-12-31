package explorer

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/sqlmetadata"
)

const PackageName = "@nocobase/app-plugin-database-explorer"

//go:embed postgres_inspection.sql
var postgresInspection string

type Binding struct {
	pools  *database.Manager
	config config.Database
}

func NewBinding(pools *database.Manager, cfg config.Database) *Binding {
	if cfg.Name == "" {
		cfg.Name = "main"
	}
	if len(cfg.Connections) == 0 {
		cfg.Connections = map[string]object{cfg.Name: {"dialect": cfg.Dialect, "database": cfg.Database, "schemaManagement": cfg.SchemaManagement}}
	}
	return &Binding{pools, cfg}
}

func (b *Binding) Settings() object {
	if b.pools == nil || b.config.Name == "none" {
		return nil
	}
	connections := make(map[string]object, len(b.config.Connections))
	for name, cfg := range b.config.Connections {
		if cfg == nil {
			continue
		}
		item := object{}
		for _, key := range []string{"dialect", "driver", "schemaManagement"} {
			if v, ok := cfg[key].(string); ok && v != "" {
				item[key] = v
			}
		}
		if naming := publicNaming(cfg["naming"]); len(naming) > 0 {
			item["naming"] = naming
		}
		if internal := stringList(cfg["internalTables"]); internal != nil {
			item["internalTables"] = internal
		}
		switch cfg["dialect"] {
		case "sqlite":
		case "oracle":
			if v, ok := cfg["serviceName"].(string); ok {
				item["serviceName"] = v
			}
		default:
			if v, ok := cfg["database"].(string); ok {
				item["database"] = v
			}
			if v, ok := cfg["schema"].(string); ok {
				item["schema"] = v
			} else if v := stringList(cfg["schema"]); v != nil {
				item["schema"] = v
			}
		}
		connections[name] = item
	}
	return object{"database": object{"default": b.config.Name, "connections": connections}}
}

type Inspection struct {
	tx                  *sql.Tx
	catalog             *postgresCatalog
	dialect, collection string
	internal            []string
	tables              []sqlmetadata.TableRef
}

func (b *Binding) Open(ctx context.Context, name, collection string) (*Inspection, error) {
	cfg := b.config.Connections[name]
	if b.pools == nil || b.config.Name == "none" || cfg == nil {
		return nil, errors.New("unconfigured connection")
	}
	dialect, err := b.pools.Dialect(name)
	if err != nil {
		return nil, err
	}
	db, err := b.pools.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	options := sql.TxOptions{ReadOnly: true}
	if dialect != "sqlite" {
		options.Isolation = sql.LevelRepeatableRead
	}
	tx, err := db.BeginTx(ctx, &options)
	if err != nil {
		return nil, err
	}
	inspection := &Inspection{tx: tx, dialect: dialect, collection: collection, internal: stringList(cfg["internalTables"])}
	if dialect == "postgres" {
		inspection.catalog, err = loadPostgresCatalog(ctx, tx)
		if err != nil {
			inspection.Close()
			return nil, err
		}
	}
	return inspection, nil
}

func (i *Inspection) Close() { _ = i.tx.Rollback() }
func (i *Inspection) internalTable(table string) bool {
	return strings.HasPrefix(table, "__nocobase_") || slices.Contains(i.internal, table)
}

type Read struct {
	Kind     string
	Table    string
	Prefixes []string
	After    struct{ Schema, TableName string }
	Limit    int
}

func (i *Inspection) Read(ctx context.Context, req Read) (any, error) {
	switch req.Kind {
	case "metadata":
		return i.metadata(ctx)
	case "list":
		if i.collection != "" || req.Limit < 1 || req.Limit > 1001 {
			return nil, errors.New("invalid list request")
		}
		if i.tables == nil {
			tables, err := sqlmetadata.ListTables(ctx, i.tx, i.dialect, "")
			if err != nil {
				return nil, err
			}
			i.tables = slices.DeleteFunc(tables, func(ref sqlmetadata.TableRef) bool { return i.internalTable(ref.TableName) })
			slices.SortFunc(i.tables, func(a, b sqlmetadata.TableRef) int { return compareTable(a, b.Schema, b.TableName) })
		}
		page := make([]sqlmetadata.TableRef, 0, min(req.Limit, len(i.tables)))
		for _, ref := range i.tables {
			if compareTable(ref, req.After.Schema, req.After.TableName) <= 0 {
				continue
			}
			if len(req.Prefixes) > 0 && !slices.ContainsFunc(req.Prefixes, func(prefix string) bool { return strings.HasPrefix(ref.TableName, prefix) }) {
				continue
			}
			page = append(page, ref)
			if len(page) == req.Limit {
				break
			}
		}
		return page, nil
	case "physical":
		if i.collection == "" || req.Table == "" || i.internalTable(req.Table) {
			return nil, nil
		}
		if i.catalog != nil {
			var row json.RawMessage
			err := i.tx.QueryRowContext(ctx, postgresInspection, req.Table).Scan(&row)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return row, err
		}
		table, err := sqlmetadata.Inspect(ctx, i.tx, i.dialect, "", req.Table)
		if errors.Is(err, sqlmetadata.ErrTableNotFound) {
			return nil, nil
		}
		return table, err
	default:
		return nil, errors.New("unsupported explorer operation")
	}
}

type summary struct {
	Name        string          `json:"name"`
	Title       *string         `json:"title,omitempty"`
	Description *string         `json:"description,omitempty"`
	Naming      json.RawMessage `json:"naming,omitempty"`
	Revision    int64           `json:"revision"`
}

func (i *Inspection) metadata(ctx context.Context) (any, error) {
	summaries := []summary{}
	result := object{"items": summaries}
	table := metadataTable
	if i.catalog != nil {
		if i.catalog.metadataSchema == "" {
			return result, nil
		}
		table = pgx.Identifier{i.catalog.metadataSchema, metadataTable}.Sanitize()
	} else {
		exists, err := sqlmetadata.ListTables(ctx, i.tx, i.dialect, "")
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(exists, func(t sqlmetadata.TableRef) bool { return t.TableName == metadataTable }) {
			return result, nil
		}
	}
	err := forRows(ctx, i.tx, "SELECT name, revision, document FROM "+table+" ORDER BY name", nil, func(row *sql.Rows) error {
		var name string
		var data []byte
		var s summary
		var revision int64
		if err := row.Scan(&name, &revision, &data); err != nil {
			return err
		}
		if json.Unmarshal(data, &s) != nil || s.Name != name || name == "" {
			return resolutionIssues{schemaDrift}
		}
		s.Revision = revision
		summaries = append(summaries, s)
		if name == i.collection {
			result["stored"] = object{"revision": s.Revision, "document": json.RawMessage(data)}
		}
		return nil
	})
	result["items"] = summaries
	return result, err
}
