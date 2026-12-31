package collectioncli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/sqlmetadata"
)

const defaultMetadataTable = "__nocobase_collection_metadata"

type metadataDocument struct {
	values   object
	revision int64
}

type metadataStore struct {
	table, schema, directory string
	docs                     map[string]metadataDocument
}

type connection struct {
	name, dialect, schema              string
	external                           bool
	db                                 *sql.DB
	naming                             naming
	store                              metadataStore
	internal                           map[string]bool
	migrationTable, migrationDirectory string
}

type issue struct {
	Name      string `json:"name"`
	TableName string `json:"tableName"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Orphaned  bool   `json:"orphaned"`
}

type entry struct {
	Connection      string        `json:"connection"`
	Directory       string        `json:"directory,omitempty"`
	Status          string        `json:"status"`
	Error           string        `json:"error,omitempty"`
	Checked         *int          `json:"checked,omitempty"`
	Issues          *[]issue      `json:"issues,omitempty"`
	Repaired        *[]string     `json:"repaired,omitempty"`
	Manifest        object        `json:"manifest,omitempty"`
	Written         *[]string     `json:"written,omitempty"`
	Deleted         *[]string     `json:"deleted,omitempty"`
	Unchanged       *int          `json:"unchanged,omitempty"`
	Differences     *[]difference `json:"differences,omitempty"`
	DirectoryExists *bool         `json:"directoryExists,omitempty"`
	UnusedMetadata  []string      `json:"unusedMetadata,omitempty"`
}

func text(value any) string   { s, _ := value.(string); return s }
func record(value any) object { m, _ := value.(map[string]any); return m }

func (o options) runConnection(ctx context.Context, cfg config.Config, item *entry) error {
	name := item.Connection
	def := cfg.Database.Connections[name]
	// Open only the selected definition. A configuration error on an unrelated connection must not block this operation.
	selected := cfg.Database
	selected.Name, selected.Connections = name, map[string]map[string]any{name: def}
	manager, err := database.NewManager(selected, cfg.Paths.Storage)
	if err != nil {
		return errors.New("Invalid database connection configuration.")
	}
	defer manager.Close()
	dialect, err := manager.Dialect(name)
	if err != nil {
		return err
	}
	db, err := manager.Open(ctx, name)
	if err != nil {
		return errors.New("Could not open the database connection.")
	}
	return o.runDatabase(ctx, cfg, db, dialect, item)
}

func (o options) runDatabase(ctx context.Context, cfg config.Config, db *sql.DB, dialect string, item *entry) error {
	name := item.Connection
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return errors.New("Invalid database connection name for the Collection directory.")
	}
	def := cfg.Database.Connections[name]
	c := connection{name: name, db: db, dialect: dialect, external: def["schemaManagement"] == "external", internal: map[string]bool{}}
	store, err := resolveStore(cfg, c.name, def["metadataStore"], c.external)
	if err != nil {
		return err
	}
	c.store = store
	c.naming = resolveNaming(def["naming"], naming{underscored: true})
	c.schema = text(def["schema"])
	switch c.dialect {
	case "postgres":
		if c.schema == "" {
			c.schema = "public"
		}
		c.store.schema = c.schema
	case "sqlite":
		c.schema = "main"
	case "mysql", "mariadb":
		if c.schema == "" {
			c.schema = text(def["database"])
		}
	case "mssql":
		if c.schema == "" {
			c.schema = "dbo"
		}
	}
	c.internal[c.store.table] = true
	c.internal[c.store.versionTable()] = true
	if names, ok := def["internalTables"].([]any); ok {
		for _, table := range names {
			c.internal[text(table)] = true
		}
	}
	for _, kind := range []string{"migrations", "seeds"} {
		local := record(def[kind])
		legacy := object(nil)
		if name == cfg.Database.Name {
			legacy = record(cfg.Setting("database." + kind).Value)
		}
		for _, task := range []object{local, legacy} {
			c.internal[text(task["tableName"])], c.internal[text(task["lockTableName"])] = true, true
		}
		if kind == "migrations" {
			c.migrationTable = text(local["tableName"])
			c.migrationDirectory = text(local["directory"])
			if value := text(legacy["tableName"]); value != "" {
				c.migrationTable = value
			}
			if value := text(legacy["directory"]); value != "" {
				if c.migrationDirectory != "" && c.migrationDirectory != value && o.command == "generate" && !c.external {
					return fmt.Errorf("Conflicting legacy and connection migrations directories for %q.", name)
				}
				c.migrationDirectory = value
			}
			if c.migrationDirectory != "" && !filepath.IsAbs(c.migrationDirectory) {
				c.migrationDirectory = filepath.Join(cfg.Paths.Code, c.migrationDirectory)
			}
		}
	}
	if err := c.store.load(ctx, c.db, c.dialect); err != nil {
		return err
	}
	if o.command == "doctor" {
		return c.doctor(ctx, item, o.mode)
	}
	return c.generate(ctx, item, o.mode)
}

func resolveStore(cfg config.Config, name string, value any, external bool) (metadataStore, error) {
	if value == nil {
		value = cfg.Setting("database.metadataStore").Value
	}
	var store metadataStore
	switch v := value.(type) {
	case nil:
		if !external {
			store.table = defaultMetadataTable
			return store, nil
		}
		store.directory = filepath.Join(cfg.Paths.Database, name, "metadata")
		if err := checkLegacyMetadata(cfg.Paths.Database, name); err != nil {
			return store, err
		}
	case string:
		store.directory = v
	case map[string]any:
		switch v["type"] {
		case "directory":
			store.directory = text(v["directory"])
		default:
			return store, errors.New("Unsupported Collection Metadata Store type.")
		}
	default:
		return store, errors.New("Invalid Collection Metadata Store configuration.")
	}
	if strings.TrimSpace(store.directory) == "" {
		return store, errors.New("Directory Collection Metadata Store requires a directory.")
	}
	if !filepath.IsAbs(store.directory) {
		store.directory = filepath.Join(cfg.Paths.Code, store.directory)
	}
	store.directory = filepath.Clean(store.directory)
	realDirectory, err := canonicalPath(store.directory)
	if err != nil {
		return store, err
	}
	realDatabase, err := canonicalPath(cfg.Paths.Database)
	if err != nil {
		return store, err
	}
	if insideGenerated(cfg.Paths.Database, store.directory) || insideGenerated(realDatabase, realDirectory) {
		return store, fmt.Errorf("Connection %q reads metadata from %s, which is a generated collections directory. Keep hand-written metadata in database/<connection>/metadata/ as one <name>.json per Collection and point metadataStore there.", name, store.directory)
	}
	return store, nil
}

func insideGenerated(root, directory string) bool {
	relative, err := filepath.Rel(root, directory)
	if err != nil {
		return false
	}
	parts := strings.Split(relative, string(filepath.Separator))
	return len(parts) > 1 && parts[0] != ".." && parts[1] == "collections"
}

// Resolve existing ancestors too, so a missing child of a symlink cannot evade an ownership check.
func canonicalPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if _, statErr := os.Lstat(path); statErr == nil {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	resolved, err = canonicalPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}

func checkLegacyMetadata(root, name string) error {
	if _, err := os.Stat(filepath.Join(root, name, "metadata")); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	generated := filepath.Join(root, name, "collections")
	if manifest, err := readObject(filepath.Join(generated, "_manifest.json")); err == nil && manifest["generated"] == true {
		return nil
	}
	entries, err := os.ReadDir(generated)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		old := filepath.Join(generated, entry.Name(), "metadata.json")
		if doc, err := readObject(old); err == nil && doc["document"] != nil {
			return fmt.Errorf("Connection %q keeps hand-written metadata in the old location, %s. Move each file's \"document\" to database/%s/metadata/<name>.json, delete %s, and run \"nocobase collections generate --connection %s\" to rebuild the cache.", name, old, name, generated, name)
		}
	}
	return nil
}

func readObject(path string) (object, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return decodeObject(data)
}

func decodeObject(data []byte) (object, error) {
	var value object
	parser := json.NewDecoder(strings.NewReader(string(data)))
	parser.UseNumber()
	if !json.Valid(data) || parser.Decode(&value) != nil || value == nil {
		return nil, errors.New("invalid metadata JSON")
	}
	return value, nil
}

func PostgresDefinition(ctx context.Context, db sqlmetadata.Querier, schema, name string) (map[string]any, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	c := connection{dialect: "postgres", schema: schema, naming: naming{underscored: true}, store: metadataStore{schema: schema, table: defaultMetadataTable}}
	if err := c.store.load(ctx, db, c.dialect); err != nil {
		return nil, err
	}
	doc := c.store.docs[name].values
	n := resolveNaming(doc["naming"], c.naming)
	table, err := sqlmetadata.Inspect(ctx, db, c.dialect, schema, n.table(name))
	if errors.Is(err, sqlmetadata.ErrTableNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	definition, _, err := c.resolve(ctx, name, n, &table, doc)
	return definition, err
}

func (s *metadataStore) load(ctx context.Context, db sqlmetadata.Querier, dialect string) error {
	s.docs = make(map[string]metadataDocument)
	if s.directory != "" {
		entries, err := os.ReadDir(s.directory)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			base := entry.Name()
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
				continue
			}
			file := filepath.Join(s.directory, base)
			if entry.IsDir() {
				if _, err := os.Stat(filepath.Join(file, "metadata.json")); err == nil {
					return fmt.Errorf("%s holds %s/metadata.json, the layout of generated Collection artifacts. A metadata directory holds one <name>.json per Collection containing only its metadata document.", s.directory, base)
				}
				continue
			}
			if !entry.Type().IsRegular() || !strings.HasSuffix(base, ".json") {
				continue
			}
			name := strings.TrimSuffix(base, ".json")
			if err := validateName(name); err != nil {
				return err
			}
			doc, err := readObject(file)
			if err != nil {
				return fmt.Errorf("%s is not valid JSON.", file)
			}
			if err := s.add(name, doc, 0); err != nil {
				return err
			}
		}
		return nil
	}
	_, err := sqlmetadata.Inspect(ctx, db, dialect, s.schema, s.table)
	if errors.Is(err, sqlmetadata.ErrTableNotFound) {
		return nil
	}
	if err != nil {
		return errors.New("Could not inspect the Collection Metadata Store.")
	}
	rows, err := db.QueryContext(ctx, "SELECT name, document, revision FROM "+s.qualified(dialect, s.table)+" ORDER BY name")
	if err != nil {
		return errors.New("Could not read the Collection Metadata Store.")
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var raw []byte
		var revision int64
		if err := rows.Scan(&name, &raw, &revision); err != nil || revision < 1 {
			return errors.New("Invalid Collection Metadata Store record.")
		}
		doc, err := decodeObject(raw)
		if err != nil {
			return fmt.Errorf("Invalid Collection Metadata document for %q.", name)
		}
		if err := s.add(name, doc, revision); err != nil {
			return err
		}
	}
	if rows.Err() != nil {
		return errors.New("Could not read the Collection Metadata Store.")
	}
	return nil
}

func (s *metadataStore) add(name string, doc object, revision int64) error {
	if doc["name"] != name || strings.TrimSpace(name) != name || name == "" {
		return fmt.Errorf("Collection Metadata document does not match %q.", name)
	}
	if fmt.Sprint(doc["version"]) != "1" {
		return fmt.Errorf("Invalid Collection Metadata document version for %q.", name)
	}
	if value := doc["metadata"]; value != nil && record(value) == nil {
		return fmt.Errorf("Invalid Collection Metadata for %q.", name)
	}
	s.docs[name] = metadataDocument{values: doc, revision: revision}
	return nil
}

func (s metadataStore) versionTable() string {
	if s.table == "" {
		return ""
	}
	prefix := s.table
	if len(prefix) > 45 {
		end := 45
		for !utf8.RuneStart(prefix[end]) {
			end--
		}
		prefix = prefix[:end]
	}
	hash := sha256.Sum256([]byte(s.table))
	return fmt.Sprintf("%s_cache_%x", prefix, hash[:4])
}

func (s metadataStore) qualified(dialect, name string) string {
	quote := func(value string) string { return `"` + strings.ReplaceAll(value, `"`, `""`) + `"` }
	if dialect == "mysql" || dialect == "mariadb" {
		quote = func(value string) string { return "`" + strings.ReplaceAll(value, "`", "``") + "`" }
	}
	if s.schema != "" {
		return quote(s.schema) + "." + quote(name)
	}
	return quote(name)
}

