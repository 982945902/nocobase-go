package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"

	"nocobase.local/server/internal/authorization"
)

type SettingsWrite struct {
	tx         *sql.Tx
	key, actor string
	enabled    bool
	revision   int
	at         time.Time
	expected   object
}

func (w *SettingsWrite) Close() {
	if w.tx != nil {
		w.tx.Rollback()
		w.tx = nil
	}
}

func (d *Directory) PrepareSettings(ctx context.Context, key string, p *authorization.Permissions, body string, w *SettingsWrite) (object, error) {
	if d.service == nil || !keyPattern.MatchString(key) || p.IsCredential() && !p.CredentialFollowsPerson() || !p.Can(ctx, authorization.ActionAccess(flowsResource, "view")) || !p.Can(ctx, authorization.ActionAccess(flowsResource, "manage")) {
		return nil, denied()
	}
	var input struct {
		Revision         *int
		Enabled          *bool
		CurrentVersionID *string
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || input.Enabled == nil || input.Revision == nil || *input.Revision < 0 || input.CurrentVersionID != nil && *input.CurrentVersionID == "" {
		return nil, errors.New("invalid approval settings submission")
	}
	s := d.service
	tx, err := s.host.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	w.tx = tx
	var current sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT current_version_id FROM approval_flows WHERE key=? FOR UPDATE", key).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return object{"key": key}, nil
	}
	if err != nil {
		return nil, err
	}
	settings, err := settingsView(ctx, tx, key, s.mode)
	if err != nil {
		return nil, err
	}
	w.key, w.actor, w.enabled, w.revision, w.at = key, p.Principal().ID, *input.Enabled, *input.Revision, now()
	who, err := person(ctx, tx, w.actor)
	if err != nil {
		return nil, err
	}
	if who == nil {
		return nil, denied()
	}
	flow := object{"currentVersionId": nil}
	currentID := "null"
	if current.Valid {
		currentID = id(current.Int64)
		flow["currentVersionId"] = currentID
	}
	out := object{"flow": flow, "key": key, "settings": settings, "actor": who, "now": timestamp(w.at)}
	if input.CurrentVersionID != nil && *input.CurrentVersionID != currentID {
		return out, nil
	}
	if w.enabled {
		if !current.Valid {
			return out, nil
		}
		def, err := findVersion(ctx, tx, "key=? AND id=? FOR UPDATE", key, current.Int64)
		if err != nil {
			return nil, err
		}
		out["current"] = object{"state": def.State, "firstUsedAt": timestamp(def.FirstUsed)}
		if def.State != "ready" || (def.FirstUsed == nil && settings["enabled"] == false && settings["revision"] == 0) {
			return out, nil
		}
		if problems := s.versionProblems(ctx, def); len(problems) > 0 {
			return nil, definitionIssues(problems)
		}
	}
	if settings["revision"] != w.revision {
		return out, nil
	}
	w.expected = object{}
	for k, v := range settings {
		w.expected[k] = v
	}
	if settings["enabled"] != w.enabled {
		w.expected["enabled"] = w.enabled
		w.expected["revision"] = w.revision + 1
		w.expected["updatedBy"] = who
		w.expected["updatedAt"] = out["now"]
	}
	return out, nil
}

func (w *SettingsWrite) Finish(ctx context.Context, status int, body *string) error {
	if status >= 400 {
		return nil
	}
	var envelope struct{ Data object }
	if status != http.StatusOK || w.expected == nil || body == nil || json.Unmarshal([]byte(*body), &envelope) != nil {
		return errors.New("missing verified approval settings")
	}
	w.expected["revision"] = float64(asInt(w.expected["revision"]))
	if asObject(w.expected["updatedBy"]) == nil {
		w.expected["updatedBy"] = nil
	}
	if !reflect.DeepEqual(envelope.Data, w.expected) {
		return errors.New("approval settings response mismatch")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := setEnabledAt(ctx, w.tx, w.key, w.actor, w.enabled, w.revision, w.at); err != nil {
		return err
	}
	err := w.tx.Commit()
	w.tx = nil
	return err
}
