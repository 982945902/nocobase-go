package apikeys

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

type personView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type systemView struct {
	keyView
	IdentityID  string         `json:"identityId"`
	Owner       *personView    `json:"owner"`
	ManagedBy   map[string]any `json:"managedBy"`
	CreatedByID *string        `json:"createdById"`
}

type systemRow struct {
	keyRow
	identity                           string
	owner, ownerName, manager, creator sql.NullString
}

const systemFrom = ` FROM "api_key_system_keys" s JOIN "apikey" k ON k."id"=s."key_id" AND k."reference_id"=s."identity_id" AND k."config_id"='default'
 JOIN "user" i ON i."id"=s."identity_id" AND i."kind"='service' AND i."deleted_at" IS NULL
 LEFT JOIN "user" o ON o."id"=s."owner_id"`
const systemColumns = keyColumns + `,s."identity_id",s."owner_id",o."name" AS owner_name,s."managed_by",s."created_by_id",k."key"`

func (row *systemRow) fields() []any {
	return append(row.keyRow.fields(), &row.identity, &row.owner, &row.ownerName, &row.manager, &row.creator, &row.hash)
}

func loadSystem(ctx context.Context, q queryer, identity, lock string) (systemRow, error) {
	var row systemRow
	query := `SELECT ` + systemColumns + systemFrom + ` WHERE s."identity_id"=?` + lock
	err := q.QueryRowContext(ctx, query, identity).Scan(row.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return row, noSystemKey()
	}
	return row, err
}

func (s *Service) systemView(ctx context.Context, q queryer, row systemRow) (systemView, error) {
	view := systemView{keyView: row.view(), IdentityID: row.identity}
	if view.Permissions == nil || legacyPermissions(row.permissions) {
		scope, err := s.systemPermissions(ctx, row.identity, q)
		if err != nil {
			return view, err
		}
		view.Permissions = scope
	}
	if row.owner.Valid {
		view.Owner = &personView{row.owner.String, row.ownerName.String}
	}
	if row.creator.Valid {
		view.CreatedByID = &row.creator.String
	}
	if row.manager.Valid {
		_ = readJSON(row.manager.String, &view.ManagedBy)
	}
	return view, nil
}

func legacyPermissions(value sql.NullString) bool {
	if !value.Valid {
		return false
	}
	var v struct {
		Version []string `json:"$v"`
	}
	return readJSON(value.String, &v) == nil && len(v.Version) > 0 && v.Version[0] == "1"
}

func (s *Service) system(w http.ResponseWriter, r *http.Request, who *actor) error {
	identity := r.PathValue("identityId")
	if identity == "" {
		if reading(r) {
			return s.listSystem(w, r)
		}
		return s.createSystem(w, r, who)
	}
	if reading(r) {
		view, err := s.getSystemKey(r.Context(), identity)
		if err != nil {
			return err
		}
		return writeData(w, http.StatusOK, view)
	}
	return s.changeSystem(w, r, who, identity)
}

func (s *Service) getSystemKey(ctx context.Context, identity string) (any, error) {
	row, err := loadSystem(ctx, s.db, identity, "")
	if err != nil {
		return nil, err
	}
	view, err := s.systemView(ctx, s.db, row)
	if err != nil {
		return nil, err
	}
	return view, nil
}

type systemListInput struct {
	Search   string `json:"search"`
	KeyID    string `json:"keyId"`
	Managed  *bool  `json:"managed"`
	Page     int    `json:"page"`
	PageSize int    `json:"pageSize"`
}

func (s *Service) listSystem(w http.ResponseWriter, r *http.Request) error {
	page, size, err := paging(r, 50)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	input := systemListInput{Search: q.Get("q"), KeyID: q.Get("keyId"), Page: page, PageSize: size}
	switch q.Get("managed") {
	case "true", "false":
		managed := q.Get("managed") == "true"
		input.Managed = &managed
	case "":
	default:
		return bad("VALIDATION_FAILED", "Invalid managed filter.")
	}
	results, total, err := s.listSystemKeys(r.Context(), input)
	if err != nil {
		return err
	}
	return writeList(w, results, map[string]any{"total": total})
}

