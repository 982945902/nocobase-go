package sqlmetadata

import (
	"context"
	"errors"

	mysql "github.com/go-sql-driver/mysql"
)

const mysqlRelations = `
FROM information_schema.tables AS t
WHERE t.table_schema = database() AND t.table_schema = coalesce(nullif(?, ''), database())
  AND t.table_type IN ('BASE TABLE', 'VIEW')`

const mysqlSummary = `SELECT t.table_schema, t.table_name,
  CASE t.table_type WHEN 'VIEW' THEN 'view' ELSE 'table' END,
  CASE t.table_type WHEN 'VIEW' THEN '' ELSE coalesce(t.table_comment, '') END`

const mysqlIndexQuery = `, CASE collation WHEN 'A' THEN 'asc' WHEN 'D' THEN 'desc' ELSE '' END, '',
  CASE WHEN sub_part IS NOT NULL THEN 0 END, 0,
  CASE WHEN index_name = 'PRIMARY' THEN 'primaryKey' WHEN non_unique = 0 THEN 'unique' ELSE '' END,
  CASE WHEN non_unique = 0 THEN index_name ELSE '' END
FROM information_schema.statistics
WHERE table_schema = ? AND table_name = ? ORDER BY index_name, seq_in_index`

var mysqlCatalog = catalog{
	list: mysqlSummary + mysqlRelations + ` ORDER BY t.table_name`,
	lookup: mysqlSummary + `, CASE WHEN t.table_type = 'VIEW' THEN (
  SELECT v.view_definition FROM information_schema.views AS v
  WHERE v.table_schema = t.table_schema AND v.table_name = t.table_name
) END, NULL, NULL ` + mysqlRelations + ` AND t.table_name = ?`,
	columns: `SELECT column_name, ordinal_position, column_type,
  CASE WHEN data_type = 'timestamp' THEN 'timestamptz'
       WHEN column_type = 'tinyint(1)' THEN 'boolean' ELSE data_type END,
  is_nullable = 'YES',
  CASE
    WHEN column_default IS NULL OR generation_expression <> '' THEN NULL
    WHEN lower(version()) LIKE '%mariadb%' OR extra LIKE '%DEFAULT_GENERATED%' THEN column_default
    WHEN character_set_name IS NOT NULL OR data_type IN ('date', 'time', 'datetime', 'timestamp', 'json')
      THEN CASE WHEN data_type IN ('datetime', 'timestamp') AND upper(column_default) LIKE 'CURRENT_TIMESTAMP%' THEN column_default
      ELSE concat(char(39), replace(column_default, char(39), concat(char(39), char(39))), char(39)) END
    ELSE column_default END,
  extra LIKE '%auto_increment%', coalesce(generation_expression, '') <> '', nullif(generation_expression, ''),
  CASE WHEN generation_expression <> '' THEN extra LIKE '%STORED%' END, '',
  character_maximum_length,
  CASE WHEN character_set_name IS NOT NULL THEN 'characters' WHEN character_maximum_length IS NOT NULL THEN 'bytes' ELSE '' END,
  character_octet_length,
  CASE WHEN data_type IN ('numeric', 'decimal') THEN numeric_precision END,
  CASE WHEN data_type IN ('numeric', 'decimal') THEN numeric_scale END,
  datetime_precision, coalesce(character_set_name, ''), coalesce(collation_name, ''), '', column_comment
FROM information_schema.columns WHERE table_schema = ? AND table_name = ? ORDER BY ordinal_position`,
	keys: `SELECT CASE tc.constraint_type WHEN 'PRIMARY KEY' THEN 'primaryKey' ELSE 'unique' END,
  tc.constraint_name, k.column_name, NULL, NULL, NULL
FROM information_schema.table_constraints AS tc
JOIN information_schema.key_column_usage AS k ON k.constraint_schema = tc.constraint_schema
  AND k.table_schema = tc.table_schema AND k.table_name = tc.table_name AND k.constraint_name = tc.constraint_name
WHERE tc.table_schema = ? AND tc.table_name = ? AND tc.constraint_type IN ('PRIMARY KEY', 'UNIQUE')
ORDER BY tc.constraint_name, k.ordinal_position`,
	indexesRead: readMySQLIndexes,
	checksRead:  readMySQLChecks,
	foreignKeys: `SELECT k.constraint_name, k.column_name, k.referenced_table_schema, k.referenced_table_name,
  k.referenced_column_name, r.update_rule, r.delete_rule, NULL, NULL
FROM information_schema.key_column_usage AS k
JOIN information_schema.referential_constraints AS r ON r.constraint_schema = k.constraint_schema
  AND r.table_name = k.table_name AND r.constraint_name = k.constraint_name
WHERE k.table_schema = ? AND k.table_name = ? AND k.referenced_table_name IS NOT NULL
ORDER BY k.constraint_name, k.ordinal_position`,
}

func readMySQLChecks(ctx context.Context, conn Querier, table *Table) error {
	const join = `SELECT tc.constraint_name, cc.check_clause
FROM information_schema.table_constraints AS tc
JOIN information_schema.check_constraints AS cc ON cc.constraint_schema = tc.constraint_schema
  AND cc.constraint_name = tc.constraint_name`
	const filter = ` WHERE tc.table_schema = ? AND tc.table_name = ? AND tc.constraint_type = 'CHECK' ORDER BY tc.constraint_name`
	// MariaDB scopes check names to a table. MySQL scopes them to the database
	// and omits TABLE_NAME from the check constraint catalog.
	err := readChecks(ctx, conn, join+` AND cc.table_name = tc.table_name`+filter, table)
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1054 {
		err = readChecks(ctx, conn, join+filter, table)
	}
	if errors.As(err, &mysqlErr) && (mysqlErr.Number == 1109 || mysqlErr.Number == 1146) {
		table.Inspection.Aspects["checkConstraints"] = "unsupported"
		return nil
	}
	return err
}

func readMySQLIndexes(ctx context.Context, conn Querier, table *Table) error {
	const fields = `SELECT index_name, non_unique = 0, NULL, index_type, 0, '', coalesce(column_name, ''), `
	args := []any{table.Schema, table.TableName}
	err := readIndexes(ctx, conn, fields+`coalesce(expression, '')`+mysqlIndexQuery, args, table)
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1054 {
		table.partial("indexes", "MYSQL_INDEX_EXPRESSION_PARTIAL", "This server does not expose functional index expressions in information_schema.statistics.")
		return readIndexes(ctx, conn, fields+`''`+mysqlIndexQuery, args, table)
	}
	return err
}
