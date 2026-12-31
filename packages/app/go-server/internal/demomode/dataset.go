package demomode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const operationStale = 10 * time.Minute

// Dataset describes the application-owned generation and full business cleanup.
// Both callbacks must respect cancellation. Clear must be safe to retry, including
// when no generation has succeeded and after a partially completed generation.
type Dataset struct {
	ID        string
	Languages []string
	TimeZone  func(language string) string
	Accounts  func(language string) []Account
	Answers   []ModelAnswer
	Generate  func(context.Context, *DatasetOperation) error
	Steps     func(language string) []DatasetStep
	Clear     func(context.Context, *DatasetOperation) error
	Counts    func(context.Context, *DatasetOperation) (map[string]int, error)
}

// DatasetStep describes one weighted generation phase.
type DatasetStep struct {
	Key    string
	Weight float64
	Run    func(context.Context, *DatasetOperation) error
}

type Account struct {
	Username string `json:"username"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Password string `json:"password"`
}

// RegisterDataset registers the isolated demo deployment's dataset before serving requests.
func (s *Service) RegisterDataset(dataset Dataset) error {
	if s.dataset != nil {
		return fmt.Errorf("a demo dataset is already registered")
	}
	if strings.TrimSpace(dataset.ID) != dataset.ID || dataset.ID == "" || len(dataset.ID) > 64 || len(dataset.Languages) == 0 || (dataset.Generate == nil) == (dataset.Steps == nil) || dataset.Clear == nil {
		return fmt.Errorf("demo dataset requires an ID, languages, generation and cleanup")
	}
	dataset.Languages = slices.Clone(dataset.Languages)
	dataset.Answers = slices.Clone(dataset.Answers)
	for i, lang := range dataset.Languages {
		if lang == "" || len(lang) > 16 || slices.Contains(dataset.Languages[:i], lang) {
			return fmt.Errorf("invalid or repeated demo dataset language %q", lang)
		}
	}
	s.dataset = &dataset
	return nil
}

type datasetRow struct {
	state                      string
	id, operation, lang, actor sql.NullString
	percent                    int
	data, failure              []byte
	created, updated, finished any
}

func (s *Service) getDataset(ctx context.Context) (datasetRow, error) {
	var r datasetRow
	err := s.db.QueryRowContext(ctx, `SELECT "state","operation_id","operation","language","actor_id","percent","data","failure","created_at","updated_at","finished_at" FROM "demo_mode_datasets" WHERE "id"=?`, s.dataset.ID).Scan(
		&r.state, &r.id, &r.operation, &r.lang, &r.actor, &r.percent, &r.data, &r.failure, &r.created, &r.updated, &r.finished,
	)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}

func instant(value any) time.Time {
	switch v := value.(type) {
	case time.Time:
		return v
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
			if parsed, err := time.Parse(layout, v); err == nil {
				return parsed
			}
		}
	case int64:
		return time.UnixMilli(v)
	}
	return time.Time{}
}

func (s *Service) datasetTimestamp(now time.Time) any {
	if database.IsOracle(s.db) {
		return goora.TimeStampTZ(now.UTC().Truncate(time.Millisecond))
	}
	if database.IsPostgres(s.db) {
		return now.UTC()
	}
	return database.UTCDateTime(now.UTC().Format("2006-01-02T15:04:05.000Z"))
}

func (s *Service) leaseTimestamp() string {
	if database.IsMySQL(s.db) {
		// MySQL reports changed rows. Advance the timestamp even when two
		// heartbeats fall in the same millisecond.
		return `GREATEST(CAST(? AS DATETIME(3)),"updated_at" + INTERVAL 1000 MICROSECOND)`
	}
	return "?"
}

func (r datasetRow) active() bool { return r.state == "importing" || r.state == "clearing" }

func (r datasetRow) stale(now time.Time) bool {
	return r.active() && now.Sub(instant(r.updated)) >= operationStale
}

func dataBusy() error {
	return demoError(apierror.FailedPrecondition, "DEMO_DATA_BUSY", "The demo data is being imported or cleared.")
}

// DatasetOperation exposes progress and durable records to the application callbacks.
type DatasetOperation struct {
	DatasetID string
	Language  string
	ActorID   string
	StartedAt time.Time
	location  *time.Location
	DB        *sql.DB

	service                                  *Service
	lease                                    string
	data                                     map[string]any
	stage                                    string
	reset                                    bool

	targetLanguage                           string
	carried                                  map[string]bool
	completedWeight, stepWeight, totalWeight float64
}

// DateAgo and DaysAgo preserve the dataset's local calendar across DST changes.
func (o *DatasetOperation) DateAgo(days int) string {
	return o.StartedAt.In(o.location).AddDate(0, 0, -days).Format(time.DateOnly)
}

func (o *DatasetOperation) DaysAgo(days, hour, minute int) time.Time {
	local := o.StartedAt.In(o.location).AddDate(0, 0, -days)
	return time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, o.location)
}

// Sample provides stable, order-independent fixture sampling for a dataset day.
func (o *DatasetOperation) Sample(key string) float64 {
	seed := o.DatasetID + "\x00" + o.Language + "\x00" + o.DateAgo(0) + "\x00" + key
	digest := sha256.Sum256([]byte(seed))
	return float64(binary.BigEndian.Uint64(digest[:8])>>11) / (1 << 53)
}

func (o *DatasetOperation) Data() map[string]any {
	copy := make(map[string]any, len(o.data))
	for key, value := range o.data {
		copy[key] = value
	}
	return copy
}

func (o *DatasetOperation) SetData(ctx context.Context, patch map[string]any) error {
	next := o.Data()
	for key, value := range patch {
		next[key] = value
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := o.update(ctx, `"data"=?`, string(data)); err != nil {
		return err
	}
	o.data = next
	return nil
}

func (o *DatasetOperation) Progress(ctx context.Context, fraction float64) error {
	if math.IsNaN(fraction) || math.IsInf(fraction, 0) {
		return fmt.Errorf("demo progress must be a finite fraction")
	}
	fraction = max(0, min(1, fraction))
	if o.totalWeight > 0 {
		fraction = (o.completedWeight + o.stepWeight*fraction) / o.totalWeight
	}
	percent := min(99, int(math.Floor(100*fraction)))
	return o.update(ctx, `"percent"=CASE WHEN "percent" < ? THEN ? ELSE "percent" END`, percent, percent)
}

type TrackedRecord struct{ Collection, RecordID, KeyField string }

func (o *DatasetOperation) Records(ctx context.Context) ([]TrackedRecord, error) {
	rows, err := o.DB.QueryContext(ctx, `SELECT "collection","record_id","key_field" FROM "demo_mode_records" WHERE "dataset_id"=? ORDER BY "ordinal"`, o.DatasetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []TrackedRecord{}
	for rows.Next() {
		var record TrackedRecord
		if err := rows.Scan(&record.Collection, &record.RecordID, &record.KeyField); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

// Track records business membership for status and cleanup without creating or deleting the business rows.
func (o *DatasetOperation) Track(ctx context.Context, collection, key string, ids ...string) error {
	if key == "" {
		key = "id"
	}
	if collection == "" || len(collection) > 128 || len(key) > 64 {
		return fmt.Errorf("invalid demo tracking collection or key")
	}
	tx, err := o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stamp := o.service.datasetTimestamp(time.Now())
	result, err := tx.ExecContext(ctx, `UPDATE "demo_mode_datasets" SET "updated_at"=`+o.service.leaseTimestamp()+` WHERE "id"=? AND "operation_id"=?`, stamp, o.DatasetID, o.lease)
	if err := requireLease(result, err); err != nil {
		return err
	}
	var ordinal int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX("ordinal"),0) FROM "demo_mode_records" WHERE "dataset_id"=?`, o.DatasetID).Scan(&ordinal); err != nil {
		return err
	}
	insert := o.service.insertIfMissing(`INSERT INTO "demo_mode_records"("dataset_id","collection","record_id","key_field","ordinal","created_at") VALUES (?,?,?,?,?,?)`, "dataset_id,collection,record_id", "record_id")
	for index, id := range ids {
		if id == "" || len(id) > 255 {
			return fmt.Errorf("invalid demo tracking record key")
		}
		if _, err := tx.ExecContext(ctx, insert, o.DatasetID, collection, id, key, ordinal+index+1, stamp); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func requireLease(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return demoError(apierror.FailedPrecondition, "DEMO_DATA_LEASE_LOST", "Another process took over this demo data operation.")
	}
	return nil
}

