package explorer

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/sqlmetadata"
)

const (
	metadataTable = "__nocobase_collection_metadata"
	nameConflict  = "COLLECTION_NAME_CONFLICT"
	schemaDrift   = "COLLECTION_SCHEMA_DRIFT"
)

type resolutionIssues []string

func (issues resolutionIssues) Error() string { return strings.Join(issues, ", ") }

func (issues *resolutionIssues) add(issue string) {
	if !slices.Contains(*issues, issue) {
		*issues = append(*issues, issue)
	}
}

type naming struct {
	Underscored bool   `json:"underscored"`
	Prefix      string `json:"tablePrefix"`
}

type namingOverride struct {
	Underscored *bool   `json:"underscored"`
	Prefix      *string `json:"tablePrefix"`
}

type fieldMetadata struct {
	Type        string   `json:"type"`
	Title       *string  `json:"title"`
	Description *string  `json:"description"`
	Values      []string `json:"values"`
}

type metadata struct {
	Version        int                      `json:"version"`
	Name           string                   `json:"name"`
	Title          *string                  `json:"title"`
	Description    *string                  `json:"description"`
	Naming         namingOverride           `json:"naming"`
	Fields         map[string]fieldMetadata `json:"fields"`
	Relations      json.RawMessage          `json:"relations"`
	OptimisticLock struct {
		Field    string `json:"field"`
		Strategy string `json:"strategy"`
	} `json:"optimisticLock"`
}

type identity struct {
	name, table, schema string
	naming              naming
	doc                 metadata
	raw                 json.RawMessage
}

type namingIndex struct {
	defaults        naming
	byName, byTable map[string]*identity
	internal        []string
	prefixes        []string
	dialect         string
	postgres        *postgresCatalog
	tables          []sqlmetadata.TableRef
}

