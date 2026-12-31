package notification

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

func isStoreConflict(err error) bool {
	var e *apierror.Error
	return errors.As(err, &e) && e.Payload("").Reason == "CONFIG_REVISION_CONFLICT"
}

func (s *Service) email(ctx context.Context, user string) (string, error) {
	var email string
	err := s.db.QueryRowContext(ctx, `SELECT "email" FROM "user" WHERE "id"=? AND "deleted_at" IS NULL AND "disabled_at" IS NULL`, user).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return email, err
}

type preferenceKey struct{ kind, channel string }

func (s *Service) preferences(ctx context.Context, user string) (map[preferenceKey]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT "kind","channel_type","enabled" FROM "notification_preferences" WHERE "user_id"=?`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := map[preferenceKey]bool{}
	for rows.Next() {
		var key preferenceKey
		var enabled bool
		if err = rows.Scan(&key.kind, &key.channel, &enabled); err != nil {
			return nil, err
		}
		values[key] = enabled
	}
	return values, rows.Err()
}

func preferenceEnabled(policy string, values map[preferenceKey]bool, key preferenceKey) bool {
	if policy == "required" {
		return true
	}
	if enabled, ok := values[key]; ok {
		return enabled
	}
	return policy == "on"
}

func (s *Service) reachable(data storedSettings) map[string]bool {
	types := map[string]bool{}
	for _, c := range s.channels(data) {
		if !c.Enabled {
			continue
		}
		if s.resolvesUsers(c) {
			types[s.registry.family(c.Type)] = true
		}
	}
	return types
}

func (s *Service) preferenceView(ctx context.Context, user string) (map[string]any, error) {
	data, _, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	values, err := s.preferences(ctx, user)
	if err != nil {
		return nil, err
	}
	email, err := s.email(ctx, user)
	if err != nil {
		return nil, err
	}
	types := s.reachable(data)
	configured := s.channels(data)
	items := []map[string]any{}
	groups := []map[string]any{}
	categories := make(map[string]bool)
	for _, k := range s.registry.allKinds() {
		if k.ID == invitationKind && k.Contributor == invitationContributor {
			continue
		}
		channels := []map[string]any{}
		policies := s.kindPolicies(k, configured)
		for _, family := range keys(policies) {
			if !types[family] {
				continue
			}
			if !categories[k.CategoryKey] {
				categories[k.CategoryKey] = true
				groups = append(groups, map[string]any{"categoryKey": k.CategoryKey, "category": k.Category})
			}
			policy := policies[family]
			if policy == "sender" {
				continue
			}
			channels = append(channels, map[string]any{"type": family, "policy": policy, "adjustable": policy != "required", "enabled": preferenceEnabled(policy, values, preferenceKey{k.ID, family})})
		}
		if len(channels) == 0 {
			continue
		}
		item := map[string]any{"id": k.ID, "contributor": k.Contributor, "name": k.Name, "category": k.Category, "categoryKey": k.CategoryKey, "channels": channels}
		if k.Trigger != nil {
			item["trigger"] = k.Trigger
		}
		items = append(items, item)
	}
	out := map[string]any{"kinds": items, "categories": groups, "channelTypes": keys(types)}
	if email != "" {
		out["email"] = email
	}
	return out, nil
}

func (s *Service) getPreferencesRoute(w http.ResponseWriter, r request) error {
	w.Header().Set("Cache-Control", "no-store")
	data, err := s.preferenceView(r.Context(), r.userID)
	if err != nil {
		return err
	}
	return respond(w, 200, data, nil)
}

func (s *Service) updatePreferencesRoute(w http.ResponseWriter, r request) error {
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		Items []struct {
			Kind    string `json:"kind"`
			Channel string `json:"channelType"`
			Enabled *bool  `json:"enabled"`
		} `json:"items"`
	}
	if err := input(w, r, &body); err != nil {
		return err
	}
	if body.Items == nil {
		return problem(apierror.InvalidArgument, "INVALID_INPUT", "Provide between 1 and 500 notification preferences.")
	}
	if len(body.Items) == 0 {
		return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{"items"}, Message: "Too small: expected array to have >=1 items", Code: "too_small"}})
	}
	if len(body.Items) > 500 {
		return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{"items"}, Message: "Too big: expected array to have <=500 items", Code: "too_big"}})
	}
	if err := s.allow(w, r, "preferencesUpdate"); err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.dbTime(time.Now())
	query := `INSERT INTO "notification_preferences" ("id","user_id","kind","channel_type","enabled","created_at","updated_at") VALUES (?,?,?,?,?,?,?)`
	isMySQL, isOracle := database.IsMySQL(s.db), database.IsOracle(s.db)
	if isMySQL {
		query += ` ON DUPLICATE KEY UPDATE "enabled"=?,"updated_at"=?`
	} else if !isOracle {
		query += ` ON CONFLICT ("user_id","kind","channel_type") DO UPDATE SET "enabled"=excluded."enabled","updated_at"=excluded."updated_at"`
	}
	for index, item := range body.Items {
		k, ok := s.registry.kind(item.Kind)
		policy := k.Channels[item.Channel]
		if !ok || policy == "" || policy == "sender" || item.Enabled == nil {
			return preferenceError(index, "NOTIFICATION_PREFERENCE_UNKNOWN", "This notification has no such channel.")
		}
		if policy == "required" {
			return preferenceError(index, "NOTIFICATION_PREFERENCE_REQUIRED", "This notification is always sent on this channel; it cannot be turned off.")
		}
		var enabled any = *item.Enabled
		if isOracle {
			flag := 0
			if *item.Enabled {
				flag = 1
			}
			enabled = flag
		}
		args := []any{uuid.NewString(), r.userID, item.Kind, item.Channel, enabled, now, now}
		if isMySQL {
			args = append(args, enabled, now)
		}
		_, err = tx.ExecContext(ctx, query, args...)
		if isOracle && oracleDuplicate(err) {
			_, err = tx.ExecContext(ctx, `UPDATE "notification_preferences" SET "enabled"=?,"updated_at"=? WHERE "user_id"=? AND "kind"=? AND "channel_type"=?`, enabled, now, r.userID, item.Kind, item.Channel)
		}
		if err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return s.getPreferencesRoute(w, r)
}

func preferenceError(index int, reason, message string) error {
	return apierror.New(apierror.Options{
		Status: apierror.InvalidArgument, Reason: reason, Domain: "notifications", Message: message,
		FieldViolations: []apierror.FieldViolation{{Field: fmt.Sprintf("items.%d", index), Description: message}},
	})
}

// Notify resolves configured channels and recipient preferences for a registered kind.
func (s *Service) Notify(ctx context.Context, userID string, input Dispatch) (Result, error) {
	input.audienceID = userID
	kind, ok := s.registry.kind(input.Kind)
	if !ok {
		return Result{}, kindNotFound()
	}
	settings, _, err := s.settings(ctx)
	if err != nil {
		return Result{}, err
	}
	var prefs map[preferenceKey]bool
	if !kind.ConfiguredSenderChannels {
		prefs, err = s.preferences(ctx, userID)
		if err != nil {
			return Result{}, err
		}
	}
	channels := s.channels(settings)
	targets := []target{}
	selected := map[string]bool{}
	for _, name := range keys(channels) {
		channel := channels[name]
		if !channel.Enabled {
			continue
		}
		family := s.registry.family(channel.Type)
		policy := kind.Channels[family]
		if !kind.ConfiguredSenderChannels {
			if selected[family] || policy == "" || policy == "sender" || !preferenceEnabled(policy, prefs, preferenceKey{kind.ID, family}) {
				continue
			}
			if !s.resolvesUsers(channel) {
				continue
			}
			selected[family] = true
		}
		recipients, err := s.recipients(ctx, channel, userID)
		if err != nil {
			return Result{}, err
		}
		if len(recipients) == 0 {
			continue
		}
		message := map[string]any{"category": fmt.Sprint(kind.Category)}
		for key, value := range input.Message {
			message[key] = value
		}
		if rendered := input.Rendered[family]; rendered != nil {
			for field, value := range rendered {
				message[field] = value
			}
		} else {
			locale := text(input.Context["locale"])
			if locale == "" {
				locale = s.options.DefaultLocale
			}
			_, defaults, overrides, _ := s.edition(settings, kind, family, locale)
			for field, value := range defaults {
				if override := overrides[field]; override != "" {
					value = override
				}
				if message[field] == nil {
					message[field] = renderTemplate(value, input.Context)
				}
			}
		}
		for _, recipient := range recipients {
			composed, err := s.compose(ctx, channel, message, recipient)
			if err != nil {
				return Result{}, err
			}
			targets = append(targets, target{channel, recipient, composed})
		}
	}
	if input.IdempotencyKey != "" {
		input.IdempotencyKey = strings.TrimSpace(input.IdempotencyKey)
	}
	return s.dispatch(ctx, input, targets)
}
