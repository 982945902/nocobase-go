package demomode

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/permissionsets"
)

// AccountCall exposes the demo account queries and session issuance needed by the account routes.
// The dispatcher supplies the verified operation, current browser user, path parameters and issuer response writer.
func (s *Service) AccountCall(r *http.Request, root, current, op, method string, payload json.RawMessage, w http.ResponseWriter) (any, error) {
	switch op {
	case "list", "signIn", "signInDefault":
	default:
		return nil, invalidAccountCall()
	}

	ctx := r.Context()
	switch method {
	case "accounts.getSession":
		if op != "signIn" {
			if current == "" {
				return nil, nil
			}
			return map[string]any{"user": map[string]string{"id": current}}, nil
		}
	case "accounts.eligibleUsers":
		return s.eligibleUsers(ctx)
	case "accounts.accounts":
		if op != "signInDefault" {
			if !s.accountsEnabled() {
				return []accountLabel{}, nil
			}
			return s.accountLabels(ctx)
		}
	case "accounts.permissionSets":
		return s.accountPermissionSets(ctx, root)
	case "accounts.listAssignments":
		return s.accountAssignments(ctx, root)
	case "accounts.issue":
		if r.Method == http.MethodPost && op != "list" {
			return s.issueAccountSession(w, r, root, current, op, payload)
		}
	}
	return nil, invalidAccountCall()
}

func invalidAccountCall() error {
	return demoError(apierror.InvalidArgument, "DEMO_ACCOUNT_CALL_INVALID", "Invalid demo account operation.")
}

func (s *Service) issueAccountSession(w http.ResponseWriter, r *http.Request, root, current, op string, payload json.RawMessage) (bool, error) {
	var requested accountTarget
	if err := json.Unmarshal(payload, &requested); err != nil || requested.ID == "" {
		return false, invalidAccountCall()
	}

	var target accountTarget
	if op == "signInDefault" {
		var err error
		target, err = s.defaultAccount(r.Context(), root, current)
		if err != nil || target != requested {
			return false, err
		}
	} else {
		username := r.PathValue("username")
		if username == "" || username != requested.Username {
			return false, invalidAccountCall()
		}
		if !s.accountsEnabled() {
			return false, accountNotFound(username)
		}
		query := `SELECT u."id", ` + accountLogin + ` FROM "user" u WHERE ` + eligibleAccountUser + ` AND ` + accountLogin + `=?` + accountOrder
		err := s.db.QueryRowContext(r.Context(), s.firstRow(query), username).Scan(&target.ID, &target.Username)
		if err == sql.ErrNoRows {
			return false, accountNotFound(username)
		}
		if err != nil {
			return false, err
		}
		if target != requested {
			return false, accountNotFound(username)
		}
	}
	if w == nil || s.IssueVisitorSession == nil {
		return false, fmt.Errorf("demo account session issuer is unavailable")
	}
	return s.IssueVisitorSession(w, r, target.ID)
}

type accountSetProtection struct {
	Hidden       bool `json:"hidden,omitempty"`
	Unrestricted bool `json:"unrestricted,omitempty"`
}

type accountPermissionSet struct {
	Key        string               `json:"key"`
	Title      json.RawMessage      `json:"title,omitempty"`
	Protection accountSetProtection `json:"protection"`
}

const eligibleAccountAssignment = `a."subject_type"='user' AND a."subject_id"=u."id" AND ` + eligibleAccountUser

func (s *Service) accountPermissionSets(ctx context.Context, root string) ([]accountPermissionSet, error) {
	sets := []accountPermissionSet{}
	if !s.accountsEnabled() || root == "" {
		return sets, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT p."key", p."title",
		p."key" LIKE 'system-key-%' AND NOT EXISTS (SELECT 1 FROM "api_key_prefix_exemptions" e WHERE e."permission_set_key"=p."key")
		FROM "authorization_permission_sets" p WHERE EXISTS (
			SELECT 1 FROM "authorization_permission_set_assignments" a JOIN "user" u ON `+eligibleAccountAssignment+`
			WHERE a."permission_set_key"=p."key"
		) ORDER BY p."key"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var set accountPermissionSet
		var title sql.NullString
		var hidden bool
		if err := rows.Scan(&set.Key, &title, &hidden); err != nil {
			return nil, err
		}
		set.Title = permissionsets.DecodeTitle(title)
		set.Protection.Unrestricted = set.Key == root
		set.Protection.Hidden = hidden && !set.Protection.Unrestricted
		sets = append(sets, set)
	}
	return sets, rows.Err()
}

type accountAssignment struct {
	Subject       authorization.Subject `json:"subject"`
	PermissionSet string                `json:"permissionSet"`
}

func (s *Service) accountAssignments(ctx context.Context, root string) ([]accountAssignment, error) {
	assignments := []accountAssignment{}
	if !s.accountsEnabled() || root == "" {
		return assignments, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT a."subject_type", a."subject_id", a."permission_set_key"
		FROM "authorization_permission_set_assignments" a JOIN "user" u ON `+eligibleAccountAssignment+` ORDER BY a."id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var assignment accountAssignment
		if err := rows.Scan(&assignment.Subject.Type, &assignment.Subject.ID, &assignment.PermissionSet); err != nil {
			return nil, err
		}
		assignments = append(assignments, assignment)
	}
	return assignments, rows.Err()
}
