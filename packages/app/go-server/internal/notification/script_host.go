package notification

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"nocobase.local/server/internal/jobs"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

const PackageName = jobsScope

func (s *Service) BindDelivery(queue *jobs.Service, run func(context.Context, string) error) error {
	if s.keyError != nil {
		return s.keyError
	}
	if s.db == nil || !database.IsPostgres(s.db) || run == nil || s.jobs != nil || queue == nil {
		return errors.New("invalid notification job binding")
	}
	return s.configureJobs(queue, run)
}

func (s *Service) ScriptTransaction(ctx context.Context) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, nil)
}
func (s *Service) ScriptEnqueue(ctx context.Context, id string) error {
	if s.jobs == nil || id == "" {
		return errors.New("notification delivery queue unavailable")
	}
	return s.submit(ctx, id)
}
func (s *Service) ScriptStatusChanged() { s.statusChanged("", "") }
func (s *Service) ScriptAccount(r *http.Request, p *authorization.Permissions) (string, error) {
	actor := p.Principal()
	if actor.Type != authorization.UserPrincipal || actor.ID == "" || p.IsCredential() {
		return "", problem("UNAUTHENTICATED", "NOTIFICATION_AUTHENTICATION_REQUIRED", "Sign in to access notification preferences.")
	}
	var email string
	err := s.db.QueryRowContext(r.Context(), `SELECT "email" FROM "user" WHERE "id"=? AND "kind"='person' AND "disabled_at" IS NULL AND "deleted_at" IS NULL`, actor.ID).Scan(&email)
	return email, err
}

func (s *Service) ScriptRecipients(ctx context.Context, raw json.RawMessage) (any, error) {
	var input struct{ UserIDs []string }
	if json.Unmarshal(raw, &input) != nil || len(input.UserIDs) == 0 || len(input.UserIDs) > 500 {
		return nil, errors.New("invalid notification recipient page")
	}
	args := make([]any, len(input.UserIDs))
	for i, id := range input.UserIDs {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT "id",COALESCE("name",''),COALESCE("username",''),"email" FROM "user" u WHERE "deleted_at" IS NULL AND "id" IN (`+notifyPlaceholders(len(args))+`) AND EXISTS (SELECT 1 FROM "notification_deliveries" d WHERE d."channel_type"='in-app' AND d."recipient_key"=u."id")`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]string, 0, len(args))
	for rows.Next() {
		var id, name, username, email string
		if err := rows.Scan(&id, &name, &username, &email); err != nil {
			return nil, err
		}
		items = append(items, map[string]string{"id": id, "name": name, "username": username, "email": email})
	}
	return map[string]any{"items": items}, rows.Err()
}
