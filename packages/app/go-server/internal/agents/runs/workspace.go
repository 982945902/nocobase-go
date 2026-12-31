package runs

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf16"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

// RegisterWorkspace registers the personal and settings workspace reset routes.
func RegisterWorkspace(mux *http.ServeMux, h *host.Host) error {
	const path = "/agents/workspaces/{subjectKind}/{subjectId}/reset"
	mux.HandleFunc("POST /api/me"+path, apierror.HandlerFunc(workspaceReset(h, true)))
	mux.HandleFunc("POST /api/settings"+path, apierror.HandlerFunc(workspaceReset(h, false)))
	return nil
}

func workspaceReset(h *host.Host, personal bool) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		actor, err := workspaceResetActor(h, r, personal)
		if err != nil {
			return err
		}
		kind, id := r.PathValue("subjectKind"), r.PathValue("subjectId")
		if personal {
			var runID string
			err = h.DB.QueryRowContext(ctx, `SELECT "id" FROM "ag_runs" WHERE "agent_type"<>'online' AND "subject_kind"=? AND "subject_id"=? AND ("actor_user_id"=? OR "owner_user_id"=?)`, kind, id, actor, actor).Scan(&runID)
			if errors.Is(err, sql.ErrNoRows) {
				return failure(apierror.PermissionDenied, "FORBIDDEN", "Only someone who started work on it may reset its working directory.")
			}
			if err != nil {
				return err
			}
		}
		if err := validateWorkspaceParams(kind, id); err != nil {
			return err
		}
		if err := transact(ctx, h.DB, func(tx *sql.Tx) error {
			return requestWorkspaceReset(ctx, tx, kind, id, actor, instant(), h.GenerateID)
		}); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func workspaceResetActor(h *host.Host, r *http.Request, personal bool) (string, error) {
	if strings.HasPrefix(r.Header.Get("x-nocobase-run-token"), "fgr_") && h.ResolveRun != nil {
		runID, actor, actions, err := h.ResolveRun(r)
		if err != nil {
			return "", err
		}
		if runID == "" {
			return "", invalidToken()
		}
		if personal || !slices.Contains(actions, "agents.agents/manage") {
			return "", apierror.New(apierror.Options{
				Status: apierror.PermissionDenied, Domain: "authentication", Reason: "CREDENTIAL_NOT_ACCEPTED",
				Message: "This endpoint does not accept this credential.",
			})
		}
		return actor.ID, nil
	}

	resolve := h.Permissions
	if personal && r.Header.Get(apikeys.Header) == "" {
		resolve = h.Person
	}
	permissions, err := resolve(r)
	if err != nil {
		return "", err
	}
	if personal {
		if permissions.CredentialFollowsPerson() {
			return "", failure(apierror.PermissionDenied, "FORBIDDEN", "Sign in to change personal settings.")
		}
		if permissions.IsCredential() {
			return "", apierror.New(apierror.Options{
				Status: apierror.PermissionDenied, Domain: "authentication", Reason: "SCOPED_KEY_FORBIDDEN",
				Message: "This endpoint does not accept scoped API keys or service-account keys.",
			})
		}
	} else if !permissions.Can(r.Context(), authorization.ActionAccess("agents.agents", "manage")) {
		return "", failure(apierror.PermissionDenied, "FORBIDDEN", "This needs agents.agents manage permission.")
	}
	return permissions.Principal().ID, nil
}

func validateWorkspaceParams(kind, id string) error {
	var issues []apierror.InputIssue
	for _, param := range []struct{ name, value string }{{"subjectKind", kind}, {"subjectId", id}} {
		length := 0
		for _, character := range param.value {
			length += utf16.RuneLen(character)
		}
		switch {
		case length == 0:
			issues = append(issues, apierror.InputIssue{Path: []any{param.name}, Code: "too_small", Message: "Too small: expected string to have >=1 characters"})
		case length > 200:
			issues = append(issues, apierror.InputIssue{Path: []any{param.name}, Code: "too_big", Message: "Too big: expected string to have <=200 characters"})
		}
	}
	if len(issues) > 0 {
		return apierror.InvalidInput(issues)
	}
	return nil
}

func requestWorkspaceReset(ctx context.Context, tx *sql.Tx, kind, id, actor, at string, generators ...func() (string, error)) error {
	resetID, err := runIDGenerator(generators...)()
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO "ag_workspace_resets"("id","subject_kind","subject_id","requested_by_id","requested_at") VALUES(?,?,?,?,?)`, resetID, kind, id, nullable(actor), database.UTCDateTime(at)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE "ag_sessions" SET "poisoned"=TRUE,"updated_at"=? WHERE "subject_kind"=? AND "subject_id"=?`, database.UTCDateTime(at), kind, id)
	return err
}

// consumeWorkspaceResets marks every pending request as delivered within the claim transaction.
func consumeWorkspaceResets(ctx context.Context, tx *sql.Tx, kind, id, runID, at string) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE "ag_workspace_resets" SET "consumed_by_run_id"=?,"consumed_at"=? WHERE "subject_kind"=? AND "subject_id"=? AND "consumed_at" IS NULL`, runID, database.UTCDateTime(at), kind, id)
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	return count > 0, err
}
