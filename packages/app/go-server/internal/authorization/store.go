package authorization

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

// Permissions holds the permission sets resolved for a single request. Create
// a new value on each request so assignments and account status are re-read.
type Permissions struct {
	service      *Service
	principal    Principal
	sets         []string
	subjects     string
	grants       []resolvedGrant
	unrestricted bool
	credential   *CredentialScope
}

type resolvedGrant struct {
	check  Check
	policy json.RawMessage
	set    string
}

func (s *Service) Resolve(ctx context.Context, principal Principal) (*Permissions, error) {
	return s.resolve(ctx, principal, nil)
}

// ResolveCredential loads the holder's grants for an already verified
// credential. The supplied scope can only narrow the holder's access.
func (s *Service) ResolveCredential(ctx context.Context, principal Principal, scope CredentialScope) (*Permissions, error) {
	if scope.Allows == nil {
		return nil, unauthenticated()
	}
	return s.resolve(ctx, principal, &scope)
}

func (s *Service) resolve(ctx context.Context, principal Principal, credential *CredentialScope) (*Permissions, error) {
	if principal.Type != UserPrincipal || principal.ID == "" {
		return nil, unauthenticated()
	}
	return s.resolveAssignments(ctx, principal, credential, true)
}

// ResolveInspection resolves the configured assignments of a hypothetical subject.
// It must only be used by administrative inspection, never for authentication.
func (s *Service) ResolveInspection(ctx context.Context, subject Subject) (*Permissions, error) {
	return s.resolveAssignments(ctx, Principal{Type: subject.Type, ID: subject.ID}, nil, false)
}

