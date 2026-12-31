// Package scheduler provides the scheduler administration API and the durable
// worker for jobs registered by the application and its plugins.
package scheduler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/submission"
)

const (
	workerCount     = 4
	leaseTTL        = time.Minute
	heartbeatPeriod = 20 * time.Second
	pollPeriod      = 500 * time.Millisecond
)

// Run identifies one durable firing. Execute should honor cancellation, which
// signals application shutdown or loss of the database lease.
type Run struct {
	ID, ScheduleID, Trigger, UserID string
	ScheduledAt, RunAt, NextRunAt   time.Time
	Payload                         map[string]any // Stored payload for an SDK rule.
}

// Job registers a code-owned schedule in an application scope. Cron and Every
// are mutually exclusive. From and To are inclusive, and Limit counts only
// scheduled firings. Job names must be unique within their scope.
type Job struct {
	Scope, Name, Title, Description string
	TitleLabel, DescriptionLabel    *Label
	Cron, Timezone, Visibility      string
	Backend                         string         // Overrides the default backend name shown in administration.
	Payload                         map[string]any // Included in the stock definition hash.
	Every                           time.Duration
	From, To                        time.Time
	Limit                           *int
	AllowOverlap, Pausable, Manual  bool
	Internal                        bool // Runs durably outside the administration API.
	Immediately                     bool // Starts a new SDK cron rule immediately.
	PersistOnly                     bool // Writes an SDK rule without attaching a local callback.
	Execute                         func(context.Context, Run) (map[string]any, error)
}

type registeredJob struct {
	hash string
	fn   func(context.Context, Run) (map[string]any, error)
}

// Service owns the work loop and the in-process callback registry. Schedule
// definitions, manual requests, leases and history live in the application DB.
type Service struct {
	db       *sql.DB
	cfg      config.Config
	app      string
	postgres bool
	mysql    bool
	oracle   bool

	mu               sync.RWMutex
	jobs             map[string]registeredJob
	bindings         string
	queueProvider    func() []jobs.QueueDescription
	stop             context.CancelFunc
	done             chan struct{}
	wakeup           chan struct{}
	jobBackends      map[string]any
	defaultBackend   string
	schedulerBackend string
	selectedBy       string
}

// New constructs a scheduler for an application whose stock schema is installed.
func New(db *sql.DB, cfg config.Config) (*Service, error) {
	if db == nil {
		return nil, errors.New("scheduler requires an application database")
	}
	rawJobs, _, _ := cfg.JobQueueSettings()
	jobSettings, _ := rawJobs.(map[string]any)
	backends, _ := jobSettings["backends"].(map[string]any)
	fallback, _ := jobSettings["default"].(string)
	name, _ := cfg.Setting("scheduler.jobs").Value.(string)
	selectedBy := "scheduler.jobs"
	if name == "" || name == "default" {
		name, selectedBy = fallback, "jobs.default"
	}
	if name == "" {
		selectedBy = "built-in"
	}
	return &Service{db: db, cfg: cfg, app: firstNonempty(cfg.App.Name, "main"), postgres: database.IsPostgres(db),
		mysql: database.IsMySQL(db), oracle: database.IsOracle(db), jobs: make(map[string]registeredJob), wakeup: make(chan struct{}, workerCount),
		jobBackends: backends, defaultBackend: fallback, schedulerBackend: name, selectedBy: selectedBy}, nil
}

// SetQueueProvider supplies ordinary job queue descriptions for the administration API.
func (s *Service) SetQueueProvider(describe func() []jobs.QueueDescription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueProvider = describe
}

// Start registers the standalone scheduler's maintenance jobs and starts its workers.
func (s *Service) Start(ctx context.Context) error {
	return s.start(ctx, s.maintenanceJobs()...)
}

// StartWorkers starts the workers and the application's receipt maintenance job.
// The scheduler plugin registers its own maintenance job separately.
func (s *Service) StartWorkers(ctx context.Context) error {
	return s.start(ctx, s.receiptMaintenanceJob())
}

func (s *Service) start(ctx context.Context, maintenance ...Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		return errors.New("scheduler already started")
	}
	for _, job := range maintenance {
		if err := s.registerJob(ctx, job); err != nil {
			return err
		}
	}
	ctx, s.stop = context.WithCancel(ctx)
	s.done = make(chan struct{})
	var workers sync.WaitGroup
	for range workerCount {
		workers.Add(1)
		go func() {
			defer workers.Done()
			s.work(ctx)
		}()
	}
	go func() {
		workers.Wait()
		close(s.done)
	}()
	return nil
}