func (c connection) doctor(ctx context.Context, item *entry, fix bool) error {
	names := sortedKeys(c.store.docs)
	checked := 0
	issues := []issue{}
	for _, name := range names {
		checked++
		doc := c.store.docs[name]
		n := resolveNaming(doc.values["naming"], c.naming)
		tableName := n.table(name)
		table, err := sqlmetadata.Inspect(ctx, c.db, c.dialect, c.documentSchema(doc), tableName)
		if errors.Is(err, sqlmetadata.ErrTableNotFound) {
			issues = append(issues, issue{name, tableName, "COLLECTION_TABLE_MISSING", fmt.Sprintf("Metadata Collection %q maps to missing physical table %q.", name, tableName), true})
			continue
		}
		if err != nil {
			return fmt.Errorf("Could not inspect Collection %q.", name)
		}
		_, _, err = c.resolve(ctx, name, n, &table, doc.values)
		if resolution, ok := err.(resolutionError); ok {
			issues = append(issues, issue{name, tableName, resolution.code, resolution.message, false})
		} else if err != nil {
			return err
		}
	}
	item.Checked, item.Issues = &checked, &issues
	if !fix {
		return nil
	}
	repaired := []string{}
	for _, problem := range issues {
		if !problem.Orphaned {
			continue
		}
		if err := c.repair(ctx, problem); err != nil {
			return err
		}
		repaired = append(repaired, problem.Name)
	}
	item.Repaired = &repaired
	return nil
}

