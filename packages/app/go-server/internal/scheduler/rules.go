package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const ruleSource = "rule"

// Rule is the persisted definition of a low-level schedule, including its next
// planned firing. An exhausted rule remains listed with a zero NextRunAt.
type Rule struct {
	Name                string
	Payload             map[string]any
	Every               time.Duration
	Cron, Timezone      string
	From, To, NextRunAt time.Time
	Limit               *int
}

// RuleBackend resolves a configured job backend name for an SDK executor.
func (s *Service) RuleBackend(name string) (string, error) {
	if name == "" || name == "default" {
		return firstNonempty(s.defaultBackend, "memory"), nil
	}
	if _, ok := s.jobBackends[name]; ok || (name == "memory" && s.defaultBackend == "") {
		return name, nil
	}
	return "", fmt.Errorf("unknown schedule backend %q", name)
}

// PutRule writes and attaches an internal SDK rule in job.Scope. Register-only
// attaches the handler by rule identity, leaving any stored definition intact.
func (s *Service) PutRule(ctx context.Context, job Job, registerOnly bool) error {
	if !job.Internal || !validRuleIdentity(job.Scope, job.Name) || (!job.PersistOnly && job.Execute == nil) {
		return errors.New("an SDK rule needs an internal job, a scope, a name and an executor")
	}
	id := s.jobID(job.Scope, job.Name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if local, ok := s.jobs[id]; ok && local.hash != ruleSource {
		return errors.New("schedule identity belongs to another definition")
	}
	if !registerOnly {
		if err := s.writeTx(ctx, func(tx *sql.Tx) error {
			existing, err := s.lookupRule(ctx, tx, job.Scope, job.Name)
			if err != nil {
				return err
			}
			return s.putRule(ctx, tx, job, id, existing)
		}); err != nil {
			return fmt.Errorf("put schedule rule %s:%s: %w", job.Scope, job.Name, err)
		}
	}
	if !job.PersistOnly {
		s.jobs[id] = registeredJob{hash: ruleSource, fn: job.Execute}
		s.refreshBindings()
	}
	return nil
}

// RemoveRule removes a rule in scope without interrupting a claimed firing.
// The local handler remains attached for subsequent creations of the rule.
func (s *Service) RemoveRule(ctx context.Context, scope, name string) error {
	if !validRuleIdentity(scope, name) {
		return errors.New("an SDK rule needs a scope and a name")
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		rule, err := s.lookupRule(ctx, tx, scope, name)
		if err != nil || !rule.active {
			return err
		}
		return s.retireRule(ctx, tx, rule.id, time.Now())
	})
}

