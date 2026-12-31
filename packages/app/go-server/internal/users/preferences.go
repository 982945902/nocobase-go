package users

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
)

var preferenceKey = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)

// PreferenceOverlay holds request-specific presentation preferences and their independent persistence.
type PreferenceOverlay interface {
	Values() map[string]json.RawMessage
	Validate(json.RawMessage) error
	Commit(http.ResponseWriter, map[string]json.RawMessage)
}

type overlayKey struct{}

func preferenceOverlay(r *http.Request) PreferenceOverlay {
	overlay, _ := r.Context().Value(overlayKey{}).(PreferenceOverlay)
	return overlay
}

func overlayValues(r *http.Request, values map[string]json.RawMessage) {
	if overlay := preferenceOverlay(r); overlay != nil {
		for key, value := range overlay.Values() {
			values[key] = value
		}
	}
}

func (h *handler) storeRequestPreferences(w http.ResponseWriter, r *http.Request, user string, values map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	overlay := preferenceOverlay(r)
	if overlay == nil {
		return h.storePreferences(r.Context(), user, values)
	}
	isolated := make(map[string]json.RawMessage)
	for key := range overlay.Values() {
		if value, ok := values[key]; ok {
			if err := overlay.Validate(value); err != nil {
				return nil, err
			}
			isolated[key] = value
			delete(values, key)
		}
	}
	stored, err := h.storePreferences(r.Context(), user, values)
	if err != nil {
		return nil, err
	}
	overlay.Commit(w, isolated)
	overlayValues(r, stored)
	return stored, nil
}

func (h *handler) preferenceRoutes(mux *http.ServeMux) {
	for pattern, fn := range map[string]func(http.ResponseWriter, *http.Request, string) error{
		"GET /api/users/me/preferences":          h.getPreferences,
		"PATCH /api/users/me/preferences":        h.patchPreferences,
		"PUT /api/users/me/preferences/{key}":    h.putPreference,
		"DELETE /api/users/me/preferences/{key}": h.deletePreference,
	} {
		mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			if err := h.rejectCredential(r); err != nil {
				return err
			}
			principal, err := h.signedIn(r)
			if err != nil {
				return err
			}
			if h.options.VisitorPreferences != nil {
				overlay, err := h.options.VisitorPreferences(w, r)
				if err != nil {
					return err
				}
				if overlay != nil {
					r = r.WithContext(context.WithValue(r.Context(), overlayKey{}, overlay))
				}
			}
			return fn(w, r, principal.ID)
		}))
	}
}

func fetchPreferences(ctx context.Context, q queryer, user string) (map[string]json.RawMessage, error) {
	rows, err := q.QueryContext(ctx, `SELECT "key", "value" FROM "user_preferences" WHERE "user_id"=?`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make(map[string]json.RawMessage)
	for rows.Next() {
		var key string
		var value []byte
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		if json.Valid(value) {
			values[key] = value
		}
	}
	return values, rows.Err()
}

func checkPreferenceKey(key string) error {
	if !preferenceKey.MatchString(key) {
		return usersError(apierror.InvalidArgument, "INVALID_PREFERENCE_KEY", "A preference key is 1 to 100 lower-case letters, digits, dots, dashes or underscores, starting with a letter.")
	}
	return nil
}

func cleanPreference(value json.RawMessage) (json.RawMessage, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, value); err != nil {
		return nil, usersError(apierror.InvalidArgument, "INVALID_PREFERENCE_VALUE", "A preference value must be JSON.")
	}
	if compact.Len() > 4096 {
		return nil, usersError(apierror.InvalidArgument, "INVALID_PREFERENCE_VALUE", "A preference value must be at most 4096 bytes of JSON.")
	}
	return compact.Bytes(), nil
}