func (c connection) documentSchema(doc metadataDocument) string {
	if schema := text(doc.values["schema"]); schema != "" {
		return schema
	}
	return c.schema
}

func (c connection) repair(ctx context.Context, problem issue) error {
	name := problem.Name
	if c.store.directory != "" {
		return fmt.Errorf("Cannot delete Collection metadata: the directory store at %s is read-only.", c.store.directory)
	}
	if c.dialect != "postgres" && c.dialect != "sqlite" {
		return errors.New("Collection metadata repair requires PostgreSQL or SQLite.")
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("Could not begin Collection Metadata repair.")
	}
	defer tx.Rollback()
	version := c.store.versionTable()
	table, err := sqlmetadata.Inspect(ctx, tx, c.dialect, c.store.schema, version)
	if err != nil {
		return errors.New("Collection Metadata cache version is missing.")
	}
	update := "UPDATE " + c.store.qualified(c.dialect, version) + " SET version = $1"
	for _, column := range table.Columns {
		if column.ColumnName == "schema_seq" {
			update += ", schema_seq = schema_seq + 1"
			break
		}
	}
	update += " WHERE id = 1"
	advance := func() error {
		result, err := tx.ExecContext(ctx, update, uuid.NewString())
		if !changedOne(result, err) {
			return errors.New("Collection Metadata cache version is missing.")
		}
		return nil
	}
	if err := advance(); err != nil {
		return err
	}
	doc := c.store.docs[name]
	_, err = sqlmetadata.Inspect(ctx, tx, c.dialect, c.documentSchema(doc), problem.TableName)
	if !errors.Is(err, sqlmetadata.ErrTableNotFound) {
		return fmt.Errorf("Could not confirm that the physical table for Collection %q is still missing.", name)
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM "+c.store.qualified(c.dialect, c.store.table)+" WHERE name = $1 AND revision = $2", name, doc.revision)
	if !changedOne(result, err) {
		return fmt.Errorf("Could not delete Collection Metadata for %q at its inspected revision.", name)
	}
	if err := advance(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errors.New("Could not commit Collection Metadata repair.")
	}
	return nil
}

func changedOne(result sql.Result, err error) bool {
	if err != nil {
		return false
	}
	count, err := result.RowsAffected()
	return err == nil && count == 1
}

func (c connection) head(ctx context.Context) (any, error) {
	if c.external {
		return nil, nil
	}
	runner, err := migration.New(c.db, migration.Options{MigrationTable: c.migrationTable})
	if err != nil {
		return nil, errors.New("Invalid Collection migration history configuration.")
	}
	history, err := runner.History(ctx)
	if err != nil {
		return nil, errors.New("Could not read Collection migration history.")
	}
	if len(history) != 0 {
		return history[len(history)-1].Name, nil
	}
	if c.migrationDirectory != "" {
		if _, err := os.Stat(c.migrationDirectory); errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("Migration source directory does not exist: %s", c.migrationDirectory)
		} else if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func sortedKeys[V any](values map[string]V) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
