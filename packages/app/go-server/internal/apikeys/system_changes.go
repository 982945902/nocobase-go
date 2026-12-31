package apikeys

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"nocobase.local/server/internal/database"
)

type systemUpdate struct {
	Name        *string         `json:"name"`
	Description json.RawMessage `json:"description"`
	OwnerID     json.RawMessage `json:"ownerId"`
}

type systemPermissionsInput struct {
	Permissions *keyPermissions `json:"permissions"`
}

func (s *Service) changeSystem(w http.ResponseWriter, r *http.Request, who *actor, identity string) error {
	action := operation(r)
	switch r.Method {
	case http.MethodDelete:
		action = "delete"
	case http.MethodPatch:
		action = "update"
	}
	var update systemUpdate
	var input systemPermissionsInput
	switch action {
	case "update":
		if err := jsonBody(w, r, &update); err != nil {
			return err
		}
	case "permissions":
		if err := jsonBody(w, r, &input); err != nil {
			return err
		}
	}
	result, err := s.changeSystemKey(r.Context(), who, identity, action, update, input.Permissions)
	if err != nil {
		return err
	}
	if action == "delete" {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return writeData(w, http.StatusOK, result)
}

func (s *Service) changeSystemKey(ctx context.Context, who *actor, identity, action string, update systemUpdate, scope *keyPermissions) (any, error) {
	var idle int
	var rotationSnapshot *systemRow
	switch action {
	case "permissions":
		if scope == nil || scope.Grants == nil {
			return nil, bad("INVALID_KEY_PERMISSIONS", "Specify the system key's permissions.")
		}
		var err error
		scope, err = s.validateGrants(ctx, who, scope, true, false)
		if err != nil {
			return nil, err
		}
	case "rotate":
		rules, err := s.rules(ctx)
		if err != nil {
			return nil, err
		}
		idle = rules.IdleDays
		if who.credential != nil {
			row, err := loadSystem(ctx, s.db, identity, "")
			if err != nil {
				return nil, err
			}
			if legacyPermissions(row.permissions) || !row.permissions.Valid {
				return nil, exceedsScope()
			}
			if _, err = s.validateGrants(ctx, who, decodePermissions(row.permissions), true, true); err != nil {
				return nil, err
			}
			rotationSnapshot = &row
		}
	}
	now := time.Now()
	actorID := who.principal.ID
	var view systemView
	var secret string
	err := s.transact(ctx, func(tx *sql.Tx) error {
		lock := ""
		if database.IsMySQL(s.db) {
			lock = ` FOR UPDATE`
		} else if database.IsPostgres(s.db) {
			lock = ` FOR UPDATE OF s,k`
		} else if database.IsOracle(s.db) {
			lock = ` FOR UPDATE OF s."identity_id",k."id"`
		}
		row, err := loadSystem(ctx, tx, identity, lock)
		if err != nil {
			return err
		}
		if row.manager.Valid && action != "disable" && action != "delete" {
			return bad("SYSTEM_KEY_MANAGED", "Change a managed key through its manager.")
		}
		if rotationSnapshot != nil && row.permissions != rotationSnapshot.permissions {
			return exceedsScope()
		}
		set := systemSetPrefix + identity
		var details any
		switch action {
		case "delete":
			for _, statement := range []struct {
				sql  string
				args []any
			}{
				{`DELETE FROM "api_key_system_keys" WHERE "identity_id"=?`, []any{identity}},
				{`DELETE FROM "apikey" WHERE "reference_id"=? AND "config_id"='default'`, []any{identity}},
				{`DELETE FROM "authorization_permission_set_assignments" WHERE "subject_type"='user' AND "subject_id"=?`, []any{identity}},
				{`UPDATE "user" SET "disabled_at"=?,"deleted_at"=?,"deleted_by"=?,"updated_at"=? WHERE "id"=? AND "kind"='service'`, []any{s.dateValue(now), s.dateValue(now), actorID, s.dateValue(now), identity}},
			} {
				if _, err := tx.ExecContext(ctx, statement.sql, statement.args...); err != nil {
					return err
				}
			}
			if err := s.checkSystemSet(ctx, tx, set); err == nil {
				if _, err := tx.ExecContext(ctx, `DELETE FROM "authorization_permission_sets" WHERE "key"=?`, set); err != nil {
					return err
				}
			} else if set != s.acl.RootPermissionSet() {
				return err
			}
		case "permissions":
			if err := s.checkSystemSet(ctx, tx, set); err != nil {
				return err
			}
			old, err := s.systemView(ctx, tx, row)
			if err != nil {
				return err
			}
			details = map[string]any{"before": old.Permissions, "after": scope}
			grants, err := json.Marshal(scope.Grants)
			if err != nil {
				return err
			}
			revision, err := randomHex(16)
			if err != nil {
				return err
			}
			changed, err := tx.ExecContext(ctx, `UPDATE "authorization_permission_sets" SET "grants"=?,"updated_at"=?,"revision"=? WHERE "key"=?`, string(grants), s.dateValue(now), revision, set)
			if err != nil {
				return err
			}
			count, err := changed.RowsAffected()
			if err != nil {
				return err
			}
			if count == 0 {
				if err := s.createSet(ctx, tx, identity, "", scope, now); err != nil {
					return err
				}
			}
			encoded, err := encodedPermissions(scope)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE "apikey" SET "permissions"=?,"updated_at"=? WHERE "id"=?`, encoded, s.dateValue(now), row.ID); err != nil {
				return err
			}
		case "rotate":
			secret, err = s.rotate(ctx, tx, now, row.keyRow, 0, idle)
			if err != nil {
				return err
			}
			details = map[string]any{"start": secret[:6]}
			if _, err := tx.ExecContext(ctx, `UPDATE "api_key_system_keys" SET "reminded_at"=NULL,"updated_at"=? WHERE "identity_id"=?`, s.dateValue(now), identity); err != nil {
				return err
			}
		case "enable", "disable":
			if _, err := tx.ExecContext(ctx, `UPDATE "apikey" SET "enabled"=?,"updated_at"=? WHERE "id"=?`, s.boolValue(action == "enable"), s.dateValue(now), row.ID); err != nil {
				return err
			}
		case "update":
			details, err = s.updateSystem(ctx, tx, row, update, now)
			if err != nil {
				return err
			}
		default:
			return noSystemKey()
		}
		if err := s.recordEvent(ctx, tx, identity, action, actorID, details, now); err != nil {
			return err
		}
		if row.manager.Valid && (action == "disable" || action == "delete") {
			how := "disabled"
			if action == "delete" {
				how = "deleted"
			}
			if err := s.storeNotice(ctx, tx, identity, row.manager.String, actorID, how, now); err != nil {
				return err
			}
		}
		if action == "delete" {
			return nil
		}
		row, err = loadSystem(ctx, tx, identity, "")
		if err != nil {
			return err
		}
		view, err = s.systemView(ctx, tx, row)
		return err
	})
	if err != nil {
		return nil, err
	}
	if action == "delete" {
		return nil, nil
	}
	if action == "rotate" {
		return issuedView{view, secret}, nil
	}
	return view, nil
}

func (s *Service) checkSystemSet(ctx context.Context, q queryer, set string) error {
	exempt, err := s.exists(ctx, q, `SELECT 1 FROM "api_key_prefix_exemptions" WHERE "permission_set_key"=?`, set)
	if err != nil {
		return err
	}
	if exempt || set == s.acl.RootPermissionSet() {
		return bad("SYSTEM_KEY_SET_TAKEN", "The system key's permission set name is reserved.")
	}
	return nil
}

func (s *Service) updateSystem(ctx context.Context, tx *sql.Tx, row systemRow, input systemUpdate, now time.Time) (any, error) {
	view := row.view()
	name, description, owner := view.Name, view.Description, viewOwner(row.owner)
	before := map[string]any{"name": name, "description": description, "ownerId": owner}
	if input.Name != nil {
		title := strings.TrimSpace(*input.Name)
		if title == "" || !textValue(title, 100) {
			return nil, bad("INVALID_NAME", "Give the key a name of at most 100 characters.")
		}
		name = &title
	}
	if len(input.Description) > 0 && (json.Unmarshal(input.Description, &description) != nil || description != nil && !textValue(*description, 500)) {
		return nil, bad("INVALID_DESCRIPTION", "Invalid description.")
	}
	if len(input.OwnerID) > 0 {
		if json.Unmarshal(input.OwnerID, &owner) != nil {
			return nil, bad("INVALID_OWNER", "The owner must be an active member.")
		}
		if err := s.validOwner(ctx, tx, owner); err != nil {
			return nil, err
		}
	}
	metadata, err := keyMetadata(row.metadata, description, len(input.Description) > 0, 0, false)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "apikey" SET "name"=?,"metadata"=?,"updated_at"=? WHERE "id"=?`, name, metadata, s.dateValue(now), row.ID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "api_key_system_keys" SET "owner_id"=?,"updated_at"=? WHERE "identity_id"=?`, owner, s.dateValue(now), row.identity); err != nil {
		return nil, err
	}
	return map[string]any{"before": before, "after": map[string]any{"name": name, "description": description, "ownerId": owner}}, nil
}

func viewOwner(owner sql.NullString) *string {
	if !owner.Valid {
		return nil
	}
	return &owner.String
}

func (s *Service) storeNotice(ctx context.Context, tx *sql.Tx, identity, manager, actor, how string, now time.Time) error {
	id, err := randomHex(16)
	if err != nil {
		return err
	}
	var by any
	if actor != "" {
		by = actor
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "api_key_manager_notices"("id","identity_id","managed_by","actor_id","how","attempts","created_at") VALUES(?,?,?,?,?,0,?)`, id, identity, manager, by, how, s.dateValue(now))
	return err
}
