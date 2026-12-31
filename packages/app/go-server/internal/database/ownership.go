package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

func ValidatePostgresOwnership(connections map[string]map[string]any, selected []string, exclusive bool) error {
	owners := make(map[postgresTarget]string)
	external := make(map[postgresTarget]string)
	names := make([]string, 0, len(connections))
	for name := range connections {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		definition := connections[name]
		if !IsPostgresDefinition(definition) {
			continue
		}
		target := ownershipTarget(definition)
		if definition["schemaManagement"] == "external" {
			external[target] = name
			continue
		}
		if other, exists := owners[target]; exists {
			return fmt.Errorf("managed database connections %q and %q target the same PostgreSQL database and schema", other, name)
		}
		owners[target] = name
	}
	if exclusive {
		for _, name := range selected {
			definition := connections[name]
			if !IsPostgresDefinition(definition) || definition["schemaManagement"] == "external" {
				continue
			}
			if alias, exists := external[ownershipTarget(definition)]; exists {
				return fmt.Errorf("database connection %q shares its PostgreSQL database and schema with external connection %q", name, alias)
			}
		}
	}
	return nil
}

func IsPostgresDefinition(definition map[string]any) bool {
	dialect, _ := definition["dialect"].(string)
	return strings.EqualFold(strings.TrimSpace(dialect), "postgres")
}

type postgresTarget struct {
	host, port, database, schema string
}

func ownershipTarget(definition map[string]any) postgresTarget {
	host, _ := definition["host"].(string)
	if strings.HasPrefix(host, "/") {
		host = filepath.Clean(host)
		if resolved, err := filepath.EvalSymlinks(host); err == nil {
			host = resolved
		}
	} else {
		host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
		if host == "" || host == "localhost" {
			host = "127.0.0.1"
		}
		if address, err := netip.ParseAddr(host); err == nil {
			host = address.Unmap().String()
		}
	}
	port := "5432"
	if definition["port"] != nil {
		port = fmt.Sprint(definition["port"])
	}
	database, _ := definition["database"].(string)
	if database == "" {
		database = "app"
	}
	schema, _ := ConfiguredSchema(definition)
	return postgresTarget{host: host, port: port, database: database, schema: schema}
}

func ConfiguredSchema(definition map[string]any) (string, bool) {
	switch schema := definition["schema"].(type) {
	case nil:
		return "public", true
	case string:
		return schema, schema != ""
	case []any:
		if len(schema) != 0 {
			first, _ := schema[0].(string)
			return first, len(schema) == 1 && first != ""
		}
	}
	return "", false
}

func OwnedPostgresSchema(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	var schema sql.NullString
	var searchPath string
	if err := db.QueryRowContext(ctx, `SELECT pg_catalog.current_schema(), pg_catalog.current_setting('search_path')`).Scan(&schema, &searchPath); err != nil {
		return "", err
	}
	if !schema.Valid || strings.HasPrefix(schema.String, "pg_") || schema.String == "information_schema" {
		return "", errors.New("database command requires a current user schema")
	}
	if searchPath != (pgx.Identifier{schema.String}).Sanitize() {
		return "", errors.New("database command requires one configured PostgreSQL schema with no search-path fallback")
	}
	return schema.String, nil
}