// Close stops the workers and waits for them to write their final outcomes.
func (s *Service) Close() {
	s.mu.RLock()
	stop, done := s.stop, s.done
	s.mu.RUnlock()
	if stop != nil {
		stop()
		<-done
	}
}

func (s *Service) maintenanceJobs() []Job {
	return []Job{
		{
			Scope: schedulerScope, Name: pruneJobName, Visibility: "system", Cron: "0 4 * * *", Timezone: "UTC",
			TitleLabel: &Label{"jobs.pruneOccurrences.title", schedulerScope}, DescriptionLabel: &Label{"jobs.pruneOccurrences.description", schedulerScope},
			Execute: func(ctx context.Context, _ Run) (object, error) { return s.prune(ctx) },
		},
		s.receiptMaintenanceJob(),
	}
}

func (s *Service) receiptMaintenanceJob() Job {
	return Job{
		Scope: "app.mutation-receipts", Name: "prune", Visibility: "system", Every: time.Hour,
		TitleLabel: &Label{"scheduler.prune.title", receiptsLocale}, DescriptionLabel: &Label{"scheduler.prune.description", receiptsLocale},
		Execute: func(ctx context.Context, _ Run) (object, error) {
			_, err := submission.Prune(ctx, s.db, 500)
			return nil, err
		},
	}
}

// RegisterJob reconciles a durable definition with its code and installs the
// callback in this instance. Re-registering preserves history and any pause
// where the current job still allows administrators to switch it off.
func (s *Service) RegisterJob(ctx context.Context, job Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registerJob(ctx, job)
}

