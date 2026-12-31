package sqlmetadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const oracleRelations = `
FROM (
  SELECT t.table_name AS relation_name,
    CASE WHEN t.partitioned = 'YES' THEN 'partitionedTable' ELSE 'table' END AS relation_kind
  FROM user_tables t
  WHERE t.nested = 'NO' AND t.secondary = 'N' AND t.dropped = 'NO'
    AND NOT EXISTS (SELECT 1 FROM user_mviews m WHERE m.mview_name = t.table_name)
  UNION ALL
  SELECT v.view_name, 'view' FROM user_views v
  UNION ALL
  SELECT m.mview_name, 'materializedView' FROM user_mviews m
) r
LEFT JOIN user_tab_comments tc ON tc.table_name = r.relation_name`

const oracleSummary = `SELECT user, r.relation_name, r.relation_kind, tc.comments`
const oracleSchema = `user = nvl(:1, user)`
const oracleColumnDetails = `c.column_name, c.column_id,
  CASE
    WHEN c.data_type = 'FLOAT' AND c.data_precision IS NOT NULL THEN c.data_type || '(' || c.data_precision || ')'
    WHEN c.data_type = 'NUMBER' AND c.data_precision IS NOT NULL THEN c.data_type || '(' || c.data_precision || ',' || nvl(c.data_scale, 0) || ')'
    WHEN c.data_type = 'NUMBER' AND c.data_scale IS NOT NULL THEN c.data_type || '(*,' || c.data_scale || ')'
    WHEN c.data_type IN ('VARCHAR2', 'CHAR') THEN c.data_type || '(' ||
      CASE WHEN c.char_used = 'B' THEN c.data_length ELSE c.char_length END ||
      CASE WHEN c.char_used = 'B' THEN ' BYTE' ELSE ' CHAR' END || ')'
    WHEN c.data_type IN ('NVARCHAR2', 'NCHAR') THEN c.data_type || '(' || c.char_length || ')'
    WHEN c.data_type = 'RAW' THEN c.data_type || '(' || c.data_length || ')'
    ELSE c.data_type END,
  CASE WHEN c.data_type_owner IS NOT NULL THEN NULL
    WHEN c.data_type = 'DATE' THEN 'datetime' WHEN c.data_type = 'FLOAT' THEN 'decimal'
    ELSE regexp_replace(c.data_type, '\([0-9]+\)', '') END,
  CASE c.nullable WHEN 'Y' THEN 1 ELSE 0 END, c.data_default,
  CASE c.identity_column WHEN 'YES' THEN 1 ELSE 0 END,
  CASE c.virtual_column WHEN 'YES' THEN 1 ELSE 0 END,
  NULL, CASE c.virtual_column WHEN 'YES' THEN 0 END,
  c.data_type_owner,
  CASE WHEN c.data_type IN ('VARCHAR2', 'CHAR', 'NVARCHAR2', 'NCHAR')
    THEN CASE WHEN c.char_used = 'B' THEN c.data_length ELSE c.char_length END
    WHEN c.data_type = 'RAW' THEN c.data_length END,
  CASE WHEN c.data_type IN ('VARCHAR2', 'CHAR', 'NVARCHAR2', 'NCHAR')
    THEN CASE WHEN c.char_used = 'B' THEN 'bytes' ELSE 'characters' END
    WHEN c.data_type = 'RAW' THEN 'bytes' END,
  CASE WHEN c.data_type IN ('VARCHAR2', 'CHAR', 'NVARCHAR2', 'NCHAR', 'RAW') THEN c.data_length END,
  c.data_precision, CASE WHEN c.data_type = 'NUMBER' THEN c.data_scale END,
  CASE WHEN c.data_type LIKE 'TIMESTAMP%' THEN c.data_scale WHEN c.data_type = 'DATE' THEN 0 END,
  c.character_set_name, c.collation, NULL, cc.comments
FROM user_tab_cols c
LEFT JOIN user_col_comments cc ON cc.table_name = c.table_name AND cc.column_name = c.column_name`

const oracleColumns = `SELECT ` + oracleColumnDetails + `
WHERE ` + oracleSchema + ` AND c.table_name = :2 AND c.hidden_column = 'NO'
ORDER BY c.column_id`

