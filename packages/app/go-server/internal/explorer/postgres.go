package explorer

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5"
)

type postgresCatalog struct {
	metadataSchema string
}

func loadPostgresCatalog(ctx context.Context, tx *sql.Tx) (*postgresCatalog, error) {
	catalog := &postgresCatalog{}
	err := tx.QueryRowContext(ctx, `SELECT n.nspname FROM pg_catalog.pg_class AS c
		JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
		WHERE n.nspname = pg_catalog.current_schema() AND c.relname = $1 AND c.relkind IN ('r', 'p')
		AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'`, metadataTable).Scan(&catalog.metadataSchema)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return catalog, err
}

func (c *postgresCatalog) metadataQuery() string {
	if c.metadataSchema == "" {
		return ""
	}
	return `SELECT name, document FROM ` + pgx.Identifier{c.metadataSchema, metadataTable}.Sanitize() + ` ORDER BY name`
}

func (c *postgresCatalog) visibleSchema(ctx context.Context, tx *sql.Tx, table string) (string, error) {
	var schema string
	err := tx.QueryRowContext(ctx, `SELECT n.nspname FROM pg_catalog.pg_class AS c
		JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND c.relkind IN ('r', 'p', 'f', 'v', 'm')
		AND n.nspname = ANY(pg_catalog.current_schemas(false))
		AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
		AND pg_catalog.pg_table_is_visible(c.oid)`, table).Scan(&schema)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return schema, err
}

