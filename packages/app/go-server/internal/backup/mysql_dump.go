package backup

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const dumpIdentifier = "`(?:[^`]|``)*`"

var (
	dumpStructure  = regexp.MustCompile(`^-- Table structure for table (` + dumpIdentifier + `)$`)
	dumpData       = regexp.MustCompile(`^-- Dumping data for table (` + dumpIdentifier + `)$`)
	dumpColumn     = regexp.MustCompile(`^  (` + dumpIdentifier + `) `)
	dumpInsert     = regexp.MustCompile(`^INSERT INTO (` + dumpIdentifier + `) \((` + dumpIdentifier + `(?:,\s*` + dumpIdentifier + `)*)\) VALUES `)
	dumpColumnName = regexp.MustCompile(dumpIdentifier)
	dumpNumber     = regexp.MustCompile(`(?i)^-?(?:\d+(?:\.\d*)?|\.\d+)(?:e[+-]?\d+)?$`)
)

type dumpTable struct {
	columns    map[string]bool
	start, end int64
}

func mysqlSnapshotInvalid() error {
	return problem("BACKUP_MYSQL_SNAPSHOT_INVALID", "A MySQL dump cannot be read as a database snapshot.")
}

func decodeDumpIdentifier(value string) string {
	return strings.ReplaceAll(value[1:len(value)-1], "``", "`")
}

func scanDumpLines(ctx context.Context, input io.Reader, visit func(string, int64, int64) error) error {
	reader := bufio.NewReader(input)
	var offset int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			end := offset + int64(len(line))
			if visitErr := visit(strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), offset, end); visitErr != nil {
				return visitErr
			}
			offset = end
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func indexMySQLDump(ctx context.Context, file *os.File) (map[string]*dumpTable, error) {
	tables := make(map[string]*dumpTable)
	var definition, current *dumpTable
	var inInsert bool
	err := scanDumpLines(ctx, file, func(line string, start, end int64) error {
		if match := dumpStructure.FindStringSubmatch(line); match != nil {
			definition = &dumpTable{columns: make(map[string]bool)}
			tables[decodeDumpIdentifier(match[1])] = definition
		}
		if definition != nil {
			if match := dumpColumn.FindStringSubmatch(line); match != nil {
				definition.columns[decodeDumpIdentifier(match[1])] = true
			}
			if strings.HasPrefix(line, ")") {
				definition = nil
			}
		}
		if match := dumpData.FindStringSubmatch(line); match != nil {
			current = tables[decodeDumpIdentifier(match[1])]
			if current == nil {
				return mysqlSnapshotInvalid()
			}
		}
		if line == "UNLOCK TABLES;" {
			current = nil
		}
		if current != nil && (inInsert || strings.HasPrefix(line, "INSERT INTO ")) {
			inInsert = !strings.HasSuffix(line, ";")
			if current.end == 0 {
				current.start = start
			}
			current.end = end
		}
		return nil
	})
	if err == nil && inInsert {
		err = mysqlSnapshotInvalid()
	}
	return tables, err
}

func collectMySQLDump(ctx context.Context, c Connection, path string, result *dbSnapshot) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	tables, err := indexMySQLDump(ctx, file)
	if err != nil {
		return err
	}
	result.migrations = []Migration{}
	migration := c.MigrationTable
	if migration == "" {
		migration = "__nocobase_migrations"
	}
	if table := tables[migration]; table != nil {
		type record struct {
			id        uint64
			migration Migration
		}
		var history []record
		err := table.rows(ctx, file, migration, []string{"id", "package_name", "name", "checksum"}, func(values []any) error {
			id, _ := values[0].(string)
			number, idErr := strconv.ParseUint(id, 10, 64)
			pkg, pkgOK := values[1].(string)
			name, nameOK := values[2].(string)
			checksum, checksumOK := values[3].(string)
			if idErr != nil || !pkgOK || !nameOK || !checksumOK {
				return problem("BACKUP_MIGRATION_HISTORY_INVALID", "The snapshot contains invalid migration history.")
			}
			history = append(history, record{number, Migration{pkg, name, checksum}})
			return nil
		})
		if err != nil {
			return err
		}
		slices.SortStableFunc(history, func(a, b record) int {
			if a.id < b.id {
				return -1
			}
			if a.id > b.id {
				return 1
			}
			return 0
		})
		for _, entry := range history {
			result.migrations = append(result.migrations, entry.migration)
		}
	}
	for _, name := range sortedKeys(tables) {
		table := tables[name]
		if table.columns["disk"] && table.columns["key"] {
			if err := table.references(ctx, file, FileReferenceSource{Table: name, KeyColumn: "key", DiskColumn: "disk"}, &result.references); err != nil {
				return err
			}
		}
	}
	for _, source := range c.FileReferences {
		if source.Schema != "" && source.Schema != c.Database {
			return problem("BACKUP_INVALID_TARGET", "A MySQL backup only contains the configured database.")
		}
		if table := tables[source.Table]; table != nil {
			if err := table.references(ctx, file, source, &result.references); err != nil {
				return err
			}
		}
	}
	return nil
}

func (table *dumpTable) references(ctx context.Context, file *os.File, source FileReferenceSource, refs *[]FileReference) error {
	columns := []string{source.KeyColumn}
	if source.DiskColumn != "" && source.DiskColumn != source.KeyColumn {
		columns = append(columns, source.DiskColumn)
	}
	return table.rows(ctx, file, source.Table, columns, func(values []any) error {
		var disk any = source.Disk
		if source.DiskColumn != "" {
			disk = values[len(values)-1]
		}
		return appendReference(refs, values[0], disk, source.KeyPrefix)
	})
}

