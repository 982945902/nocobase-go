package runs

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const staleComment = "The comment belongs to an earlier owner assignment."

func subjectBinding(h *host.Host, kind string) host.SubjectBinding {
	if h == nil {
		return host.SubjectBinding{}
	}
	return h.Subjects[kind]
}

func responsibility(ctx context.Context, c connection, h *host.Host, kind, id string) (host.Responsibility, error) {
	if resolve := subjectBinding(h, kind).Responsibility; resolve != nil {
		return resolve(ctx, c, id)
	}
	if kind != "conversation" {
		return host.Responsibility{}, nil
	}
	var owner string
	err := c.QueryRowContext(ctx, `SELECT "user_id" FROM "ag_conversations" WHERE "id"=?`, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return host.Responsibility{}, nil
	}
	// A conversation is owned by the person who created it. Public subjects
	// with transferable responsibility supply their own assignment version.
	return host.Responsibility{UserID: owner, AssignmentKey: owner}, err
}

func selectEnqueueIdentity(ctx context.Context, c connection, h *host.Host, in *EnqueueInput) error {
	causeID := first(in.CausedByRunID, in.ParentRunID)
	if causeID != "" && (h != nil || in.Comment) {
		cause, err := lookup(ctx, c, `"ag_runs"`, causeID, "Run")
		if err != nil {
			return err
		}
		if cause["comment_root_run_id"] != nil || in.CausedByRunID != "" {
			in.RequestedByUserID = first(text(cause["requested_by_user_id"]), text(cause["actor_user_id"]))
		}
		if cause["comment_root_run_id"] != nil && !in.Comment {
			if cause["subject_kind"] != in.SubjectKind || cause["subject_id"] != in.SubjectID {
				return invalid("A comment authorization cannot cross subjects.")
			}
			root, current, err := commentAuthority(ctx, c, h, cause)
			if err != nil {
				return err
			}
			if !current {
				return failure(apierror.FailedPrecondition, "RUN_REQUEST_SETTLED", staleComment)
			}
			in.commentRootID, in.commentExecution, in.commentOwnerKey = text(root["id"]), text(root["comment_execution"]), text(root["comment_owner_key"])
			in.OwnerUserID, in.ActorUserID = text(root["owner_user_id"]), text(root["actor_user_id"])
			in.ConfirmedByUserID = text(root["confirmed_by_user_id"])
		}
	}
	if in.Comment {
		owner, err := responsibility(ctx, c, h, in.SubjectKind, in.SubjectID)
		if err != nil {
			return err
		}
		if owner.UserID == "" || owner.AssignmentKey == "" {
			return noIdentity("noOwner")
		}
		in.InputType = "comment"
		in.ActorUserID, in.OwnerUserID = owner.UserID, owner.UserID
		in.commentExecution, in.commentOwnerKey = "owner", owner.AssignmentKey
		in.ConfirmedByUserID = ""
	}
	if in.commentExecution != "" {
		in.ResponsibleUserID = ""
	}
	resolve := subjectBinding(h, in.SubjectKind).ActsAs
	if resolve == nil {
		return nil
	}
	identity, err := resolve(ctx, c, host.SubjectIdentityInput{
		SubjectID: in.SubjectID, AgentID: in.AgentID, ActorUserID: in.ActorUserID,
		CausedByRunID: causeID, CommentExecution: in.commentExecution,
		Inputs: []host.SubjectInput{{Type: in.InputType, ActorKind: in.InputActorKind, ActorID: in.InputActorID, ActorName: in.InputActorName, Text: in.Text, Payload: in.Payload}},
	})
	if err != nil || identity == nil {
		return err
	}
	if identity.ActorUserID == "" {
		return noIdentity(identity.Reason)
	}
	if in.commentExecution == "" {
		in.ActorUserID, in.OwnerUserID = identity.ActorUserID, identity.ActorUserID
		in.ResponsibleUserID = ""
	}
	return nil
}

func noIdentity(reason string) error {
	return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Domain: "agents", Reason: "FORBIDDEN", Message: "The subject has no valid execution identity.", Metadata: object{"identityReason": first(reason, "noOwner")}})
}