func loadNaming(ctx context.Context, tx *sql.Tx, cfg object, dialect string) (*namingIndex, error) {
	defaults := naming{Underscored: true}
	options, _ := cfg["naming"].(map[string]any)
	if flag, ok := options["underscored"].(bool); ok {
		defaults.Underscored = flag
	}
	if prefix, ok := options["tablePrefix"].(string); ok {
		defaults.Prefix = prefix
	}
	index := &namingIndex{defaults: defaults, byName: map[string]*identity{}, byTable: map[string]*identity{}, internal: stringList(cfg["internalTables"]), prefixes: []string{defaults.Prefix}, dialect: dialect}
	var query string
	switch dialect {
	case "postgres":
		catalog, err := loadPostgresCatalog(ctx, tx)
		if err != nil {
			return nil, err
		}
		index.postgres = catalog
		query = catalog.metadataQuery()
	case "mysql", "mariadb":
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.tables
			WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE' AND CAST(table_name AS BINARY) = ?)`, metadataTable).Scan(&exists); err != nil || !exists {
			return index, err
		}
		query = "SELECT name, document FROM `" + metadataTable + "` ORDER BY name"
	default:
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name=?)`, metadataTable).Scan(&exists); err != nil || !exists {
			return index, err
		}
		query = `SELECT name, document FROM main.__nocobase_collection_metadata ORDER BY name`
	}
	if query == "" {
		return index, nil
	}
	err := forRows(ctx, tx, query, nil, func(row *sql.Rows) error {
		entry := &identity{naming: defaults}
		var data string
		if err := row.Scan(&entry.name, &data); err != nil {
			return err
		}
		entry.raw = json.RawMessage(data)
		if err := json.Unmarshal(entry.raw, &entry.doc); err != nil || entry.doc.Name != entry.name || entry.doc.Version != 1 || entry.name == "" {
			return resolutionIssues{schemaDrift}
		}
		if option := entry.doc.Naming.Underscored; option != nil {
			entry.naming.Underscored = *option
		}
		if option := entry.doc.Naming.Prefix; option != nil {
			entry.naming.Prefix = *option
		}
		entry.table = entry.naming.table(entry.name)
		if index.byTable[entry.table] != nil {
			return resolutionIssues{nameConflict}
		}
		index.byName[entry.name], index.byTable[entry.table] = entry, entry
		if !slices.Contains(index.prefixes, entry.naming.Prefix) {
			index.prefixes = append(index.prefixes, entry.naming.Prefix)
		}
		return nil
	})
	slices.Sort(index.prefixes)
	return index, err
}

var (
	camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	wordSeparator = regexp.MustCompile(`[-\s\p{Z}\x{FEFF}]+`)
	snakeBoundary = regexp.MustCompile(`_[a-z]`)
)

func (n naming) table(name string) string { return n.Prefix + n.column(name) }

func (n naming) column(name string) string {
	if !n.Underscored {
		return name
	}
	return strings.ToLower(wordSeparator.ReplaceAllString(camelBoundary.ReplaceAllString(name, `${1}_${2}`), "_"))
}

func (n naming) logical(column string) string {
	if !n.Underscored {
		return column
	}
	name := snakeBoundary.ReplaceAllStringFunc(column, func(part string) string { return strings.ToUpper(part[1:]) })
	if n.column(name) != column {
		return ""
	}
	return name
}

func (index *namingIndex) isInternal(table string) bool {
	return strings.HasPrefix(table, "__nocobase_") || slices.Contains(index.internal, table)
}

func (index *namingIndex) fromTable(table string) (*identity, error) {
	if entry := index.byTable[table]; entry != nil {
		return entry, nil
	}
	name, ok := strings.CutPrefix(table, index.defaults.Prefix)
	if !ok {
		return nil, nil
	}
	name = index.defaults.logical(name)
	if name == "" {
		return nil, nil
	}
	if index.byName[name] != nil {
		return nil, resolutionIssues{nameConflict}
	}
	return &identity{name: name, table: table, naming: index.defaults}, nil
}

func (index *namingIndex) find(ctx context.Context, tx *sql.Tx, name string) (*identity, error) {
	entry := index.byName[name]
	defaultTable := index.defaults.table(name)
	if entry == nil {
		entry = &identity{name: name, table: defaultTable, naming: index.defaults}
	}
	schema, err := index.tableSchema(ctx, tx, entry.table)
	if err != nil {
		return nil, err
	}
	if schema == "" {
		if entry.raw != nil {
			return nil, resolutionIssues{schemaDrift}
		}
		return nil, nil
	}
	if index.isInternal(entry.table) {
		return nil, nil
	}
	canonical, err := index.fromTable(entry.table)
	if err != nil {
		return nil, err
	}
	if canonical != nil && canonical.name != name {
		return nil, resolutionIssues{nameConflict}
	}
	if entry.raw != nil && entry.table != defaultTable {
		otherSchema, err := index.tableSchema(ctx, tx, defaultTable)
		if err != nil {
			return nil, err
		}
		if otherSchema != "" {
			return nil, resolutionIssues{nameConflict}
		}
	}
	entry.schema = schema
	return entry, nil
}

func (index *namingIndex) tableSchema(ctx context.Context, tx *sql.Tx, table string) (string, error) {
	switch index.dialect {
	case "postgres":
		return index.postgres.visibleSchema(ctx, tx, table)
	case "mysql", "mariadb":
		var schema string
		err := tx.QueryRowContext(ctx, `SELECT table_schema FROM information_schema.tables
			WHERE table_schema = DATABASE() AND table_type IN ('BASE TABLE', 'VIEW') AND CAST(table_name AS BINARY) = ?`, table).Scan(&schema)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return schema, err
	}
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%' AND name=?)`, table).Scan(&exists)
	if exists {
		return "main", err
	}
	return "", err
}

type cursor struct {
	Version int `json:"version"`
	After   struct {
		Schema string `json:"schema"`
		Table  string `json:"tableName"`
	} `json:"after"`
	Filter json.RawMessage `json:"filter"`
}

