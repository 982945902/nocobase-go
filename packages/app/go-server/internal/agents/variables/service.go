// Package variables stores and delivers scoped Agents environment variables.
package variables

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

const (
	variablePurpose = "@nocobase/app-plugin-agents/variables"
	modelKeyPurpose = "@nocobase/app-plugin-agents/model-service-keys"
	isoMillis       = "2006-01-02T15:04:05.000Z"
)

var variableName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)

type Target struct {
	Scope   string `json:"scope"`
	ScopeID string `json:"scopeId"`
}

type Ref struct {
	Scope   string `json:"scope"`
	ScopeID string `json:"scopeId"`
	Name    string `json:"name"`
}

type Value struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Conn is the run or job transaction, or a database for read-only operations.
type Conn interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type Service struct {
	db            *sql.DB
	pg            bool
	box, modelBox secrets.Keyring
	cliPrefix     string
	generateID    func() (string, error)
}

func NewService(db *sql.DB, keys []config.SecretKey, generators ...func() (string, error)) *Service {
	// An invalid configuration leaves the keyrings unready, so metadata and runner-only variables still work.
	box, _ := secrets.New(keys, variablePurpose)
	modelBox, _ := secrets.New(keys, modelKeyPurpose)
	generateID := func() (string, error) {
		id, err := uuid.NewV7()
		return id.String(), err
	}
	if len(generators) > 0 && generators[0] != nil {
		generateID = generators[0]
	}
	return &Service{db: db, pg: database.IsPostgres(db), box: box, modelBox: modelBox, generateID: generateID}
}

type info struct {
	Name            string    `json:"name"`
	TeamRunnersOnly *bool     `json:"teamRunnersOnly,omitempty"`
	FromRunner      bool      `json:"fromRunner,omitempty"`
	UpdatedAt       timestamp `json:"updatedAt"`
	UpdatedByID     *string   `json:"updatedById"`
	UpdatedByName   *string   `json:"updatedByName"`
}

type timestamp string

func (t *timestamp) Scan(src any) error {
	switch value := src.(type) {
	case time.Time:
		*t = timestamp(value.UTC().Format(isoMillis))
	case string:
		*t = timestamp(value)
	case []byte:
		*t = timestamp(value)
	default:
		return errors.New("invalid variable timestamp")
	}
	return nil
}

func problem(status apierror.Status, code, message string) *apierror.Error {
	return apierror.New(apierror.Options{Status: status, Reason: code, Domain: "agents", Message: message})
}

func invalid(message, reason string) *apierror.Error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_REQUEST", Domain: "agents", Message: message, Metadata: map[string]any{"reason": reason}})
}

func keyError(err error) error {
	if errors.Is(err, secrets.ErrNotConfigured) {
		return problem(apierror.Unavailable, "SECRETS_KEY_MISSING", "Secrets need a key: set secrets.keys in the application configuration, or SECRETS_KEYS in the environment.")
	}
	return err
}

func checkName(name, cliPrefix string) error {
	if !variableName.MatchString(name) {
		return invalid("A variable name uses upper-case letters, digits and underscores, and does not start with a digit.", "pattern")
	}
	switch name {
	case "PATH", "HOME", "TMPDIR", "TMP", "TEMP", "SHELL", "USER":
		return invalid(name+" is reserved.", "reserved")
	}
	for _, prefix := range []string{"NOCOBASE_RUNNER_", "AGENT_RUN_", "GIT_", cliPrefix} {
		if prefix != "" && strings.HasPrefix(name, prefix) {
			return invalid(name+" is reserved.", "reserved")
		}
	}
	return nil
}

// ModelKey opens the configured credential for the named model service.
func (s *Service) ModelKey(ctx context.Context, conn Conn, name string) (string, error) {
	var sealed sql.NullString
	err := conn.QueryRowContext(ctx, `SELECT "api_key_encrypted" FROM "ag_model_services" WHERE "name" = ?`, name).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !sealed.Valid) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	value, err := s.modelBox.Open(sealed.String, name)
	return value, keyError(err)
}

func (s *Service) open(target Target, name, sealed string) (string, error) {
	value, err := s.box.Open(sealed, target.Scope, target.ScopeID, name)
	return value, keyError(err)
}

