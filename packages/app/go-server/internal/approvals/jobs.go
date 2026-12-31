package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/scheduler"
)

const (
	approvalEffectJob = "approvalFlows/effect"
	approvalSweepJob  = "approvalFlows-sweep"
	orphanSweepJob    = "approvalFlows-orphan-attachments"
	effectLease       = 5 * time.Minute
	effectTimeout     = 10 * time.Second
	effectBatchSize   = 100
)

type approvalJobs struct {
	executor *jobs.Executor
	effect   *jobs.JobType
}

type effectJobPayload struct {
	EffectRunID string `json:"effectRunId"`
}

func (s *service) registerJobs(ctx context.Context) error {
	if s.host.Jobs == nil {
		return nil
	}
	executor, err := s.host.Jobs.GetJobExecutor(PackageName)
	if err != nil {
		return err
	}
	effect, err := jobs.NewJobType(approvalEffectJob, s.executeEffectJob)
	if err != nil {
		return err
	}
	if err := executor.RegisterJob(effect); err != nil {
		return err
	}
	// The handler and dispatcher must exist before Setup restores jobs from disk.
	s.jobs = &approvalJobs{executor: executor, effect: effect}
	if err := executor.Setup(); err != nil {
		return err
	}
	if s.host.Scheduler != nil {
		for _, job := range []scheduler.Job{
			{Scope: PackageName, Name: approvalSweepJob, Every: time.Minute, Internal: true, Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
				return nil, s.dispatchEffects(ctx, 0)
			}},
			{Scope: PackageName, Name: orphanSweepJob, Every: time.Hour, Internal: true, Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
				cleaned, err := s.cleanAttachments(ctx)
				return object{"expiredAttachments": cleaned}, err
			}},
		} {
			if err := s.host.Scheduler.RegisterJob(ctx, job); err != nil {
				return err
			}
		}
	}
	return s.dispatchEffects(ctx, 0)
}

func (s *service) dispatchNotices(ctx context.Context, documentID int64) {
	if s.notices == nil && s.outbox == nil {
		return
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), effectTimeout)
	defer cancel()
	if err := s.dispatchEffects(bounded, documentID); err != nil {
		slog.WarnContext(bounded, "Approval effects remain in the outbox", "documentId", documentID)
	}
}

func (s *service) jobTimeComparison(column, operator string) string {
	if database.IsPostgres(s.host.DB) || database.IsMySQL(s.host.DB) || database.IsOracle(s.host.DB) {
		return column + operator + "?"
	}
	// SQLite holds both ISO timestamps from the upstream runtime and timestamps
	// written by the Go driver's default time.Time encoding.
	return `julianday(replace(` + column + `, ' +0000 UTC', 'Z'))` + operator + `julianday(replace(?, ' +0000 UTC', 'Z'))`
}

func (s *service) runnableEffect() string {
	return `((status IN ('pending','queued') AND (run_after IS NULL OR ` + s.jobTimeComparison("run_after", "<=") +
		`)) OR (status='running' AND ` + s.jobTimeComparison("claimed_at", "<") + `))`
}

func (s *service) dispatchEffects(ctx context.Context, documentID int64) error {
	var err error
	if s.notices != nil {
		err = s.dispatchEffectType(ctx, documentID, noticeEffect)
	}
	if s.outbox != nil && s.functions.DeliveryReady() {
		return errors.Join(err, s.dispatchEffectType(ctx, documentID, s.outboxName))
	}
	return err
}

func (s *service) dispatchEffectType(ctx context.Context, documentID int64, effect string) error {
	db := s.db()
	at := now()
	statement := `SELECT id FROM approval_flow_effect_runs WHERE lifecycle=? AND effect=? AND ` + s.runnableEffect()
	args := []any{lifecycleName, effect, at, at.Add(-effectLease)}
	if documentID != 0 {
		statement += ` AND record_id=?`
		args = append(args, id(documentID))
	}
	args = append(args, int64(0), effectBatchSize)
	for {
		ids, err := stringRows(ctx, db, statement+` AND id>? ORDER BY id LIMIT ?`, args...)
		if err != nil {
			return err
		}
		for _, value := range ids {
			effectID, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return err
			}
			args[len(args)-2] = effectID
			if s.jobs == nil {
				if err := s.runEffect(ctx, effectID); err != nil {
					return err
				}
				continue
			}
			if _, err := s.jobs.executor.AddJob(s.jobs.effect, effectJobPayload{EffectRunID: value}); err != nil {
				return err
			}
		}
		if len(ids) < effectBatchSize {
			return nil
		}
	}
}

func (s *service) executeEffectJob(ctx context.Context, raw json.RawMessage, _ jobs.Execution) error {
	var payload effectJobPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	effectID, err := strconv.ParseInt(payload.EffectRunID, 10, 64)
	if err != nil || effectID <= 0 {
		return fmt.Errorf("%s requires a valid effectRunId", approvalEffectJob)
	}
	return s.runEffect(ctx, effectID)
}

