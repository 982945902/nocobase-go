package users

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
)

const preferenceLocaleKey = "i18n.locale"

type preferenceState struct {
	overlay     PreferenceOverlay
	pending     map[string]json.RawMessage
	lockedOwner string
	liveOwner   bool
}

type preferenceBindingRow struct {
	ID        string    `json:"id"`
	UserID    string    `json:"userId"`
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type preferenceBindingInput struct {
	UserID     string                 `json:"userId"`
	Projection string                 `json:"projection"`
	Key        string                 `json:"key"`
	Keys       []string               `json:"keys"`
	Value      string                 `json:"value"`
	UpdatedAt  time.Time              `json:"updatedAt"`
	Entries    [][2]string            `json:"entries"`
	Rows       []preferenceBindingRow `json:"rows"`
}

// Preferences is the transaction-bound data access used by the upstream preferences service.
func (i *Invocation) Preferences(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var input preferenceBindingInput
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, fmt.Errorf("invalid preference binding input: %w", err)
	}
	if input.UserID == "" {
		return nil, userActionDenied()
	}
	switch method {
	case "load":
		switch input.Projection {
		case "list", "value":
			if !i.ownPreferences(input.UserID) && (input.Projection != "value" || input.Key != preferenceLocaleKey || input.UserID != i.actor) {
				return nil, userActionDenied()
			}
		case "locale":
			if input.Key != preferenceLocaleKey || input.UserID != i.actor {
				return nil, userActionDenied()
			}
		case "held":
			if !i.writesPreferences(input.UserID) || !i.hasPreferenceOwner(input.UserID) {
				return nil, userActionDenied()
			}
		default:
			return nil, fmt.Errorf("unsupported preference projection %q", input.Projection)
		}
	case "stageVisitor", "lockOwner", "owner", "insert", "update":
		if !i.writesPreferences(input.UserID) {
			return nil, userActionDenied()
		}
	case "remove":
		if input.Keys == nil {
			if i.action != "delete" || input.UserID != i.target {
				return nil, userActionDenied()
			}
		} else if !i.ownPreferences(input.UserID) || (i.r.Method != http.MethodDelete && (!i.writesPreferences(input.UserID) || !i.hasPreferenceOwner(input.UserID))) {
			return nil, userActionDenied()
		}
	default:
		return nil, fmt.Errorf("unsupported preference operation %q", method)
	}

	if i.preferences == nil {
		state := &preferenceState{}
		if i.ownPreferences(input.UserID) && i.h.options.VisitorPreferences != nil {
			overlay, err := i.h.options.VisitorPreferences(i.w, i.r)
			if err != nil {
				return nil, err
			}
			state.overlay = overlay
		}
		i.preferences = state
	}
	state := i.preferences
	switch method {
	case "load":
		return i.loadPreferences(ctx, input)
	case "stageVisitor":
		return i.stageVisitorPreferences(input)
	case "lockOwner":
		var owner string
		err := i.tx.QueryRowContext(ctx, `SELECT "id" FROM "user" WHERE "id"=? AND "deleted_at" IS NULL FOR UPDATE`, input.UserID).Scan(&owner)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		state.lockedOwner, state.liveOwner = input.UserID, err == nil
		return nil, nil
	case "owner":
		if state.lockedOwner != input.UserID {
			return nil, userActionDenied()
		}
		if !state.liveOwner {
			return nil, nil
		}
		return map[string]string{"id": input.UserID}, nil
	case "insert":
		if !i.hasPreferenceOwner(input.UserID) {
			return nil, userActionDenied()
		}
		return nil, i.insertPreferences(ctx, input)
	case "update":
		if !i.hasPreferenceOwner(input.UserID) {
			return nil, userActionDenied()
		}
		if err := i.checkDurablePreferenceWrite(input.Key, input.Value); err != nil {
			return nil, err
		}
		_, err := i.tx.ExecContext(ctx, `UPDATE "user_preferences" SET "value"=?, "updated_at"=? WHERE "user_id"=? AND "key"=?`, input.Value, input.UpdatedAt, input.UserID, input.Key)
		return nil, err
	case "remove":
		return nil, i.removePreferences(ctx, input)
	}
	return nil, fmt.Errorf("unsupported preference operation %q", method)
}

func (i *Invocation) ownPreferences(userID string) bool {
	return i.action == "preferences" && userID == i.actor
}

func (i *Invocation) writesPreferences(userID string) bool {
	if i.action == "accept" {
		return userID == i.created
	}
	return i.ownPreferences(userID) && (i.r.Method == http.MethodPut || i.r.Method == http.MethodPatch)
}

func (i *Invocation) hasPreferenceOwner(userID string) bool {
	return i.preferences != nil && i.preferences.lockedOwner == userID && i.preferences.liveOwner
}

func (i *Invocation) checkDurablePreferenceWrite(key, value string) error {
	if overlay := i.preferences.overlay; overlay != nil {
		if _, isolated := overlay.Values()[key]; isolated {
			return userActionDenied()
		}
	}
	return i.checkPreferenceWrite(key, value)
}

func (i *Invocation) checkPreferenceWrite(key, value string) error {
	if i.action == "accept" && key != preferenceLocaleKey {
		return userActionDenied()
	}
	if err := checkPreferenceKey(key); err != nil {
		return err
	}
	if !json.Valid([]byte(value)) {
		return usersError(apierror.InvalidArgument, "INVALID_PREFERENCE_VALUE", "A preference value must be JSON.")
	}
	if len(value) > 4096 {
		return usersError(apierror.InvalidArgument, "INVALID_PREFERENCE_VALUE", "A preference value must be at most 4096 bytes of JSON.")
	}
	return nil
}