// commentAuthority resolves the immutable root and compares its assignment with
// the subject's current responsibility. Both the owner and version must match.
func commentAuthority(ctx context.Context, c connection, h *host.Host, run object) (object, bool, error) {
	rootID := text(run["comment_root_run_id"])
	if rootID == "" {
		return nil, true, nil
	}
	root := run
	if rootID != text(run["id"]) {
		var err error
		root, err = one(ctx, c, `SELECT * FROM "ag_runs" WHERE "id"=?`, rootID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	if root["comment_root_run_id"] != rootID || root["subject_kind"] != run["subject_kind"] || root["subject_id"] != run["subject_id"] || root["comment_owner_key"] != run["comment_owner_key"] {
		return nil, false, nil
	}
	current, err := responsibility(ctx, c, h, text(root["subject_kind"]), text(root["subject_id"]))
	return root, current.UserID != "" && current.AssignmentKey != "" && root["owner_user_id"] == current.UserID && root["comment_owner_key"] == current.AssignmentKey, err
}

func subjectInput(row object) host.SubjectInput {
	return host.SubjectInput{ID: text(row["id"]), At: text(row["created_at"]), Type: text(row["type"]), ActorKind: text(row["actor_kind"]), ActorID: text(row["actor_id"]), ActorName: text(row["actor_name"]), Text: text(row["text"]), Payload: decoded(row["payload"])}
}

func copiedInput(row object) EnqueueInput {
	in := EnqueueInput{InputType: text(row["type"]), InputActorKind: text(row["actor_kind"]), InputActorID: text(row["actor_id"]), InputActorName: text(row["actor_name"]), Text: text(row["text"])}
	if row["payload"] != nil {
		in.Payload = obj(row["payload"])
	}
	return in
}

func retryIdentity(ctx context.Context, tx *sql.Tx, h *host.Host, run object, inputs []object, in *EnqueueInput) (object, error) {
	binding := subjectBinding(h, in.SubjectKind)
	rootID := text(run["comment_root_run_id"])
	var origin object
	if rootID != "" {
		root, current, err := commentAuthority(ctx, tx, h, run)
		if err != nil {
			return nil, err
		}
		if root == nil {
			return nil, settledComment()
		}
		in.commentRootID, in.commentExecution, in.commentOwnerKey = rootID, text(run["comment_execution"]), text(root["comment_owner_key"])
		in.RequestedByUserID = first(text(run["requested_by_user_id"]), text(run["actor_user_id"]))
		in.OwnerUserID = text(root["owner_user_id"])
		if !current {
			owner, err := responsibility(ctx, tx, h, in.SubjectKind, in.SubjectID)
			if err != nil {
				return nil, err
			}
			if owner.UserID == "" || owner.AssignmentKey == "" {
				return nil, noIdentity("noOwner")
			}
			in.commentRootID, in.OwnerUserID, in.commentOwnerKey = "", owner.UserID, owner.AssignmentKey
			if in.commentExecution == "requester" && in.ActorUserID != run["actor_user_id"] {
				in.commentExecution = "owner"
			}
			origins := inputs
			if rootID != run["id"] {
				origins, err = query(ctx, tx, `SELECT * FROM "ag_run_inputs" WHERE "run_id"=? AND "type"='comment' ORDER BY "created_at","id"`, rootID)
				if err != nil {
					return nil, err
				}
			}
			origin = commentSource(origins)
		}
	} else if binding.Responsibility != nil {
		for _, row := range inputs {
			if row["type"] == "comment" && (row["actor_kind"] != "user" || row["actor_id"] != run["owner_user_id"] || obj(row["payload"])["byAgent"] == true) {
				return nil, failure(apierror.FailedPrecondition, "RUN_NOT_RETRYABLE", "Post the comment again to start a new authorized comment chain.")
			}
		}
	}
	if binding.ActsAs != nil {
		args := host.SubjectIdentityInput{SubjectID: in.SubjectID, AgentID: in.AgentID, ActorUserID: text(run["actor_user_id"]), CausedByRunID: text(run["retry_of_run_id"]), CommentExecution: in.commentExecution, Inputs: make([]host.SubjectInput, len(inputs))}
		for i, row := range inputs {
			args.Inputs[i] = subjectInput(row)
		}
		identity, err := binding.ActsAs(ctx, tx, args)
		if err != nil {
			return nil, err
		}
		if identity != nil {
			if identity.ActorUserID == "" {
				return nil, noIdentity(identity.Reason)
			}
			in.ActorUserID = identity.ActorUserID
			if rootID == "" {
				in.OwnerUserID = identity.ActorUserID
			}
		}
	}
	if in.commentExecution == "requester" {
		in.ActorUserID = text(run["actor_user_id"])
	}
	return origin, nil
}

func refreshQueuedIdentity(ctx context.Context, tx *sql.Tx, h *host.Host, run object, now time.Time) (object, error) {
	root, current, err := commentAuthority(ctx, tx, h, run)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, invalidateComment(ctx, tx, run, now)
	}
	resolve := subjectBinding(h, text(run["subject_kind"])).ActsAs
	if resolve == nil || run["dispatched_at"] != nil || number(run["attempt"]) > 1 || len(array(run["execution_history"])) > 0 {
		return run, nil
	}
	rows, err := query(ctx, tx, `SELECT * FROM "ag_run_inputs" WHERE "run_id"=? ORDER BY "created_at","id"`, run["id"])
	if err != nil {
		return nil, err
	}
	in := host.SubjectIdentityInput{SubjectID: text(run["subject_id"]), AgentID: text(run["agent_id"]), ActorUserID: text(run["actor_user_id"]), CausedByRunID: first(text(run["parent_run_id"]), text(run["retry_of_run_id"])), CommentExecution: text(run["comment_execution"]), Inputs: make([]host.SubjectInput, 0, len(rows))}
	for _, row := range rows {
		input := subjectInput(row)
		if in.CausedByRunID == "" {
			in.CausedByRunID = text(obj(input.Payload)["causedByRunId"])
		}
		in.Inputs = append(in.Inputs, input)
	}
	identity, err := resolve(ctx, tx, in)
	if err != nil {
		return nil, err
	}
	if identity == nil {
		return run, nil
	}
	actor := identity.ActorUserID
	if actor == "" {
		_, err = runWork.finish(ctx, tx, run, "cancelled", "", first(identity.Reason, "noOwner"), now, false)
		if err == nil && root != nil {
			err = withdrawCommentRequests(ctx, tx, text(root["id"]), text(run["id"]), now)
		}
		return nil, err
	}
	if root != nil || run["actor_user_id"] == actor && run["owner_user_id"] == actor {
		return run, nil
	}
	requester := first(text(run["requested_by_user_id"]), text(run["actor_user_id"]))
	stmt := `UPDATE "ag_runs" SET "actor_user_id"=?,"owner_user_id"=?,"requested_by_user_id"=?,"updated_at"=?,"revision"="revision"+1`
	if run["actor_user_id"] != actor {
		stmt += `,"runner_preference"=(SELECT "runner_preference" FROM "ag_chat_preferences" WHERE "user_id"=?),"confirmed_by_user_id"=NULL,"failure_params"=NULL,"failure_reason"=NULL,"failure_detail"=NULL,"claim_failures"=0,"available_at"=CASE WHEN "claim_failures">0 OR "failure_reason" IS NOT NULL THEN NULL ELSE "available_at" END`
		_, err = tx.ExecContext(ctx, stmt+` WHERE "id"=?`, actor, actor, requester, database.UTCDateTime(timestamp(now)), actor, run["id"])
	} else {
		_, err = tx.ExecContext(ctx, stmt+` WHERE "id"=?`, actor, actor, requester, database.UTCDateTime(timestamp(now)), run["id"])
	}
	if err != nil {
		return nil, err
	}
	return lookup(ctx, tx, `"ag_runs"`, text(run["id"]), "Run")
}

func invalidateComment(ctx context.Context, tx *sql.Tx, run object, now time.Time) error {
	if _, err := runWork.finish(ctx, tx, run, "cancelled", "", staleComment, now, false); err != nil {
		return err
	}
	return withdrawCommentRequests(ctx, tx, text(run["comment_root_run_id"]), "", now)
}