// ReconcileScopes archives retired definitions for scopes whose complete job
// registry has been loaded. Leave a scope out when another deployment owns it.
// History remains available. AutoPrune can disable reconciliation on instances
// deliberately running only a subset of the application's plugins.
func (s *Service) ReconcileScopes(ctx context.Context, scopes ...string) error {
	if len(scopes) == 0 || !s.cfg.SchedulerConfig().AutoPrune {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.jobs))
	for id := range s.jobs {
		ids = append(ids, id)
	}
	scopeJSON, err := json.Marshal(scopes)
	if err != nil {
		return err
	}
	idJSON, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		now := s.stamp(time.Now())
		_, err := tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET "lifecycle_state"='inactive',"inactive_reason"='definition_removed',
 "deactivated_at"=?,"updated_at"=?,"next_run_at"=NULL WHERE "app_name"=? AND "source_type"='code' AND "lifecycle_state"='active'
 AND "scope" IN (`+s.jsonValues()+`) AND "id" NOT IN (`+s.jsonValues()+`)`,
			now, now, s.app, string(scopeJSON), string(idJSON))
		return err
	})
}

func (s *Service) registerJob(ctx context.Context, job Job) error {
	if !validRuleIdentity(job.Scope, job.Name) || job.Execute == nil {
		return errors.New("a schedule needs a scope, a name and an executor")
	}
	if err := validateTiming(job); err != nil {
		return err
	}
	if job.Visibility == "" {
		job.Visibility = "business"
	}
	if job.Visibility != "system" && job.Visibility != "business" {
		return errors.New("invalid schedule visibility")
	}
	if job.Internal {
		job.Pausable, job.Manual = false, false
	}
	if (job.TitleLabel != nil && (job.TitleLabel.Key == "" || job.TitleLabel.Namespace == "")) ||
		(job.DescriptionLabel != nil && (job.DescriptionLabel.Key == "" || job.DescriptionLabel.Namespace == "")) {
		return errors.New("a schedule label needs a key and a namespace")
	}
	overlap := "skip"
	if job.AllowOverlap {
		overlap = "allow"
	}
	timezone := firstNonempty(job.Timezone, "UTC")
	options := object{}
	if job.Cron != "" {
		options["cron"] = job.Cron
	} else {
		options["every"] = job.Every.Milliseconds()
	}
	if job.Timezone != "" {
		options["tz"] = timezone
	}
	if !job.From.IsZero() {
		options["startDate"] = date(job.From)
	}
	if !job.To.IsZero() {
		options["endDate"] = date(job.To)
	}
	if job.Limit != nil {
		options["limit"] = *job.Limit
	}
	metadata := object{"overlap": overlap, "visibility": job.Visibility, "pausable": job.Pausable, "manualTrigger": job.Manual}
	if job.TitleLabel != nil {
		metadata["title"] = object{"key": job.TitleLabel.Key, "ns": job.TitleLabel.Namespace}
	} else if job.Title != "" {
		metadata["title"] = job.Title
	}
	if job.DescriptionLabel != nil {
		metadata["description"] = object{"key": job.DescriptionLabel.Key, "ns": job.DescriptionLabel.Namespace}
	} else if job.Description != "" {
		metadata["description"] = job.Description
	}
	// The stock governor hashes sorted JSON, using JSON.stringify string escapes.
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	payload := job.Payload
	if payload == nil {
		payload = object{}
	}
	if err := encoder.Encode(object{"meta": metadata, "options": options, "payload": payload}); err != nil {
		return err
	}
	hash := digest(stockJSONEscapes.Replace(strings.TrimSuffix(encoded.String(), "\n")))
	id := s.jobID(job.Scope, job.Name)
	if s.jobs[id].hash == ruleSource {
		return errors.New("schedule identity belongs to an internal SDK rule")
	}
	if err := s.writeTx(ctx, func(tx *sql.Tx) error {
		d, err := s.upsertJob(ctx, tx, job, id, hash, overlap, timezone)
		if err != nil {
			return err
		}
		id = d.id
		if !d.enabled || d.nextRun != "" {
			return nil
		}
		return s.setNext(ctx, tx, d.id, firstFiring(d, time.Now()))
	}); err != nil {
		return fmt.Errorf("register schedule %s:%s: %w", job.Scope, job.Name, err)
	}
	s.jobs[id] = registeredJob{hash: hash, fn: job.Execute}
	s.refreshBindings()
	return nil
}

// refreshBindings publishes local callback registrations while mu is held.
func (s *Service) refreshBindings() {
	bindings := make([]jobBinding, 0, len(s.jobs))
	for id, registered := range s.jobs {
		bindings = append(bindings, jobBinding{ID: id, Hash: registered.hash})
	}
	encodedBindings, _ := json.Marshal(bindings)
	s.bindings = string(encodedBindings)
	s.signal()
}

func (s *Service) upsertJob(ctx context.Context, tx *sql.Tx, job Job, id, hash, overlap, timezone string) (definition, error) {
	var existing, source string
	key := job.Scope + ":" + job.Name
	// A pre-governor definition can still own the legacy app/key index.
	err := tx.QueryRowContext(ctx, `SELECT "id","source_type" FROM "schedule_definitions" WHERE "app_name"=? AND
 (("scope"=? AND "job_name"=?) OR ("key"=? AND ("source_type"='rule' OR ("source_type"='code' AND "scope" IS NULL AND "job_name" IS NULL))))
 ORDER BY CASE WHEN "source_type"='rule' THEN 0 WHEN "scope" IS NULL THEN 2 ELSE 1 END`+s.limit("1"), s.app, job.Scope, job.Name, key).Scan(&existing, &source)
	if err == nil {
		if source == ruleSource {
			return definition{}, errors.New("schedule identity belongs to an internal SDK rule")
		}
		id = existing
	} else if !errors.Is(err, sql.ErrNoRows) {
		return definition{}, err
	}
	now := s.stamp(time.Now())
	const insert = `INSERT INTO "schedule_definitions" (
 "id","app_name","key","source_type","title","description","definition_hash","cron","timezone","from_date","to_date","run_limit",
 "target_type","target_config","last_seen_manifest","created_at","updated_at","scope","job_name","backend_name","visibility","title_i18n",
 "description_i18n","every_ms","overlap","pausable","manual_trigger")
 VALUES (?,?,?,'code',?,?,?,?,?,?,?,?,'job','{}',?,?,?,?,?,?,?,?,?,?,?,?,?)`
	// MySQL-family upserts evaluate assignments left to right. Evaluate the
	// previous definition hash and lifecycle before either column changes.
	update := ` "next_run_at"=CASE WHEN "schedule_definitions"."definition_hash"=excluded."definition_hash" AND "schedule_definitions"."lifecycle_state"='active'
 THEN "schedule_definitions"."next_run_at" ELSE NULL END,
 "title"=excluded."title","description"=excluded."description","cron"=excluded."cron",
 "timezone"=excluded."timezone","from_date"=excluded."from_date","to_date"=excluded."to_date","run_limit"=excluded."run_limit",
 "scope"=excluded."scope","job_name"=excluded."job_name","backend_name"=excluded."backend_name",
 "visibility"=excluded."visibility","title_i18n"=excluded."title_i18n","description_i18n"=excluded."description_i18n",
 "every_ms"=excluded."every_ms","overlap"=excluded."overlap","pausable"=excluded."pausable","manual_trigger"=excluded."manual_trigger",
 "enabled"=CASE WHEN NOT excluded."pausable" THEN TRUE ELSE "schedule_definitions"."enabled" END,
 "lifecycle_state"='active',"inactive_reason"=NULL,"deactivated_at"=NULL,"sync_status"='synced',"sync_error"=NULL,
 "definition_hash"=excluded."definition_hash","updated_at"=excluded."updated_at"`
	clause := ` ON CONFLICT("id") DO UPDATE SET`
	if s.mysql {
		clause = ` ON DUPLICATE KEY UPDATE`
		update = mysqlInsertedColumn.ReplaceAllString(update, `VALUES($1)`)
	}
	visibility := job.Visibility
	if job.Internal {
		visibility = internalVisibility
	}
	cron := job.Cron
	if s.oracle && cron == "" {
		// The stock Oracle schema requires a non-NULL cron column.
		cron = " "
	}
	title := firstNonempty(job.Title, job.Name)
	backend := firstNonempty(job.Backend, s.backendName(job.Scope))
	if s.oracle && existing != "" {
		// The app's sync-row lock covers both the lookup and this write.
		_, err = tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET
 "next_run_at"=CASE WHEN "definition_hash"=? AND "lifecycle_state"='active' THEN "next_run_at" ELSE NULL END,
 "title"=?,"description"=?,"cron"=?,"timezone"=?,"from_date"=?,"to_date"=?,"run_limit"=?,
 "scope"=?,"job_name"=?,"backend_name"=?,"visibility"=?,"title_i18n"=?,"description_i18n"=?,
 "every_ms"=?,"overlap"=?,"pausable"=?,"manual_trigger"=?,"enabled"=CASE WHEN ?=0 THEN 1 ELSE "enabled" END,
 "lifecycle_state"='active',"inactive_reason"=NULL,"deactivated_at"=NULL,"sync_status"='synced',"sync_error"=NULL,
 "definition_hash"=?,"updated_at"=? WHERE "id"=?`,
			hash, title, nullable(job.Description), cron, timezone, s.optionalStamp(job.From), s.optionalStamp(job.To), job.Limit,
			job.Scope, job.Name, backend, visibility, storedLabel(job.TitleLabel), storedLabel(job.DescriptionLabel),
			nullableInterval(job.Every), overlap, boolNumber(job.Pausable), boolNumber(job.Manual), boolNumber(job.Pausable), hash, now, id)
	} else {
		if s.oracle {
			clause, update = "", ""
		}
		_, err = tx.ExecContext(ctx, insert+clause+update,
			id, s.app, key, title, nullable(job.Description), hash, cron, timezone,
			s.optionalStamp(job.From), s.optionalStamp(job.To), job.Limit, hash, now, now, job.Scope, job.Name, backend, visibility,
			storedLabel(job.TitleLabel), storedLabel(job.DescriptionLabel), nullableInterval(job.Every), overlap, s.boolean(job.Pausable), s.boolean(job.Manual))
	}
	if err != nil {
		return definition{}, err
	}
	return s.definition(ctx, tx, id)
}

