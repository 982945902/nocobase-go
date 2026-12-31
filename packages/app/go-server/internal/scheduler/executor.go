package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"nocobase.local/server/internal/jobs"
)

const pruneJobName = "prune-occurrences"

// RegisterPrune binds the maintenance job created by the scheduler plugin to
// its executor in the current runtime. Registration preserves the durable plan.
func (s *Service) RegisterPrune(ctx context.Context, payload json.RawMessage, run func(context.Context, Run) (map[string]any, error)) error {
	var descriptor struct {
		Scope   string `json:"scope"`
		Name    string `json:"name"`
		Options struct {
			Cron     string `json:"cron"`
			Timezone string `json:"tz"`
		} `json:"options"`
		Payload map[string]any `json:"payload"`
		Meta    struct {
			Title         *Label `json:"title"`
			Description   *Label `json:"description"`
			Visibility    string `json:"visibility"`
			Overlap       string `json:"overlap"`
			Pausable      bool   `json:"pausable"`
			ManualTrigger bool   `json:"manualTrigger"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(payload, &descriptor); err != nil {
		return fmt.Errorf("decode scheduler maintenance job: %w", err)
	}
	if descriptor.Name != pruneJobName || (descriptor.Scope != "" && descriptor.Scope != schedulerScope) ||
		descriptor.Meta.Visibility != "system" || descriptor.Meta.Overlap != "skip" ||
		descriptor.Meta.Pausable || descriptor.Meta.ManualTrigger {
		return errors.New("unsupported scheduler maintenance job")
	}
	return s.RegisterJob(ctx, Job{
		Scope: schedulerScope, Name: descriptor.Name, Cron: descriptor.Options.Cron, Timezone: descriptor.Options.Timezone,
		Visibility: descriptor.Meta.Visibility, TitleLabel: descriptor.Meta.Title, DescriptionLabel: descriptor.Meta.Description,
		Payload: descriptor.Payload, Execute: run,
	})
}

type executorInput struct {
	Scope    string `json:"scope"`
	Name     string `json:"name"`
	JobID    string `json:"jobId"`
	Cron     string `json:"cron"`
	Timezone string `json:"timezone"`
	After    string `json:"after"`
	Count    int    `json:"count"`
}

// ExecutorCall exposes the PostgreSQL job backend to the scheduler provider
// and administration service. Their store owns the enabled switch.
func (s *Service) ExecutorCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if !s.postgres {
		return nil, errors.New("the scheduler executor bridge requires PostgreSQL")
	}
	var result any
	var err error
	switch method {
	case "scheduler.registered":
		result, err = s.executorRegistered(ctx)
	case "scheduler.queues":
		result, err = s.executorQueues()
	case "scheduler.count", "scheduler.enable", "scheduler.disable", "scheduler.exists", "scheduler.trigger", "scheduler.cron":
		var input executorInput
		if err := json.Unmarshal(payload, &input); err != nil {
			return nil, fmt.Errorf("decode %s: %w", method, err)
		}
		result, err = s.executorOperation(ctx, method, input)
	default:
		return nil, fmt.Errorf("unsupported scheduler executor method %q", method)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (s *Service) executorOperation(ctx context.Context, method string, input executorInput) (any, error) {
	if method == "scheduler.cron" {
		return executorCron(input)
	}
	if input.Scope == "" || strings.ContainsRune(input.Scope, 0) || (method != "scheduler.count" && !validRuleIdentity(input.Scope, input.Name)) {
		return nil, errors.New("invalid scheduler executor identity")
	}
	switch method {
	case "scheduler.count":
		var count int
		err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM "schedule_definitions" d
 WHERE d."app_name"=? AND d."scope"=? AND `+effectiveExecutorRule, s.app, input.Scope).Scan(&count)
		return count, err
	case "scheduler.exists":
		var exists bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "schedule_definitions" d
 WHERE d."app_name"=? AND d."scope"=? AND d."job_name"=? AND `+effectiveExecutorRule+`)`, s.app, input.Scope, input.Name).Scan(&exists)
		return exists, err
	case "scheduler.enable":
		return object{}, s.executorEnable(ctx, input.Scope, input.Name)
	case "scheduler.disable":
		return nil, s.executorDisable(ctx, input.Scope, input.Name)
	case "scheduler.trigger":
		return s.executorTrigger(ctx, input)
	default:
		return nil, fmt.Errorf("unsupported scheduler executor method %q", method)
	}
}

const effectiveExecutorRule = `d."lifecycle_state"='active' AND d."enabled" AND d."next_run_at" IS NOT NULL`

const visibleCodeIdentity = `d."app_name"=? AND d."scope"=? AND d."job_name"=? AND d."source_type"='code'
 AND d."visibility" IN ('system','business')`

func (s *Service) executorRegistered(ctx context.Context) ([]object, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT "id","definition_hash","scope","job_name","visibility" FROM "schedule_definitions"
 WHERE "app_name"=? AND "source_type"='code' AND "lifecycle_state"='active' AND "visibility" IN ('system','business')
 AND "scope" IS NOT NULL AND "job_name" IS NOT NULL ORDER BY "scope","job_name"`, s.app)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	registered := make([]object, 0)
	for rows.Next() {
		var id, hash, scope, name, visibility string
		if err := rows.Scan(&id, &hash, &scope, &name, &visibility); err != nil {
			return nil, err
		}
		if job := s.jobs[id]; job.fn != nil && job.hash == hash {
			registered = append(registered, object{"scope": scope, "job": object{"name": name, "meta": object{"visibility": visibility}}})
		}
	}
	return registered, rows.Err()
}

