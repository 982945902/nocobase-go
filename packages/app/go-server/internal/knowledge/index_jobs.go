package knowledge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/scheduler"
)

const knowledgeJobScope = "@nocobase/app-plugin-knowledge"

const (
	indexDocumentJob   = "knowledge.indexing.document"
	indexGenerationJob = "knowledge.indexing.generation"
	indexDropJob       = "knowledge.indexing.dropTarget"
	indexReconcileJob  = "knowledge.indexing.reconcile"
	indexCleanupJob    = "knowledge.indexing.cleanup"
)

type indexJobs struct {
	service                    *service
	executor                   *jobs.Executor
	document, generation, drop *jobs.JobType
}

type indexJobPayload struct {
	Version        int    `json:"version"`
	GenerationID   string `json:"generationId"`
	DocID          string `json:"docId,omitempty"`
	SourceRevision string `json:"sourceRevision,omitempty"`
}

func (s *service) registerIndexJobs(ctx context.Context) error {
	if s.options.Index == nil || s.h.Jobs == nil {
		return nil
	}
	var names []string
	if raw := s.h.Config.Setting("knowledge.jobs").Value; raw != nil {
		name := strings.TrimSpace(str(raw))
		section, _, _ := s.h.Config.JobQueueSettings()
		config, _ := section.(map[string]any)
		backends, _ := config["backends"].(map[string]any)
		if name == "" || name == "default" || chars(name) > 100 || strings.ContainsFunc(name, unicode.IsSpace) || backends[name] == nil {
			return nil
		}
		names = []string{name}
	}
	executor, err := s.h.Jobs.GetJobExecutor(knowledgeJobScope, names...)
	if err != nil {
		return err
	}
	worker := &indexJobs{service: s, executor: executor}
	for _, definition := range []struct {
		name string
		typ  **jobs.JobType
		run  func(*request, indexJobPayload, jobs.Execution) error
	}{
		{indexDocumentJob, &worker.document, worker.runDocument},
		{indexGenerationJob, &worker.generation, worker.runGeneration},
		{indexDropJob, &worker.drop, worker.runDrop},
	} {
		job, err := jobs.NewJobType(definition.name, func(ctx context.Context, raw json.RawMessage, run jobs.Execution) error {
			payload, err := parseIndexJobPayload(raw, definition.name == indexDocumentJob)
			if err != nil {
				return err
			}
			return definition.run(worker.request(ctx), payload, run)
		})
		if err != nil {
			return err
		}
		if err := executor.RegisterJob(job); err != nil {
			return err
		}
		*definition.typ = job
	}
	// A restored job can start as soon as Setup returns control to the executor.
	s.indexJobs = worker
	if err := executor.Setup(); err != nil {
		s.indexJobs = nil
		slog.Error("INDEXING_JOBS_UNAVAILABLE")
		return nil
	}
	for _, schedule := range []scheduler.Job{
		{
			Scope: knowledgeJobScope, Name: indexReconcileJob, Internal: true, Every: 30 * time.Second,
			Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
				return nil, worker.reconcile(ctx)
			},
		},
		{
			Scope: knowledgeJobScope, Name: indexCleanupJob, Visibility: "system", Every: time.Hour,
			TitleLabel:       &scheduler.Label{Namespace: knowledgeJobScope, Key: "scheduler.cleanup.title"},
			DescriptionLabel: &scheduler.Label{Namespace: knowledgeJobScope, Key: "scheduler.cleanup.description"},
			Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
				return nil, worker.cleanup(ctx)
			},
		},
	} {
		schedule.Backend = executor.Backend()
		schedule.Payload = record{"version": 1}
		if err := s.h.Scheduler.RegisterJob(ctx, schedule); err != nil {
			return err
		}
	}
	if index, ok := s.options.Index.(*stockIndexer); ok {
		index.jobs = true
	}
	worker.dispatch(ctx)
	return nil
}