const oracleKeyDetails = `CASE k.constraint_type WHEN 'P' THEN 'primaryKey' ELSE 'unique' END,
  k.constraint_name, c.column_name,
  CASE k.deferrable WHEN 'DEFERRABLE' THEN 1 ELSE 0 END,
  CASE k.deferred WHEN 'DEFERRED' THEN 1 ELSE 0 END,
  CASE WHEN k.status = 'ENABLED' AND k.validated = 'VALIDATED' THEN 1 ELSE 0 END
FROM user_constraints k
JOIN user_cons_columns c ON c.constraint_name = k.constraint_name AND c.table_name = k.table_name`

var oracleCatalog = catalog{
	list:        oracleSummary + oracleRelations + ` WHERE ` + oracleSchema + ` ORDER BY r.relation_name`,
	lookup:      oracleSummary + `, NULL, NULL, NULL ` + oracleRelations + ` WHERE ` + oracleSchema + ` AND r.relation_name = :2`,
	columnsRead: readOracleColumns,
	keys: `SELECT ` + oracleKeyDetails + `
WHERE ` + oracleSchema + ` AND k.table_name = :2 AND k.constraint_type IN ('P', 'U')
ORDER BY k.constraint_name, c.position`,
	indexesRead: readOracleIndexes,
	foreignKeys: `SELECT fk.constraint_name, c.column_name, rt.owner, rt.table_name, rc.column_name,
  'NO ACTION', fk.delete_rule, CASE fk.deferrable WHEN 'DEFERRABLE' THEN 1 ELSE 0 END,
  CASE fk.deferred WHEN 'DEFERRED' THEN 1 ELSE 0 END
FROM user_constraints fk
JOIN user_cons_columns c ON c.constraint_name = fk.constraint_name AND c.table_name = fk.table_name
LEFT JOIN all_constraints rt ON rt.owner = fk.r_owner AND rt.constraint_name = fk.r_constraint_name
LEFT JOIN all_cons_columns rc ON rc.owner = rt.owner AND rc.constraint_name = rt.constraint_name AND rc.position = c.position
WHERE ` + oracleSchema + ` AND fk.table_name = :2 AND fk.constraint_type = 'R'
ORDER BY fk.constraint_name, c.position`,
	checks: `SELECT k.constraint_name, k.search_condition_vc FROM user_constraints k
WHERE ` + oracleSchema + ` AND k.table_name = :2 AND k.constraint_type = 'C'
  AND k.search_condition_vc IS NOT NULL
  AND (k.generated <> 'GENERATED NAME' OR NOT regexp_like(k.search_condition_vc, '^"([^"]|"")+"[[:space:]]+IS[[:space:]]+NOT[[:space:]]+NULL$', 'i'))
ORDER BY k.constraint_name`,
}

func readOracleColumns(ctx context.Context, conn Querier, table *Table) error {
	if err := readColumns(ctx, conn, oracleColumns, []any{table.Schema, table.TableName}, table); err != nil {
		return err
	}
	var query string
	switch table.Kind {
	case "view":
		query = `SELECT text FROM user_views WHERE view_name = :1`
	case "materializedView":
		query = `SELECT query FROM user_mviews WHERE mview_name = :1`
	default:
		return nil
	}
	var definition sql.NullString
	if err := conn.QueryRowContext(ctx, query, table.TableName).Scan(&definition); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	table.ViewDefinition = strings.TrimSpace(definition.String)
	return nil
}