func (index *namingIndex) list(ctx context.Context, tx *sql.Tx, limit int, token string) (object, error) {
	var position cursor
	position.Version = 1
	if index.dialect == "sqlite" {
		position.After.Schema = "main"
	}
	position.Filter, _ = json.Marshal(object{"tableNamePrefixes": index.prefixes})
	if token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		var decoded cursor
		var filter object
		if err == nil && json.Unmarshal(raw, &decoded) == nil {
			err = json.Unmarshal(decoded.Filter, &filter)
		}
		if err != nil || decoded.Version != 1 || strings.TrimSpace(decoded.After.Schema) == "" || strings.TrimSpace(decoded.After.Table) == "" || len(filter) != 1 || !slices.Equal(stringList(filter["tableNamePrefixes"]), index.prefixes) {
			return nil, explorerError(apierror.InvalidArgument, "INVALID_CURSOR", "The cursor does not belong to this listing. Start the listing again.")
		}
		position.After = decoded.After
	}
	items := make([]object, 0, limit)
	meta := object{}
	seen := make(map[string]bool, limit)
	if index.dialect == "sqlite" && position.After.Schema != "main" {
		return object{"data": items, "meta": meta}, nil
	}
	for len(items) < limit {
		remaining := limit - len(items)
		page, err := index.tablePage(ctx, tx, position.After.Schema, position.After.Table, remaining+1)
		if err != nil {
			return nil, err
		}
		more := len(page) > remaining
		if more {
			page = page[:remaining]
		}
		for _, table := range page {
			position.After.Schema, position.After.Table = table.Schema, table.TableName
			if index.isInternal(table.TableName) {
				continue
			}
			entry, err := index.fromTable(table.TableName)
			if err != nil {
				return nil, err
			}
			if entry == nil || seen[entry.name] {
				return nil, resolutionIssues{nameConflict}
			}
			seen[entry.name] = true
			item := object{"name": entry.name, "tableName": table.TableName, "kind": collectionKind(table.Kind), "schema": table.Schema}
			copyText(item, "title", entry.doc.Title)
			copyText(item, "description", entry.doc.Description)
			items = append(items, item)
		}
		if !more {
			break
		}
		if len(items) == limit {
			value, _ := json.Marshal(position)
			meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString(value)
		}
	}
	return object{"data": items, "meta": meta}, nil
}

func (index *namingIndex) tablePage(ctx context.Context, tx *sql.Tx, schema, after string, limit int) ([]sqlmetadata.TableRef, error) {
	if index.dialect != "sqlite" {
		if index.tables == nil {
			refs, err := sqlmetadata.ListTables(ctx, tx, index.dialect, "")
			if err != nil {
				return nil, err
			}
			index.tables = slices.DeleteFunc(refs, func(ref sqlmetadata.TableRef) bool {
				return !slices.ContainsFunc(index.prefixes, func(prefix string) bool { return strings.HasPrefix(ref.TableName, prefix) })
			})
			slices.SortFunc(index.tables, func(a, b sqlmetadata.TableRef) int { return compareTable(a, b.Schema, b.TableName) })
		}
		start := sort.Search(len(index.tables), func(i int) bool { return compareTable(index.tables[i], schema, after) > 0 })
		return index.tables[start:min(start+limit, len(index.tables))], nil
	}
	query := `SELECT name,type FROM main.sqlite_schema WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%'`
	var args []any
	if after != "" {
		query += " AND name > ?"
		args = append(args, after)
	}
	if !slices.Contains(index.prefixes, "") {
		terms := make([]string, 0, len(index.prefixes))
		for _, prefix := range index.prefixes {
			terms = append(terms, `substr(name,1,length(?))=?`)
			args = append(args, prefix, prefix)
		}
		query += " AND (" + strings.Join(terms, " OR ") + ")"
	}
	query += " ORDER BY name LIMIT ?"
	args = append(args, limit)
	page := make([]sqlmetadata.TableRef, 0, limit)
	err := forRows(ctx, tx, query, args, func(row *sql.Rows) error {
		item := sqlmetadata.TableRef{Schema: "main"}
		if err := row.Scan(&item.TableName, &item.Kind); err != nil {
			return err
		}
		page = append(page, item)
		return nil
	})
	return page, err
}

func compareTable(a sqlmetadata.TableRef, schema, table string) int {
	if n := cmp.Compare(a.Schema, schema); n != 0 {
		return n
	}
	return cmp.Compare(a.TableName, table)
}

func copyText(to object, key string, value *string) {
	if value != nil {
		to[key] = *value
	}
}

func forRows(ctx context.Context, tx *sql.Tx, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}
