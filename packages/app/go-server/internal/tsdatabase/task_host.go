package tsdatabase

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/script"
)

const (
	salesMembers  = "authorizationExampleSalesMembers"
	salesOrders   = "authorizationExampleOrders"
	metadataTable = "__nocobase_collection_metadata"
)

type insertGrant struct {
	columns  string
	optional bool
}

// These grants apply only to the official sales seed. Column names come from
// the collection contract, and SQL identifiers are resolved in its own schema.
var salesInserts = map[string]insertGrant{
	"user":                                    {columns: "id username name email emailVerified createdAt updatedAt"},
	"account":                                 {columns: "id accountId providerId userId password createdAt updatedAt"},
	salesMembers:                              {columns: "id region"},
	"authorizationExampleCarriers":            {columns: "id title active"},
	"authorizationPermissionSets":             {columns: "id key title grants createdAt updatedAt"},
	"authorizationPermissionSetAssignments":   {columns: "id subjectType subjectId permissionSetKey createdAt updatedAt"},
	"authorizationDefaultAccessRules":         {"id key resourceType resourceId actions createdAt updatedAt", true},
	"authorizationSharingRules":               {"id key title resourceType resourceId actions reason createdAt updatedAt", true},
	"authorizationSharingRuleAssignments":     {columns: "id sharingRuleId subjectType subjectId createdAt"},
	"authorizationRestrictionRules":           {"id key title resourceType resourceId actions reason createdAt updatedAt", true},
	"authorizationRestrictionRuleAssignments": {columns: "id restrictionRuleId subjectType subjectId createdAt"},
	"authorizationExampleProjects":            {columns: "id title region ownerId confidential notes"},
	"authorizationExampleQuotes":              {columns: "id projectId preparedById preparedByName title notes amount status"},
	salesOrders:                               {columns: "id projectId quoteId title status deliveryReference"},
}

var physicalBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)

func physicalName(logical string) string {
	return strings.ToLower(physicalBoundary.ReplaceAllString(logical, `${1}_${2}`))
}

type taskHost struct {
	conn      migration.Conn
	schema    string
	mode      string
	down      migration.Action
	checked   bool
	matched   bool
	altered   bool
	hashed    bool
	finished  bool
	scriptErr *string
}

func liveAction(factory script.HostInstantiator, mode string, down migration.Action) migration.Action {
	return func(ctx context.Context, conn migration.Conn) error {
		host := taskHost{conn: conn, mode: mode, down: down}
		if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&host.schema); err != nil {
			return fmt.Errorf("resolve database task schema: %w", err)
		}
		instance, err := factory.InstantiateWithHost(ctx, host.call)
		if err != nil {
			return err
		}
		defer instance.Close()
		if _, err := instance.Invoke(script.Maintenance(ctx), liveTaskInput(mode)); err != nil {
			return err
		}
		if host.scriptErr != nil {
			return errors.New(*host.scriptErr)
		}
		if !host.finished || !host.checked || (down != nil && !host.altered) {
			return errors.New("incomplete plugin database task")
		}
		return nil
	}
}

func (h *taskHost) table(name string) string {
	return pgx.Identifier{h.schema, physicalName(name)}.Sanitize()
}

type hostRequest struct {
	Table  string `json:"table"`
	Column string `json:"column"`
	Where  *struct {
		Field    string          `json:"field"`
		Operator string          `json:"operator"`
		Value    json.RawMessage `json:"value"`
	} `json:"where"`
	Rows  []map[string]json.RawMessage `json:"rows"`
	Field string                       `json:"field"`
	Spec  struct {
		Type     string `json:"type"`
		Length   int    `json:"length"`
		Nullable *bool  `json:"nullable"`
	} `json:"spec"`
	Password string  `json:"password"`
	Error    *string `json:"error"`
}

