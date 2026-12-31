package sqlmetadata

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const mssqlObjects = `
FROM sys.objects AS o JOIN sys.schemas AS s ON s.schema_id = o.schema_id`
const mssqlRelationFilter = `s.name = @p1 AND o.name = @p2`
const mssqlCollections = mssqlObjects + `
LEFT JOIN sys.extended_properties AS ep ON ep.class = 1 AND ep.major_id = o.object_id
  AND ep.minor_id = 0 AND ep.name = 'MS_Description'
WHERE o.type IN ('U', 'V') AND o.is_ms_shipped = 0
  AND s.name = coalesce(nullif(@p1, N''), schema_name(), N'dbo')`
const mssqlSummary = `SELECT s.name, o.name, CASE WHEN o.type = 'V' THEN 'view' ELSE 'table' END,
  coalesce(cast(ep.value AS nvarchar(max)), N'')`

var mssqlCatalog = catalog{
	finishIndex: finishMSSQLIndex,
	list:        mssqlSummary + mssqlCollections + ` ORDER BY o.name`,
	lookup:      mssqlSummary + `, CASE WHEN o.type = 'V' THEN object_definition(o.object_id) END, NULL, NULL ` + mssqlCollections + ` AND o.name = @p2`,
	columns: `SELECT c.name, c.column_id,
  CASE
    WHEN t.is_user_defined = 1 THEN t.name
    WHEN t.name IN ('varchar', 'char', 'varbinary', 'binary', 'nvarchar', 'nchar')
      THEN concat(t.name, '(', CASE WHEN c.max_length = -1 THEN 'max'
        WHEN t.name IN ('nvarchar', 'nchar') THEN convert(varchar(8), c.max_length / 2)
        ELSE convert(varchar(8), c.max_length) END, ')')
    WHEN t.name IN ('numeric', 'decimal') THEN concat(t.name, '(', c.precision, ',', c.scale, ')')
    WHEN t.name IN ('datetime2', 'datetimeoffset', 'time') THEN concat(t.name, '(', c.scale, ')')
    WHEN t.name = 'float' THEN concat(t.name, '(', c.precision, ')')
    ELSE t.name END,
  CASE WHEN t.is_user_defined = 1 THEN ''
    WHEN t.name IN ('varchar', 'nvarchar') AND c.max_length = -1 THEN 'text'
    WHEN t.name = 'float' AND c.precision > 24 THEN 'double'
    WHEN t.name = 'float' THEN 'real'
    WHEN t.name = 'bit' THEN 'boolean' WHEN t.name = 'timestamp' THEN 'rowversion' ELSE t.name END,
  c.is_nullable, dc.definition, c.is_identity, c.is_computed, cc.definition, cc.is_persisted,
  CASE WHEN t.is_user_defined = 1 THEN schema_name(t.schema_id) ELSE '' END,
  CASE WHEN c.max_length > 0 AND t.name IN ('nvarchar', 'nchar') THEN c.max_length / 2
    WHEN c.max_length > 0 AND t.name IN ('varchar', 'char', 'varbinary', 'binary') THEN c.max_length END,
  CASE WHEN c.max_length > 0 AND t.name IN ('nvarchar', 'nchar') THEN 'utf16CodeUnits'
    WHEN c.max_length > 0 AND t.name IN ('varchar', 'char', 'varbinary', 'binary') THEN 'bytes' ELSE '' END,
  CASE WHEN c.max_length > 0 AND t.name IN ('nvarchar', 'nchar', 'varchar', 'char', 'varbinary', 'binary') THEN c.max_length END,
  CASE WHEN t.name IN ('decimal', 'numeric', 'money', 'smallmoney') THEN c.precision END,
  CASE WHEN t.name IN ('decimal', 'numeric', 'money', 'smallmoney') THEN c.scale END,
  CASE WHEN t.name IN ('datetimeoffset', 'datetime2', 'time', 'smalldatetime', 'date') THEN c.scale END,
  '', coalesce(c.collation_name, ''), '', coalesce(cast(ep.value AS nvarchar(max)), N'') ` + mssqlObjects + `
JOIN sys.columns AS c ON c.object_id = o.object_id
JOIN sys.types AS t ON t.user_type_id = c.user_type_id
LEFT JOIN sys.default_constraints AS dc ON dc.object_id = c.default_object_id
LEFT JOIN sys.computed_columns AS cc ON cc.object_id = o.object_id AND cc.column_id = c.column_id
LEFT JOIN sys.extended_properties AS ep ON ep.class = 1 AND ep.major_id = o.object_id
  AND ep.minor_id = c.column_id AND ep.name = 'MS_Description'
WHERE ` + mssqlRelationFilter + ` ORDER BY c.column_id`,
	keys: `SELECT CASE k.type WHEN 'PK' THEN 'primaryKey' ELSE 'unique' END,
  k.name, c.name, NULL, NULL, CASE WHEN i.is_disabled = 0 THEN 1 ELSE 0 END ` + mssqlObjects + `
JOIN sys.key_constraints AS k ON k.parent_object_id = o.object_id
JOIN sys.indexes AS i ON i.object_id = o.object_id AND i.index_id = k.unique_index_id
JOIN sys.index_columns AS ic ON ic.object_id = o.object_id AND ic.index_id = i.index_id AND ic.key_ordinal > 0
JOIN sys.columns AS c ON c.object_id = o.object_id AND c.column_id = ic.column_id
WHERE ` + mssqlRelationFilter + ` ORDER BY k.name, ic.key_ordinal`,
	indexes: `SELECT i.name, i.is_unique, CASE WHEN i.is_disabled = 0 THEN 1 ELSE 0 END,
  i.type_desc, i.has_filter, coalesce(i.filter_definition, ''), c.name, '',
  CASE WHEN ic.key_ordinal = 0 THEN '' WHEN ic.is_descending_key = 1 THEN 'desc' ELSE 'asc' END,
  '', NULL, CASE WHEN ic.is_included_column = 1 AND i.type NOT IN (5, 6) THEN 1 ELSE 0 END,
  CASE k.type WHEN 'PK' THEN 'primaryKey' WHEN 'UQ' THEN 'unique' ELSE '' END, coalesce(k.name, '') ` + mssqlObjects + `
JOIN sys.indexes AS i ON i.object_id = o.object_id
JOIN sys.index_columns AS ic ON ic.object_id = o.object_id AND ic.index_id = i.index_id
JOIN sys.columns AS c ON c.object_id = o.object_id AND c.column_id = ic.column_id
LEFT JOIN sys.key_constraints AS k ON k.parent_object_id = o.object_id AND k.unique_index_id = i.index_id
WHERE ` + mssqlRelationFilter + ` AND i.index_id > 0 AND i.is_hypothetical = 0 AND i.name IS NOT NULL
ORDER BY i.name, ic.is_included_column, ic.key_ordinal, ic.index_column_id`,
	foreignKeys: `SELECT fk.name, c.name, rs.name, rt.name, rc.name,
  fk.update_referential_action_desc, fk.delete_referential_action_desc, NULL, NULL ` + mssqlObjects + `
JOIN sys.foreign_keys AS fk ON fk.parent_object_id = o.object_id
JOIN sys.foreign_key_columns AS fc ON fc.constraint_object_id = fk.object_id
JOIN sys.columns AS c ON c.object_id = o.object_id AND c.column_id = fc.parent_column_id
JOIN sys.tables AS rt ON rt.object_id = fc.referenced_object_id
JOIN sys.schemas AS rs ON rs.schema_id = rt.schema_id
JOIN sys.columns AS rc ON rc.object_id = rt.object_id AND rc.column_id = fc.referenced_column_id
WHERE ` + mssqlRelationFilter + ` ORDER BY fk.name, fc.constraint_column_id`,
	checks: `SELECT ck.name, ck.definition ` + mssqlObjects + `
JOIN sys.check_constraints AS ck ON ck.parent_object_id = o.object_id
WHERE ` + mssqlRelationFilter + ` AND ck.definition IS NOT NULL ORDER BY ck.name`,
}

var mssqlNotNullTerm = regexp.MustCompile(`(?i)\[((?:[^\]]|\]\])*)\]\s+IS\s+NOT\s+NULL`)
var mssqlNotNullConjunction = regexp.MustCompile(`(?i)^1(?:AND1)*$`)

func finishMSSQLIndex(index *Index) {
	if index.Predicate == "" {
		return
	}
	predicate := mssqlNotNullTerm.ReplaceAllStringFunc(index.Predicate, func(term string) string {
		column := strings.ReplaceAll(mssqlNotNullTerm.FindStringSubmatch(term)[1], "]]", "]")
		if slices.ContainsFunc(index.Keys, func(key IndexKey) bool { return key.ColumnName == column }) {
			return "1"
		}
		return term
	})
	predicate = strings.Map(func(char rune) rune {
		if char == '(' || char == ')' || unicode.IsSpace(char) {
			return -1
		}
		return char
	}, predicate)
	if mssqlNotNullConjunction.MatchString(predicate) {
		index.PredicateSatisfiedByNonNullKeys = new(true)
	}
}
