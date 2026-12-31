package scheduler

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/jobs"
)

type queued struct {
	Run
	definitionID, hash, planned string
}

type jobBinding struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
}

type firing struct {
	Run
	lease   string
	overlap bool
	job     registeredJob // Callback attached when the firing was claimed.
}

func (s *Service) work(ctx context.Context) {
	ticker := time.NewTicker(pollPeriod)
	defer ticker.Stop()
	for ctx.Err() == nil {
		item, _, err := s.findWork(ctx)
		if err == nil && item.definitionID != "" {
			var run firing
			run, err = s.claim(ctx, item)
			if err == nil {
				if run.ID != "" {
					s.execute(ctx, run.job, run)
				}
				continue
			}
		}
		if err != nil && ctx.Err() == nil {
			logFailure(ctx, "scheduler: could not claim work", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-s.wakeup:
		}
	}
}

func (s *Service) findWork(ctx context.Context) (queued, registeredJob, error) {
	s.mu.RLock()
	bindings := s.bindings
	s.mu.RUnlock()
	if bindings == "" {
		return queued{}, registeredJob{}, nil
	}
	var item queued
	now := s.stamp(time.Now())
	entries := `SELECT json_extract(value, '$.id') AS "id",json_extract(value, '$.hash') AS hash FROM json_each(?)`
	if s.postgres {
		entries = `SELECT "id",hash FROM jsonb_to_recordset(CAST(? AS jsonb)) AS jobs("id" text, hash text)`
	} else if s.mysql {
		entries = `SELECT "id",hash FROM JSON_TABLE(?, '$[*]' COLUMNS("id" VARCHAR(255) PATH '$.id', hash VARCHAR(64) PATH '$.hash')) AS jobs`
	}
	if s.oracle {
		entries = `SELECT "id",hash FROM JSON_TABLE(?, '$[*]' COLUMNS("id" VARCHAR2(255) PATH '$.id', hash VARCHAR2(64) PATH '$.hash')) jobs`
	}
	err := s.db.QueryRowContext(ctx, `WITH known AS (
 SELECT d."id",d."definition_hash",d."enabled",d."next_run_at",d."source_type" FROM (`+entries+`) j JOIN "schedule_definitions" d ON d."id"=j."id"
 AND ((d."source_type"='rule' AND j.hash='rule') OR (d."source_type"<>'rule' AND d."definition_hash"=j.hash))
 WHERE d."app_name"=? AND d."lifecycle_state"='active'
 ), work AS (
 SELECT d."id" AS definition_id,d."definition_hash" AS hash,d."next_run_at" AS planned,'' AS occurrence_id,'scheduled' AS "trigger_type"
 FROM known d WHERE `+s.enabledPredicate()+` AND d."next_run_at"<=?
 UNION ALL
 SELECT d."id",d."definition_hash",o."scheduled_at",o."id",'manual' FROM known d JOIN "schedule_occurrences" o ON o."schedule_id"=d."id"
 WHERE o."status"='pending' AND o."trigger_type"='manual' AND o."definition_hash"=d."definition_hash" AND d."source_type"<>'rule'
 ) SELECT definition_id,hash,planned,occurrence_id,"trigger_type" FROM work ORDER BY planned,occurrence_id`+s.limit("1"),
		bindings, s.app, now).Scan(&item.definitionID, &item.hash, (*stampValue)(&item.planned), (*textValue)(&item.ID), &item.Trigger)
	if errors.Is(err, sql.ErrNoRows) {
		return queued{}, registeredJob{}, nil
	}
	if err != nil {
		return queued{}, registeredJob{}, err
	}
	s.mu.RLock()
	job, exists := s.jobs[item.definitionID]
	s.mu.RUnlock()
	if !exists || (job.hash != ruleSource && item.hash != job.hash) {
		return queued{}, registeredJob{}, nil
	}
	return item, job, nil
}

func (s *Service) claim(ctx context.Context, item queued) (firing, error) {
	// The scheduler backend timestamps dispatch before the governor claims the run.
	runAt := time.Now()
	started := s.stamp(runAt)
	s.mu.RLock()
	defer s.mu.RUnlock()
	var run firing
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		// The TypeScript store switches and archives definitions directly. Lock
		// the row so a stale claim cannot advance a paused or archived plan.
		d, err := s.readDefinition(ctx, tx, item.definitionID, s.postgres)
		if err != nil || d.lifecycle != "active" || d.hash != item.hash {
			return err
		}
		job := s.jobs[d.id]
		bindingHash := d.hash
		if d.source == ruleSource {
			bindingHash = ruleSource
		}
		if job.fn == nil || job.hash != bindingHash {
			return nil
		}
		now := time.Now()
		stamp := s.stamp(now)
		planned := parseDate(item.planned)
		manual := item.Trigger == "manual"
		if manual {
			var status string
			if err := tx.QueryRowContext(ctx, `SELECT "status","triggered_by_user_id" FROM "schedule_occurrences"
 WHERE "id"=? AND "schedule_id"=? AND "definition_hash"=?`, item.ID, d.id, d.hash).Scan(&status, (*textValue)(&item.UserID)); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			}
			if status != "pending" {
				return nil
			}
			if planned.Before(now.Add(-24 * time.Hour)) {
				_, err := tx.ExecContext(ctx, `UPDATE "schedule_occurrences" SET "status"='interrupted',"reason"='never-started',"finished_at"=?,"updated_at"=? WHERE "id"=? AND "status"='pending'`, stamp, stamp, item.ID)
				return err
			}
		} else {
			if !d.enabled || d.nextRun != item.planned || planned.After(now) || planned.IsZero() {
				return nil
			}
			if d.limit.Valid && d.scheduledCount >= d.limit.Int64 {
				return s.setNext(ctx, tx, d.id, time.Time{})
			}
			identity := d.id + "\x00" + d.name
			if d.source == ruleSource {
				identity += "\x00" + d.hash
			}
			item.ID = digest(identity + ":" + fmt.Sprint(planned.UnixMilli()))[:32]
		}
		overlap := d.overlap == "allow"
		skipped := !overlap && d.running(now)
		next := parseDate(d.nextRun)
		if !manual {
			if !skipped {
				d.scheduledCount++
			}
			next = nextAfter(d, now)
			if err := s.setNext(ctx, tx, d.id, next); err != nil {
				return err
			}
		}
		if skipped {
			finishedAt := time.Now()
			finished := s.stamp(finishedAt)
			duration := runDuration(runAt, finishedAt).Milliseconds()
			if manual {
				_, err := tx.ExecContext(ctx, `UPDATE "schedule_occurrences" SET "status"='skipped',"reason"='overlap',"finished_at"=?,"duration_ms"=?,"updated_at"=? WHERE "id"=?`, finished, duration, finished, item.ID)
				return err
			}
			_, err := s.insertOccurrence(ctx, tx, `INSERT INTO "schedule_occurrences" ("id","schedule_id","definition_hash","status","reason","target_type",
 "execution_count","scheduled_at","started_at","last_started_at","created_at","updated_at","finished_at","trigger_type","duration_ms","attempt")
 VALUES (?,?,?,'skipped','overlap','job',0,?,?,?,?,?,?,'scheduled',?,1)`,
				item.ID, d.id, d.hash, s.stamp(planned), started, started, finished, finished, finished, duration)
			return err
		}
		if !overlap && d.activeOccurrence != "" && d.lease != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE "schedule_occurrences" SET "status"='interrupted',"reason"='lease-expired',
 "finished_at"=?,"updated_at"=?,"lease_token"=NULL,"lease_expires_at"=NULL WHERE "id"=? AND "schedule_id"=? AND "lease_token"=? AND "status"='running'`,
				stamp, stamp, d.activeOccurrence, d.id, d.lease); err != nil {
				return err
			}
		}
		token := hexToken()
		expires := s.stamp(now.Add(leaseTTL))
		var ownExpiry any
		if overlap {
			ownExpiry = expires
		}
		if manual {
			result, err := tx.ExecContext(ctx, `UPDATE "schedule_occurrences" SET "status"='running',"execution_count"=1,"attempt"=1,
 "started_at"=?,"last_started_at"=?,"updated_at"=?,"lease_token"=?,"lease_expires_at"=? WHERE "id"=? AND "status"='pending'`,
				started, started, stamp, token, ownExpiry, item.ID)
			if err != nil {
				return err
			}
			claimed, err := result.RowsAffected()
			if err != nil || claimed == 0 {
				return err
			}
		} else {
			inserted, err := s.insertOccurrence(ctx, tx, `INSERT INTO "schedule_occurrences" ("id","schedule_id","definition_hash","status","target_type",
 "execution_count","scheduled_at","started_at","last_started_at","created_at","updated_at","trigger_type","lease_token","lease_expires_at","attempt")
 VALUES (?,?,?,'running','job',1,?,?,?,?,?,'scheduled',?,?,1)`,
				item.ID, d.id, d.hash, s.stamp(planned), started, started, stamp, stamp, token, ownExpiry)
			if err != nil || !inserted {
				return err
			}
		}
		if !overlap {
			if _, err := tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET "active_lease_token"=?,"active_occurrence_id"=?,"lease_expires_at"=? WHERE "id"=?`, token, item.ID, expires, d.id); err != nil {
				return err
			}
		}
		latest := `"last_run_at" IS NULL OR ` + s.dateAtMost(`"last_run_at"`, `?`)
		if _, err := tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET "run_count"="run_count"+1,"scheduled_count"="scheduled_count"+?,
 "last_run_at"=CASE WHEN `+latest+` THEN ? ELSE "last_run_at" END,
 "last_occurrence_id"=CASE WHEN `+latest+` THEN ? ELSE "last_occurrence_id" END,
 "updated_at"=? WHERE "id"=?`, boolNumber(!manual), started, started, started, item.ID, stamp, d.id); err != nil {
			return err
		}
		item.ScheduleID, item.ScheduledAt, item.RunAt, item.NextRunAt = d.id, planned, runAt, next
		run = firing{Run: item.Run, lease: token, overlap: overlap, job: job}
		if d.source == ruleSource {
			return s.rulePayload(ctx, tx, d.id, &run.Payload)
		}
		return nil
	})
	return run, err
}

func boolNumber(value bool) int {
	if value {
		return 1
	}
	return 0
}

func hexToken() string {
	var token [16]byte
	_, _ = rand.Read(token[:])
	return fmt.Sprintf("%x", token)
}

func (s *Service) execute(ctx context.Context, job registeredJob, run firing) {
	jobCtx, cancel := context.WithCancel(ctx)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(heartbeatPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				ok, err := s.heartbeat(jobCtx, run)
				if err != nil && jobCtx.Err() == nil {
					logFailure(jobCtx, "scheduler: could not renew run lease", err)
				} else if !ok {
					cancel()
					return
				}
			}
		}
	}()
	summary, err := invoke(jobCtx, job, run.Run)
	duration := runDuration(run.RunAt, time.Now())
	interrupted := jobCtx.Err() != nil || (job.hash == ruleSource && errors.Is(err, jobs.ErrInterrupted))
	cancel()
	<-heartbeatDone
	status, reason := "succeeded", ""
	if interrupted {
		status, reason = "interrupted", "interrupted"
	} else if err != nil {
		status, reason = "failed", redactReason(err.Error())
	}
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	if err := s.finish(finishCtx, run, status, reason, summary, duration); err != nil {
		logFailure(finishCtx, "scheduler: could not record run outcome", err)
	}
}

func runDuration(start, end time.Time) time.Duration {
	return time.Duration(max(0, end.UnixMilli()-start.UnixMilli())) * time.Millisecond
}

func invoke(ctx context.Context, job registeredJob, run Run) (summary object, err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("schedule callback panicked: %v", value)
		}
	}()
	return job.fn(ctx, run)
}

func (s *Service) heartbeat(ctx context.Context, run firing) (bool, error) {
	var rows int64
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		now := time.Now()
		stamp, expires := s.stamp(now), s.stamp(now.Add(leaseTTL))
		var result sql.Result
		var err error
		if run.overlap {
			result, err = tx.ExecContext(ctx, `UPDATE "schedule_occurrences" SET "lease_expires_at"=? WHERE "id"=? AND "status"='running' AND "lease_token"=? AND "lease_expires_at">?`, expires, run.ID, run.lease, stamp)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET "lease_expires_at"=? WHERE "id"=? AND "active_lease_token"=? AND "lease_expires_at">?`, expires, run.ScheduleID, run.lease, stamp)
		}
		if err != nil {
			return err
		}
		rows, err = result.RowsAffected()
		return err
	})
	return rows == 1, err
}