func (i *Invocation) loadPreferences(ctx context.Context, input preferenceBindingInput) (any, error) {
	switch input.Projection {
	case "held":
		rows, err := i.tx.QueryContext(ctx, `SELECT "key", "id", "created_at" FROM "user_preferences" WHERE "user_id"=?`, input.UserID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		type heldPreference struct {
			Key       string    `json:"key"`
			ID        string    `json:"id"`
			CreatedAt time.Time `json:"createdAt"`
		}
		result := make([]heldPreference, 0)
		for rows.Next() {
			var row heldPreference
			if err := rows.Scan(&row.Key, &row.ID, &row.CreatedAt); err != nil {
				return nil, err
			}
			result = append(result, row)
		}
		return result, rows.Err()
	case "value", "locale":
		if err := checkPreferenceKey(input.Key); err != nil {
			return nil, err
		}
		var value string
		err := i.tx.QueryRowContext(ctx, `SELECT "value" FROM "user_preferences" WHERE "user_id"=? AND "key"=?`, input.UserID, input.Key).Scan(&value)
		if err == sql.ErrNoRows {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]string{"key": input.Key, "value": value, "userId": input.UserID}, nil
	}

	values, err := fetchPreferences(ctx, i.tx, input.UserID)
	if err != nil {
		return nil, err
	}
	if state := i.preferences; state.overlay != nil {
		for key, value := range state.overlay.Values() {
			values[key] = value
		}
		for key, value := range state.pending {
			if value != nil {
				values[key] = value
			}
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	type preferenceValue struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	result := make([]preferenceValue, 0, len(keys))
	for _, key := range keys {
		result = append(result, preferenceValue{Key: key, Value: string(values[key])})
	}
	return result, nil
}

func (i *Invocation) stageVisitorPreferences(input preferenceBindingInput) ([]string, error) {
	state := i.preferences
	if state.overlay == nil {
		return nil, nil
	}
	keys := state.overlay.Values()
	var isolated []string
	for _, entry := range input.Entries {
		key, value := entry[0], entry[1]
		if _, ok := keys[key]; !ok {
			continue
		}
		if err := i.checkPreferenceWrite(key, value); err != nil {
			return nil, err
		}
		encoded := json.RawMessage(value)
		if err := state.overlay.Validate(encoded); err != nil {
			return nil, err
		}
		state.stage(key, encoded)
		isolated = append(isolated, key)
	}
	return isolated, nil
}

func (state *preferenceState) stage(key string, value json.RawMessage) {
	if state.pending == nil {
		state.pending = make(map[string]json.RawMessage)
	}
	state.pending[key] = value
}

func (i *Invocation) insertPreferences(ctx context.Context, input preferenceBindingInput) error {
	if len(input.Rows) == 0 || len(input.Rows) > 100 {
		return fmt.Errorf("invalid preference insert batch size")
	}
	args := make([]any, 0, len(input.Rows)*6)
	var query strings.Builder
	query.WriteString(`INSERT INTO "user_preferences" ("id", "user_id", "key", "value", "created_at", "updated_at") VALUES `)
	for index, row := range input.Rows {
		if row.UserID != input.UserID {
			return userActionDenied()
		}
		if err := i.checkDurablePreferenceWrite(row.Key, row.Value); err != nil {
			return err
		}
		if index > 0 {
			query.WriteString(", ")
		}
		query.WriteString("(?, ?, ?, ?, ?, ?)")
		args = append(args, row.ID, row.UserID, row.Key, row.Value, row.CreatedAt, row.UpdatedAt)
	}
	_, err := i.tx.ExecContext(ctx, query.String(), args...)
	return err
}

func (i *Invocation) removePreferences(ctx context.Context, input preferenceBindingInput) error {
	query := `DELETE FROM "user_preferences" WHERE "user_id"=?`
	if input.Keys == nil {
		_, err := i.tx.ExecContext(ctx, query, input.UserID)
		return err
	}
	if len(input.Keys) == 0 || len(input.Keys) > 200 || (i.r.Method == http.MethodDelete && len(input.Keys) != 1) {
		return fmt.Errorf("invalid preference delete batch size")
	}
	args := make([]any, 1, len(input.Keys)+1)
	args[0] = input.UserID
	for _, key := range input.Keys {
		if err := checkPreferenceKey(key); err != nil {
			return err
		}
		if state := i.preferences; state.overlay != nil {
			if _, isolated := state.overlay.Values()[key]; isolated {
				if i.r.Method != http.MethodDelete {
					return userActionDenied()
				}
				state.stage(key, nil)
				return nil
			}
		}
		args = append(args, key)
	}
	query += ` AND "key" IN (?` + strings.Repeat(", ?", len(input.Keys)-1) + ")"
	_, err := i.tx.ExecContext(ctx, query, args...)
	return err
}

// FinishPreferences applies visitor cookies to the response after a successful database commit.
func (i *Invocation) FinishPreferences() error {
	if state := i.preferences; state != nil && len(state.pending) > 0 {
		state.overlay.Commit(i.w, state.pending)
		state.pending = nil
	}
	return nil
}