func (s *Service) resolveAssignments(ctx context.Context, principal Principal, credential *CredentialScope, authenticate bool) (*Permissions, error) {
	if s.db == nil {
		return nil, errors.New("authorization database is unavailable")
	}
	subjects, err := s.resolveSubjects(ctx, principal)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: !database.IsOracle(s.db)})
	if err != nil {
		return nil, fmt.Errorf("read authorization assignments: %w", err)
	}
	defer tx.Rollback()
	if authenticate {
		var id, kind string
		kinds := `'person'`
		if credential != nil {
			kinds += `, 'service'`
		}
		err = tx.QueryRowContext(ctx, `SELECT "id", "kind" FROM "user"
			WHERE "id" = ? AND "disabled_at" IS NULL AND "deleted_at" IS NULL
			AND "kind" IN (`+kinds+`)`, principal.ID).Scan(&id, &kind)
		if errors.Is(err, sql.ErrNoRows) || err == nil && id != principal.ID {
			return nil, unauthenticated()
		}
		if err != nil {
			return nil, fmt.Errorf("read authorization principal: %w", err)
		}
		if credential != nil && kind == "service" {
			credential.Personless = true
		}
	}
	grantsColumn := `CAST(s."grants" AS text)`
	setJoin := `s."key" = a."permission_set_key"`
	if database.IsMySQL(s.db) {
		grantsColumn = `CAST(s."grants" AS CHAR)`
		setJoin += ` AND CAST(s."key" AS BINARY) = CAST(a."permission_set_key" AS BINARY)`
	} else if database.IsOracle(s.db) {
		grantsColumn = `s."grants"`
	}
	rows, err := tx.QueryContext(ctx, subjectCTE(s.db)+`SELECT a."permission_set_key", `+grantsColumn+`,
		MAX(CASE WHEN a."subject_type" = 'user' THEN 1 ELSE 0 END)
		FROM "authorization_permission_set_assignments" a
		`+subjectJoin(s.db)+`
		LEFT JOIN "authorization_permission_sets" s ON `+setJoin+`
		GROUP BY a."permission_set_key", `+grantsColumn+` ORDER BY a."permission_set_key"`, subjects)
	if err != nil {
		return nil, fmt.Errorf("read authorization permission sets: %w", err)
	}
	defer rows.Close()
	p := &Permissions{service: s, principal: principal, subjects: subjects, credential: credential}
	for rows.Next() {
		var key string
		var raw sql.NullString
		var direct bool
		if err := rows.Scan(&key, &raw, &direct); err != nil {
			return nil, fmt.Errorf("read authorization permission set: %w", err)
		}
		if !raw.Valid {
			return nil, fmt.Errorf("unknown permission set %q", key)
		}
		// Only direct assignments can confer the host's protected root set.
		if key == s.rootSet && !direct {
			continue
		}
		grants, err := decodeArray[Grant](raw.String)
		if err != nil {
			return nil, fmt.Errorf("read grants for permission set %q: %w", key, err)
		}
		p.sets = append(p.sets, key)
		p.unrestricted = p.unrestricted || key == s.rootSet
		for _, grant := range grants {
			for _, action := range grant.Actions {
				check := Check{Resource: grant.Resource, Action: action.Action}
				if validCheck(check) {
					p.grants = append(p.grants, resolvedGrant{check: check, policy: action.Policy, set: key})
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read authorization permission sets: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("finish reading authorization permission sets: %w", err)
	}
	return p, nil
}

func subjectJoin(db *sql.DB) string {
	join := `JOIN subjects ON subjects.type = a."subject_type" AND subjects.id = a."subject_id"`
	if database.IsMySQL(db) {
		join += ` AND CAST(subjects.type AS BINARY) = CAST(a."subject_type" AS BINARY)
			AND CAST(subjects.id AS BINARY) = CAST(a."subject_id" AS BINARY)`
	}
	return join
}

func subjectCTE(db *sql.DB) string {
	if database.IsOracle(db) {
		return `WITH subjects AS (
			SELECT type, id FROM JSON_TABLE(?, '$[*]' COLUMNS (
				type VARCHAR2(255) PATH '$.type', id VARCHAR2(255) PATH '$.id'
			))
		) `
	}
	if database.IsMySQL(db) {
		return `WITH subjects AS (
			SELECT type, id FROM JSON_TABLE(?, '$[*]' COLUMNS (
				type VARCHAR(255) PATH '$.type', id VARCHAR(255) PATH '$.id'
			)) AS entries
		) `
	}
	if database.IsPostgres(db) {
		return `WITH subjects AS (
			SELECT value->>'type' AS type, value->>'id' AS id FROM jsonb_array_elements(CAST(? AS jsonb))
		) `
	}
	return `WITH subjects AS (
		SELECT json_extract(value, '$.type') AS type, json_extract(value, '$.id') AS id FROM json_each(?)
	) `
}

func (s *Service) resolveSubjects(ctx context.Context, principal Principal) (string, error) {
	subjects, err := s.SubjectsFor(ctx, principal)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(subjects)
	return string(encoded), err
}

func (s *Service) subjectsForUser(ctx context.Context, principal Principal) ([]Subject, error) {
	s.mu.RLock()
	sources := maps.Clone(s.subjectSources)
	s.mu.RUnlock()
	subjects := []Subject{{Type: principal.Type, ID: principal.ID}}
	if principal.Type == UserPrincipal {
		subjects = append(subjects, Subject{Type: "authenticated", ID: "*"})
	}
	for _, kind := range slices.Sorted(maps.Keys(sources)) {
		ids, err := sources[kind](ctx, principal)
		if err != nil {
			return nil, fmt.Errorf("resolve authorization subjects of type %q: %w", kind, err)
		}
		seen := make(map[string]bool, len(ids))
		for _, id := range ids {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			subjects = append(subjects, Subject{Type: kind, ID: id})
		}
	}
	return subjects, nil
}

func decodeArray[T any](value string) ([]T, error) {
	raw := bytes.TrimSpace([]byte(value))
	// Knex's SQLite JSON writes may wrap an already serialized JSON array.
	if len(raw) > 0 && raw[0] == '"' {
		var decoded string
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return nil, err
		}
		raw = bytes.TrimSpace([]byte(decoded))
	}
	if len(raw) == 0 || raw[0] != '[' {
		return nil, errors.New("expected a JSON array")
	}
	var items []T
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func unauthenticated() error {
	return apierror.New(apierror.Options{Status: apierror.Unauthenticated, Message: "Authentication required"})
}