func list(ctx context.Context, conn Conn, target Target, name string) ([]info, error) {
	query := `SELECT entry."name", entry.team_only, entry.from_runner, entry."updated_at", entry."updated_by_id", person."name"
		FROM (SELECT "name", "team_runners_only" AS team_only, 0 AS from_runner, "updated_at", "updated_by_id"
		      FROM "ag_secrets" WHERE "scope" = ? AND "scope_id" = ?
		      UNION ALL
		      SELECT "name", NULL, 1, "updated_at", "updated_by_id"
		      FROM "ag_runner_variables" WHERE "scope" = ? AND "scope_id" = ?) entry
		LEFT JOIN "user" person ON person."id" = entry."updated_by_id"`
	args := []any{target.Scope, target.ScopeID, target.Scope, target.ScopeID}
	if name != "" {
		query += ` WHERE entry."name" = ?`
		args = append(args, name)
	}
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []info{}
	for rows.Next() {
		var item info
		var teamOnly sql.NullBool
		if err := rows.Scan(&item.Name, &teamOnly, &item.FromRunner, &item.UpdatedAt, &item.UpdatedByID, &item.UpdatedByName); err != nil {
			return nil, err
		}
		if !item.FromRunner {
			item.TeamRunnersOnly = &teamOnly.Bool
		}
		items = append(items, item)
	}
	if name == "" {
		// Variable names are ASCII. Keep their order independent of database collation.
		slices.SortFunc(items, func(a, b info) int { return cmp.Compare(a.Name, b.Name) })
	}
	return items, rows.Err()
}

func (s *Service) now() any {
	now := time.Now().UTC().Truncate(time.Millisecond)
	if s.pg || database.IsMySQL(s.db) || database.IsOracle(s.db) {
		return now
	}
	return now.Format(isoMillis)
}

func (s *Service) mutate(ctx context.Context, target Target, fn func(*sql.Tx) error) error {
	if database.IsMySQL(s.db) {
		_, err := MySQLLockedMutation(ctx, s.db, "agent-variables:"+target.Scope+":"+target.ScopeID, func(tx *sql.Tx) (struct{}, error) {
			return struct{}{}, fn(tx)
		})
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.pg {
		// Serialize switches between stored and runner-supplied values, which live in separate tables.
		key := target.Scope + ":" + target.ScopeID
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, key); err != nil {
			return err
		}
	} else if database.IsOracle(s.db) {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE "ag_secrets" IN SHARE ROW EXCLUSIVE MODE WAIT 10`); err != nil {
			return err
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type setInput struct {
	Value           *string
	TeamRunnersOnly *bool
	FromRunner      bool
}

func (s *Service) set(ctx context.Context, target Target, name, userID string, body setInput) (*info, error) {
	if body.FromRunner {
		if body.Value != nil {
			return nil, invalid("A variable taken from the runner has no value here; leave the value out.", "valueNotAllowed")
		}
		if body.TeamRunnersOnly != nil && *body.TeamRunnersOnly {
			return nil, invalid("A variable taken from the runner never leaves the runner; it cannot be for shared runners only.", "teamRunnersOnlyNotAllowed")
		}
	}
	if body.FromRunner || body.Value != nil {
		if err := checkName(name, s.cliPrefix); err != nil {
			return nil, err
		}
	}
	var sealed *string
	if body.Value != nil {
		if len(*body.Value) > 8192 {
			return nil, invalid("The value is larger than 8 KB.", "tooLong")
		}
		value, err := s.box.Seal(*body.Value, target.Scope, target.ScopeID, name)
		if err != nil {
			return nil, keyError(err)
		}
		sealed = &value
	}
	var updated *info
	err := s.mutate(ctx, target, func(tx *sql.Tx) error {
		var stored, taken bool
		err := tx.QueryRowContext(ctx, `SELECT MAX(stored), MAX(taken) FROM (
			SELECT COUNT(*) AS stored, 0 AS taken FROM "ag_secrets" WHERE "scope" = ? AND "scope_id" = ? AND "name" = ?
			UNION ALL SELECT 0, COUNT(*) FROM "ag_runner_variables" WHERE "scope" = ? AND "scope_id" = ? AND "name" = ?) existing`,
			target.Scope, target.ScopeID, name, target.Scope, target.ScopeID, name).Scan(&stored, &taken)
		if err != nil {
			return err
		}
		if !body.FromRunner && sealed == nil {
			if taken {
				return invalid("This variable is taken from the runner; give it a value to keep one here instead.", "valueRequired")
			}
			if !stored {
				return invalid("A new variable needs a value.", "valueRequired")
			}
		}
		if err := s.writeVariable(ctx, tx, target, name, userID, stored, taken, body, sealed); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, target, "set", []string{name}, &userID, nil, nil, nil); err != nil {
			return err
		}
		change := "added"
		if stored || taken {
			change = "changed"
		}
		if err := s.noteChange(ctx, tx, target, name, change, userID); err != nil {
			return err
		}
		items, err := list(ctx, tx, target, name)
		if len(items) > 0 {
			updated = &items[0]
		}
		return err
	})
	return updated, err
}

func (s *Service) writeVariable(ctx context.Context, tx *sql.Tx, target Target, name, userID string, stored, taken bool, input setInput, sealed *string) error {
	now := s.now()
	if input.FromRunner {
		if stored {
			if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_secrets" WHERE "scope" = ? AND "scope_id" = ? AND "name" = ?`, target.Scope, target.ScopeID, name); err != nil {
				return err
			}
		}
		if taken {
			_, err := tx.ExecContext(ctx, `UPDATE "ag_runner_variables" SET "updated_by_id" = ?, "updated_at" = ? WHERE "scope" = ? AND "scope_id" = ? AND "name" = ?`, userID, now, target.Scope, target.ScopeID, name)
			return err
		}
		id, err := s.generateID()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO "ag_runner_variables" ("id", "scope", "scope_id", "name", "created_by_id", "updated_by_id", "created_at", "updated_at")
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, target.Scope, target.ScopeID, name, userID, userID, now, now)
		return err
	}
	if taken {
		if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_runner_variables" WHERE "scope" = ? AND "scope_id" = ? AND "name" = ?`, target.Scope, target.ScopeID, name); err != nil {
			return err
		}
	}
	if stored {
		query := `UPDATE "ag_secrets" SET "updated_by_id" = ?, "updated_at" = ?`
		args := []any{userID, now}
		if sealed != nil {
			query += `, "value_encrypted" = ?`
			args = append(args, *sealed)
		}
		if input.TeamRunnersOnly != nil {
			query += `, "team_runners_only" = ?`
			args = append(args, *input.TeamRunnersOnly)
		}
		_, err := tx.ExecContext(ctx, query+` WHERE "scope" = ? AND "scope_id" = ? AND "name" = ?`, append(args, target.Scope, target.ScopeID, name)...)
		return err
	}
	id, err := s.generateID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "ag_secrets" ("id", "scope", "scope_id", "name", "value_encrypted", "team_runners_only", "created_by_id", "updated_by_id", "created_at", "updated_at")
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, target.Scope, target.ScopeID, name, sealed, input.TeamRunnersOnly != nil && *input.TeamRunnersOnly, userID, userID, now, now)
	return err
}

