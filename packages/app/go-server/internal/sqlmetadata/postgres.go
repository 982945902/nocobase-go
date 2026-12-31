package sqlmetadata

const postgresRelations = `
FROM pg_catalog.pg_class AS c
JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'f', 'v', 'm')
  AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
  AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')`

const postgresTable = `
FROM pg_catalog.pg_class AS c
JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace`

const postgresTableFilter = `n.nspname = $1 AND c.relname = $2`
const postgresKind = `CASE c.relkind
  WHEN 'p' THEN 'partitionedTable' WHEN 'f' THEN 'foreignTable'
  WHEN 'v' THEN 'view' WHEN 'm' THEN 'materializedView' ELSE 'table' END`
const postgresSummary = `SELECT n.nspname, c.relname, ` + postgresKind + `,
  coalesce(pg_catalog.obj_description(c.oid, 'pg_class'), '')`

var postgresCatalog = catalog{
	list: postgresSummary + postgresRelations + `
AND CASE WHEN $1 = '' THEN n.nspname = ANY(pg_catalog.current_schemas(false)) ELSE n.nspname = $1 END
ORDER BY n.nspname, c.relname`,
	lookup: postgresSummary + `,
  CASE WHEN c.relkind IN ('v', 'm') THEN pg_catalog.pg_get_viewdef(c.oid, true) END, NULL,
  CASE WHEN c.relkind = 'r' THEN EXISTS (
    SELECT 1 FROM pg_catalog.pg_inherits AS i
    JOIN pg_catalog.pg_class AS child ON child.oid = i.inhrelid
    WHERE i.inhparent = c.oid AND NOT child.relispartition
  ) END ` + postgresRelations + `
AND c.relname = $2 AND CASE WHEN $1 = '' THEN pg_catalog.pg_table_is_visible(c.oid) ELSE n.nspname = $1 END`,
	columns: `SELECT a.attname, a.attnum, pg_catalog.format_type(a.atttypid, a.atttypmod),
  CASE WHEN tn.nspname = 'pg_catalog' THEN t.typname ELSE '' END,
  NOT a.attnotnull, CASE WHEN a.attgenerated = '' THEN pg_catalog.pg_get_expr(d.adbin, d.adrelid) END,
  a.attidentity <> '' OR (a.attgenerated = '' AND coalesce(pg_catalog.pg_get_expr(d.adbin, d.adrelid) LIKE 'nextval(%', false)),
  a.attgenerated <> '', CASE WHEN a.attgenerated <> '' THEN pg_catalog.pg_get_expr(d.adbin, d.adrelid) END,
  CASE WHEN a.attgenerated <> '' THEN a.attgenerated = 's' END,
  CASE WHEN tn.nspname = 'pg_catalog' THEN '' ELSE tn.nspname END,
  information_schema._pg_char_max_length(a.atttypid, a.atttypmod),
  CASE WHEN information_schema._pg_char_max_length(a.atttypid, a.atttypmod) IS NOT NULL THEN 'characters' ELSE '' END,
  information_schema._pg_char_octet_length(a.atttypid, a.atttypmod),
  CASE WHEN t.typname = 'numeric' THEN information_schema._pg_numeric_precision(a.atttypid, a.atttypmod) END,
  CASE WHEN t.typname = 'numeric' THEN information_schema._pg_numeric_scale(a.atttypid, a.atttypmod) END,
  information_schema._pg_datetime_precision(a.atttypid, a.atttypmod),
  CASE WHEN t.typcategory = 'S' THEN pg_catalog.current_setting('server_encoding') ELSE '' END,
  coalesce(co.collname, ''), coalesce(cn.nspname, ''), coalesce(pg_catalog.col_description(c.oid, a.attnum), '') ` + postgresTable + `
JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.oid
JOIN pg_catalog.pg_type AS t ON t.oid = a.atttypid
JOIN pg_catalog.pg_namespace AS tn ON tn.oid = t.typnamespace
LEFT JOIN pg_catalog.pg_attrdef AS d ON d.adrelid = c.oid AND d.adnum = a.attnum
LEFT JOIN pg_catalog.pg_collation AS co ON co.oid = a.attcollation
LEFT JOIN pg_catalog.pg_namespace AS cn ON cn.oid = co.collnamespace
WHERE ` + postgresTableFilter + ` AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`,
	keys: `SELECT CASE k.contype WHEN 'p' THEN 'primaryKey' ELSE 'unique' END,
  k.conname, a.attname, k.condeferrable, k.condeferred, k.convalidated ` + postgresTable + `
JOIN pg_catalog.pg_constraint AS k ON k.conrelid = c.oid
CROSS JOIN LATERAL unnest(k.conkey) WITH ORDINALITY AS keys(attnum, position)
JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.oid AND a.attnum = keys.attnum
WHERE ` + postgresTableFilter + ` AND k.contype IN ('p', 'u')
ORDER BY k.conname, keys.position`,
	indexes: `SELECT ic.relname, i.indisunique, i.indisvalid AND i.indisready, am.amname,
  i.indpred IS NOT NULL, coalesce(pg_catalog.pg_get_expr(i.indpred, i.indrelid), ''),
  coalesce(a.attname, ''),
  CASE WHEN a.attname IS NULL THEN pg_catalog.pg_get_indexdef(i.indexrelid, keys.position::integer, true) ELSE '' END,
  CASE WHEN am.amname = 'btree' AND keys.position <= i.indnkeyatts
    THEN CASE WHEN (i.indoption[keys.position::integer - 1] & 1) = 1 THEN 'desc' ELSE 'asc' END ELSE '' END,
  CASE WHEN am.amname = 'btree' AND keys.position <= i.indnkeyatts
    THEN CASE WHEN (i.indoption[keys.position::integer - 1] & 2) = 2 THEN 'first' ELSE 'last' END ELSE '' END,
  CASE WHEN a.attname IS NOT NULL AND keys.position <= i.indnkeyatts
    THEN i.indcollation[keys.position::integer - 1] = a.attcollation AND coalesce(opc.opcdefault AND
      (opc.opcintype = a.atttypid OR (a.atttypid = 'pg_catalog.varchar'::regtype AND opc.opcintype = 'pg_catalog.text'::regtype)), false) END,
  keys.position > i.indnkeyatts,
  CASE k.contype WHEN 'p' THEN 'primaryKey' WHEN 'u' THEN 'unique' ELSE '' END, coalesce(k.conname, '') ` + postgresTable + `
JOIN pg_catalog.pg_index AS i ON i.indrelid = c.oid
JOIN pg_catalog.pg_class AS ic ON ic.oid = i.indexrelid
JOIN pg_catalog.pg_am AS am ON am.oid = ic.relam
CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS keys(attnum, position)
LEFT JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.oid AND a.attnum = keys.attnum
LEFT JOIN pg_catalog.pg_opclass AS opc ON opc.oid = i.indclass[keys.position::integer - 1]
LEFT JOIN pg_catalog.pg_constraint AS k ON k.conindid = i.indexrelid AND k.conrelid = c.oid AND k.contype IN ('p', 'u')
WHERE ` + postgresTableFilter + ` ORDER BY ic.relname, keys.position`,
	foreignKeys: `SELECT k.conname, a.attname, rn.nspname, rc.relname, ra.attname,
  k.confupdtype::text, k.confdeltype::text, k.condeferrable, k.condeferred ` + postgresTable + `
JOIN pg_catalog.pg_constraint AS k ON k.conrelid = c.oid AND k.contype = 'f'
JOIN pg_catalog.pg_class AS rc ON rc.oid = k.confrelid
JOIN pg_catalog.pg_namespace AS rn ON rn.oid = rc.relnamespace
CROSS JOIN LATERAL unnest(k.conkey, k.confkey) WITH ORDINALITY AS keys(attnum, refnum, position)
JOIN pg_catalog.pg_attribute AS a ON a.attrelid = c.oid AND a.attnum = keys.attnum
JOIN pg_catalog.pg_attribute AS ra ON ra.attrelid = rc.oid AND ra.attnum = keys.refnum
WHERE ` + postgresTableFilter + ` ORDER BY k.conname, keys.position`,
	checks: `SELECT k.conname, pg_catalog.pg_get_expr(k.conbin, k.conrelid) ` + postgresTable + `
JOIN pg_catalog.pg_constraint AS k ON k.conrelid = c.oid AND k.contype = 'c'
WHERE ` + postgresTableFilter + ` ORDER BY k.conname`,
}