func parseIndexJobPayload(raw json.RawMessage, document bool) (indexJobPayload, error) {
	var payload indexJobPayload
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var err error
	if document {
		err = decoder.Decode(&payload)
	} else {
		var generation struct {
			Version      int    `json:"version"`
			GenerationID string `json:"generationId"`
		}
		err = decoder.Decode(&generation)
		payload.Version, payload.GenerationID = generation.Version, generation.GenerationID
	}
	valid := err == nil && payload.Version == 1 && payload.GenerationID != "" && chars(payload.GenerationID) <= 64
	if document {
		revision, err := strconv.ParseInt(payload.SourceRevision, 10, 64)
		valid = valid && payload.DocID != "" && chars(payload.DocID) <= 64 && err == nil && revision >= 0 && strconv.FormatInt(revision, 10) == payload.SourceRevision
	}
	if !valid {
		return indexJobPayload{}, errors.New("invalid knowledge indexing job payload")
	}
	return payload, nil
}

func (w *indexJobs) request(ctx context.Context) *request {
	return &request{ctx: ctx, db: w.service.h.DB, s: w.service}
}

func (w *indexJobs) dispatch(ctx context.Context) {
	if err := w.reconcile(ctx); err != nil && ctx.Err() == nil {
		slog.Error("INDEXING_DISPATCH_FAILED")
	}
}

func generationLifecycle(target record) record {
	life, _ := target["lifecycle"].(map[string]any)
	return life
}

func generationTarget(row record) record {
	target, _ := row["target"].(map[string]any)
	if target == nil {
		target = record{}
	}
	return target
}

