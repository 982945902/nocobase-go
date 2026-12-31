package knowledge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

type IndexConfig struct {
	Version int            `json:"version"`
	Key     string         `json:"key"`
	Options map[string]any `json:"options"`
}
type IndexChannel struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}
type IndexInstance struct {
	Key       string         `json:"key"`
	Name      string         `json:"name"`
	Type      string         `json:"type"`
	Channels  []IndexChannel `json:"channels"`
	Available bool           `json:"available"`
	Reason    *string        `json:"reason"`
}
type EmbeddingModel struct {
	Value      string `json:"value"`
	Label      string `json:"label"`
	Dimensions *int   `json:"dimensions"`
}
type EmbeddingService struct {
	Name     string           `json:"name"`
	Title    string           `json:"title"`
	Provider string           `json:"provider"`
	Models   []EmbeddingModel `json:"models"`
}
type IndexGeneration struct {
	ID, Namespace, Type                     string
	ConfigHash, ResourceHash, EmbeddingHash string
	Dimension                               int
	Config                                  IndexConfig
	Target                                  map[string]any
}
type IndexChunk struct {
	ID, Text, Hash, Gate string
	Ordinal              int
}
type IndexDocument struct {
	ID, SpaceID             string
	Revision                int64
	Version                 int
	Deleted, ForceEmbedding bool
	Chunks                  []IndexChunk
}

// SemanticIndexer is supplied by the application. Operations must be idempotent:
// a host job can be retried after an interruption before its watermark commits.
// Replace must reject or ignore a revision older than the one already applied.
type SemanticIndexer interface {
	Instances(context.Context) ([]IndexInstance, error)
	EmbeddingModels(context.Context) ([]EmbeddingService, error)
	Validate(context.Context, IndexConfig) error
	Open(context.Context, IndexGeneration) (target map[string]any, dimension int, err error)
	Replace(context.Context, IndexGeneration, IndexDocument) error
	Drop(context.Context, IndexGeneration) error
}

// SemanticSearchProvider reads only the generation the application is serving.
type SemanticSearchProvider interface {
	SearchIndex(context.Context, IndexGeneration, []SearchSpace, string, int) ([]SearchRank, error)
}

func semanticUnavailable() error {
	return invalid("SEMANTIC_SEARCH_UNAVAILABLE", "This application has no semantic search indexer.")
}
func (r *request) notifyIndex() string {
	if r.s.options.Index != nil && r.s.h.Sockets != nil {
		return "partial"
	}
	return "none"
}
func (s *service) indexRoutes(mux *http.ServeMux, scripted bool) {
	if !scripted {
		for _, route := range []struct {
			path string
			fn   endpoint
			need Level
		}{
			{"GET /chunking", (*request).getChunking, Read}, {"PUT /chunking", (*request).setChunking, Manage},
			{"GET /indexing", (*request).unfinishedIndex, Read}, {"POST /docs/{id}/reindex", (*request).reindex, Edit},
			{"GET /indexingSettings", (*request).indexSettings, NoAccess}, {"GET /indexingSettings/status", (*request).indexStatus, NoAccess},
			{"GET /indexingInstances", (*request).indexInstances, NoAccess}, {"GET /embeddingModels", (*request).embeddingModels, NoAccess},
		} {
			s.route(mux, route.path, route.fn, route.need, false)
		}
		for _, route := range []struct{ method, path, action string }{
			{"PUT", "", "save"}, {"POST", "/rebuild", "rebuild"}, {"POST", "/retry", "retry"},
		} {
			s.route(mux, route.method+" /indexingSettings"+route.path, func(r *request) error { return r.changeIndex(route.action) }, NoAccess, false)
		}
	}
}