func (h *taskHost) call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	var req hostRequest
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return nil, fmt.Errorf("invalid database task arguments: %w", err)
	}
	value, err := h.execute(ctx, method, req)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (h *taskHost) execute(ctx context.Context, method string, req hostRequest) (any, error) {
	denied := func() error { return fmt.Errorf("database task operation %q denied for %q", method, req.Table) }
	if h.finished {
		return nil, denied()
	}
	if method == "finish" {
		h.finished = true
		h.scriptErr = req.Error
		return nil, nil
	}
	if method == "first" {
		if h.checked || req.Column != "id" {
			return nil, denied()
		}
		switch {
		case h.mode == "seed" && req.Table == salesMembers && req.Where == nil:
			return h.first(ctx, req.Table, "SHARE ROW EXCLUSIVE", "")
		case h.mode == "down" && req.Table == salesOrders && req.Where != nil &&
			req.Where.Field == "deliveryReference" && req.Where.Operator == "is" && string(req.Where.Value) == "null":
			return h.first(ctx, req.Table, "ACCESS EXCLUSIVE", ` WHERE "delivery_reference" IS NULL`)
		}
		return nil, denied()
	}
	if !h.checked || h.matched {
		return nil, denied()
	}
	if h.mode == "down" {
		if method != "alter" || h.altered || req.Table != salesOrders || req.Field != "deliveryReference" ||
			req.Spec.Type != "string" || req.Spec.Length != 255 || req.Spec.Nullable == nil || *req.Spec.Nullable {
			return nil, denied()
		}
		if err := h.down(ctx, h.conn); err != nil {
			return nil, err
		}
		h.altered = true
		return nil, nil
	}
	if h.mode != "seed" {
		return nil, denied()
	}
	switch method {
	case "uuid":
		id, err := uuid.NewRandom()
		return id.String(), err
	case "hashPassword":
		if h.hashed || req.Password == "" || len(req.Password) > 128 {
			return nil, denied()
		}
		h.hashed = true
		return authentication.HashPassword(req.Password)
	case "exists":
		if !salesInserts[req.Table].optional {
			return nil, denied()
		}
		return h.exists(ctx, req.Table)
	case "insert":
		grant, ok := salesInserts[req.Table]
		if !ok {
			return nil, denied()
		}
		return nil, h.insert(ctx, req.Table, strings.Fields(grant.columns), req.Rows)
	default:
		return nil, denied()
	}
}

func (h *taskHost) first(ctx context.Context, name, lock, predicate string) (any, error) {
	table := h.table(name)
	if _, err := h.conn.ExecContext(ctx, `LOCK TABLE `+table+` IN `+lock+` MODE`); err != nil {
		return nil, fmt.Errorf("lock %s: %w", name, err)
	}
	var id string
	err := h.conn.QueryRowContext(ctx, `SELECT "id" FROM `+table+predicate+` LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		h.checked = true
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check %s: %w", name, err)
	}
	// If the guard matched a row, the source task must return or refuse the action.
	h.checked = true
	h.matched = true
	return map[string]string{"id": id}, nil
}

func (h *taskHost) exists(ctx context.Context, name string) (any, error) {
	var installed, exists bool
	metadata := pgx.Identifier{h.schema, metadataTable}.Sanitize()
	if err := h.conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+metadata+` WHERE name = $1)`, name).Scan(&installed); err != nil {
		return nil, fmt.Errorf("probe collection %s: %w", name, err)
	}
	if installed {
		if err := h.conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+h.table(name)+`)`).Scan(&exists); err != nil {
			return nil, fmt.Errorf("probe table for %s: %w", name, err)
		}
	}
	return map[string]bool{"installed": installed, "exists": exists}, nil
}

func (h *taskHost) insert(ctx context.Context, table string, allowed []string, rows []map[string]json.RawMessage) error {
	if len(rows) == 0 {
		return errors.New("database seed requires at least one record")
	}
	fields := make([]string, 0, len(rows[0]))
	columns := make([]string, 0, len(rows[0]))
	for _, field := range allowed {
		if _, ok := rows[0][field]; ok {
			fields = append(fields, field)
			columns = append(columns, pgx.Identifier{physicalName(field)}.Sanitize())
		}
	}
	if len(fields) == 0 || len(fields) != len(rows[0]) || len(rows) > 65535/len(fields) {
		return fmt.Errorf("invalid insert fields or row count for %q", table)
	}
	values := make([]any, 0, len(rows)*len(fields))
	var sql strings.Builder
	fmt.Fprintf(&sql, "INSERT INTO %s (%s) VALUES ", h.table(table), strings.Join(columns, ", "))
	for i, row := range rows {
		if len(fields) != len(row) {
			return fmt.Errorf("inconsistent insert fields for %q", table)
		}
		if i > 0 {
			sql.WriteString(", ")
		}
		sql.WriteByte('(')
		for j, field := range fields {
			raw, ok := row[field]
			if !ok {
				return fmt.Errorf("inconsistent insert fields for %q", table)
			}
			value, err := seedValue(field, raw)
			if err != nil {
				return fmt.Errorf("invalid insert value for %s.%s: %w", table, field, err)
			}
			values = append(values, value)
			if j > 0 {
				sql.WriteString(", ")
			}
			fmt.Fprintf(&sql, "$%d", len(values))
		}
		sql.WriteByte(')')
	}
	if _, err := h.conn.ExecContext(ctx, sql.String(), values...); err != nil {
		return fmt.Errorf("insert seed records in %s: %w", table, err)
	}
	return nil
}

func seedValue(field string, input json.RawMessage) (any, error) {
	if field == "createdAt" || field == "updatedAt" {
		var date time.Time
		if err := json.Unmarshal(input, &date); err != nil {
			return nil, err
		}
		return date.In(time.Local), nil
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	switch value := value.(type) {
	case nil, string, bool:
		return value, nil
	case json.Number:
		return value.Int64()
	default:
		return nil, errors.New("expected a scalar")
	}
}
