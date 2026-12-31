package main

import (
	"context"
	"database/sql"
	"fmt"

	"nocobase.local/server/internal/stockdb/snapshot"
)

// Reject catalog features outside the Default template's schema format. A new
// feature in the official schema must be supported explicitly before extraction.
const unsupportedSQL = `SELECT EXISTS (
	SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	WHERE n.nspname = 'public' AND (
		c.relkind NOT IN ('r', 'i', 'S') OR c.relpersistence <> 'p' OR c.reloptions IS NOT NULL
		OR c.relrowsecurity OR (c.relkind = 'r' AND c.relreplident <> 'd') OR c.reltablespace <> 0)
	UNION ALL
	SELECT 1 FROM pg_type t
	WHERE t.typnamespace = 'public'::regnamespace AND NOT (
		EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = t.typrelid AND c.relkind = 'r')
		OR EXISTS (SELECT 1 FROM pg_type elem JOIN pg_class c ON c.oid = elem.typrelid
			WHERE elem.oid = t.typelem AND elem.typarray = t.oid AND c.relkind = 'r'))
	UNION ALL
	SELECT 1 FROM pg_proc WHERE pronamespace = 'public'::regnamespace
	UNION ALL
	SELECT 1 FROM pg_collation WHERE collnamespace = 'public'::regnamespace
	UNION ALL
	SELECT 1 FROM pg_inherits h JOIN pg_class c ON c.oid = h.inhrelid
	WHERE c.relnamespace = 'public'::regnamespace
	UNION ALL
	SELECT 1 FROM pg_trigger g JOIN pg_class c ON c.oid = g.tgrelid
	WHERE c.relnamespace = 'public'::regnamespace AND NOT g.tgisinternal
	UNION ALL
	SELECT 1 FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class
	WHERE c.relnamespace = 'public'::regnamespace
	UNION ALL
	SELECT 1 FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'
		AND a.attnum > 0 AND NOT a.attisdropped AND a.attidentity <> ''
	UNION ALL
	SELECT 1 FROM pg_constraint x WHERE x.connamespace = 'public'::regnamespace
		AND (x.contype NOT IN ('c', 'f', 'p', 'u', 'x') OR x.conparentid <> 0)
)`

// PostgreSQL deparses column types, expressions, indexes, and constraints from
// its own catalogs. All standalone sequences exist before defaults reference
// them. Unique keys and standalone indexes exist before foreign keys.
// pg_get_indexdef always schema-qualifies the indexed table, so remove its
// known declaration prefix and retain the server's complete index definition.
const objectsSQL = `WITH relations AS (
	SELECT c.*, quote_ident(c.relname) AS sql_name
	FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	WHERE n.nspname = 'public'
), objects AS (
	SELECT 1 AS phase, 'sequence' AS kind, c.relname AS name, ''::name AS table_name,
		format('CREATE SEQUENCE %s AS %s INCREMENT BY %s MINVALUE %s MAXVALUE %s START WITH %s CACHE %s %s',
			c.sql_name, format_type(s.seqtypid, NULL), s.seqincrement, s.seqmin, s.seqmax,
			s.seqstart, s.seqcache, CASE WHEN s.seqcycle THEN 'CYCLE' ELSE 'NO CYCLE' END) AS ddl
	FROM relations c JOIN pg_sequence s ON s.seqrelid = c.oid
	UNION ALL
	SELECT 2, 'table', c.relname, ''::name,
		format('CREATE TABLE %s (%s%s%s)', c.sql_name, chr(10),
			COALESCE(string_agg('  ' || format('%I %s%s%s%s', a.attname,
				format_type(a.atttypid, a.atttypmod),
				CASE WHEN a.attcollation <> t.typcollation THEN
					format(' COLLATE %I.%I', collns.nspname, coll.collname) ELSE '' END,
				CASE a.attgenerated WHEN 's' THEN
					' GENERATED ALWAYS AS (' || pg_get_expr(d.adbin, d.adrelid) || ') STORED'
					ELSE COALESCE(' DEFAULT ' || pg_get_expr(d.adbin, d.adrelid), '') END,
				CASE WHEN a.attnotnull THEN ' NOT NULL' ELSE '' END), ',' || chr(10) ORDER BY a.attnum)
				FILTER (WHERE a.attnum IS NOT NULL), ''), chr(10))
	FROM relations c
	LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
	LEFT JOIN pg_type t ON t.oid = a.atttypid
	LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
	LEFT JOIN pg_collation coll ON coll.oid = a.attcollation
	LEFT JOIN pg_namespace collns ON collns.oid = coll.collnamespace
	WHERE c.relkind = 'r'
	GROUP BY c.relname, c.sql_name
	UNION ALL
	SELECT 3, 'sequence ownership', s.relname, c.relname,
		format('ALTER SEQUENCE %s OWNED BY %s.%I', s.sql_name, c.sql_name, a.attname)
	FROM pg_depend d
	JOIN relations s ON s.oid = d.objid AND s.relkind = 'S'
	JOIN relations c ON c.oid = d.refobjid AND c.relkind = 'r'
	JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.refobjsubid
	WHERE d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass AND d.deptype = 'a'
	UNION ALL
	SELECT CASE WHEN x.contype = 'f' THEN 6 ELSE 4 END, 'constraint', x.conname, c.relname,
		format('ALTER TABLE %s ADD CONSTRAINT %I %s', c.sql_name, x.conname, pg_get_constraintdef(x.oid))
	FROM pg_constraint x JOIN relations c ON c.oid = x.conrelid
	UNION ALL
	SELECT 5, 'index', i.relname, c.relname,
		CASE WHEN starts_with(def.ddl, declaration.prefix || 'public.') THEN
			declaration.prefix || substr(def.ddl, length(declaration.prefix) + length('public.') + 1) END
	FROM pg_index x JOIN relations i ON i.oid = x.indexrelid JOIN relations c ON c.oid = x.indrelid
	CROSS JOIN LATERAL (SELECT format('CREATE %sINDEX %s ON ',
		CASE WHEN x.indisunique THEN 'UNIQUE ' ELSE '' END, i.sql_name) AS prefix) declaration
	CROSS JOIN LATERAL (SELECT pg_get_indexdef(i.oid) AS ddl) def
	WHERE NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = i.oid AND k.contype IN ('p', 'u', 'x'))
)
SELECT kind, name, table_name, ddl FROM objects ORDER BY phase, table_name COLLATE "C", name COLLATE "C"`

func extractSchema(ctx context.Context, tx *sql.Tx) ([]snapshot.Object, error) {
	var unsupported bool
	if err := tx.QueryRowContext(ctx, unsupportedSQL).Scan(&unsupported); err != nil {
		return nil, err
	}
	if unsupported {
		return nil, fmt.Errorf("reference public schema contains unsupported PostgreSQL objects")
	}
	return readRows(ctx, tx, objectsSQL, func(rows *sql.Rows) (snapshot.Object, error) {
		var object snapshot.Object
		err := rows.Scan(&object.Type, &object.Name, &object.Table, &object.SQL)
		return object, err
	})
}