const oracleIndexDetails = `i.index_name, CASE i.uniqueness WHEN 'UNIQUE' THEN 1 ELSE 0 END,
  CASE
    WHEN i.partitioned = 'NO' AND i.status = 'VALID' THEN 1
    WHEN i.partitioned = 'YES' AND EXISTS (
      SELECT 1 FROM user_ind_partitions p WHERE p.index_name = i.index_name
    ) AND NOT EXISTS (
      SELECT 1 FROM user_ind_partitions p
      LEFT JOIN user_ind_subpartitions s ON s.index_name = p.index_name AND s.partition_name = p.partition_name
      WHERE p.index_name = i.index_name AND nvl(CASE p.composite WHEN 'YES' THEN s.status ELSE p.status END, 'UNUSABLE') <> 'USABLE'
    ) THEN 1 ELSE 0 END,
  i.index_type, 0, NULL, ic.column_name, ie.column_expression, lower(ic.descend), NULL,
  CASE WHEN regexp_like(tc.data_type, '^(N?VARCHAR2?|N?CHAR|LONG|N?CLOB)$')
    AND nvl(tc.collation, 'UNKNOWN') <> 'BINARY' THEN 0 END, 0, NULL, NULL
FROM user_indexes i
JOIN user_ind_columns ic ON ic.index_name = i.index_name AND ic.table_name = i.table_name
LEFT JOIN user_ind_expressions ie ON ie.index_name = i.index_name AND ie.column_position = ic.column_position
LEFT JOIN user_tab_cols tc ON tc.table_name = ic.table_name AND tc.column_name = ic.column_name`

// InspectOracleCollectionTables loads the columns and identity candidates used
// by the repository catalog. Full inspection remains available through Inspect.
func InspectOracleCollectionTables(ctx context.Context, conn Querier, schema string, names []string) (map[string]*Table, error) {
	result := make(map[string]*Table, len(names))
	if len(names) == 0 {
		return result, nil
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	refs, err := ListTables(ctx, conn, "oracle", schema)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if wanted[ref.TableName] {
			result[ref.TableName] = &Table{TableRef: ref}
		}
	}
	if len(result) == 0 {
		return result, nil
	}

	args := []any{schema}
	target := tableTarget{byName: result}
	const columns = `SELECT c.table_name, ` + oracleColumnDetails + `
WHERE ` + oracleSchema + ` AND c.hidden_column = 'NO'
ORDER BY c.table_name, c.column_id`
	if err := readTableColumns(ctx, conn, columns, args, target); err != nil {
		return nil, fmt.Errorf("inspect Oracle collection columns: %w", err)
	}
	const keys = `SELECT k.table_name, ` + oracleKeyDetails + `
WHERE ` + oracleSchema + ` AND k.constraint_type IN ('P', 'U')
ORDER BY k.table_name, k.constraint_name, c.position`
	if err := readTableKeys(ctx, conn, keys, args, target); err != nil {
		return nil, fmt.Errorf("inspect Oracle collection keys: %w", err)
	}
	const indexes = `SELECT i.table_name, ` + oracleIndexDetails + `
WHERE ` + oracleSchema + ` AND i.uniqueness = 'UNIQUE'
ORDER BY i.table_name, i.index_name, ic.column_position`
	if err := readTableIndexes(ctx, conn, indexes, args, target); err != nil {
		return nil, fmt.Errorf("inspect Oracle collection indexes: %w", err)
	}
	return result, nil
}

func readOracleIndexes(ctx context.Context, conn Querier, table *Table) error {
	const query = `SELECT ` + oracleIndexDetails + `
WHERE ` + oracleSchema + ` AND i.table_name = :2 ORDER BY i.index_name, ic.column_position`
	args := []any{table.Schema, table.TableName}
	if err := readIndexes(ctx, conn, query, args, table); err != nil {
		return err
	}
	indexes := make(map[string]*Index, len(table.Indexes))
	for pos := range table.Indexes {
		indexes[table.Indexes[pos].Name] = &table.Indexes[pos]
	}
	const backing = `SELECT k.index_name, k.constraint_name,
  CASE k.constraint_type WHEN 'P' THEN 'primaryKey' ELSE 'unique' END
FROM user_constraints k WHERE ` + oracleSchema + ` AND k.table_name = :2
  AND k.constraint_type IN ('P', 'U') AND k.index_name IS NOT NULL
ORDER BY k.index_name, k.constraint_name`
	return scanRows(ctx, conn, backing, args, func(rows *sql.Rows) error {
		var indexName string
		var ref ConstraintRef
		if err := rows.Scan(&indexName, &ref.Name, &ref.Kind); err != nil {
			return err
		}
		if entry := indexes[indexName]; entry != nil {
			entry.BacksConstraints = append(entry.BacksConstraints, ref)
			entry.BacksConstraint = &entry.BacksConstraints[0]
		}
		return nil
	})
}