func (o *DatasetOperation) update(ctx context.Context, fields string, args ...any) error {
	args = append(args, o.service.datasetTimestamp(time.Now()), o.DatasetID, o.lease)
	return requireLease(o.DB.ExecContext(ctx, `UPDATE "demo_mode_datasets" SET `+fields+`, "updated_at"=`+o.service.leaseTimestamp()+` WHERE "id"=? AND "operation_id"=?`, args...))
}

// RunDataset claims and runs generation, clear, or reset, including when invoked by a CLI.
func (s *Service) RunDataset(ctx context.Context, operation, actor, lang string) error {
	o, err := s.claimDataset(ctx, operation, actor, lang)
	if err != nil {
		return err
	}
	return s.executeDataset(ctx, operation, o)
}

func (s *Service) claimDataset(ctx context.Context, operation, actor, lang string) (*DatasetOperation, error) {
	if !s.Enabled() {
		return nil, demoError(apierror.FailedPrecondition, "DEMO_MODE_REQUIRED", "Enable demo mode before changing demo data.")
	}
	if s.dataset == nil {
		return nil, demoError(apierror.NotFoundStatus, "DEMO_DATA_UNAVAILABLE", "This application provides no demo data.")
	}
	if s.db == nil {
		return nil, fmt.Errorf("demo mode database has not been probed")
	}
	if operation != "import" && operation != "clear" && operation != "reset" {
		return nil, fmt.Errorf("unknown demo dataset operation %q", operation)
	}
	r, err := s.getDataset(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if r.active() && !r.stale(now) {
		return nil, dataBusy()
	}
	if operation == "import" && r.state == "ready" {
		return nil, demoError(apierror.AlreadyExists, "DEMO_DATA_EXISTS", "Demo data has already been generated.")
	}
	if operation != "import" {
		if lang == "" {
			lang = r.lang.String
		}
		if actor == "" {
			actor = r.actor.String
		}
	}
	if actor == "" {
		return nil, demoError(apierror.FailedPrecondition, "DEMO_DATA_ACTOR_REQUIRED", "No account is available to run the demo data operation.")
	}
	if lang == "" {
		lang = s.dataset.Languages[0]
	}
	if !slices.Contains(s.dataset.Languages, lang) {
		return nil, demoError(apierror.InvalidArgument, "DEMO_DATA_LANGUAGE", fmt.Sprintf("The demo data is not written in %s.", lang))
	}
	stage := "clearing"
	if operation == "import" && r.state == "" {
		stage = "importing"
	}
	location := time.UTC
	if s.dataset.TimeZone != nil {
		name := s.dataset.TimeZone(lang)
		if name != "" {
			location, err = time.LoadLocation(name)
			if err != nil {
				return nil, fmt.Errorf("invalid demo dataset time zone %q", name)
			}
		}
	}
	o := &DatasetOperation{DatasetID: s.dataset.ID, Language: lang, ActorID: actor, StartedAt: now, DB: s.db, location: location,
		service: s, lease: uuid.NewString(), stage: stage, reset: operation == "reset", data: map[string]any{}}
	if len(r.data) != 0 {
		if err := json.Unmarshal(r.data, &o.data); err != nil {
			return nil, err
		}
	}
	stamp := s.datasetTimestamp(now)
	var result sql.Result
	if r.state == "" {
		result, err = s.db.ExecContext(ctx, s.insertIfMissing(`INSERT INTO "demo_mode_datasets"("id","state","operation_id","operation","language","actor_id","percent","data","created_at","updated_at") VALUES (?,?,?,?,?,?,0,'{}',?,?)`, "id", "id"), o.DatasetID, stage, o.lease, operation, lang, actor, stamp, stamp)
	} else {
		result, err = s.db.ExecContext(ctx, s.datasetClaimSQL(), stage, o.lease, operation, actor, stamp, o.DatasetID, r.state, r.updated, r.id, s.nullLease(r.id))
	}
	if err != nil {
		return nil, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, dataBusy()
	}
	if stage == "clearing" && r.lang.Valid {
		o.Language = r.lang.String
	}
	o.targetLanguage = lang
	return o, nil
}

func (s *Service) executeDataset(ctx context.Context, operation string, o *DatasetOperation) (failure error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := o.update(ctx, `"state"="state"`); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-done
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			failure = fmt.Errorf("demo dataset callback panicked")
		}
		if failure != nil {
			statusCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			message, _ := json.Marshal(map[string]string{"code": "DEMO_DATA_OPERATION_FAILED", "message": "The demo dataset operation failed."})
			failure = errors.Join(failure, o.update(statusCtx, `"state"='failed', "failure"=?, "finished_at"=?, "operation_id"=NULL`, string(message), s.datasetTimestamp(time.Now())))
		}
	}()
	if o.stage == "clearing" {
		if err := o.readCarried(ctx); err != nil {
			return err
		}
		if err := s.dataset.Clear(ctx, o); err != nil {
			return err
		}
		if err := s.clearTracked(ctx, o, operation == "clear", operation == "clear"); err != nil || operation == "clear" {
			return err
		}
		o.data = map[string]any{}
		o.stage = "importing"
	}
	o.Language = o.targetLanguage
	if err := o.update(ctx, `"state"='importing', "percent"=0, "language"=?, "created_at"=?, "data"='{}'`, o.Language, s.datasetTimestamp(o.StartedAt)); err != nil {
		return err
	}
	if err := s.generate(ctx, o); err != nil {
		if leaseErr := o.update(ctx, `"state"='clearing'`); leaseErr != nil {
			return errors.Join(err, leaseErr)
		}
		o.stage = "clearing"
		if clearErr := s.dataset.Clear(ctx, o); clearErr != nil {
			return errors.Join(err, clearErr)
		}
		if carryErr := o.readCarried(ctx); carryErr != nil {
			return errors.Join(err, carryErr)
		}
		return errors.Join(err, s.clearTracked(ctx, o, false, true))
	}
	tx, err := o.identityTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := o.retireIdentities(ctx, tx, true); err != nil {
		return err
	}
	if err := requireLease(tx.ExecContext(ctx, `UPDATE "demo_mode_datasets" SET "state"='ready',"percent"=100,"finished_at"=?,"operation_id"=NULL WHERE "id"=? AND "operation_id"=?`, s.datasetTimestamp(time.Now()), o.DatasetID, o.lease)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) generate(ctx context.Context, o *DatasetOperation) error {
	if s.dataset.Generate != nil {
		return s.dataset.Generate(ctx, o)
	}
	steps := slices.Clone(s.dataset.Steps(o.Language))
	seen := make(map[string]bool, len(steps))
	for i := range steps {
		step := &steps[i]
		if step.Run == nil || step.Key == "" || seen[step.Key] || step.Weight < 0 || math.IsInf(step.Weight, 0) || math.IsNaN(step.Weight) {
			return fmt.Errorf("invalid demo dataset step %q", step.Key)
		}
		seen[step.Key] = true
		if step.Weight == 0 {
			step.Weight = 1
		}
		o.totalWeight += step.Weight
	}
	defer func() { o.totalWeight, o.completedWeight, o.stepWeight = 0, 0, 0 }()
	for _, step := range steps {
		o.stepWeight = step.Weight
		if err := step.Run(ctx, o); err != nil {
			return err
		}
		if err := o.Progress(ctx, 1); err != nil {
			return err
		}
		o.completedWeight += step.Weight
	}
	return nil
}

func (s *Service) clearTracked(ctx context.Context, o *DatasetOperation, removeDataset, retire bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireLease(tx.ExecContext(ctx, `UPDATE "demo_mode_datasets" SET "updated_at"=`+s.leaseTimestamp()+` WHERE "id"=? AND "operation_id"=?`, s.datasetTimestamp(time.Now()), o.DatasetID, o.lease)); err != nil {
		return err
	}
	if retire {
		if err := o.retireIdentities(ctx, tx, false); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM "demo_mode_records" WHERE "dataset_id"=?`, o.DatasetID); err != nil {
		return err
	}
	if removeDataset {
		if _, err := tx.ExecContext(ctx, `DELETE FROM "demo_mode_datasets" WHERE "id"=? AND "operation_id"=?`, o.DatasetID, o.lease); err != nil {
			return err
		}
	}
	return tx.Commit()
}
