package runs

import (
	"context"
	"database/sql"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func subjectClaim(h *host.Host, run, agent, runner object, inputs []host.SubjectInput) host.SubjectClaim {
	app := appIdentity(h)
	claim := host.SubjectClaim{Run: runView(run), Agent: project(agent, "id name type owner_user_id tool status"), Inputs: inputs, AppName: text(app["name"]), CLI: runnerCLI(h, app)}
	if runner != nil {
		claim.Runner = project(runner, "id name trust owner_user_id os arch version")
		claim.Runner["features"] = strs(runner["features"])
		claim.Run["runnerId"], claim.Run["status"] = runner["id"], "dispatched"
		claim.Run["failureReason"], claim.Run["failureDetail"], claim.Run["failureParams"] = nil, nil, nil
	}
	return claim
}

func decideInputs(ctx context.Context, c connection, binding host.SubjectBinding, claim host.SubjectClaim) (map[string]bool, *host.SubjectRejection, error) {
	if binding.Admit != nil {
		rejection, err := binding.Admit(ctx, c, claim)
		if err != nil || rejection != nil {
			return nil, rejection, err
		}
	}
	selectIDs := binding.SelectInputs
	if claim.Runner != nil {
		selectIDs = binding.AssembleInputs
	}
	if selectIDs == nil {
		return nil, nil, nil
	}
	ids, err := selectIDs(ctx, c, claim)
	if err != nil {
		return nil, nil, err
	}
	selected := make(map[string]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	return selected, nil, nil
}

func mayAppend(ctx context.Context, c connection, h *host.Host, run, agent object, in EnqueueInput, now string) (bool, error) {
	binding := subjectBinding(h, in.SubjectKind)
	if binding.Admit == nil && binding.SelectInputs == nil {
		return true, nil
	}
	input := host.SubjectInput{At: now, Type: in.InputType, ActorKind: in.InputActorKind, ActorID: in.InputActorID, ActorName: in.InputActorName, Text: in.Text, Payload: inputPayload(in, text(run["id"]))}
	selected, refusal, err := decideInputs(ctx, c, binding, subjectClaim(h, run, agent, nil, []host.SubjectInput{input}))
	return refusal == nil && (selected == nil || selected[""]), err
}

type pendingBatch struct {
	kept            []object
	withheld, fresh []any
}

func pendingFor(ctx context.Context, c connection, h *host.Host, run, agent, runner object) (pendingBatch, *host.SubjectRejection, error) {
	rows, err := query(ctx, c, `SELECT * FROM "ag_run_inputs" WHERE "run_id"=? AND "handled_at" IS NULL ORDER BY "created_at","id"`, run["id"])
	if err != nil {
		return pendingBatch{}, nil, err
	}
	binding := subjectBinding(h, text(run["subject_kind"]))
	claiming := runner != nil
	check := binding.Admit != nil || claiming && binding.AssembleInputs != nil || !claiming && binding.SelectInputs != nil
	batch := pendingBatch{kept: rows[:0]}
	var candidates []host.SubjectInput
	for _, row := range rows {
		if claiming || row["delivered_at"] == nil {
			if root := run["comment_root_run_id"]; root != nil && row["type"] == "comment" && obj(row["payload"])["commentRootRunId"] != root {
				batch.withheld = append(batch.withheld, row["id"])
				continue
			}
			if check {
				candidates = append(candidates, subjectInput(row))
			}
		}
		batch.kept = append(batch.kept, row)
	}
	var selected map[string]bool
	var rejected *host.SubjectRejection
	if check && (claiming || len(candidates) > 0) {
		if agent == nil {
			agent, err = lookup(ctx, c, `"ag_agents"`, text(run["agent_id"]), "Agent")
			if err != nil {
				return pendingBatch{}, nil, err
			}
		}
		selected, rejected, err = decideInputs(ctx, c, binding, subjectClaim(h, run, agent, runner, candidates))
		if err != nil || claiming && rejected != nil {
			return pendingBatch{}, rejected, err
		}
	}
	kept := batch.kept[:0]
	for _, row := range batch.kept {
		if claiming || row["delivered_at"] == nil {
			if rejected != nil || selected != nil && !selected[text(row["id"])] {
				batch.withheld = append(batch.withheld, row["id"])
				continue
			}
			if row["delivered_at"] == nil {
				batch.fresh = append(batch.fresh, row["id"])
			}
		}
		kept = append(kept, inputView(row, true))
	}
	batch.kept = kept
	return batch, nil, nil
}

func (b pendingBatch) settle(ctx context.Context, tx *sql.Tx, run object, at string, deliver bool) error {
	mark := func(column string, ids []any) error {
		for len(ids) > 0 {
			n := min(len(ids), 500)
			args := append([]any{database.UTCDateTime(at), run["id"]}, ids[:n]...)
			result, err := tx.ExecContext(ctx, `UPDATE "ag_run_inputs" SET `+column+`=? WHERE "run_id"=? AND "handled_at" IS NULL AND "delivered_at" IS NULL AND "id" IN (`+placeholders(n)+`)`, args...)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed != int64(n) {
				return errClaimChanged
			}
			ids = ids[n:]
		}
		return nil
	}
	if err := mark(`"handled_at"`, b.withheld); err != nil {
		return err
	}
	if deliver {
		return mark(`"delivered_at"`, b.fresh)
	}
	return nil
}

func claimInputs(ctx context.Context, tx *sql.Tx, h *host.Host, run, agent, runner object, now time.Time) (*pendingBatch, error) {
	batch, rejection, err := pendingFor(ctx, tx, h, run, agent, runner)
	if err != nil {
		return nil, err
	}
	if rejection != nil {
		detail := rejection.Reason
		if rejection.Detail != "" {
			detail += ": " + rejection.Detail
		}
		_, err = runWork.finish(ctx, tx, run, "cancelled", "", detail, now, false)
		if err == nil && run["comment_root_run_id"] != nil {
			err = withdrawCommentRequests(ctx, tx, text(run["comment_root_run_id"]), text(run["id"]), now)
		}
		return nil, err
	}
	return &batch, nil
}
