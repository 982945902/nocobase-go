package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
)

type syncTask struct {
	Version          int    `json:"version"`
	SyncRunID        string `json:"syncRunId"`
	ExpectedRevision int    `json:"expectedRevision"`
	ExpectedPhase    string `json:"expectedPhase"`
}

type sendTask struct {
	Version      int    `json:"version"`
	SubmissionID string `json:"submissionId"`
	Retry        int    `json:"retry,omitempty"`
	EventID      string `json:"eventId,omitempty"`
}

type mailQueue struct {
	executor *jobs.Executor
	sync     *jobs.JobType
	send     *jobs.JobType
}

func (s *service) registerJobs(ctx context.Context) (*mailQueue, error) {
	if s.Jobs == nil {
		return nil, nil
	}
	settings, err := s.runtimeSettings(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	if raw := settings["jobs"]["value"]; raw != nil {
		name := text(raw)
		configured, _, _ := s.Config.JobQueueSettings()
		if name == "" || name == "default" || object(object(object(configured)["backends"])[name]) == nil {
			return nil, fmt.Errorf("mail.jobs names %q, which is not a jobs configuration", name)
		}
		names = append(names, name)
	}
	executor, err := s.Jobs.GetJobExecutor(mailJobScope, names...)
	if err != nil {
		return nil, err
	}
	syncJob, err := jobs.NewJobType(mailJobScope+"/sync-mailbox", func(ctx context.Context, payload json.RawMessage, _ jobs.Execution) error {
		var task syncTask
		if err := json.Unmarshal(payload, &task); err != nil || task.Version != 1 || !isID(task.SyncRunID) || task.ExpectedRevision < 0 || task.ExpectedPhase == "" {
			return errors.New("invalid mail sync job payload")
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return s.processSync(ctx, task)
	})
	if err != nil {
		return nil, err
	}
	sendJob, err := jobs.NewJobType(mailJobScope+"/send-scheduled-mail", func(ctx context.Context, payload json.RawMessage, _ jobs.Execution) error {
		var task sendTask
		if err := json.Unmarshal(payload, &task); err != nil || task.Version != 1 || !isID(task.SubmissionID) || task.Retry < 0 || task.EventID != "" && !isID(task.EventID) {
			return errors.New("invalid scheduled mail job payload")
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return s.deliver(ctx, task)
	})
	if err != nil {
		return nil, err
	}
	for _, job := range []*jobs.JobType{syncJob, sendJob} {
		if err := executor.RegisterJob(job); err != nil {
			return nil, err
		}
	}
	if _, err := executor.Subscribe(func(event jobs.Event) error {
		if event.Name == jobs.JobError && event.Reason != jobs.Interrupted {
			slog.Warn("Mail background job failed", "jobId", event.JobID, "jobName", event.JobName, "attempt", event.Attempt, "reason", event.Reason, "error", event.Err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return &mailQueue{executor: executor, sync: syncJob, send: sendJob}, nil
}

func (s *service) insertOutbox(ctx context.Context, c sqlWriter, kind, aggregateID, key string, payload any, available database.UTCDateTime) error {
	_, err := c.ExecContext(ctx, `INSERT INTO mail_outbox (id,type,aggregate_id,deduplication_key,payload,status,available_at,created_at) VALUES (?,?,?,?,?,'pending',?,?)`, newID(), kind, aggregateID, key, encode(payload), available, now())
	return err
}

func (s *service) insertSyncTask(ctx context.Context, c sqlWriter, id string, sequence, revision int, phase, retryID string, available database.UTCDateTime) error {
	key := fmt.Sprintf("sync:%s:%d:%s", id, sequence, phase)
	if retryID != "" {
		key += ":retry:" + retryID
	}
	return s.insertOutbox(ctx, c, "syncMailbox", id, key, syncTask{1, id, revision, phase}, available)
}

const outboxDue = `available_at<=? AND (status='pending' OR (status='publishing' AND lease_expires_at<=?))`

func (s *service) publishOutbox(ctx context.Context, queue *mailQueue) error {
	stamp, token, expires := now(), newID(), future(30*time.Second)
	rows, err := readRows(ctx, s.sql, `SELECT id,type,payload,attempts FROM mail_outbox WHERE `+outboxDue+` ORDER BY created_at,id LIMIT 50`, stamp, stamp)
	if err != nil {
		return err
	}
	for _, row := range rows {
		id, attempts := text(row["id"]), number(row["attempts"])
		if attempts >= 10 {
			if _, err := s.sql.ExecContext(ctx, `UPDATE mail_outbox SET status='dead',published_at=?,lease_token=NULL,lease_expires_at=NULL WHERE id=? AND attempts=? AND `+outboxDue, stamp, id, attempts, stamp, stamp); err != nil {
				return err
			}
			continue
		}
		claim, err := s.sql.ExecContext(ctx, `UPDATE mail_outbox SET status='publishing',attempts=attempts+1,lease_token=?,lease_expires_at=? WHERE id=? AND attempts=? AND `+outboxDue, token, expires, id, attempts, stamp, stamp)
		if err != nil {
			return err
		}
		count, err := claim.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			continue
		}
		if err := s.dispatchOutbox(ctx, queue, text(row["type"]), id, token, json.RawMessage(text(row["payload"]))); err != nil {
			delay := max(65*time.Second, min(5*time.Minute, time.Second<<min(attempts+1, 8)))
			_, releaseErr := s.sql.ExecContext(ctx, `UPDATE mail_outbox SET status='pending',available_at=?,lease_token=NULL,lease_expires_at=NULL WHERE id=? AND status='publishing' AND lease_token=?`, future(delay), id, token)
			if releaseErr != nil {
				return errors.Join(err, releaseErr)
			}
			slog.Error("Mail outbox message could not be published", "outboxId", id, "error", err)
			continue
		}
	}
	return nil
}

func markOutboxPublished(ctx context.Context, c sqlWriter, id, token string) (sql.Result, error) {
	return c.ExecContext(ctx, `UPDATE mail_outbox SET status='published',published_at=?,lease_token=NULL,lease_expires_at=NULL WHERE id=? AND status='publishing' AND lease_token=?`, now(), id, token)
}

func (s *service) dispatchOutbox(ctx context.Context, queue *mailQueue, kind, id, token string, payload json.RawMessage) error {
	var enqueueErr error
	switch kind {
	case "syncMailbox":
		_, enqueueErr = queue.executor.AddJob(queue.sync, payload)
	case "sendScheduledMail":
		var task sendTask
		if err := json.Unmarshal(payload, &task); err != nil {
			return err
		}
		task.EventID = id
		_, enqueueErr = queue.executor.AddJob(queue.send, task)
	case "requestMailboxSync":
		var task struct {
			Version   int    `json:"version"`
			AccountID string `json:"accountId"`
		}
		if err := json.Unmarshal(payload, &task); err != nil || task.Version != 1 || !isID(task.AccountID) {
			return errors.New("invalid mailbox refresh event")
		}
		return s.atomic(ctx, func(tx sqlWriter) error {
			result, err := markOutboxPublished(ctx, tx, id, token)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil || count != 1 {
				return err
			}
			return s.persistPushSync(ctx, tx, task.AccountID)
		})
	default:
		return fmt.Errorf("unknown mail outbox event %q", kind)
	}
	if enqueueErr != nil {
		return enqueueErr
	}
	_, err := markOutboxPublished(ctx, s.sql, id, token)
	return err
}

func (s *service) runOutbox(ctx context.Context, queue *mailQueue) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		logBackground(ctx, "activate push synchronization", s.queuePushSync(ctx))
		logBackground(ctx, "publish outbox", s.publishOutbox(ctx, queue))
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wakeOutbox:
		}
	}
}

func (s *service) runAccountRemovals(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		_, err := s.removeAccounts(ctx)
		logBackground(ctx, "remove accounts", err)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wakeRemoval:
		}
	}
}

func (s *service) runHousekeeping(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	var lastMaintenance time.Time
	for ctx.Err() == nil {
		logBackground(ctx, "recover submissions", s.recoverSubmissions(ctx))
		logBackground(ctx, "recover synchronization", s.recoverSyncRuns(ctx))
		s.cleanupStorage(ctx)
		_, err := s.maintainPushSubscriptions(ctx)
		logBackground(ctx, "maintain push subscriptions", err)
		logBackground(ctx, "schedule automatic synchronization", s.queueDueSync(ctx))
		if time.Since(lastMaintenance) >= time.Hour {
			err := s.cleanupLogs(ctx)
			logBackground(ctx, "prune mail logs", err)
			if err == nil {
				lastMaintenance = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func logBackground(ctx context.Context, operation string, err error) {
	if err != nil && ctx.Err() == nil {
		slog.Warn("Mail background operation failed", "operation", operation, "error", err)
	}
}