func (s *Service) listSystemKeys(ctx context.Context, input systemListInput) ([]systemView, int, error) {
	args := []any{}
	where := systemFrom + ` WHERE 1=1`
	if search := strings.TrimSpace(input.Search); search != "" {
		where += ` AND lower(k."name") LIKE lower(?) ESCAPE '!'`
		args = append(args, containsPattern(search))
	}
	if input.KeyID != "" {
		where += ` AND k."id"=?`
		args = append(args, input.KeyID)
	}
	if input.Managed != nil {
		if *input.Managed {
			where += ` AND s."managed_by" IS NOT NULL`
		} else {
			where += ` AND s."managed_by" IS NULL`
		}
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 || input.Page-1 > (total-1)/input.PageSize {
		return []systemView{}, total, nil
	}
	pageSQL, args := s.page(args, input.PageSize, (input.Page-1)*input.PageSize)
	rows, err := s.db.QueryContext(ctx, `SELECT `+systemColumns+where+` ORDER BY k."created_at" DESC,k."id"`+pageSQL, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var found []systemRow
	for rows.Next() {
		var row systemRow
		if err := rows.Scan(row.fields()...); err != nil {
			return nil, 0, err
		}
		found = append(found, row)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	results := make([]systemView, 0, len(found))
	for _, row := range found {
		view, err := s.systemView(ctx, s.db, row)
		if err != nil {
			return nil, 0, err
		}
		results = append(results, view)
	}
	return results, total, nil
}

func (s *Service) createSystem(w http.ResponseWriter, r *http.Request, who *actor) error {
	in, scope, days, err := readCreate(w, r, true)
	if err != nil {
		return err
	}
	result, err := s.createSystemKey(r.Context(), who, in, scope, days)
	if err != nil {
		return err
	}
	return writeData(w, http.StatusCreated, result)
}

func (s *Service) createSystemKey(ctx context.Context, who *actor, in createInput, scope *keyPermissions, days int) (any, error) {
	scope, err := s.validateGrants(ctx, who, scope, true, false)
	if err != nil {
		return nil, err
	}
	rules, err := s.rules(ctx)
	if err != nil {
		return nil, err
	}
	identity, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var result issuedView
	err = s.transact(ctx, func(tx *sql.Tx) error {
		if err := s.validOwner(ctx, tx, in.OwnerID); err != nil {
			return err
		}
		keyName := systemSetPrefix + identity
		taken, err := s.exists(ctx, tx, `SELECT 1 FROM "api_key_prefix_exemptions" WHERE "permission_set_key"=? UNION ALL SELECT 1 FROM "authorization_permission_sets" WHERE "key"=?`, keyName, keyName)
		if err != nil {
			return err
		}
		if taken || keyName == s.acl.RootPermissionSet() {
			return bad("SYSTEM_KEY_SET_TAKEN", "The system key's permission set name is reserved.")
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO "user"("id","name","email","kind","description","created_at","updated_at") VALUES(?,?,?,'service',?,?,?)`, identity, in.Name, identity+"@service.invalid", in.Description, s.dateValue(now), s.dateValue(now))
		if err != nil {
			return err
		}
		if err := s.createSet(ctx, tx, identity, in.Name, scope, now); err != nil {
			return err
		}
		id, secret, err := s.issue(ctx, tx, now, identity, in.Name, in.Description, scope, days, rules.IdleDays)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO "api_key_system_keys"("identity_id","key_id","owner_id","created_by_id","created_at","updated_at") VALUES(?,?,?,?,?,?)`, identity, id, in.OwnerID, who.principal.ID, s.dateValue(now), s.dateValue(now))
		if err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, identity, "create", who.principal.ID, map[string]any{"expiresInDays": in.Days, "permissions": scope}, now); err != nil {
			return err
		}
		row, err := loadSystem(ctx, tx, identity, "")
		if err != nil {
			return err
		}
		view, err := s.systemView(ctx, tx, row)
		result = issuedView{view, secret}
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Service) createSet(ctx context.Context, tx *sql.Tx, identity, title string, scope *keyPermissions, now time.Time) error {
	name := systemSetPrefix + identity
	id, err := randomHex(16)
	if err != nil {
		return err
	}
	grants, err := json.Marshal(scope.Grants)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "authorization_permission_sets"("id","key","title","grants","created_at","updated_at","revision") VALUES(?,?,?,?,?,?,?)`, id, name, title, string(grants), s.dateValue(now), s.dateValue(now), id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "authorization_permission_set_assignments"("id","subject_type","subject_id","permission_set_key","created_at","updated_at") VALUES(?,'user',?,?,?,?)`, "user:"+identity+":"+name, identity, name, s.dateValue(now), s.dateValue(now))
	return err
}

func (s *Service) validOwner(ctx context.Context, q queryer, owner *string) error {
	if owner == nil {
		return nil
	}
	exists, err := s.exists(ctx, q, `SELECT 1 FROM "user" WHERE "id"=? AND "kind"='person' AND "disabled_at" IS NULL AND "deleted_at" IS NULL`, *owner)
	if err != nil {
		return err
	}
	if !exists {
		return bad("INVALID_OWNER", "The owner must be an active member.")
	}
	return nil
}

func (s *Service) recordEvent(ctx context.Context, tx *sql.Tx, identity, action, actor string, details any, now time.Time) error {
	id, err := randomHex(16)
	if err != nil {
		return err
	}
	var value any
	if details != nil {
		raw, err := json.Marshal(details)
		if err != nil {
			return err
		}
		value = string(raw)
	}
	var by any
	if actor != "" {
		by = actor
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "api_key_events"("id","identity_id","action","actor_id","details","created_at") VALUES(?,?,?,?,?,?)`, id, identity, action, by, value, s.dateValue(now))
	return err
}

func (s *Service) events(w http.ResponseWriter, r *http.Request, _ *actor) error {
	data, err := s.systemEvents(r.Context(), r.PathValue("identityId"))
	if err != nil {
		return err
	}
	return writeList(w, data, map[string]any{"total": len(data)})
}

func (s *Service) systemEvents(ctx context.Context, identity string) ([]any, error) {
	if _, err := loadSystem(ctx, s.db, identity, ""); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e."id",e."action",e."actor_id",u."name",e."details",e."created_at" FROM "api_key_events" e LEFT JOIN "user" u ON u."id"=e."actor_id" WHERE e."identity_id"=? ORDER BY e."created_at" DESC,e."id" DESC`, identity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := []any{}
	for rows.Next() {
		var id, action, created string
		var actor, name, raw sql.NullString
		if err := rows.Scan(&id, &action, &actor, &name, &raw, &created); err != nil {
			return nil, err
		}
		var person *personView
		if actor.Valid {
			person = &personView{actor.String, name.String}
		}
		var details map[string]any
		if raw.Valid {
			_ = readJSON(raw.String, &details)
		}
		data = append(data, map[string]any{"id": id, "action": action, "actor": person, "details": details, "createdAt": created})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return data, nil
}