func (s *service) runEffect(ctx context.Context, effectID int64) error {
	db := s.db()
	claim := now()
	filter := ` WHERE id=? AND lifecycle=? AND ` + s.runnableEffect()
	args := []any{effectID, lifecycleName, claim, claim.Add(-effectLease)}
	var effect string
	var payload sql.NullString
	var attempts, maxAttempts int
	err := db.QueryRowContext(ctx, `SELECT effect,CAST(payload AS text),attempts,max_attempts FROM approval_flow_effect_runs`+filter, args...).Scan(&effect, &payload, &attempts, &maxAttempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if effect == noticeEffect {
		if s.notices == nil {
			return nil
		}
	} else if s.outbox == nil || effect != s.outboxName || !s.functions.DeliveryReady() {
		return nil
	}
	filter += ` AND effect=? AND attempts=?`
	args = append(args, effect, attempts)
	if attempts >= maxAttempts {
		_, err := db.ExecContext(ctx, `UPDATE approval_flow_effect_runs SET status='dead',run_after=NULL,claimed_at=NULL,error=?,updated_at=?`+filter,
			append([]any{fmt.Sprintf("None of its %d attempt(s) recorded an outcome; it needs a person to retry it.", attempts), claim}, args...)...)
		return err
	}
	updated, err := db.ExecContext(ctx, `UPDATE approval_flow_effect_runs SET status='running',attempts=attempts+1,claimed_at=?,updated_at=?`+filter,
		append([]any{claim, claim}, args...)...)
	if err != nil {
		return err
	}
	count, err := updated.RowsAffected()
	if err != nil || count == 0 {
		return err
	}

	bounded, cancel := context.WithTimeout(ctx, effectTimeout)
	var deliveryErr error
	if effect == noticeEffect {
		var item approvalNotice
		if deliveryErr = decodeStoredJSON(payload.String, &item); deliveryErr == nil {
			deliveryErr = s.deliverNotice(bounded, item)
		}
	} else {
		run := HookEffect{IdempotencyKey: lifecycleName + ":" + id(effectID), Attempt: attempts + 1, Payload: json.RawMessage(payload.String)}
		deliveryErr = s.outbox.Deliver(bounded, run, func(name string, args any, actor object) error {
			_, err := s.functions.Invoke(bounded, functions.Call{Name: name, Async: true, Args: args, Actor: actor, IdempotencyKey: run.IdempotencyKey})
			return err
		})
	}
	cancel()
	status := "succeeded"
	var retry, problem any
	var retryAt time.Time
	at := now()
	attempt := attempts + 1
	if deliveryErr != nil {
		status = "failed"
		problem = "The approval notification could not be delivered."
		if effect != noticeEffect {
			problem = "The approval hook effect could not be delivered."
		}
		if attempt < maxAttempts {
			status = "queued"
			retryAt = at
			if effect == noticeEffect {
				retryAt = at.Add(time.Duration(attempt) * time.Minute)
			}
			retry = retryAt
		}
	}
	// An older worker cannot record an outcome after another worker reclaimed its attempt.
	result, err := db.ExecContext(ctx, `UPDATE approval_flow_effect_runs SET status=?,run_after=?,claimed_at=NULL,error=?,updated_at=? WHERE id=? AND attempts=? AND status='running'`,
		status, retry, problem, at, effectID, attempt)
	if err != nil || retryAt.IsZero() {
		return err
	}
	count, err = result.RowsAffected()
	if err == nil && count == 1 {
		if s.jobs == nil {
			if retryAt.Equal(at) {
				return s.runEffect(ctx, effectID)
			}
		} else {
			go s.jobs.retryEffect(ctx, id(effectID), retryAt)
		}
	}
	return err
}

func (q *approvalJobs) retryEffect(ctx context.Context, effectID string, at time.Time) {
	// The stored run_after lets the sweep recover this retry after a restart.
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
		if _, err := q.executor.AddJob(q.effect, effectJobPayload{EffectRunID: effectID}); err != nil && !errors.Is(err, jobs.ErrClosed) {
			slog.WarnContext(ctx, "Approval effect retry remains in the outbox", "effectRunId", effectID)
		}
	}
}

func (s *service) cleanAttachments(ctx context.Context) (int, error) {
	if err := s.drive.Initialize(ctx); err != nil {
		return 0, err
	}
	db := s.db()
	cutoff := now().Add(-24 * time.Hour)
	expired := s.jobTimeComparison("created_at", "<")
	cleaned, cursor := 0, ""
	var failures []error
	for {
		statement := `SELECT id FROM approval_flow_attachments WHERE document_id IS NULL AND ` + expired
		args := []any{cutoff}
		if cursor != "" {
			statement += ` AND id>?`
			args = append(args, cursor)
		}
		ids, err := stringRows(ctx, db, statement+` ORDER BY id LIMIT 100`, args...)
		if err != nil {
			return cleaned, errors.Join(append(failures, err)...)
		}
		for _, fileID := range ids {
			cursor = fileID
			if err := ctx.Err(); err != nil {
				return cleaned, errors.Join(append(failures, err)...)
			}
			removed := false
			err := s.mutate(ctx, func(tx migration.Conn) error {
				var diskName, key string
				lock := `UPDATE approval_flow_attachments SET updated_at=updated_at WHERE id=? AND document_id IS NULL AND ` + expired + ` RETURNING disk,"key"`
				if approvalMySQL(tx) || approvalOracle(tx) {
					lock = `SELECT disk,"key" FROM approval_flow_attachments WHERE id=? AND document_id IS NULL AND ` + expired + ` FOR UPDATE`
				}
				err := tx.QueryRowContext(ctx, lock, fileID, cutoff).Scan(&diskName, &key)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				if err != nil {
					return err
				}
				disk, err := s.drive.Use(diskName)
				if err != nil {
					return err
				}
				if err := disk.Delete(key); err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `DELETE FROM approval_flow_attachments WHERE id=?`, fileID)
				removed = err == nil
				return err
			})
			if err != nil {
				failures = append(failures, fmt.Errorf("remove expired approval attachment %s: %w", fileID, err))
				slog.WarnContext(ctx, "Could not remove an expired approval attachment; the next sweep retries it", "fileId", fileID)
			} else if removed {
				cleaned++
			}
		}
		if len(ids) < 100 {
			return cleaned, errors.Join(failures...)
		}
	}
}