func (h *handler) setPreference(ctx context.Context, tx *sql.Tx, user, key string, value json.RawMessage) error {
	now := h.instant(time.Now())
	encoded := string(value)
	if h.oracle {
		// The caller holds the owner's row lock across the update or insert.
		result, err := tx.ExecContext(ctx, `UPDATE "user_preferences" SET "value"=?, "updated_at"=? WHERE "user_id"=? AND "key"=?`, encoded, now, user, key)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil || count > 0 {
			return err
		}
	}
	query := `INSERT INTO "user_preferences" ("id", "user_id", "key", "value", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?, ?)`
	args := []any{uuid.NewString(), user, key, encoded, now, now}
	if h.mysql {
		query += ` ON DUPLICATE KEY UPDATE "value"=?, "updated_at"=?`
		args = append(args, encoded, now)
	} else if !h.oracle {
		query += ` ON CONFLICT("user_id", "key") DO UPDATE SET "value"=excluded."value", "updated_at"=excluded."updated_at"`
	}
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

func (h *handler) storePreferences(ctx context.Context, user string, values map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	for key, value := range values {
		if err := checkPreferenceKey(key); err != nil {
			return nil, err
		}
		cleaned, err := cleanPreference(value)
		if err != nil {
			return nil, err
		}
		values[key] = cleaned
	}
	if len(values) == 0 {
		return fetchPreferences(ctx, h.db, user)
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	owner := `SELECT "id" FROM "user" WHERE "id"=? AND "deleted_at" IS NULL`
	if h.postgres || h.mysql || h.oracle {
		owner += ` FOR UPDATE`
	} else if _, err := tx.ExecContext(ctx, `UPDATE "user_preferences" SET "user_id"="user_id" WHERE 0`); err != nil {
		return nil, err
	}
	var live string
	if err := tx.QueryRowContext(ctx, owner, user).Scan(&live); err != nil {
		if err == sql.ErrNoRows {
			return nil, domainError(apierror.NotFoundStatus, "authentication", "USER_NOT_FOUND", "User not found.")
		}
		return nil, err
	}
	for key, value := range values {
		if err := h.setPreference(ctx, tx, user, key, value); err != nil {
			return nil, err
		}
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM "user_preferences" WHERE "user_id"=?`, user).Scan(&count); err != nil {
		return nil, err
	}
	if count > 200 {
		return nil, usersError(apierror.InvalidArgument, "TOO_MANY_PREFERENCES", "A person keeps at most 200 preferences.")
	}
	result, err := fetchPreferences(ctx, tx, user)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

func (h *handler) getPreferences(w http.ResponseWriter, r *http.Request, user string) error {
	result, err := fetchPreferences(r.Context(), h.db, user)
	if err != nil {
		return err
	}
	overlayValues(r, result)
	return dataResponse(w, http.StatusOK, result)
}

func (h *handler) patchPreferences(w http.ResponseWriter, r *http.Request, user string) error {
	var input map[string]json.RawMessage
	if err := decodeObject(w, r, &input); err != nil {
		return err
	}
	if len(input) > 200 {
		return invalid("", "At most 200 preferences are allowed.")
	}
	result, err := h.storeRequestPreferences(w, r, user, input)
	if err != nil {
		return err
	}
	return dataResponse(w, http.StatusOK, result)
}

func (h *handler) putPreference(w http.ResponseWriter, r *http.Request, user string) error {
	var input struct {
		Value          json.RawMessage `json:"value"`
		ExpectedUserID json.RawMessage `json:"expectedUserId"`
	}
	if err := decodeObject(w, r, &input); err != nil {
		return err
	}
	if input.Value == nil {
		return invalid("value", "A preference is { value }.")
	}
	if input.ExpectedUserID != nil {
		expected, err := textField(input.ExpectedUserID, "expectedUserId", false)
		if err != nil {
			return err
		}
		if expected == "" {
			return invalid("expectedUserId", "Expected a nonempty string.")
		}
		if user != expected {
			return usersError(apierror.Aborted, "USER_PREFERENCE_IDENTITY_CHANGED", "The signed-in account changed.")
		}
	}
	key := r.PathValue("key")
	values, err := h.storeRequestPreferences(w, r, user, map[string]json.RawMessage{key: input.Value})
	if err != nil {
		return err
	}
	return dataResponse(w, http.StatusOK, map[string]json.RawMessage{"value": values[key]})
}

func (h *handler) deletePreference(w http.ResponseWriter, r *http.Request, user string) error {
	key := r.PathValue("key")
	if err := checkPreferenceKey(key); err != nil {
		return err
	}
	if overlay := preferenceOverlay(r); overlay != nil && overlay.Values()[key] != nil {
		overlay.Commit(w, map[string]json.RawMessage{key: nil})
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if _, err := h.db.ExecContext(r.Context(), `DELETE FROM "user_preferences" WHERE "user_id"=? AND "key"=?`, user, key); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