func (s *Service) executorQueues() ([]jobs.QueueDescription, error) {
	s.mu.RLock()
	describe := s.queueProvider
	s.mu.RUnlock()
	if describe == nil {
		return nil, errors.New("job queue descriptions are unavailable")
	}
	if queues := describe(); queues != nil {
		return queues, nil
	}
	return []jobs.QueueDescription{}, nil
}

func (s *Service) executorEnable(ctx context.Context, scope, name string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var d definition
		err := tx.QueryRowContext(ctx, `SELECT `+definitionFields+` FROM "schedule_definitions" d WHERE `+visibleCodeIdentity+` FOR UPDATE`,
			s.app, scope, name).Scan(d.columns()...)
		if errors.Is(err, sql.ErrNoRows) {
			return unavailable()
		}
		if err != nil {
			return err
		}
		if job := s.jobs[d.id]; job.fn == nil || job.hash != d.hash || d.lifecycle != "active" {
			return unavailable()
		}
		if !d.enabled || d.nextRun != "" {
			return nil
		}
		return s.setNext(ctx, tx, d.id, firstFiring(d, time.Now()))
	})
	if err == nil {
		s.signal()
	}
	// The Go backend has already persisted the plan. An empty receipt keeps
	// the administration store from overwriting a worker's subsequent advance.
	return err
}

func (s *Service) executorDisable(ctx context.Context, scope, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE "schedule_definitions" d SET "next_run_at"=NULL WHERE `+visibleCodeIdentity+`
 AND (NOT d."enabled" OR d."lifecycle_state"<>'active') AND d."next_run_at" IS NOT NULL`, s.app, scope, name)
	return err
}

func (s *Service) executorTrigger(ctx context.Context, input executorInput) (object, error) {
	if input.JobID == "" || strings.ContainsRune(input.JobID, 0) {
		return nil, errors.New("a manual schedule firing needs a job ID")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var id, hash string
	err := s.db.QueryRowContext(ctx, `SELECT d."id",d."definition_hash" FROM "schedule_definitions" d WHERE `+visibleCodeIdentity+`
 AND d."lifecycle_state"='active' AND d."manual_trigger"`, s.app, input.Scope, input.Name).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, unavailable()
	}
	if err != nil {
		return nil, err
	}
	if job := s.jobs[id]; job.fn == nil || job.hash != hash {
		return nil, unavailable()
	}
	occurrenceID := digest(id + "\x00" + input.JobID)[:32]
	var status string
	var enqueued stampValue
	err = s.db.QueryRowContext(ctx, `SELECT o."status",o."created_at"`+joinedHistory+`WHERE o."id"=? AND d."id"=?
 AND d."definition_hash"=? AND d."lifecycle_state"='active' AND d."manual_trigger"
 AND o."definition_hash"=d."definition_hash" AND o."trigger_type"='manual'`, occurrenceID, id, hash).Scan(&status, &enqueued)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, occurrenceNotFound(occurrenceID)
	}
	if err != nil {
		return nil, err
	}
	// A polling worker may have started or finished this occurrence already.
	// Its durable ID is the same for either outcome and for a repeated trigger.
	if status == "pending" {
		s.signal()
	}
	return object{"enqueuedAt": normalizedDate(string(enqueued))}, nil
}

func executorCron(input executorInput) ([]string, error) {
	if input.Count < 0 || input.Count > 100 {
		return nil, errors.New("scheduler cron count must be between 0 and 100")
	}
	after, err := time.Parse(time.RFC3339Nano, input.After)
	if err != nil {
		return nil, fmt.Errorf("invalid scheduler cron start: %w", err)
	}
	rule, err := parseCron(input.Cron, input.Timezone)
	if err != nil {
		return nil, err
	}
	runs := make([]string, 0, input.Count)
	for range input.Count {
		after = rule.next(after)
		if after.IsZero() {
			break
		}
		runs = append(runs, date(after))
	}
	return runs, nil
}
