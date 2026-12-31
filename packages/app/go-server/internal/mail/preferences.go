package mail

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"nocobase.local/server/internal/apierror"
)

func (s *service) namedRecords(kind string) handler {
	table := "mail_" + kind + "s"
	view := func(row obj) obj {
		if kind == "label" {
			return fields(row, "id", "name", "color", "created_at", "updated_at")
		}
		out := fields(row, "id", "name", "subject", "text", "owner_id")
		out["html"] = text(row["html"])
		return out
	}
	allowed := []string{"name", "subject", "text", "html"}
	if kind == "label" {
		allowed = []string{"name", "color"}
	}
	return func(r request) error {
		ctx := r.Context()
		id := r.PathValue(kind + "Id")
		if r.Method == "GET" {
			rows, err := readRows(ctx, s.sql, "SELECT * FROM "+table+" WHERE owner_id=? ORDER BY name,id", r.actor)
			if err != nil {
				return err
			}
			for i, row := range rows {
				rows[i] = view(row)
			}
			return r.list(rows)
		}
		create := r.Method == "POST"
		if !create && !isID(id) {
			return missing(kind)
		}
		if r.Method == "DELETE" {
			result, err := s.sql.ExecContext(ctx, "DELETE FROM "+table+" WHERE id=? AND owner_id=?", id, r.actor)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return missing(kind)
			}
			return r.empty()
		}
		var body map[string]string
		if err := r.body(&body); err != nil {
			return err
		}
		if body == nil {
			return invalid("", "Invalid mail request.")
		}
		for key, value := range body {
			if !slices.Contains(allowed, key) {
				return invalid(key, "Unknown mail field.")
			}
			n := utf8.RuneCountInString(value)
			limit := 2 << 20
			switch key {
			case "name":
				limit = 255
			case "subject":
				limit = 2000
			case "color":
				if !slices.Contains(strings.Fields("slate red orange amber green sky blue violet pink"), value) {
					return invalid(key, "Invalid label color.")
				}
			}
			if n > limit {
				return invalid(key, "Mail field is too long.")
			}
		}
		if name, ok := body["name"]; ok || create {
			if strings.TrimSpace(name) == "" {
				return invalid("name", "Enter a name.")
			}
			body["name"] = strings.TrimSpace(name)
		}
		var saved obj
		err := s.atomic(ctx, func(tx sqlWriter) error {
			stamp := now()
			if create {
				id = newID()
				var result sql.Result
				var err error
				if kind == "template" {
					result, err = tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_templates (id,owner_id,name,subject,text,html,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`), id, r.actor, body["name"], body["subject"], nullable(body["text"]), body["html"], stamp, stamp)
				} else {
					result, err = tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_labels (id,owner_id,name,color,created_at,updated_at) VALUES (?,?,?,?,?,?) ON CONFLICT DO NOTHING`), id, r.actor, body["name"], firstNonblank(body["color"], "blue"), stamp, stamp)
				}
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if n == 0 {
					return nameConflict(kind)
				}
			} else {
				update := []string{"updated_at=?"}
				args := []any{stamp}
				for _, key := range allowed {
					if value, ok := body[key]; ok {
						update = append(update, key+"=?")
						args = append(args, value)
					}
				}
				args = append(args, id, r.actor)
				where := " WHERE id=? AND owner_id=?"
				if name, ok := body["name"]; ok {
					where += " AND NOT EXISTS (SELECT 1 FROM " + table + " other WHERE other.owner_id=? AND other.name=? AND other.id<>?)"
					args = append(args, r.actor, name, id)
				}
				result, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+strings.Join(update, ",")+where, args...)
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if n == 0 {
					row, err := readOne(ctx, tx, "SELECT id FROM "+table+" WHERE id=? AND owner_id=?", id, r.actor)
					if err != nil {
						return err
					}
					if row == nil {
						return missing(kind)
					}
					return nameConflict(kind)
				}
			}
			var err error
			saved, err = readOne(ctx, tx, "SELECT * FROM "+table+" WHERE id=? AND owner_id=?", id, r.actor)
			return err
		})
		if err != nil {
			return err
		}
		status := 200
		if create {
			status = 201
		}
		return r.data(status, view(saved))
	}
}

func nameConflict(kind string) error {
	return refusal(apierror.Aborted, "MAIL_"+strings.ToUpper(kind)+"_NAME_TAKEN", "A mail "+kind+" with this name already exists.")
}