func (s *Service) remove(ctx context.Context, target Target, name, userID string) error {
	return s.mutate(ctx, target, func(tx *sql.Tx) error {
		stored, err := tx.ExecContext(ctx, `DELETE FROM "ag_secrets" WHERE "scope" = ? AND "scope_id" = ? AND "name" = ?`, target.Scope, target.ScopeID, name)
		if err != nil {
			return err
		}
		taken, err := tx.ExecContext(ctx, `DELETE FROM "ag_runner_variables" WHERE "scope" = ? AND "scope_id" = ? AND "name" = ?`, target.Scope, target.ScopeID, name)
		if err != nil {
			return err
		}
		storedCount, err := stored.RowsAffected()
		if err != nil {
			return err
		}
		takenCount, err := taken.RowsAffected()
		if err != nil {
			return err
		}
		if storedCount+takenCount == 0 {
			return problem(apierror.NotFoundStatus, "VARIABLE_NOT_FOUND", "Variable not found.")
		}
		if err := s.audit(ctx, tx, target, "delete", []string{name}, &userID, nil, nil, nil); err != nil {
			return err
		}
		return s.noteChange(ctx, tx, target, name, "removed", userID)
	})
}

func (s *Service) noteChange(ctx context.Context, conn Conn, target Target, name, change, userID string) error {
	if target.Scope != "agent" {
		return nil
	}
	changes, err := json.Marshal([]map[string]string{{"field": "variable", "name": name, "change": change}})
	if err != nil {
		return err
	}
	id, err := s.generateID()
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO "ag_agent_changes" ("id", "agent_id", "revision", "action", "actor_user_id", "changes", "created_at")
		SELECT ?, "id", "revision", 'variables', ?, ?, ? FROM "ag_agents" WHERE "id" = ?`, id, userID, string(changes), s.now(), target.ScopeID)
	return err
}