func (s *Service) finish(ctx context.Context, run firing, status, reason string, summary object, duration time.Duration) error {
	encoded := encodeSummary(summary)
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		now := s.stamp(time.Now())
		if !run.overlap {
			result, err := tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET "active_lease_token"=NULL,"active_occurrence_id"=NULL,"lease_expires_at"=NULL
 WHERE "id"=? AND "active_lease_token"=? AND "lease_expires_at">?`, run.ScheduleID, run.lease, now)
			if err != nil {
				return err
			}
			rows, err := result.RowsAffected()
			if err != nil || rows == 0 {
				return err
			}
		}
		query := `UPDATE "schedule_occurrences" SET "status"=?,"reason"=?,"result_summary"=?,"finished_at"=?,"duration_ms"=?,"updated_at"=?,
 "lease_token"=NULL,"lease_expires_at"=NULL WHERE "id"=? AND "lease_token"=? AND "status"='running'`
		args := []any{status, nullable(reason), encoded, now, duration.Milliseconds(), now, run.ID, run.lease}
		if run.overlap {
			query += ` AND "lease_expires_at">?`
			args = append(args, now)
		}
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}

func (s *Service) enqueue(ctx context.Context, id, retryID, user string) (object, error) {
	if retryID != "" {
		err := s.db.QueryRowContext(ctx, `SELECT d."id"`+joinedHistory+`WHERE d."app_name"=? AND o."id"=? AND `+visibleDefinitions, s.app, retryID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, occurrenceNotFound(retryID)
		}
		if err != nil {
			return nil, err
		}
	}
	d, err := s.visibleDefinition(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	job, registered := s.callback(d)
	var receipt object
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		d, err := s.visibleDefinition(ctx, tx, id)
		if err != nil {
			return err
		}
		if !d.manual {
			return refusal(apierror.PermissionDenied, "SCHEDULE_OPERATION_DISABLED", "This schedule cannot be run by hand: its code does not set meta.manualTrigger.")
		}
		if d.lifecycle != "active" {
			return inactive()
		}
		now := time.Now()
		stamp := s.stamp(now)
		if retryID != "" {
			var status string
			err := tx.QueryRowContext(ctx, s.clockCTE()+`SELECT `+s.effectiveStatus()+joinedHistory+`WHERE d."app_name"=? AND d."id"=? AND o."id"=?`, stamp, s.app, id, retryID).Scan(&status)
			if errors.Is(err, sql.ErrNoRows) {
				return occurrenceNotFound(retryID)
			}
			if err != nil {
				return err
			}
			if status != "failed" && status != "interrupted" {
				if status == "running" {
					status = "still running"
				}
				return refusal(apierror.Aborted, "OCCURRENCE_NOT_RETRYABLE", "Only a failed or interrupted run can be retried; this one is "+status+".")
			}
			if status == "interrupted" {
				if _, err := tx.ExecContext(ctx, `UPDATE "schedule_occurrences" SET "status"='interrupted',"reason"='lease-expired',
 "finished_at"=?,"updated_at"=?,"lease_token"=NULL,"lease_expires_at"=NULL WHERE "id"=? AND "status"='running'`, stamp, stamp, retryID); err != nil {
					return err
				}
			}
		}
		if !registered || job.hash != d.hash {
			return unavailable()
		}
		if d.overlap != "allow" {
			var pending int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM "schedule_occurrences" WHERE "schedule_id"=? AND "status"='pending'
 AND "definition_hash"=? AND "created_at">=?`+s.limit("1"), id, d.hash, s.stamp(now.Add(-24*time.Hour))).Scan(&pending)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if d.running(now) || pending != 0 {
				return refusal(apierror.Aborted, "SCHEDULE_ALREADY_RUNNING", "This schedule is running; it does not allow overlapping runs.")
			}
		}
		occurrenceID := digest(id + "\x00" + hexToken())[:32]
		_, err = tx.ExecContext(ctx, `INSERT INTO "schedule_occurrences" ("id","schedule_id","definition_hash","status","target_type","execution_count",
 "scheduled_at","started_at","last_started_at","created_at","updated_at","trigger_type","triggered_by_user_id") VALUES (?,?,?,'pending','job',0,?,?,?,?,?,'manual',?)`,
			occurrenceID, id, d.hash, stamp, stamp, stamp, stamp, stamp, nullable(user))
		if err == nil {
			receipt = object{"occurrenceId": occurrenceID, "scheduleId": id, "enqueuedAt": date(now)}
		}
		return err
	})
	if err == nil {
		s.signal()
	}
	return receipt, err
}