// DetachRule stops this service from claiming a rule without changing its
// persisted definition or interrupting a claimed firing.
func (s *Service) DetachRule(scope, name string) error {
	if !validRuleIdentity(scope, name) {
		return errors.New("an SDK rule needs a scope and a name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.jobID(scope, name)
	if s.jobs[id].hash == ruleSource {
		delete(s.jobs, id)
		s.refreshBindings()
	}
	return nil
}

// ListRules returns the SDK rules currently stored in scope, ordered by next
// firing time, with ended rules last and ties ordered by name.
func (s *Service) ListRules(ctx context.Context, scope string) ([]Rule, error) {
	if scope == "" || strings.ContainsRune(scope, 0) {
		return nil, errors.New("an SDK rule needs a scope")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT "job_name","target_config",coalesce("every_ms",0),nullif("cron",' '),nullif("timezone",' '),
 "from_date","to_date","next_run_at","run_limit" FROM "schedule_definitions"
 WHERE "app_name"=? AND "scope"=? AND "source_type"='rule' AND "visibility"='internal' AND "lifecycle_state"='active'`, s.app, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rules := make([]Rule, 0)
	for rows.Next() {
		var rule Rule
		var every int64
		var limit sql.NullInt64
		var payload []byte
		var from, to, next stampValue
		if err := rows.Scan(&rule.Name, &payload, &every, (*textValue)(&rule.Cron), (*textValue)(&rule.Timezone), &from, &to, &next, &limit); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(payload, &rule.Payload); err != nil {
			return nil, fmt.Errorf("read schedule rule %q payload: %w", rule.Name, err)
		}
		rule.Every = time.Duration(every) * time.Millisecond
		rule.From, rule.To, rule.NextRunAt = parseDate(string(from)), parseDate(string(to)), parseDate(string(next))
		if limit.Valid {
			value := int(limit.Int64)
			rule.Limit = &value
		}
		rules = append(rules, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(rules, func(a, b Rule) int {
		if a.NextRunAt.IsZero() && !b.NextRunAt.IsZero() {
			return 1
		}
		if b.NextRunAt.IsZero() && !a.NextRunAt.IsZero() {
			return -1
		}
		if order := a.NextRunAt.Compare(b.NextRunAt); order != 0 {
			return order
		}
		return strings.Compare(a.Name, b.Name)
	})
	return rules, nil
}

func validRuleIdentity(scope, name string) bool {
	return scope != "" && name != "" && !strings.ContainsRune(scope, 0) && !strings.ContainsRune(name, 0)
}

func (s *Service) jobID(scope, name string) string {
	return digest(s.app + "\x00" + scope + "\x00" + name)
}

func validateTiming(job Job) error {
	if (job.Cron != "") == (job.Every != 0) || job.Every < 0 || job.Every%time.Millisecond != 0 {
		return errors.New("a schedule needs either a cron rule or a positive millisecond interval")
	}
	if (job.Limit != nil && *job.Limit < 1) || (!job.From.IsZero() && !job.To.IsZero() && job.From.After(job.To)) {
		return errors.New("invalid schedule firing window or limit")
	}
	if job.Cron != "" {
		_, err := parseCron(job.Cron, job.Timezone)
		return err
	}
	if job.Timezone != "" {
		_, err := time.LoadLocation(job.Timezone)
		return err
	}
	return nil
}

type storedRule struct {
	id, fingerprint string
	active          bool
}

// lookupRule also checks the legacy app/key index for schedules that own the
// desired key. Only a row of this API's source and exact scope is reusable.
func (s *Service) lookupRule(ctx context.Context, tx *sql.Tx, scope, name string) (storedRule, error) {
	var rule storedRule
	var source, visibility, lifecycle string
	var storedScope, storedName, fingerprint textValue
	err := tx.QueryRowContext(ctx, `SELECT "id","source_type","visibility","scope","job_name","last_seen_manifest","lifecycle_state"
 FROM "schedule_definitions" WHERE "app_name"=? AND (("scope"=? AND "job_name"=?) OR "key"=?)
 ORDER BY CASE WHEN "source_type"='rule' THEN 1 ELSE 0 END`+s.limit("1"), s.app, scope, name, scope+":"+name).
		Scan(&rule.id, &source, &visibility, &storedScope, &storedName, &fingerprint, &lifecycle)
	if errors.Is(err, sql.ErrNoRows) {
		return storedRule{}, nil
	}
	if err != nil {
		return storedRule{}, err
	}
	if source != ruleSource || visibility != internalVisibility || string(storedScope) != scope || string(storedName) != name {
		return storedRule{}, errors.New("schedule identity belongs to another definition")
	}
	rule.fingerprint, rule.active = string(fingerprint), lifecycle == "active"
	return rule, nil
}

func (s *Service) putRule(ctx context.Context, tx *sql.Tx, job Job, id string, existing storedRule) error {
	if err := validateTiming(job); err != nil {
		return err
	}
	if !job.From.IsZero() && !job.To.IsZero() && job.From.UnixMilli() >= job.To.UnixMilli() {
		return errors.New("an SDK rule needs an end date later than its start date")
	}
	if job.Immediately && job.Cron != "" && !job.From.IsZero() {
		return errors.New("an immediate cron rule cannot have a start date")
	}
	backend, err := s.RuleBackend(job.Backend)
	if err != nil {
		return err
	}
	// The stock schema requires a non-NULL timezone column.
	storedTimezone := firstNonempty(job.Timezone, " ")
	effectiveTimezone := job.Timezone
	if job.Cron != "" {
		effectiveTimezone = firstNonempty(effectiveTimezone, "UTC")
	}
	overlap := "skip"
	if job.AllowOverlap {
		overlap = "allow"
	}
	payload, err := json.Marshal(job.Payload)
	if err != nil {
		return fmt.Errorf("encode rule payload: %w", err)
	}
	definitionJSON, err := json.Marshal(object{
		"cron": job.Cron, "timezone": effectiveTimezone, "every": job.Every.Milliseconds(), "from": date(job.From), "to": date(job.To),
		"limit": job.Limit, "payload": json.RawMessage(payload), "backend": backend, "overlap": overlap,
	})
	if err != nil {
		return err
	}
	fingerprint := digest(string(definitionJSON))
	if existing.active && existing.fingerprint == fingerprint {
		return nil
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if !job.To.IsZero() && !job.To.After(now) {
		if existing.active {
			return s.retireRule(ctx, tx, existing.id, now)
		}
		return nil
	}
	// Each replacement gets a distinct revision so a worker that selected a
	// firing before a rewrite cannot claim it after the rewrite commits.
	revision := hexToken()
	cron := job.Cron
	if s.oracle && cron == "" {
		cron = " "
	}
	plan := definition{every: job.Every.Milliseconds(), cron: job.Cron, timezone: effectiveTimezone}
	if !job.From.IsZero() {
		plan.from = date(job.From)
	}
	if !job.To.IsZero() {
		plan.to = date(job.To)
	}
	next := firstFiring(plan, now)
	if !existing.active && job.Immediately && job.Cron != "" {
		next = now
	}
	if existing.id == "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO "schedule_definitions" (
 "id","app_name","key","source_type","title","definition_hash","cron","timezone","from_date","to_date","run_limit",
 "target_type","target_config","last_seen_manifest","created_at","updated_at","scope","job_name","backend_name","visibility",
 "every_ms","overlap","pausable","manual_trigger","next_run_at")
 VALUES (?,?,?,'rule',?,?,?,?,?,?,?,'job',?,?,?,?,?,?,?,'internal',?,?,?,?,?)`,
			id, s.app, job.Scope+":"+job.Name, job.Name, revision, cron, storedTimezone, s.optionalStamp(job.From), s.optionalStamp(job.To),
			job.Limit, string(payload), fingerprint, s.stamp(now), s.stamp(now), job.Scope, job.Name, backend, nullableInterval(job.Every),
			overlap, s.boolean(false), s.boolean(false), s.optionalStamp(next))
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET "definition_hash"=?,"cron"=?,"timezone"=?,"from_date"=?,"to_date"=?,
 "run_limit"=?,"target_config"=?,"last_seen_manifest"=?,"updated_at"=?,"backend_name"=?,"every_ms"=?,"overlap"=?,"next_run_at"=?,
 "run_count"=0,"scheduled_count"=0,"last_run_at"=NULL,"last_occurrence_id"=NULL,
 "lifecycle_state"='active',"inactive_reason"=NULL,"deactivated_at"=NULL WHERE "id"=?`,
		revision, cron, storedTimezone, s.optionalStamp(job.From), s.optionalStamp(job.To), job.Limit, string(payload), fingerprint, s.stamp(now),
		backend, nullableInterval(job.Every), overlap, s.optionalStamp(next), existing.id)
	return err
}

func (s *Service) retireRule(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET "lifecycle_state"='inactive',"inactive_reason"='definition_removed',
 "deactivated_at"=?,"updated_at"=?,"next_run_at"=NULL WHERE "id"=?`, s.stamp(now), s.stamp(now), id)
	return err
}

func (s *Service) rulePayload(ctx context.Context, tx *sql.Tx, id string, payload *map[string]any) error {
	var encoded []byte
	if err := tx.QueryRowContext(ctx, `SELECT "target_config" FROM "schedule_definitions" WHERE "id"=?`, id).Scan(&encoded); err != nil {
		return err
	}
	return json.Unmarshal(encoded, payload)
}
