package authorization

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"nocobase.local/server/internal/database"
)

type EffectiveAssignment struct {
	ID            string          `json:"id"`
	PermissionSet string          `json:"permissionSet"`
	Subject       Subject         `json:"subject"`
	Title         json.RawMessage `json:"-"`
}

func (p *Permissions) EffectiveAssignments(ctx context.Context) ([]EffectiveAssignment, error) {
	db := p.service.db
	filter := subjectJoin(db)
	if database.IsPostgres(db) {
		filter = `WHERE (a."subject_type", a."subject_id") IN (SELECT type, id FROM subjects)`
	}
	rows, err := db.QueryContext(ctx, subjectCTE(db)+`SELECT a."id", a."permission_set_key",
		(SELECT s."title" FROM "authorization_permission_sets" s WHERE s."key" = a."permission_set_key"), a."subject_type", a."subject_id"
		FROM "authorization_permission_set_assignments" a `+filter, p.subjects)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []EffectiveAssignment{}
	for rows.Next() {
		var entry EffectiveAssignment
		var title sql.NullString
		if err := rows.Scan(&entry.ID, &entry.PermissionSet, &title, &entry.Subject.Type, &entry.Subject.ID); err != nil {
			return nil, err
		}
		if !slices.Contains(p.sets, entry.PermissionSet) || entry.PermissionSet == p.service.rootSet && entry.Subject.Type != UserPrincipal {
			continue
		}
		if title.Valid {
			if json.Valid([]byte(title.String)) {
				entry.Title = json.RawMessage(title.String)
			} else {
				entry.Title, _ = json.Marshal(title.String)
			}
		}
		result = append(result, entry)
	}
	return result, rows.Err()
}