var stockJSONEscapes = strings.NewReplacer(`\\`, `\\`, `\u2028`, "\u2028", `\u2029`, "\u2029")

func (s *Service) backendName(scope string) string {
	if scope == schedulerScope {
		return firstNonempty(s.schedulerBackend, "memory")
	}
	return firstNonempty(s.defaultBackend, "memory")
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func storedLabel(label *Label) any {
	if label == nil {
		return nil
	}
	encoded, _ := json.Marshal(label)
	return string(encoded)
}

func nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}

func nullableInterval(every time.Duration) any {
	if every == 0 {
		return nil
	}
	return every.Milliseconds()
}

func (s *Service) setNext(ctx context.Context, q queryer, id string, next time.Time) error {
	_, err := q.ExecContext(ctx, `UPDATE "schedule_definitions" SET "next_run_at"=? WHERE "id"=?`, s.optionalStamp(next), id)
	return err
}

func (s *Service) signal() {
	select {
	case s.wakeup <- struct{}{}:
	default:
	}
}

func (s *Service) callback(d definition) (registeredJob, bool) {
	s.mu.RLock()
	job, ok := s.jobs[d.id]
	s.mu.RUnlock()
	return job, ok && job.hash == d.hash
}

func logFailure(ctx context.Context, message string, err error) {
	slog.ErrorContext(ctx, message, "error", redactReason(err.Error()))
}
