// Package explorer serves read-only database and collection inspection routes.
package explorer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	sqlite "modernc.org/sqlite/lib"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/sqlmetadata"
)

type object = map[string]any

type service struct {
	manager *database.Manager
	cfg     config.Database
}

// Register installs the database explorer routes and their authorization action.
func Register(mux *http.ServeMux, manager *database.Manager, resolve func(*http.Request) (*authorization.Permissions, error), authz *authorization.Service, cfg config.Config) error {
	if mux == nil || resolve == nil || authz == nil {
		return errors.New("database explorer requires a router, authentication, and authorization")
	}
	access := authorization.ActionAccess("databaseExplorer", "read")
	if err := authz.Register(access, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
		return err
	}
	if err := authz.Register(authorization.PageAccess("settings.databaseExplorer"), authorization.ActionOptions{}); err != nil {
		return err
	}
	s := service{manager: manager, cfg: cfg.Database}
	if s.cfg.Name == "" {
		s.cfg.Name = "main"
	}
	if len(s.cfg.Connections) == 0 {
		s.cfg.Connections = map[string]map[string]any{s.cfg.Name: {
			"dialect": s.cfg.Dialect, "database": s.cfg.Database, "schemaManagement": s.cfg.SchemaManagement,
		}}
	}
	register := func(path string, endpoint func(*http.Request) (object, error)) {
		mux.HandleFunc("GET /api/databaseExplorer/connections"+path, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Cache-Control", "private, no-store")
			permissions, err := resolve(r)
			if err != nil {
				return err
			}
			if !permissions.Can(r.Context(), access) {
				return explorerError(apierror.PermissionDenied, "DATABASE_EXPLORER_FORBIDDEN", "Database Explorer access is required.")
			}
			if s.manager == nil || s.cfg.Name == "none" {
				return explorerError(apierror.Unavailable, "DATABASE_UNAVAILABLE", "This application is configured without a database.")
			}
			data, err := endpoint(r)
			if err != nil {
				return err
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			return json.NewEncoder(w).Encode(data)
		}))
	}
	register("", s.connections)
	register("/{connection}/collections", s.collections)
	register("/{connection}/collections/{collection}", s.detail(false))
	register("/{connection}/collections/{collection}/physicalSchema", s.detail(true))
	return nil
}

func (s service) connections(_ *http.Request) (object, error) {
	names := make([]string, 0, len(s.cfg.Connections))
	for name := range s.cfg.Connections {
		names = append(names, name)
	}
	slices.Sort(names)
	items := make([]object, 0, len(names))
	for _, name := range names {
		cfg := s.cfg.Connections[name]
		if cfg == nil {
			continue
		}
		item := object{"name": name, "isDefault": name == s.cfg.Name, "dialect": cfg["dialect"], "schemaManagement": "managed"}
		for _, key := range []string{"driver", "schemaManagement"} {
			if value, ok := cfg[key].(string); ok && value != "" {
				item[key] = value
			}
		}
		if options := publicNaming(cfg["naming"]); len(options) > 0 {
			item["naming"] = options
		}
		if tables := stringList(cfg["internalTables"]); tables != nil {
			item["internalTables"] = tables
		}
		switch cfg["dialect"] {
		case "sqlite":
		case "oracle":
			if value, ok := cfg["serviceName"].(string); ok && value != "" {
				item["databaseName"] = value
			}
		default:
			if value, ok := cfg["database"].(string); ok && value != "" {
				item["databaseName"] = value
			}
			if value, ok := cfg["schema"].(string); ok && value != "" {
				item["schemas"] = []string{value}
			} else if values := stringList(cfg["schema"]); len(values) > 0 {
				item["schemas"] = values
			}
		}
		items = append(items, item)
	}
	return object{"data": items, "meta": object{"total": len(items)}}, nil
}

func publicNaming(value any) object {
	cfg, _ := value.(map[string]any)
	result := object{}
	if underscored, ok := cfg["underscored"].(bool); ok {
		result["underscored"] = underscored
	}
	if prefix, ok := cfg["tablePrefix"].(string); ok && prefix != "" {
		result["tablePrefix"] = prefix
	}
	return result
}

func stringList(value any) []string {
	switch in := value.(type) {
	case []string:
		return in
	case []any:
		out := make([]string, 0, len(in))
		for _, entry := range in {
			text, ok := entry.(string)
			if !ok {
				return nil
			}
			out = append(out, text)
		}
		return out
	default:
		return nil
	}
}

func (s service) collections(r *http.Request) (object, error) {
	if err := validateRefresh(r); err != nil {
		return nil, err
	}
	pageSize := 20
	query := r.URL.Query()
	if query.Has("pageSize") {
		number := queryNumber(query.Get("pageSize"))
		switch {
		case math.IsNaN(number) || math.IsInf(number, 0):
			return nil, invalid("pageSize", "Invalid input: expected number", "invalid_type")
		case math.Trunc(number) != number:
			return nil, invalid("pageSize", "Invalid input: expected int, received number", "invalid_type")
		case number < 1:
			return nil, invalid("pageSize", "Too small: expected number to be >=1", "too_small")
		case number > 500:
			return nil, invalid("pageSize", "Too big: expected number to be <=500", "too_big")
		}
		pageSize = int(number)
	}
	token := query.Get("pageToken")
	if query.Has("pageToken") && token == "" {
		return nil, invalid("pageToken", "Too small: expected string to have >=1 characters", "too_small")
	}
	return s.inspect(r, func(ctx context.Context, tx *sql.Tx, index *namingIndex) (object, error) {
		return index.list(ctx, tx, pageSize, token)
	})
}