func identityView(row obj) obj {
	out := fields(row, "id", "account_id", "address", "display_name")
	out["isPrimary"] = row["primary_for_account_id"] != nil
	out["canSend"] = boolean(row["can_send"])
	return out
}
func (s *service) listIdentities(r request) error {
	row, err := s.account(r, r.PathValue("accountId"), false)
	if err != nil {
		return err
	}
	rows, err := readRows(r.Context(), s.sql, `SELECT * FROM mail_identities WHERE account_id=? ORDER BY CASE WHEN primary_for_account_id IS NULL THEN 1 ELSE 0 END,address`, row["id"])
	if err != nil {
		return err
	}
	for i, row := range rows {
		rows[i] = identityView(row)
	}
	return r.list(rows)
}
func (s *service) updateIdentity(r request) error {
	row, err := s.account(r, r.PathValue("accountId"), false)
	if err != nil {
		return err
	}
	id := r.PathValue("identityId")
	if !isID(id) {
		return missing("identity")
	}
	var in struct {
		DisplayName json.RawMessage `json:"displayName"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	if len(in.DisplayName) > 0 {
		var v *string
		if json.Unmarshal(in.DisplayName, &v) != nil || v != nil && utf8.RuneCountInString(*v) > 255 {
			return invalid("displayName", "Invalid display name.")
		}
		if _, err := s.sql.ExecContext(r.Context(), `UPDATE mail_identities SET display_name=? WHERE account_id=? AND id=?`, v, row["id"], id); err != nil {
			return err
		}
	}
	result, err := readOne(r.Context(), s.sql, `SELECT * FROM mail_identities WHERE account_id=? AND id=?`, row["id"], id)
	if err != nil {
		return err
	}
	if result == nil {
		return missing("identity")
	}
	return r.data(200, identityView(result))
}
func signatureView(row obj) obj {
	out := fields(row, "id", "account_id", "name", "text", "html", "created_at", "updated_at")
	out["isDefault"] = row["default_for_account_id"] != nil || row["default_for_identity_id"] != nil
	return out
}
func (s *service) listSignatures(r request) error {
	row, err := s.account(r, r.PathValue("accountId"), false)
	if err != nil {
		return err
	}
	rows, err := readRows(r.Context(), s.sql, `SELECT * FROM mail_signatures WHERE account_id=? ORDER BY name,id`, row["id"])
	if err != nil {
		return err
	}
	for i, row := range rows {
		rows[i] = signatureView(row)
	}
	return r.list(rows)
}
func (s *service) deleteSignature(r request) error {
	row, err := s.account(r, r.PathValue("accountId"), false)
	if err != nil {
		return err
	}
	id := r.PathValue("signatureId")
	if !isID(id) {
		return missing("signature")
	}
	result, err := s.sql.ExecContext(r.Context(), `DELETE FROM mail_signatures WHERE account_id=? AND id=?`, row["id"], id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return missing("signature")
	}
	return r.empty()
}
func (s *service) saveSignature(r request) error {
	row, err := s.account(r, r.PathValue("accountId"), false)
	if err != nil {
		return err
	}
	id, accountID := r.PathValue("signatureId"), text(row["id"])
	create := r.Method == "POST"
	if !create && !isID(id) {
		return missing("signature")
	}
	var in struct {
		Name    *string         `json:"name"`
		Text    *string         `json:"text"`
		HTML    json.RawMessage `json:"html"`
		Default *bool           `json:"isDefault"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" || utf8.RuneCountInString(trimmed) > 255 {
			return invalid("name", "Enter a valid signature name.")
		}
		in.Name = &trimmed
	} else if create {
		return invalid("name", "Enter a signature name.")
	}
	var html *string
	if len(in.HTML) > 0 && json.Unmarshal(in.HTML, &html) != nil {
		return invalid("html", "Invalid signature HTML.")
	}
	var saved obj
	ctx := r.Context()
	err = s.atomic(ctx, func(tx sqlWriter) error {
		// Serialize changes to the unique default, including concurrent creates.
		if _, err := tx.ExecContext(ctx, `UPDATE mail_accounts SET updated_at=updated_at WHERE id=?`, accountID); err != nil {
			return err
		}
		var old obj
		if create {
			identity, err := readOne(ctx, tx, `SELECT id FROM mail_identities WHERE primary_for_account_id=?`, accountID)
			if err != nil {
				return err
			}
			if identity == nil {
				return missing("identity")
			}
			id = newID()
			old = obj{"identity_id": identity["id"], "text": "", "created_at": now()}
		} else {
			var err error
			old, err = readOne(ctx, tx, `SELECT * FROM mail_signatures WHERE id=? AND account_id=?`, id, accountID)
			if err != nil {
				return err
			}
			if old == nil {
				return missing("signature")
			}
		}
		if in.Name != nil {
			old["name"] = *in.Name
		}
		if in.Text != nil {
			old["text"] = *in.Text
		}
		if len(in.HTML) > 0 {
			old["html"] = html
		}
		if in.Default != nil {
			if *in.Default {
				if _, err := tx.ExecContext(ctx, `UPDATE mail_signatures SET default_for_account_id=NULL,default_for_identity_id=NULL WHERE account_id=? AND id<>? AND (default_for_account_id IS NOT NULL OR default_for_identity_id=?)`, accountID, id, old["identity_id"]); err != nil {
					return err
				}
				old["default_for_account_id"] = accountID
				old["default_for_identity_id"] = old["identity_id"]
			} else {
				old["default_for_account_id"] = nil
				old["default_for_identity_id"] = nil
			}
		}
		other, err := readOne(ctx, tx, `SELECT id FROM mail_signatures WHERE account_id=? AND name=? AND id<>?`, accountID, old["name"], id)
		if err != nil {
			return err
		}
		if other != nil {
			return nameConflict("signature")
		}
		if create {
			_, err = tx.ExecContext(ctx, `INSERT INTO mail_signatures (id,account_id,identity_id,name,text,html,default_for_identity_id,default_for_account_id,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)`, id, accountID, old["identity_id"], old["name"], old["text"], old["html"], old["default_for_identity_id"], old["default_for_account_id"], old["created_at"], now())
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE mail_signatures SET name=?,text=?,html=?,default_for_identity_id=?,default_for_account_id=?,updated_at=? WHERE id=? AND account_id=?`, old["name"], old["text"], old["html"], old["default_for_identity_id"], old["default_for_account_id"], now(), id, accountID)
		}
		if err != nil {
			return err
		}
		saved, err = readOne(ctx, tx, `SELECT * FROM mail_signatures WHERE id=?`, id)
		return err
	})
	if err != nil {
		return err
	}
	status := 200
	if create {
		status = 201
	}
	return r.data(status, signatureView(saved))
}