func (r *request) indexChange(docID, spaceID string, deleted, force bool) error {
	r.changed(spaceID, docID, "")
	if r.s.options.Index == nil {
		return nil
	}
	var revision int64
	mysql, oracle := database.IsMySQL(r.s.h.DB), isOracle(r.db)
	query := `UPDATE "kb_indexing_settings" SET "source_seq"="source_seq"+1 WHERE "id"='global'`
	if mysql || oracle {
		// The transaction already holds the global settings row lock.
		if _, err := r.db.ExecContext(r.ctx, query); err != nil {
			return err
		}
		query = `SELECT "source_seq" FROM "kb_indexing_settings" WHERE "id"='global'`
	} else {
		query += ` RETURNING "source_seq"`
	}
	if err := r.db.QueryRowContext(r.ctx, query).Scan(&revision); err != nil {
		return err
	}
	forced := int64(0)
	if force {
		forced = revision
	}
	query = `INSERT INTO "kb_index_sources"("doc_id","space_id","revision","deleted","force_embedding_revision","updated_at") VALUES (?,?,?,?,?,?)`
	if mysql {
		query += ` ON DUPLICATE KEY UPDATE
			"space_id"=VALUES("space_id"), "revision"=VALUES("revision"), "deleted"=VALUES("deleted"),
			"force_embedding_revision"=IF(VALUES("force_embedding_revision")>0,VALUES("force_embedding_revision"),"force_embedding_revision"),
			"updated_at"=VALUES("updated_at")`
	} else if oracle {
		query = `MERGE INTO "kb_index_sources" d USING (
			SELECT ? doc_id, ? space_id, ? revision, ? deleted, ? force_revision, ? updated_at FROM dual
		) s ON (d."doc_id"=s.doc_id)
		WHEN MATCHED THEN UPDATE SET d."space_id"=s.space_id,d."revision"=s.revision,d."deleted"=s.deleted,
			d."force_embedding_revision"=CASE WHEN s.force_revision>0 THEN s.force_revision ELSE d."force_embedding_revision" END,
			d."updated_at"=s.updated_at
		WHEN NOT MATCHED THEN INSERT ("doc_id","space_id","revision","deleted","force_embedding_revision","updated_at")
			VALUES (s.doc_id,s.space_id,s.revision,s.deleted,s.force_revision,s.updated_at)`
	} else {
		query += ` ON CONFLICT("doc_id") DO UPDATE SET "space_id"=excluded."space_id","revision"=excluded."revision","deleted"=excluded."deleted","force_embedding_revision"=CASE WHEN excluded."force_embedding_revision">0 THEN excluded."force_embedding_revision" ELSE "kb_index_sources"."force_embedding_revision" END,"updated_at"=excluded."updated_at"`
	}
	if _, err := r.db.ExecContext(r.ctx, query, docID, spaceID, revision, sqlBool(r.db, deleted), forced, database.UTCDateTime(now())); err != nil {
		return err
	}
	settings, err := r.indexRow()
	if err != nil {
		return err
	}
	for _, key := range []string{"activeGenerationId", "buildingGenerationId"} {
		if generationID := str(settings[key]); generationID != "" {
			if err := r.queueIndex(generationID, docID, revision); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *request) queueIndex(generationID, docID string, revision int64) error {
	var current int64
	err := r.db.QueryRowContext(r.ctx, `SELECT "wanted_revision" FROM "kb_index_work" WHERE "generation_id"=? AND "doc_id"=?`, generationID, docID).Scan(&current)
	t := database.UTCDateTime(now())
	switch {
	case err == sql.ErrNoRows:
		id, err := r.persistentID()
		if err != nil {
			return err
		}
		if _, err := r.db.ExecContext(r.ctx, `INSERT INTO "kb_index_work"("id","generation_id","doc_id","wanted_revision","state","created_at","updated_at") VALUES (?,?,?,?,'pending',?,?)`, id, generationID, docID, revision, t, t); err != nil {
			return err
		}
	case err != nil:
		return err
	case revision > current:
		if _, err := r.db.ExecContext(r.ctx, `UPDATE "kb_index_work" SET "wanted_revision"=?,"state"='pending',"dispatch_id"=NULL,"last_job_id"=NULL,"last_dispatched_at"=NULL,"last_activity_at"=NULL,"updated_at"=? WHERE "generation_id"=? AND "doc_id"=?`, revision, t, generationID, docID); err != nil {
			return err
		}
	}
	r.indexDirty = true
	return nil
}
func (r *request) indexRow() (record, error) {
	return one(r.ctx, r.db, "kb_indexing_settings", `WHERE "id"='global'`)
}
func (r *request) workForDoc(docID any) (record, bool, error) {
	if r.s.options.Index == nil {
		return nil, false, nil
	}
	settings, err := r.indexRow()
	if err != nil {
		return nil, false, err
	}
	generation := settings["buildingGenerationId"]
	if generation == nil {
		generation = settings["activeGenerationId"]
	}
	if generation == nil {
		return nil, false, nil
	}
	work, err := one(r.ctx, r.db, "kb_index_work", `WHERE "generation_id"=? AND "doc_id"=?`, generation, docID)
	return work, true, err
}
func (r *request) docIndex() error {
	state, err := r.permitDoc(r.PathValue("id"), Read)
	if err != nil {
		return err
	}
	data, err := r.docIndexView(state.doc)
	if err != nil {
		return err
	}
	return r.json(200, data, record{"notifications": r.notifyIndex()})
}
func (r *request) docIndexView(doc record) (record, error) {
	version := integer(doc["currentVersion"])
	chunks, err := read(r.ctx, r.db, "kb_chunks", `WHERE "doc_id"=? AND "version"=? ORDER BY "ordinal"`, doc["id"], version)
	if err != nil {
		return nil, err
	}
	work, enabled, err := r.workForDoc(doc["id"])
	if err != nil {
		return nil, err
	}
	enabled = enabled && doc["kind"] != "folder" && doc["archivedAt"] == nil
	var state, reason any
	counts := map[string]int{}
	if enabled && len(chunks) > 0 {
		state = "pending"
		if work["state"] == "done" {
			state = "done"
		}
		if work["state"] == "failed" {
			state = "failed"
			reason = "Knowledge indexing failed."
		}
		counts[str(state)] = len(chunks)
	}
	view := make([]record, 0, len(chunks))
	for _, row := range chunks {
		view = append(view, record{"ordinal": row["ordinal"], "headingPath": row["headingPath"], "anchor": row["anchor"], "lines": []any{row["lineStart"], row["lineEnd"]}, "chars": row["charCount"], "state": state, "error": reason})
	}
	return record{"docId": doc["id"], "version": version, "enabled": enabled, "total": len(chunks), "indexed": counts["done"], "pending": counts["pending"], "failed": counts["failed"], "state": state, "chunks": view}, nil
}
func (r *request) reindex() error {
	id := r.PathValue("id")
	err := r.transact(func() error {
		state, err := r.permitDoc(id, Edit)
		if err != nil {
			return err
		}
		if state.doc["kind"] == "folder" {
			return nil
		}
		return r.indexChange(id, str(state.doc["spaceId"]), state.doc["archivedAt"] != nil, true)
	})
	if err != nil {
		return err
	}
	return r.docIndex()
}
func (r *request) unfinishedIndex() error {
	ref, err := r.queryScope()
	if err != nil {
		return err
	}
	space, err := r.findSpace(ref)
	if err != nil {
		return err
	}
	enabled := false
	if global, err := r.indexRow(); err != nil {
		return err
	} else {
		enabled = global["activeGenerationId"] != nil || global["buildingGenerationId"] != nil
	}
	rows, _, err := r.visibleDocs(ref, space)
	if err != nil {
		return err
	}
	output := []record{}
	if enabled {
		for _, doc := range rows {
			if doc["archivedAt"] != nil || doc["kind"] == "folder" {
				continue
			}
			index, err := r.docIndexView(doc)
			if err != nil {
				return err
			}
			if index["state"] == "pending" || index["state"] == "failed" {
				var reason any
				if index["state"] == "failed" {
					reason = index["chunks"].([]record)[0]["error"]
				}
				output = append(output, record{"docId": doc["id"], "title": doc["title"], "kind": doc["kind"], "pending": index["pending"], "failed": index["failed"], "error": reason})
			}
		}
	}
	sort.SliceStable(output, func(i, j int) bool {
		a, b := output[i], output[j]
		if a["failed"] != b["failed"] {
			return integer(a["failed"]) > integer(b["failed"])
		}
		if a["pending"] != b["pending"] {
			return integer(a["pending"]) > integer(b["pending"])
		}
		return str(a["title"]) < str(b["title"])
	})
	return r.json(200, output[:min(len(output), 50)], record{"enabled": enabled, "notifications": r.notifyIndex()})
}
func (r *request) visibleDocs(ref Space, space record) ([]record, Level, error) {
	level, err := r.rootAccess(ref)
	if err != nil {
		return nil, NoAccess, err
	}
	output := []record{}
	if space != nil {
		rows, err := read(r.ctx, r.db, "kb_docs", `WHERE "space_id"=? ORDER BY "sort_order","title","id"`, space["id"])
		if err != nil {
			return nil, NoAccess, err
		}
		for _, row := range rows {
			l, _, err := r.docAccess(row, space)
			if err != nil {
				return nil, NoAccess, err
			}
			if l >= Read {
				output = append(output, row)
			}
		}
	}
	if level < Read && len(output) == 0 {
		return nil, NoAccess, failure(404, "SPACE_NOT_FOUND", "Knowledge space not found.")
	}
	return output, level, nil
}

func (r *request) chunkingView(space record, level Level) record {
	defaults := r.chunkDefaults()
	result := record{"defaults": defaults, "override": nil, "effective": defaults, "rechunking": false, "canManage": level >= Manage}
	settings, _ := space["settings"].(map[string]any)
	if override, ok := chunkingOf(settings["chunking"]); ok {
		result["override"], result["effective"] = override, override
	}
	return result
}
func (r *request) getChunking() error {
	ref, err := r.queryScope()
	if err != nil {
		return err
	}
	space, err := r.findSpace(ref)
	if err != nil {
		return err
	}
	_, level, err := r.visibleDocs(ref, space)
	if err != nil {
		return err
	}
	return r.json(200, r.chunkingView(space, level), nil)
}
func (r *request) setChunking() error {
	body, err := r.body()
	if err != nil {
		return err
	}
	if err := checked(body, "scope override", "scopeId"); err != nil {
		return err
	}
	ref, err := r.scope(str(body["scope"]), str(body["scopeId"]))
	if err != nil {
		return err
	}
	if body["override"] != nil {
		if _, ok := chunkingOf(body["override"]); !ok {
			return invalid("INVALID_CHUNKING", "Invalid chunking limits.")
		}
	}
	var data record
	err = r.transact(func() error {
		level, err := r.rootAccess(ref)
		if err != nil {
			return err
		}
		if level < Manage {
			return forbidden()
		}
		space, err := r.ensureSpace(ref)
		if err != nil {
			return err
		}
		previous := r.chunkingView(space, level)["effective"]
		settings, _ := space["settings"].(map[string]any)
		if settings == nil {
			settings = map[string]any{}
		}
		if body["override"] == nil {
			delete(settings, "chunking")
		} else {
			settings["chunking"] = body["override"]
		}
		space["settings"] = settings
		if _, err := set(r.ctx, r.db, "kb_spaces", `WHERE "id"=?`, record{"settings": settings, "updatedAt": now()}, space["id"]); err != nil {
			return err
		}
		data = r.chunkingView(space, level)
		if previous == data["effective"] {
			return nil
		}
		docs, err := read(r.ctx, r.db, "kb_docs", `WHERE "space_id"=? AND "kind"<>'folder'`, space["id"])
		if err != nil {
			return err
		}
		for _, doc := range docs {
			version := integer(doc["currentVersion"])
			versionRow, err := r.findVersion(doc["id"], version)
			if err != nil {
				return err
			}
			if versionRow != nil {
				if err := r.replaceChunks(doc, space, version, str(versionRow["content"])); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return r.json(200, data, nil)
}

func (r *request) indexAllowed(action string) bool {
	return r.permissions.Can(r.ctx, authorization.ActionAccess("kb.indexing", action))
}
func (r *request) indexSettings() error {
	if !r.indexAllowed("read") {
		return forbidden()
	}
	global, err := r.indexRow()
	if err != nil {
		return err
	}
	return r.json(200, record{"revision": revisionText(global["revision"]), "config": global["config"], "updatedAt": global["updatedAt"], "capabilities": record{"configure": r.indexAllowed("manage"), "rebuild": r.indexAllowed("rebuild")}}, nil)
}
func (r *request) indexInstances() error {
	if !r.indexAllowed("read") {
		return forbidden()
	}
	rows, err := r.s.options.Index.Instances(r.ctx)
	if err != nil {
		return err
	}
	if rows == nil {
		rows = []IndexInstance{}
	}
	return r.json(200, rows, record{"total": len(rows), "reason": nil})
}
func (r *request) embeddingModels() error {
	if !r.indexAllowed("read") {
		return forbidden()
	}
	rows, err := r.s.options.Index.EmbeddingModels(r.ctx)
	if err != nil {
		return err
	}
	if rows == nil {
		rows = []EmbeddingService{}
	}
	var reason any
	if stock, ok := r.s.options.Index.(*stockIndexer); ok && stock.embedding == nil {
		reason = "INDEXING_MODEL_UNKNOWN"
	}
	return r.json(200, rows, record{"total": len(rows), "reason": reason})
}
func (r *request) indexStatus() error {
	if !r.indexAllowed("read") {
		return forbidden()
	}
	global, err := r.indexRow()
	if err != nil {
		return err
	}
	serving, err := r.generationStatus(global["activeGenerationId"])
	if err != nil {
		return err
	}
	target, err := r.generationStatus(global["buildingGenerationId"])
	if err != nil {
		return err
	}
	availability := "disabled"
	var reason any
	building := target != nil
	if target == nil {
		target = serving
	}
	if global["config"] != nil {
		if stock, ok := r.s.options.Index.(*stockIndexer); ok {
			if !stock.jobs {
				reason = "INDEXING_JOBS_UNAVAILABLE"
			} else {
				id := global["activeGenerationId"]
				if id == nil {
					id = global["buildingGenerationId"]
				}
				if id != nil {
					row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, id)
					if err != nil {
						return err
					}
					g, err := indexGeneration(global, row)
					if err != nil {
						return err
					}
					if _, _, err = stock.currentPlan(r.ctx, g); err != nil {
						reason, _ = indexFailure(err)
					}
				}
			}
		}
		failed := target["state"] == "failed" || generationCount(target, "failed") > 0
		switch {
		case reason != nil || serving == nil && failed:
			availability = "unavailable"
		case serving == nil:
			availability = "building"
		case failed || generationCount(serving, "pending") > 0 || generationCount(serving, "failed") > 0:
			availability = "degraded"
		case building:
			availability = "building"
		default:
			availability = "ready"
		}
	}
	return r.json(200, record{"revision": revisionText(global["revision"]), "enabled": global["config"] != nil, "availability": availability, "reason": reason, "serving": serving, "target": target, "observedAt": now()}, nil)
}
func generationCount(generation record, key string) int {
	counts, _ := generation["documents"].(record)
	return integer(counts[key])
}

func (r *request) generationStatus(id any) (record, error) {
	if id == nil {
		return nil, nil
	}
	row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, id)
	if err != nil || row == nil {
		return nil, err
	}
	data := record{}
	for _, key := range strings.Fields("id state type instanceKey scanComplete dimension createdAt publishedAt cleanupAfter") {
		data[key] = row[key]
	}
	data["configRevision"], data["retryPolicy"], data["error"] = revisionText(row["configRevision"]), "hostJobs", nil
	if row["errorReason"] != nil {
		data["error"] = record{"reason": row["errorReason"], "message": "Knowledge indexing failed."}
	}
	var total, done, pending, failed, sections, prepared, committed int
	err = r.db.QueryRowContext(r.ctx, `SELECT count(*),count(CASE WHEN "state"='done' THEN 1 END),count(CASE WHEN "state" IN ('pending','running') THEN 1 END),count(CASE WHEN "state"='failed' THEN 1 END),coalesce(sum("total_chunks"),0),coalesce(sum("prepared_chunks"),0),coalesce(sum(CASE WHEN "state"='done' THEN "total_chunks" ELSE 0 END),0) FROM "kb_index_work" WHERE "generation_id"=?`, id).Scan(&total, &done, &pending, &failed, &sections, &prepared, &committed)
	if err != nil {
		return nil, err
	}
	var totalDocs, totalChunks any
	if row["scanComplete"] == true {
		totalDocs, totalChunks = total, sections
	}
	data["documents"] = record{"total": totalDocs, "done": done, "pending": pending, "failed": failed}
	data["chunks"] = record{"total": totalChunks, "prepared": prepared, "committed": committed}
	return data, nil
}

func revisionText(value any) string {
	if value == nil {
		return "0"
	}
	return fmt.Sprint(value)
}
func revisionNumber(value any) int64 { n, _ := strconv.ParseInt(revisionText(value), 10, 64); return n }
func parseIndexConfig(value any) (IndexConfig, error) {
	m, ok := value.(map[string]any)
	if !ok || len(m) != 3 {
		return IndexConfig{}, invalid("INVALID_INDEXING_CONFIG", "Invalid indexing configuration.")
	}
	options, ok := m["options"].(map[string]any)
	key := str(m["key"])
	if !ok || key == "" || len(key) > 64 || integer(m["version"]) != 1 {
		return IndexConfig{}, invalid("INVALID_INDEXING_CONFIG", "Invalid indexing configuration.")
	}
	return IndexConfig{1, key, options}, nil
}
func (r *request) changeIndex(operation string) error {
	action := operation
	if action == "save" {
		action = "manage"
	} else {
		action = "rebuild"
	}
	if !r.indexAllowed(action) {
		return forbidden()
	}
	body, err := r.body()
	if err != nil {
		return err
	}
	required := "requestId expectedRevision acknowledgeFullRebuild"
	if operation == "save" {
		required += " config"
	}
	if operation == "retry" {
		required += " generationId"
	}
	if err := checked(body, required, ""); err != nil {
		return err
	}
	requestID := str(body["requestId"])
	parsedID, err := uuid.Parse(requestID)
	if err != nil || parsedID.String() != requestID {
		return invalid("INVALID_ARGUMENT", "requestId must be a lowercase UUID.")
	}
	expected := str(body["expectedRevision"])
	revision, err := strconv.ParseInt(expected, 10, 64)
	if err != nil || revision < 0 || strconv.FormatInt(revision, 10) != expected {
		return invalid("INVALID_ARGUMENT", "Invalid expected revision.")
	}
	ack, ok := body["acknowledgeFullRebuild"].(bool)
	if !ok || (!ack && (operation != "save" || body["config"] != nil)) {
		return invalid("INVALID_INPUT", "Acknowledge the full index rebuild.")
	}
	body["operation"] = operation
	payloadHash := canonicalHash(body)
	p := r.permissions.Principal()
	status := 200
	if operation != "save" {
		status = 202
	}
	loadReceipt := func() (any, error) {
		old, err := one(r.ctx, r.db, "kb_index_requests", `WHERE "principal_type"=? AND "principal_id"=? AND "request_id"=?`, p.Type, p.ID, requestID)
		if err != nil || old == nil {
			return nil, err
		}
		if old["operation"] != operation || old["payloadHash"] != payloadHash {
			return nil, failure(409, "INDEXING_REQUEST_CONFLICT", "The request ID already names a different change.")
		}
		return old["receipt"], nil
	}
	receipt, err := loadReceipt()
	if err != nil {
		return err
	}
	if receipt != nil {
		return r.json(status, receipt, nil)
	}
	snapshot, err := r.indexRow()
	if err != nil {
		return err
	}
	if revisionText(snapshot["revision"]) != expected {
		return failure(409, "INDEXING_REVISION_CONFLICT", "The indexing settings have changed.")
	}
	configValue := snapshot["config"]
	if operation == "save" {
		configValue = body["config"]
	}
	if operation != "save" && configValue == nil {
		return invalid("INDEXING_DISABLED", "Indexing is disabled.")
	}
	var config IndexConfig
	var hash, resourceHash, embeddingHash, dimension any
	var instanceType string
	if configValue != nil {
		config, err = parseIndexConfig(configValue)
		if err != nil {
			return err
		}
		if planner, ok := r.s.options.Index.(indexPlanner); ok && operation != "retry" {
			plan, err := planner.plan(r.ctx, config)
			if err != nil {
				return err
			}
			configValue = record{"version": plan.Config.Version, "key": plan.Config.Key, "options": plan.Config.Options}
			hash, resourceHash, embeddingHash, dimension, instanceType = plan.ConfigHash, plan.ResourceHash, plan.EmbeddingHash, plan.Dimension, plan.Type
			if plan.Dimension == nil {
				dimension = nil
			}
		} else if operation != "retry" {
			if err := r.s.options.Index.Validate(r.ctx, config); err != nil {
				return invalid("INDEXING_OPTIONS_INVALID", "Invalid knowledge indexing options.")
			}
			instances, err := r.s.options.Index.Instances(r.ctx)
			if err != nil {
				return err
			}
			for _, item := range instances {
				if item.Key == config.Key && item.Available {
					instanceType = item.Type
					break
				}
			}
			if instanceType == "" {
				return invalid("INDEXING_INSTANCE_UNKNOWN", "Unknown indexing instance.")
			}
			hash = canonicalHash(configValue)
			resourceHash = hash
		}
		if stock, ok := r.s.options.Index.(*stockIndexer); ok {
			if !stock.jobs {
				return invalid("INDEXING_JOBS_UNAVAILABLE", "Host jobs are unavailable.")
			}
			if operation == "retry" {
				id := str(body["generationId"])
				if id == "" || id != snapshot["buildingGenerationId"] && id != snapshot["activeGenerationId"] {
					return invalid("INDEXING_UNAVAILABLE", "This index generation is no longer current.")
				}
				row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, id)
				if err != nil {
					return err
				}
				g, err := indexGeneration(snapshot, row)
				if err != nil {
					return err
				}
				if _, _, err := stock.currentPlan(r.ctx, g); err != nil {
					return err
				}
			}
		}
	}
	err = r.transact(func() error {
		var err error
		receipt, err = loadReceipt()
		if err != nil || receipt != nil {
			return err
		}
		settings, err := r.indexRow()
		if err != nil {
			return err
		}
		if revisionText(settings["revision"]) != expected {
			return failure(409, "INDEXING_REVISION_CONFLICT", "The indexing settings have changed.")
		}
		generationID := settings["buildingGenerationId"]
		if generationID == nil {
			generationID = settings["activeGenerationId"]
		}
		t := now()
		changed := operation != "save" || hash != settings["configHash"]
		if changed {
			r.indexDirty = configValue != nil
			if operation == "retry" {
				generationID = str(body["generationId"])
				if generationID == "" || generationID != settings["buildingGenerationId"] && generationID != settings["activeGenerationId"] {
					return invalid("INDEXING_UNAVAILABLE", "This index generation is no longer current.")
				}
				if _, err := r.db.ExecContext(r.ctx, `UPDATE "kb_index_work" SET "state"='pending',"dispatch_id"=NULL,"last_job_id"=NULL,"last_dispatched_at"=NULL,"last_activity_at"=NULL,"error_reason"=NULL,"error_message"=NULL,"error_revision"=NULL,"error_retryable"=NULL WHERE "generation_id"=? AND "state"='failed'`, generationID); err != nil {
					return err
				}
				generation, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=? AND "state"='failed'`, generationID)
				if err != nil {
					return err
				}
				if generation != nil {
					newState := "building"
					if generationID == settings["activeGenerationId"] {
						newState = "active"
					}
					target, _ := generation["target"].(map[string]any)
					if target["openFailed"] == true {
						newState = "queued"
						generation["scanCursor"] = nil
					}
					delete(target, "lifecycle")
					delete(target, "openLease")
					if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": newState, "target": target, "scanCursor": generation["scanCursor"], "errorReason": nil, "errorMessage": nil}, generationID); err != nil {
						return err
					}
				}
			} else {
				if revision == 1<<63-1 {
					return failure(409, "INDEXING_REVISION_CONFLICT", "The indexing revision cannot advance.")
				}
				revision++
				if building := settings["buildingGenerationId"]; building != nil {
					if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": "superseded", "cleanupAfter": iso(time.Now().Add(indexRetention)), "updatedAt": t}, building); err != nil {
						return err
					}
				}
				generationID = nil
				if configValue != nil {
					id, err := r.persistentID()
					if err != nil {
						return err
					}
					generationID = id
					row := record{"id": generationID, "configRevision": revision, "instanceKey": config.Key, "type": instanceType, "contractVersion": 1, "config": configValue, "configHash": hash, "resourceHash": resourceHash, "embeddingHash": embeddingHash, "dimension": dimension, "target": record{}, "state": "queued", "createdAt": t, "updatedAt": t}
					if _, err := set(r.ctx, r.db, "kb_index_generations", "", row); err != nil {
						return err
					}
				}
				updates := record{"config": configValue, "configHash": hash, "buildingGenerationId": generationID, "revision": revision, "updatedAt": t, "updatedByKind": p.Type, "updatedById": p.ID}
				if configValue == nil {
					if active := settings["activeGenerationId"]; active != nil {
						if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"state": "retired", "retiredAt": t, "cleanupAfter": iso(time.Now().Add(indexRetention)), "updatedAt": t}, active); err != nil {
							return err
						}
					}
					updates["activeGenerationId"] = nil
				}
				if _, err := set(r.ctx, r.db, "kb_indexing_settings", `WHERE "id"='global'`, updates); err != nil {
					return err
				}
			}
		}
		receipt = record{"requestId": requestID, "revision": strconv.FormatInt(revision, 10), "changed": changed, "enabled": configValue != nil, "generationId": generationID, "acceptedAt": t}
		id, err := r.persistentID()
		if err != nil {
			return err
		}
		_, err = set(r.ctx, r.db, "kb_index_requests", "", record{"id": id, "principalType": p.Type, "principalId": p.ID, "requestId": requestID, "operation": operation, "payloadHash": payloadHash, "receipt": receipt, "createdAt": t, "expiresAt": iso(time.Now().Add(7 * 24 * time.Hour))})
		return err
	})
	if err != nil {
		return err
	}
	return r.json(status, receipt, nil)
}

func indexGeneration(settings, row record) (IndexGeneration, error) {
	config, err := parseIndexConfig(row["config"])
	if err != nil {
		return IndexGeneration{}, err
	}
	target, _ := row["target"].(map[string]any)
	return IndexGeneration{ID: str(row["id"]), Namespace: str(settings["namespace"]), Type: str(row["type"]), ConfigHash: str(row["configHash"]), ResourceHash: str(row["resourceHash"]), EmbeddingHash: str(row["embeddingHash"]), Dimension: integer(row["dimension"]), Config: config, Target: target}, nil
}
func (r *request) semanticSearch(provider SemanticSearchProvider, spaces []SearchSpace, query string, limit int) ([]SearchRank, error) {
	settings, err := r.indexRow()
	if err != nil || settings["activeGenerationId"] == nil {
		return nil, err
	}
	row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=? AND "state"='active'`, settings["activeGenerationId"])
	if err != nil || row == nil {
		return nil, err
	}
	generation, err := indexGeneration(settings, row)
	if err != nil {
		return nil, err
	}
	readable, fences, err := r.semanticFences(generation.ID, spaces)
	if err != nil || len(readable) == 0 {
		return nil, err
	}
	ranks, err := provider.SearchIndex(r.ctx, generation, readable, query, limit)
	if err != nil || len(ranks) == 0 {
		return nil, err
	}
	latest, err := r.indexRow()
	if err != nil || latest["activeGenerationId"] != generation.ID {
		return nil, err
	}
	after, newFences, err := r.semanticFences(generation.ID, readable)
	if err != nil {
		return nil, err
	}
	if len(after) != len(readable) {
		return nil, nil
	}
	for i := range fences {
		if fences[i] != newFences[i] {
			return nil, nil
		}
	}
	return ranks, nil
}

func (r *request) semanticFences(generation string, spaces []SearchSpace) ([]SearchSpace, []int64, error) {
	eligible := make([]SearchSpace, 0, len(spaces))
	fences := make([]int64, 0, len(spaces))
	for _, space := range spaces {
		var fence int64
		var outstanding int
		err := r.db.QueryRowContext(r.ctx, `SELECT coalesce(max(s."revision"),0),count(CASE WHEN w."id" IS NULL OR w."state"<>'done' OR w."applied_revision"<>s."revision" THEN 1 END) FROM "kb_index_sources" s LEFT JOIN "kb_index_work" w ON w."doc_id"=s."doc_id" AND w."generation_id"=? WHERE s."space_id"=?`, generation, space.ID).Scan(&fence, &outstanding)
		if err != nil {
			return nil, nil, err
		}
		if fence == 0 || outstanding > 0 {
			continue
		}
		eligible = append(eligible, space)
		fences = append(fences, fence)
	}
	return eligible, fences, nil
}

// ProcessIndex processes a bounded number of durable work items. The application
// calls this from its job worker; no model or vector backend is contacted until
// the application explicitly installs a provider and schedules the operation.
func ProcessIndex(ctx context.Context, h *host.Host, index SemanticIndexer, limit int) (int, error) {
	if index == nil {
		return 0, errors.New("knowledge index provider is required")
	}
	r := &request{ctx: ctx, db: h.DB, s: &service{h: h, options: Options{Index: index}}}
	processed := 0
	for range min(max(limit, 1), 100) {
		worked, err := r.processOneIndex()
		if err != nil {
			return processed, err
		}
		if !worked {
			break
		}
		processed++
	}
	if processed > 0 && h.Sockets != nil {
		_, _ = h.Sockets.Publish(ctx, "knowledge", knowledgeChange{Kind: "knowledge.changed"})
	}
	return processed, nil
}

const indexLease = 5 * time.Minute
const indexProviderTimeout = 4 * time.Minute
const indexRetention = 24 * time.Hour

func (r *request) processOneIndex() (bool, error) {
	worked := false
	var operation func() error
	err := r.transact(func() error {
		settings, err := r.indexRow()
		if err != nil {
			return err
		}
		index := r.s.options.Index
		for _, key := range []string{"buildingGenerationId", "activeGenerationId"} {
			id := settings[key]
			if id == nil {
				continue
			}
			row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, id)
			if err != nil {
				return err
			}
			if row == nil || row["state"] == "failed" {
				continue
			}
			generation, err := indexGeneration(settings, row)
			if err != nil {
				return err
			}
			if row["state"] == "queued" {
				cutoff := iso(time.Now().Add(-indexLease))
				if generation.Target["openLease"] != nil && str(row["updatedAt"]) > cutoff {
					continue
				}
				lease := newID()
				target := make(record, len(generation.Target)+1)
				for key, value := range generation.Target {
					target[key] = value
				}
				target["openLease"] = lease
				if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, record{"target": target, "updatedAt": now()}, id); err != nil {
					return err
				}
				operation = func() error { return r.openIndex(index, generation, lease) }
				worked = true
				return nil
			}
			if row["scanComplete"] != true {
				worked = true
				_, err := r.scanIndex(row)
				return err
			}
			item, err := one(r.ctx, r.db, "kb_index_work", `WHERE "generation_id"=? AND ("state"='pending' OR ("state"='running' AND "last_dispatched_at"<=?) OR ("state"='failed' AND "error_retryable"=? AND "last_activity_at"<=?)) ORDER BY "wanted_revision","doc_id"`, id, database.UTCDateTime(iso(time.Now().Add(-indexLease))), sqlBool(r.db, true), database.UTCDateTime(iso(time.Now().Add(-time.Minute))))
			if err != nil {
				return err
			}
			if item != nil {
				data, err := r.indexDocument(item)
				if err != nil {
					return err
				}
				dispatch := newID()
				if _, err := set(r.ctx, r.db, "kb_index_work", `WHERE "id"=?`, record{"state": "running", "dispatchId": dispatch, "lastDispatchedAt": now()}, item["id"]); err != nil {
					return err
				}
				operation = func() error { return r.applyIndexWork(index, generation, data, str(item["id"]), dispatch) }
				worked = true
				return nil
			}
			if key == "buildingGenerationId" {
				worked, err = r.publishIndex(settings, row)
				if worked || err != nil {
					return err
				}
			}
		}
		retired, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "state" IN ('retired','superseded','failed','dropping') AND "id" NOT IN (COALESCE(?, ' '),COALESCE(?, ' ')) AND "cleanup_after"<=? ORDER BY "cleanup_after"`, settings["activeGenerationId"], settings["buildingGenerationId"], database.UTCDateTime(now()))
		if err != nil {
			return err
		}
		if retired != nil {
			operation = func() error { return r.dropIndex(index, str(retired["id"])) }
			worked = true
			return nil
		}
		_, err = r.db.ExecContext(r.ctx, `DELETE FROM "kb_index_requests" WHERE "expires_at"<=?`, database.UTCDateTime(now()))
		return err
	})
	if err == nil && operation != nil {
		err = operation()
	}
	return worked, err
}

func (r *request) openIndex(index SemanticIndexer, generation IndexGeneration, lease string) error {
	ctx, cancel := context.WithTimeout(r.ctx, indexProviderTimeout)
	defer cancel()
	target, dimension, openErr := index.Open(ctx, generation)
	if r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	if dimension < 0 || dimension > 8192 {
		openErr = fmt.Errorf("index dimension out of range: %d", dimension)
	}
	update := record{"state": "building", "errorReason": nil, "errorMessage": nil, "updatedAt": now()}
	var retry error
	if openErr != nil {
		reason, retryable := indexFailure(openErr)
		update["state"], update["errorReason"], update["errorMessage"] = "failed", reason, "Knowledge indexing failed."
		update["target"] = record{"openFailed": true, "openRetryable": retryable}
		if retryable && r.s.indexJobs != nil {
			retry = errors.New(reason)
		}
	} else {
		if target == nil {
			target = map[string]any{}
		}
		update["target"] = target
		if dimension > 0 {
			update["dimension"] = dimension
		}
	}
	err := r.transact(func() error {
		row, err := one(r.ctx, r.db, "kb_index_generations", `WHERE "id"=? AND "state"='queued'`, generation.ID)
		if err != nil || row == nil {
			retry = nil
			return err
		}
		target, _ := row["target"].(map[string]any)
		if target["openLease"] != lease {
			retry = nil
			return nil
		}
		if lifecycle := generationLifecycle(target); lifecycle != nil {
			lifecycle["lastActivityAt"] = now()
			update["target"].(map[string]any)["lifecycle"] = lifecycle
		}
		_, err = set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=?`, update, generation.ID)
		return err
	})
	if err != nil {
		return err
	}
	return retry
}

func (r *request) indexDocument(work record) (IndexDocument, error) {
	id := str(work["docId"])
	source, err := one(r.ctx, r.db, "kb_index_sources", `WHERE "doc_id"=?`, id)
	if err != nil {
		return IndexDocument{}, err
	}
	doc, err := r.findDoc(id)
	if err != nil {
		return IndexDocument{}, err
	}
	revision := revisionNumber(work["wantedRevision"])
	data := IndexDocument{ID: id, SpaceID: str(source["spaceId"]), Revision: revision, Version: integer(doc["currentVersion"]), Deleted: doc == nil || source["deleted"] == true, ForceEmbedding: revisionNumber(source["forceEmbeddingRevision"]) > revisionNumber(work["appliedRevision"])}
	if !data.Deleted {
		chunks, err := read(r.ctx, r.db, "kb_chunks", `WHERE "doc_id"=? AND "version"=? ORDER BY "ordinal"`, id, data.Version)
		if err != nil {
			return IndexDocument{}, err
		}
		data.Chunks = make([]IndexChunk, 0, len(chunks))
		for _, chunk := range chunks {
			gate := "space:" + data.SpaceID
			if acl := str(chunk["aclKey"]); acl != "" {
				gate = "node:" + acl
			}
			data.Chunks = append(data.Chunks, IndexChunk{str(chunk["id"]), str(chunk["text"]), str(chunk["hash"]), gate, integer(chunk["ordinal"])})
		}
	}
	return data, nil
}

func (r *request) applyIndexWork(index SemanticIndexer, generation IndexGeneration, data IndexDocument, workID, dispatch string) error {
	ctx, cancel := context.WithTimeout(r.ctx, indexProviderTimeout)
	defer cancel()
	update := record{"totalChunks": len(data.Chunks), "dispatchId": nil}
	revision := data.Revision
	replaceErr := index.Replace(ctx, generation, data)
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if replaceErr != nil {
		reason, retryable := indexFailure(replaceErr)
		update["state"], update["errorReason"], update["errorMessage"], update["errorRevision"], update["errorRetryable"] = "failed", reason, "Knowledge indexing failed.", revision, retryable
	} else {
		update["state"], update["appliedRevision"], update["preparedChunks"] = "done", revision, len(data.Chunks)
		update["errorReason"], update["errorMessage"], update["errorRevision"], update["errorRetryable"] = nil, nil, nil, nil
		if stock, ok := index.(*stockIndexer); ok && generation.Dimension == 0 && len(data.Chunks) > 0 {
			dimension, err := stock.indexDimension(ctx, generation)
			if err != nil {
				return err
			}
			if dimension > 0 {
				if _, err := set(r.ctx, r.db, "kb_index_generations", `WHERE "id"=? AND "dimension" IS NULL`, record{"dimension": dimension}, generation.ID); err != nil {
					return err
				}
			}
		}
	}
	t := now()
	update["lastActivityAt"], update["updatedAt"] = t, t
	result, err := set(r.ctx, r.db, "kb_index_work", `WHERE "id"=? AND "dispatch_id"=?`, update, workID, dispatch)
	if err != nil || r.s.indexJobs == nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected > 0 && update["errorRetryable"] == true {
		return errors.New(str(update["errorReason"]))
	}
	return nil
}