func (w *indexJobs) reconcile(ctx context.Context) error {
	r := w.request(ctx)
	return r.transact(func() error {
		settings, err := r.indexRow()
		if err != nil || settings["config"] == nil {
			return err
		}
		t := time.Now()
		cutoff := iso(t.Add(-indexLease))
		building, _ := settings["buildingGenerationId"].(string)
		var targetToDispatch record
		var generationDispatchID string
		if building != "" {
			row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, building)
			if err != nil {
				return err
			}
			if row != nil && row["scanComplete"] != true {
				target := generationTarget(row)
				life := generationLifecycle(target)
				canScan := row["state"] == "queued" || row["state"] == "building" || row["state"] == "failed" && target["openRetryable"] == true
				if canScan && str(life["lastDispatchedAt"]) <= cutoff && str(life["lastActivityAt"]) <= cutoff {
					generationDispatchID, err = r.persistentID()
					if err != nil {
						return err
					}
					targetToDispatch = target
				}
			} else if row != nil && row["state"] == "building" {
				if _, err := r.publishIndex(settings, row); err != nil {
					return err
				}
			}
		}
		stamp := database.UTCDateTime(cutoff)
		work, err := read(r.ctx, r.db, "kb_index_work", `WHERE "generation_id" IN (
			SELECT "id" FROM "kb_index_generations" WHERE "id" IN (?,?) AND "state" IN ('building','active'))
			AND ("last_dispatched_at" IS NULL OR "last_dispatched_at"<=?)
			AND ("last_activity_at" IS NULL OR "last_activity_at"<=?)
			AND ("state" IN ('pending','running') OR ("state"='failed' AND "error_retryable"=?))
			ORDER BY "wanted_revision","doc_id"`+limitRows(r.db, "100"), building, str(settings["activeGenerationId"]), stamp, stamp, sqlBool(r.db, true))
		if err != nil {
			return err
		}
		// Allocate the entire batch before handing any job to the executor.
		dispatchIDs := make([]string, len(work))
		for i := range work {
			dispatchIDs[i], err = r.persistentID()
			if err != nil {
				return err
			}
		}
		if targetToDispatch != nil {
			receipt, err := w.executor.AddJob(w.generation, indexJobPayload{Version: 1, GenerationID: building})
			if err != nil {
				return err
			}
			targetToDispatch["lifecycle"] = record{"dispatchId": generationDispatchID, "lastJobId": receipt.JobID, "lastDispatchedAt": iso(t)}
			if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"target": targetToDispatch}, building); err != nil {
				return err
			}
		}
		for i, item := range work {
			receipt, err := w.executor.AddJob(w.document, indexJobPayload{
				Version: 1, GenerationID: str(item["generationId"]), DocID: str(item["docId"]), SourceRevision: revisionText(item["wantedRevision"]),
			})
			if err != nil {
				return err
			}
			if _, err := set(r.ctx, r.db, "kb_index_work", `WHERE "id"=?`, record{"lastJobId": receipt.JobID, "lastDispatchedAt": iso(t), "dispatchId": dispatchIDs[i]}, item["id"]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *indexJobs) runGeneration(r *request, payload indexJobPayload, run jobs.Execution) error {
	for {
		var generation IndexGeneration
		var lease string
		var more bool
		err := r.transact(func() error {
			settings, err := r.indexRow()
			if err != nil || settings["buildingGenerationId"] != payload.GenerationID || settings["config"] == nil {
				return err
			}
			row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, payload.GenerationID)
			if err != nil || row == nil || row["scanComplete"] == true {
				return err
			}
			target := generationTarget(row)
			life := generationLifecycle(target)
			if life["lastJobId"] != run.JobID {
				return nil
			}
			switch row["state"] {
			case "failed":
				if target["openRetryable"] != true {
					return nil
				}
				fallthrough
			case "queued":
				generation, err = indexGeneration(settings, row)
				if err != nil {
					return err
				}
				lease = newID()
				target["openLease"] = lease
				life["lastActivityAt"] = now()
				_, err = set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": "queued", "target": target, "updatedAt": now()}, payload.GenerationID)
				return err
			case "building":
				life["lastActivityAt"] = now()
				row["target"] = target
				more, err = r.scanIndex(row)
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
		if lease != "" {
			if err := r.openIndex(w.service.options.Index, generation, lease); err != nil {
				return err
			}
			continue
		}
		if err := w.reconcile(r.ctx); err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}

func (w *indexJobs) runDocument(r *request, payload indexJobPayload, run jobs.Execution) error {
	var generation IndexGeneration
	var data IndexDocument
	var workID, lease string
	err := r.transact(func() error {
		settings, err := r.indexRow()
		if err != nil || !currentIndex(settings, payload.GenerationID) || settings["config"] == nil {
			return err
		}
		row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=? AND "state" IN ('building','active')`, payload.GenerationID)
		if err != nil || row == nil {
			return err
		}
		work, err := one(r.ctx, r.db, "kb_index_work", `WHERE "generation_id"=? AND "doc_id"=?`, payload.GenerationID, payload.DocID)
		if err != nil || work == nil || work["lastJobId"] != run.JobID || revisionText(work["wantedRevision"]) != payload.SourceRevision || work["state"] == "done" || work["state"] == "failed" && work["errorRetryable"] != true {
			return err
		}
		var sourceRevision int64
		err = r.db.QueryRowContext(r.ctx, `SELECT "revision" FROM "kb_index_sources" WHERE "doc_id"=?`, payload.DocID).Scan(&sourceRevision)
		if err == sql.ErrNoRows || err == nil && strconv.FormatInt(sourceRevision, 10) != payload.SourceRevision {
			return nil
		}
		if err != nil {
			return err
		}
		generation, err = indexGeneration(settings, row)
		if err != nil {
			return err
		}
		data, err = r.indexDocument(work)
		if err != nil {
			return err
		}
		workID, lease = str(work["id"]), newID()
		_, err = set(r.ctx, r.db, "kb_index_work", `WHERE "id"=?`, record{"state": "running", "dispatchId": lease, "lastActivityAt": now()}, workID)
		return err
	})
	if err != nil || lease == "" {
		return err
	}
	err = r.applyIndexWork(w.service.options.Index, generation, data, workID, lease)
	if r.s.h.Sockets != nil {
		_, _ = r.s.h.Sockets.Publish(r.ctx, "knowledge", knowledgeChange{Kind: "knowledge.changed", DocID: data.ID})
	}
	if err != nil {
		return err
	}
	return w.reconcile(r.ctx)
}

func currentIndex(settings record, id string) bool {
	return settings["activeGenerationId"] == id || settings["buildingGenerationId"] == id
}

// scanIndex advances one committed page. Source tombstones cover documents that
// disappeared before the scan reached their original positions.
func (r *request) scanIndex(row record) (bool, error) {
	id := str(row["id"])
	where := `WHERE "kind"<>'folder'`
	var args []any
	if cursor := str(row["scanCursor"]); cursor != "" {
		where += ` AND "id">?`
		args = append(args, cursor)
	}
	docs, err := read(r.ctx, r.db, "kb_docs", where+` ORDER BY "id"`+limitRows(r.db, "100"), args...)
	if err != nil {
		return false, err
	}
	for _, doc := range docs {
		var revision int64
		err := r.db.QueryRowContext(r.ctx, `SELECT "revision" FROM "kb_index_sources" WHERE "doc_id"=?`, doc["id"]).Scan(&revision)
		if err == sql.ErrNoRows {
			err = r.indexChange(str(doc["id"]), str(doc["spaceId"]), doc["archivedAt"] != nil, false)
		} else if err == nil {
			err = r.queueIndex(id, str(doc["id"]), revision)
		}
		if err != nil {
			return false, err
		}
	}
	more := len(docs) != 0
	updates := record{"updatedAt": now(), "target": row["target"]}
	if more {
		updates["scanCursor"] = docs[len(docs)-1]["id"]
	} else {
		missing, err := read(r.ctx, r.db, "kb_index_sources", `s WHERE NOT EXISTS (
			SELECT 1 FROM "kb_index_work" w WHERE w."generation_id"=? AND w."doc_id"=s."doc_id")
			ORDER BY s."doc_id"`+limitRows(r.db, "100"), id)
		if err != nil {
			return false, err
		}
		for _, source := range missing {
			if err := r.queueIndex(id, str(source["docId"]), revisionNumber(source["revision"])); err != nil {
				return false, err
			}
		}
		more = len(missing) == 100
	}
	updates["scanComplete"] = !more
	_, err = set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, updates, id)
	return more, err
}

func (r *request) publishIndex(settings, generation record) (bool, error) {
	id := generation["id"]
	failed, err := one(r.ctx, r.db, "kb_index_work", `WHERE "generation_id"=? AND "state"='failed' AND ("error_retryable" IS NULL OR "error_retryable"=?) ORDER BY "doc_id"`, id, sqlBool(r.db, false))
	if err != nil {
		return false, err
	}
	t := now()
	if failed != nil {
		_, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": "failed", "errorReason": failed["errorReason"], "errorMessage": failed["errorMessage"], "updatedAt": t}, id)
		return true, err
	}
	pending, err := one(r.ctx, r.db, "kb_index_work", `WHERE "generation_id"=? AND ("state"<>'done' OR "applied_revision"<>"wanted_revision")`, id)
	if err != nil || pending != nil {
		return false, err
	}
	if active := settings["activeGenerationId"]; active != nil && active != id {
		if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": "retired", "retiredAt": t, "cleanupAfter": iso(time.Now().Add(indexRetention)), "updatedAt": t}, active); err != nil {
			return false, err
		}
	}
	if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": "active", "publishedAt": t, "updatedAt": t}, id); err != nil {
		return false, err
	}
	_, err = set(r.ctx, r.db, "kb_indexing_settings", `WHERE "id"='global'`, record{"activeGenerationId": id, "buildingGenerationId": nil})
	if err == nil {
		r.changed("", "", "")
	}
	return true, err
}

func (w *indexJobs) cleanup(ctx context.Context) error {
	r := w.request(ctx)
	var due []record
	err := r.transact(func() error {
		settings, err := r.indexRow()
		if err != nil {
			return err
		}
		t := time.Now()
		active, building := str(settings["activeGenerationId"]), str(settings["buildingGenerationId"])
		expired, err := read(r.ctx, r.db, "kb_index_generations", `WHERE "state"='dropped' AND "id" NOT IN (COALESCE(?, ' '),COALESCE(?, ' ')) AND "updated_at"<=? ORDER BY "updated_at","id"`+limitRows(r.db, "10"), active, building, database.UTCDateTime(iso(t.Add(-7*indexRetention))))
		if err != nil {
			return err
		}
		for _, row := range expired {
			if _, err := r.db.ExecContext(r.ctx, `DELETE FROM "kb_index_work" WHERE "generation_id"=?`, row["id"]); err != nil {
				return err
			}
			if _, err := r.db.ExecContext(r.ctx, `DELETE FROM "kb_index_generations" WHERE "id"=?`, row["id"]); err != nil {
				return err
			}
		}
		stamp := database.UTCDateTime(iso(t))
		requests, err := read(r.ctx, r.db, "kb_index_requests", `WHERE "expires_at"<=? ORDER BY "expires_at","id"`+limitRows(r.db, "100"), stamp)
		if err != nil {
			return err
		}
		for _, row := range requests {
			if _, err := r.db.ExecContext(r.ctx, `DELETE FROM "kb_index_requests" WHERE "id"=?`, row["id"]); err != nil {
				return err
			}
		}
		due, err = read(r.ctx, r.db, "kb_index_generations", `WHERE "state" IN ('retired','superseded','failed','dropping') AND "id" NOT IN (COALESCE(?, ' '),COALESCE(?, ' ')) AND "cleanup_after"<=? ORDER BY "updated_at","id"`+limitRows(r.db, "10"), active, building, stamp)
		if err != nil {
			return err
		}
		for _, row := range due {
			if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": "dropping", "updatedAt": iso(t)}, row["id"]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, row := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := w.executor.AddJob(w.drop, indexJobPayload{Version: 1, GenerationID: str(row["id"])}); err != nil {
			slog.Error("INDEXING_CLEANUP_DISPATCH_FAILED")
		}
	}
	if err := cleanupIndexSpools(ctx, w.service.h.Config.Paths.Storage, time.Now().Add(-indexRetention)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Error("INDEXING_SPOOL_CLEANUP_FAILED")
	}
	return nil
}

var indexSpoolFilename = regexp.MustCompile(`^kb-[a-f0-9]{24}-[a-f0-9-]{36}\.jsonl$`)

func cleanupIndexSpools(ctx context.Context, storage string, cutoff time.Time) error {
	root, err := os.OpenRoot(filepath.Join(storage, "knowledge-indexing-spool"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	removed := 0
	for range 10 {
		entries, err := dir.ReadDir(100)
		if err != nil && err != io.EOF {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !entry.Type().IsRegular() || !indexSpoolFilename.MatchString(entry.Name()) {
				continue
			}
			info, err := root.Lstat(entry.Name())
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
				continue
			}
			if err := root.Remove(entry.Name()); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			removed++
			if removed == 100 {
				return nil
			}
		}
		if err == io.EOF {
			break
		}
	}
	return nil
}

func (w *indexJobs) runDrop(r *request, payload indexJobPayload, _ jobs.Execution) error {
	return r.dropIndex(w.service.options.Index, payload.GenerationID)
}

func (r *request) dropIndex(index SemanticIndexer, id string) error {
	var generation IndexGeneration
	err := r.transact(func() error {
		settings, err := r.indexRow()
		if err != nil || currentIndex(settings, id) {
			return err
		}
		row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=? AND "state" IN ('retired','superseded','failed','dropping') AND "cleanup_after"<=?`, id, database.UTCDateTime(now()))
		if err != nil || row == nil {
			return err
		}
		generation, err = indexGeneration(settings, row)
		if err != nil {
			return err
		}
		_, err = set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": "dropping", "updatedAt": now()}, id)
		return err
	})
	if err != nil || generation.ID == "" {
		return err
	}
	ctx, cancel := context.WithTimeout(r.ctx, indexProviderTimeout)
	defer cancel()
	dropErr := index.Drop(ctx, generation)
	if err := r.ctx.Err(); err != nil {
		return err
	}
	update := record{"state": "dropped", "errorReason": nil, "errorMessage": nil, "updatedAt": now()}
	if dropErr != nil {
		reason, _ := indexFailure(dropErr)
		update["state"], update["errorReason"], update["errorMessage"] = "dropping", reason, "Knowledge index cleanup failed."
		slog.Error("INDEXING_CLEANUP_FAILED", "reason", reason)
	}
	err = r.transact(func() error {
		settings, err := r.indexRow()
		if err != nil || currentIndex(settings, id) {
			return err
		}
		_, err = set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=? AND "state"='dropping'`, update, id)
		return err
	})
	if err == nil && r.s.indexJobs == nil {
		return dropErr
	}
	return err
}