func (s service) detail(physicalOnly bool) func(*http.Request) (object, error) {
	return func(r *http.Request) (object, error) {
		name := r.PathValue("collection")
		if strings.TrimSpace(name) != name || name == "" {
			return nil, invalid("collection", "A Collection name has no surrounding whitespace.", "custom")
		}
		if err := validateRefresh(r); err != nil {
			return nil, err
		}
		return s.inspect(r, func(ctx context.Context, tx *sql.Tx, index *namingIndex) (object, error) {
			identity, err := index.find(ctx, tx, name)
			if err != nil {
				return nil, err
			}
			if identity == nil {
				return nil, explorerError(apierror.NotFoundStatus, "COLLECTION_NOT_FOUND", fmt.Sprintf("Collection %q does not exist on connection %q.", name, r.PathValue("connection")))
			}
			artifact := object{"formatVersion": 1, "name": name}
			var schema *physicalSchema
			if index.dialect != "sqlite" {
				native, err := sqlmetadata.Inspect(ctx, tx, index.dialect, identity.schema, identity.table)
				if err != nil {
					return nil, err
				}
				if physicalOnly {
					artifact["physical"] = native
					return object{"data": object{"schema": artifact}}, nil
				}
				schema = logicalNativeSchema(&native)
			} else {
				schema, err = inspectSchema(ctx, tx, identity.table)
				if err != nil {
					return nil, err
				}
				if physicalOnly {
					artifact["physical"] = schema
					return object{"data": object{"schema": artifact}}, nil
				}
			}
			definition, warnings, err := resolveCollection(index, identity, schema)
			if err != nil {
				return nil, err
			}
			artifact["collection"], artifact["warnings"] = definition, warnings
			return object{"data": object{"collection": artifact, "metadata": identity.raw}}, nil
		})
	}
}

func (s service) inspect(r *http.Request, inspection func(context.Context, *sql.Tx, *namingIndex) (object, error)) (object, error) {
	name := r.PathValue("connection")
	cfg := s.cfg.Connections[name]
	if cfg == nil {
		return nil, explorerError(apierror.NotFoundStatus, "CONNECTION_NOT_FOUND", fmt.Sprintf("Connection %q is not configured.", name))
	}
	dialect, err := s.manager.Dialect(name)
	if err != nil || (dialect != "sqlite" && dialect != "postgres" && dialect != "mysql" && dialect != "mariadb") {
		return nil, explorerError(apierror.Unavailable, "CONNECTION_UNAVAILABLE", fmt.Sprintf("Connection %q cannot be opened by this application.", name))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	result, err := s.inspectConnection(ctx, name, dialect, cfg, inspection)
	if err == nil {
		return result, nil
	}
	var apiErr *apierror.Error
	var issues resolutionIssues
	var dbErr interface{ Code() int }
	var pgErr interface{ SQLState() string }
	var mysqlErr *mysql.MySQLError
	switch {
	case errors.As(err, &apiErr):
		return nil, apiErr
	case errors.As(err, &issues):
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "databaseExplorer", Reason: "COLLECTION_UNRESOLVABLE", Message: fmt.Sprintf("A Collection on connection %q cannot be resolved (%s).", name, strings.Join(issues, ", ")), Metadata: object{"issues": []string(issues)}})
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, explorerError(apierror.DeadlineExceeded, "INSPECTION_TIMEOUT", fmt.Sprintf("Connection %q did not answer within 30 seconds.", name))
	case errors.As(err, &dbErr) && (dbErr.Code() == sqlite.SQLITE_AUTH || dbErr.Code() == sqlite.SQLITE_PERM),
		errors.As(err, &pgErr) && pgErr.SQLState() == "42501",
		errors.As(err, &mysqlErr) && (mysqlErr.Number == 1142 || mysqlErr.Number == 1143):
		return nil, explorerError(apierror.Unavailable, "SCHEMA_READ_DENIED", "The database account may not read this schema.")
	default:
		return nil, explorerError(apierror.Unavailable, "CONNECTION_UNREACHABLE", fmt.Sprintf("Connection %q could not be read.", name))
	}
}

func (s service) inspectConnection(ctx context.Context, name, dialect string, cfg object, inspection func(context.Context, *sql.Tx, *namingIndex) (object, error)) (object, error) {
	db, err := s.manager.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	options := sql.TxOptions{ReadOnly: true}
	if dialect != "sqlite" {
		options.Isolation = sql.LevelRepeatableRead
	}
	tx, err := db.BeginTx(ctx, &options)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	index, err := loadNaming(ctx, tx, cfg, dialect)
	if err != nil {
		return nil, err
	}
	result, err := inspection(ctx, tx, index)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

var (
	decimalQueryNumber = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)
	basedQueryNumber   = regexp.MustCompile(`^0([xX][0-9a-fA-F]+|[oO][0-7]+|[bB][01]+)$`)
)

func queryNumber(raw string) float64 {
	value := strings.TrimSpace(raw)
	switch {
	case value == "":
		return 0
	case decimalQueryNumber.MatchString(value):
		number, _ := strconv.ParseFloat(value, 64)
		return number
	case basedQueryNumber.MatchString(value):
		number, _ := strconv.ParseUint(value, 0, 64)
		return float64(number)
	default:
		return math.NaN()
	}
}

func validateRefresh(r *http.Request) error {
	query := r.URL.Query()
	if value := query.Get("refresh"); query.Has("refresh") && value != "true" && value != "false" {
		return invalid("refresh", `Invalid option: expected one of "true"|"false"`, "invalid_value")
	}
	return nil
}

func invalid(field, message, reason string) error {
	return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{field}, Message: message, Code: reason}})
}

func explorerError(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "databaseExplorer", Message: message})
}