func (table *dumpTable) rows(ctx context.Context, file *os.File, name string, columns []string, visit func([]any) error) error {
	if table.end == 0 {
		return nil
	}
	var statement strings.Builder
	err := scanDumpLines(ctx, io.NewSectionReader(file, table.start, table.end-table.start), func(line string, _, _ int64) error {
		if statement.Len() == 0 {
			if !strings.HasPrefix(line, "INSERT INTO ") {
				return nil
			}
			if strings.HasSuffix(line, ";") {
				return parseDumpInsert(line, name, columns, visit)
			}
		} else {
			statement.WriteByte(' ')
		}
		statement.WriteString(line)
		if !strings.HasSuffix(line, ";") {
			return nil
		}
		err := parseDumpInsert(statement.String(), name, columns, visit)
		statement.Reset()
		return err
	})
	if err == nil && statement.Len() != 0 {
		return mysqlSnapshotInvalid()
	}
	return err
}

func parseDumpInsert(line, table string, columns []string, visit func([]any) error) error {
	match := dumpInsert.FindStringSubmatch(line)
	if match == nil || decodeDumpIdentifier(match[1]) != table {
		return mysqlSnapshotInvalid()
	}
	names := dumpColumnName.FindAllString(match[2], -1)
	selected := make([]int, len(names))
	for i, name := range names {
		selected[i] = slices.Index(columns, decodeDumpIdentifier(name))
	}
	for i := range columns {
		if !slices.Contains(selected, i) {
			return mysqlSnapshotInvalid()
		}
	}
	values := make([]any, len(columns))
	sql := dumpLiterals{sql: line[len(match[0]):]}
	for {
		if !sql.consume('(') {
			return mysqlSnapshotInvalid()
		}
		for i, j := range selected {
			if i > 0 && !sql.consume(',') {
				return mysqlSnapshotInvalid()
			}
			value, err := sql.literal(j >= 0)
			if err != nil {
				return err
			}
			if j >= 0 {
				values[j] = value
			}
		}
		if !sql.consume(')') {
			return mysqlSnapshotInvalid()
		}
		if err := visit(values); err != nil {
			return err
		}
		if !sql.consume(',') {
			break
		}
	}
	if !sql.consume(';') || strings.TrimSpace(sql.sql[sql.pos:]) != "" {
		return mysqlSnapshotInvalid()
	}
	return nil
}

type dumpLiterals struct {
	sql string
	pos int
}

func (v *dumpLiterals) skipSpaces() {
	for v.pos < len(v.sql) && (v.sql[v.pos] == ' ' || v.sql[v.pos] == '\t') {
		v.pos++
	}
}

func (v *dumpLiterals) consume(ch byte) bool {
	v.skipSpaces()
	if v.pos == len(v.sql) || v.sql[v.pos] != ch {
		return false
	}
	v.pos++
	return true
}

func (v *dumpLiterals) literal(selected bool) (any, error) {
	v.skipSpaces()
	start := v.pos
	if v.pos < len(v.sql) && v.sql[v.pos] == '_' {
		for v.pos < len(v.sql) && dumpWord(v.sql[v.pos]) {
			v.pos++
		}
		v.skipSpaces()
	}
	valueStart := v.pos
	if v.pos < len(v.sql) && v.sql[v.pos] == '\'' {
		return v.quoted(selected)
	}
	for v.pos < len(v.sql) && v.sql[v.pos] != ',' && v.sql[v.pos] != ')' {
		v.pos++
	}
	if v.pos == valueStart {
		return nil, mysqlSnapshotInvalid()
	}
	if !selected {
		return nil, nil
	}
	token := strings.TrimSpace(v.sql[valueStart:v.pos])
	if token == "NULL" {
		return nil, nil
	}
	if strings.HasPrefix(token, "0x") || strings.HasPrefix(token, "0X") {
		decoded, err := hex.DecodeString(token[2:])
		if err != nil {
			return nil, mysqlSnapshotInvalid()
		}
		return strings.ToValidUTF8(string(decoded), "\uFFFD"), nil
	}
	if start != valueStart || !dumpNumber.MatchString(token) {
		return nil, mysqlSnapshotInvalid()
	}
	return token, nil
}

func dumpWord(ch byte) bool {
	return ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9'
}

func (v *dumpLiterals) quoted(selected bool) (any, error) {
	v.pos++
	segment := v.pos
	var value strings.Builder
	for v.pos < len(v.sql) {
		ch := v.sql[v.pos]
		v.pos++
		switch ch {
		case '\\':
			if v.pos == len(v.sql) {
				return nil, mysqlSnapshotInvalid()
			}
			if selected {
				value.WriteString(v.sql[segment : v.pos-1])
				value.WriteByte(dumpEscape(v.sql[v.pos]))
			}
			v.pos++
			segment = v.pos
		case '\'':
			if v.pos < len(v.sql) && v.sql[v.pos] == '\'' {
				if selected {
					value.WriteString(v.sql[segment:v.pos])
				}
				v.pos++
				segment = v.pos
				continue
			}
			if !selected {
				return nil, nil
			}
			if value.Len() == 0 {
				return v.sql[segment : v.pos-1], nil
			}
			value.WriteString(v.sql[segment : v.pos-1])
			return value.String(), nil
		}
	}
	return nil, mysqlSnapshotInvalid()
}

func dumpEscape(ch byte) byte {
	switch ch {
	case '0':
		return 0
	case 'b':
		return '\b'
	case 'n':
		return '\n'
	case 'r':
		return '\r'
	case 't':
		return '\t'
	case 'Z':
		return 26
	default:
		return ch
	}
}
