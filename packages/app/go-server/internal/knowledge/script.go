package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/drive"
)

type Binding struct {
	service         *service
	sweep           chan struct{}
	graceHours      float64
	intervalMinutes float64
}

func NewBinding(h *host.Host, access AccessProvider) (*Binding, error) {
	options, err := stockOptions(h, access)
	if err != nil {
		return nil, err
	}
	s := newService(h, options)
	s.rechunk = make(chan struct{}, 1)
	s.ingest = make(chan struct{}, 1)
	b := &Binding{service: s, graceHours: 24, intervalMinutes: 60}
	if setting := h.Config.Setting("knowledge.cleanup").Value; setting != false {
		b.sweep = make(chan struct{}, 1)
		tuning, _ := setting.(map[string]any)
		if value, ok := tuning["intervalMinutes"]; ok {
			b.intervalMinutes = max(1, cleanupNumber(value))
		}
		if value, ok := tuning["graceHours"]; ok {
			b.graceHours = max(0, cleanupNumber(value))
		}
	}
	return b, nil
}
func (b *Binding) RegisterRemaining(mux *http.ServeMux) error { return b.service.register(mux, true) }
func (b *Binding) Settings() map[string]any {
	settings := map[string]any{"maxFileSize": b.service.maxBytes, "proposals": b.service.proposals, "indexingEnabled": b.service.options.Index != nil, "realtime": b.service.h.Sockets != nil}
	settings["agents"] = b.service.h.Config.HasPlugin("agents")
	settings["cleanup"] = false
	if b.sweep != nil {
		settings["cleanup"] = record{"intervalMinutes": b.intervalMinutes, "graceHours": b.graceHours}
	}
	if stock, ok := b.service.options.Index.(*stockIndexer); ok && len(stock.instances) != 0 {
		instances := make(map[string]any, len(stock.instances))
		for key, item := range stock.instances {
			instances[key] = record{"type": item.info.Type, "name": item.info.Name, "resourceHash": item.resourceHash}
		}
		settings["indexing"] = instances
	}
	return settings
}

func cleanupNumber(value any) float64 {
	if n, ok := value.(float64); ok {
		return n
	}
	return float64(integer(value))
}

func (b *Binding) BindPrompt(registered bool, render func(context.Context, string) (string, error)) error {
	if registered != b.service.h.Config.HasPlugin("agents") {
		return errors.New("unexpected Knowledge online agent registration")
	}
	if registered {
		b.service.h.KnowledgePrompt = render
	}
	return nil
}

func (b *Binding) RegisterUsage(raw json.RawMessage) error {
	var usage struct {
		ID, Plugin, Collection, Download string
		Title                            drive.TranslatedTitle
		Disk                             struct{ Config string }
	}
	if json.Unmarshal(raw, &usage) != nil || usage.ID != "knowledge.files" || usage.Plugin != PackageName || usage.Collection != "kbFiles" || usage.Disk.Config != "knowledge.disk" || usage.Download != "authenticated" || usage.Title.Namespace != PackageName {
		return errors.New("invalid Knowledge file usage")
	}
	if b.service.h.Drive == nil {
		return nil
	}
	return b.service.h.Drive.RegisterUsage(drive.Usage{ID: usage.ID, Title: usage.Title, Plugin: usage.Plugin, Collection: usage.Collection, Table: "kb_files", DiskConfigPath: usage.Disk.Config, Download: usage.Download})
}

func (b *Binding) QueueSweep(raw json.RawMessage) error {
	var request struct{ GraceMs float64 }
	if b.sweep == nil || json.Unmarshal(raw, &request) != nil || request.GraceMs != b.graceHours*60*60000 {
		return errors.New("invalid Knowledge cleanup request")
	}
	select {
	case b.sweep <- struct{}{}:
	default:
	}
	return nil
}

type Invocation struct {
	r                           *request
	state                       docState
	files                       map[string]bool
	downloading                 bool
	download                    record
	people                      map[string]any
	detail                      bool
	tree, permissions, subjects bool
	need                        Level
	adminData                   record
	adminWrite                  *indexWrite
	searchSpace                 *Space
	search                      *searchInvocation
	indexList                   bool
	tuning                      *chunkRequest
	proposal                    *proposalRequest
	upload                      *stagedUpload
	parsePending                bool
	referenced                  map[string]bool
	grants                      *grantWrite
	action                      string
	mutation                    *docMutation
}

func (b *Binding) Open(in *http.Request, path string) (*Invocation, string, error) {
	r := &request{Request: in, s: b.service, ctx: in.Context(), db: b.service.h.DB}
	switch path {
	case "/knowledge/indexingSettings", "/knowledge/indexingSettings/status", "/knowledge/indexingInstances", "/knowledge/embeddingModels", "/knowledge/indexingSettings/rebuild", "/knowledge/indexingSettings/retry":
		return r.openIndexAdmin(path)
	}
	if path == "/knowledge/tickets/:ticketId/redeem" {
		return &Invocation{r: r, need: Propose, action: "propose", upload: &stagedUpload{}, detail: true}, "", nil
	}
	need := Read
	var action string
	switch path {
	case "/knowledge/chunking":
		if in.Method == http.MethodPut {
			need = Manage
		}
	case "/knowledge/proposals/:proposalId/accept":
		need, action = Edit, "accepted"
	case "/knowledge/proposals/:proposalId/reject":
		need, action = Edit, "rejected"
	case "/knowledge/proposals/:proposalId/withdraw":
		need, action = Propose, "withdrawn"
	case "/knowledge/proposals", "/knowledge/proposals/upload":
		if in.Method == http.MethodPost {
			need, action = Propose, "propose"
		}
	case "/knowledge/docs/:docId/replaceFile":
		need, action = Edit, "update"
	case "/knowledge/docs", "/knowledge/docs/upload":
		need, action = Edit, "create"
	case "/knowledge/docs/:docId":
		if in.Method == http.MethodPatch {
			need, action = Edit, "update"
		}
	case "/knowledge/docs/:docId/permissions", "/knowledge/subjects":
		need = Manage
	case "/knowledge/docs/:docId/reparse", "/knowledge/docs/:docId/reindex", "/knowledge/docs/:docId/move", "/knowledge/docs/:docId/archive", "/knowledge/docs/:docId/restore", "/knowledge/docs/:docId/verify":
		need = Edit
		action = path[strings.LastIndexByte(path, '/')+1:]
	}
	if h := b.service.h; h.Permissions != nil && in.Header.Get("X-API-Key") != "" {
		p, err := h.Permissions(in)
		if err != nil {
			return nil, "", err
		}
		if p == nil || !p.IsCredential() {
			return nil, "", credentialForbidden()
		}
		r.grants.all[need] = p.Can(r.ctx, authorization.ActionAccess("kb.knowledge", levelNames[need]+".all"))
		r.grants.related[need] = p.Can(r.ctx, authorization.ActionAccess("kb.knowledge", levelNames[need]+".related"))
		if need == Edit {
			r.grants.all[Manage] = p.Can(r.ctx, authorization.ActionAccess("kb.knowledge", "manage.all"))
			r.grants.related[Manage] = p.Can(r.ctx, authorization.ActionAccess("kb.knowledge", "manage.related"))
		}
		if !r.grants.allowsRoute(need) {
			return nil, "", credentialForbidden()
		}
		actor, err := h.Authz.Resolve(r.ctx, p.Principal())
		if err != nil {
			return nil, "", err
		}
		if err := r.identify(actor); err != nil {
			return nil, "", err
		}
	} else if err := r.authenticate(need, false); err != nil {
		return nil, "", err
	}
	v := &Invocation{r: r, action: action, detail: action != "" || path == "/knowledge/docs/:docId", tree: path == "/knowledge/spaces", need: need, subjects: path == "/knowledge/subjects", permissions: path == "/knowledge/docs/:docId/permissions" || path == "/knowledge/docs/:docId/access"}
	if path == "/knowledge/docs/upload" || path == "/knowledge/docs/:docId/replaceFile" || path == "/knowledge/proposals/upload" {
		v.upload = &stagedUpload{}
	}
	if path == "/knowledge/chunking" {
		v.tuning = &chunkRequest{}
	}
	v.downloading = path == "/knowledge/docs/:docId/file" || path == "/knowledge/proposals/:proposalId/file"
	v.indexList = path == "/knowledge/indexing"
	if path == "/knowledge/search" || v.indexList {
		v.search = &searchInvocation{}
	}
	if id := in.PathValue("docId"); id != "" {
		state, err := r.permitDoc(id, need)
		if err != nil {
			return nil, "", err
		}
		if state.doc["archivedAt"] != nil && r.actor.Type != "" && state.level < Edit {
			return nil, "", docMissing()
		}
		if r.actor.ID == "" && r.grants.allowsRoute(need) {
			allowed, e := r.spaceGrant(refOf(state.space), need)
			if e != nil {
				return nil, "", e
			}
			if !allowed {
				return nil, "", docMissing()
			}
			state.level = min(need, state.level)
		}
		v.state = state
	}
	return v, r.id, nil
}

var errReadScope = errors.New("knowledge read outside authorized document")

func (v *Invocation) Call(ctx context.Context, method string, payload json.RawMessage) (any, error) {
	if v.adminWrite != nil && v.adminData != nil && method != "indexAdmin" {
		return v.adminWrite.call(v.r, method, payload)
	}
	if method == "indexAdmin" && v.adminData != nil {
		return v.adminData, nil
	}
	if v.upload != nil {
		switch method {
		case "ticketFile":
			if v.r.PathValue("ticketId") == "" {
				return nil, errReadScope
			}
			return record{"size": v.upload.size, "ticket": v.upload.ticket}, nil
		case "uploadForm", "attachUpload", "discardUpload", "files", "uploadedVersions", "uploadedProposals":
			return v.uploadCall(method, payload)
		}
	}
	if v.proposal != nil {
		return v.proposalCall(method, payload)
	}
	if v.tuning != nil {
		return v.tuningCall(method, payload)
	}
	if v.mutation != nil && (v.mutation.action == "rechunk" || v.mutation.action == "extraction") && method != "revisionID" {
		return nil, errReadScope
	}
	if v.search != nil {
		if v.indexList {
			switch method {
			case "unfinished":
				return v.unfinished(ctx, payload)
			case "searchRows", "tree":
			default:
				return nil, errReadScope
			}
		}
		return v.searchCall(ctx, method, payload)
	}
	if v.mutation != nil {
		switch method {
		case "revisionActor", "revisionID", "revisionParse", "finishRevision":
			return v.revisionCall(method, payload)
		case "createRef", "createSpace", "slugTaken", "finishCreate":
			return v.createCall(method, payload)
		case "moveAccess":
			return v.moveAccess()
		case "beginDocMutation":
			return v.beginDocMutation()
		case "retryParse":
			return v.retryParse(payload)
		case "finishDocMutation":
			return v.finishDocMutation(payload)
		case "mutationTime":
			return v.mutation.stamp, nil
		}
	}
	if v.permissions || v.subjects {
		return v.permissionCall(ctx, method, payload)
	}
	if v.tree && method == "tree" {
		return v.treeSnapshot(ctx, payload)
	}
	r := v.r
	doc := v.state.doc
	if doc == nil && !(v.action == "create" && (method == "doc" || method == "space")) {
		return nil, errReadScope
	}
	id := str(doc["id"])

	var in struct {
		ID                     string
		Version, Limit, Offset int
		IDs                    []string
		Columns                []string
	}
	if json.Unmarshal(payload, &in) != nil {
		return nil, errReadScope
	}
	switch method {
	case "doc":
		if doc == nil || in.ID != id {
			return v.destination(in.ID)
		}
		if v.detail {
			v.people = make(map[string]any)
			v.allowPerson(str(doc["updatedByKind"]), str(doc["updatedById"]))
			v.allowPerson("user", str(doc["verifiedById"]))
			return doc, nil
		}
		return record{"id": id, "currentVersion": doc["currentVersion"], "spaceId": doc["spaceId"], "kind": doc["kind"], "archivedAt": doc["archivedAt"]}, nil
	case "space":
		if in.ID != str(v.state.space["id"]) {
			return nil, errReadScope
		}
		return v.state.space, nil
	case "access":
		if in.ID != id {
			return nil, errReadScope
		}
		return access(v.state.level), nil
	case "files":
		return v.fileRows(ctx, in.IDs)

	case "breadcrumbs", "counts":
		if !v.detail || in.ID != id {
			return nil, errReadScope
		}
		if method == "breadcrumbs" {
			return r.breadcrumbs(doc, v.state.space)
		}
		children, pending, entries, err := r.docCounts(id)
		return record{"children": children, "pending": pending, "entries": entries}, err
	case "names":
		return v.people, nil
	}
	if in.ID != id && !(in.ID == "" && method == "work") {
		return nil, errReadScope
	}
	indexing := v.action == "reindex" || strings.HasSuffix(r.URL.Path, "/index")
	if indexing {
		switch method {
		case "chunks":
			if in.Version != integer(doc["currentVersion"]) {
				return nil, errReadScope
			}
			return readColumns(ctx, r.db, "kb_chunks", chunkFields, `WHERE "doc_id"=? AND "version"=? ORDER BY "ordinal"`, id, in.Version)
		case "work":
			return v.scriptWork(ctx, in.ID)
		case "reindex":
			return v.queueReindex(in.ID)
		case "indexChanged":
			if w := v.mutation; w != nil && w.queued && !w.done {
				w.announcements++
				w.done = w.announcements == 2
				r.queueChange("", id, "", w.announcements)
				return true, nil
			}
		}
		return nil, errReadScope
	}
	if v.downloading {
		if method != "version" || in.Version < 1 || doc["kind"] != "file" || len(v.files) != 0 {
			return nil, errReadScope
		}
		rows, err := readColumns(ctx, r.db, "kb_doc_versions", downloadFields, "WHERE doc_id=? AND version=?", id, in.Version)
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		v.files = map[string]bool{str(rows[0]["fileId"]): true}
		return rows[0], nil
	}
	version := r.PathValue("version")
	if method == "version" && (version != "" && in.Version > 0 || v.detail && in.Version == integer(doc["currentVersion"])) {
		row, err := r.findVersion(id, in.Version)
		if err != nil {
			return nil, err
		}
		if row != nil {
			v.allowVersion(row)
		}
		return row, nil
	}
	if version != "" || v.detail {
		return nil, errReadScope
	}
	switch method {
	case "count":
		var n int
		err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_doc_versions WHERE doc_id=?`, id).Scan(&n)
		return n, err

	case "history":
		if in.Limit < 1 || in.Limit > 100 || in.Offset < 0 || !slices.Equal(in.Columns, versionKeys) {
			return nil, errReadScope
		}
		rows, err := readColumns(ctx, r.db, "kb_doc_versions", versionFields, `WHERE "doc_id"=? ORDER BY "version" DESC LIMIT ? OFFSET ?`, id, in.Limit, in.Offset)
		if err != nil {
			return nil, err
		}
		for _, entry := range rows {
			v.allowVersion(entry)
		}
		return rows, nil
	}
	return nil, errReadScope
}
func (v *Invocation) fileRows(ctx context.Context, ids []string) (any, error) {
	if len(ids) > 100 {
		return nil, errReadScope
	}
	items := make([]record, 0, len(ids))
	for _, key := range ids {
		if !v.files[key] {
			return nil, errReadScope
		}
		row, err := one(ctx, v.r.db, "kb_files", `WHERE "id"=?`, key)
		if err != nil {
			return nil, err
		}
		if row != nil {
			if v.downloading {
				if v.download != nil || len(ids) != 1 {
					return nil, errReadScope
				}
				v.download = row
			}
			items = append(items, record{"id": key, "filename": row["filename"], "ext": row["ext"], "mimeType": row["mimeType"], "size": row["size"]})
		}
	}
	return items, nil
}

func (v *Invocation) allowVersion(row record) {
	if id := str(row["fileId"]); id != "" {
		if v.files == nil {
			v.files = map[string]bool{}
		}
		v.files[id] = true
	}
	if v.people == nil {
		v.people = map[string]any{}
	}
	v.allowPerson(str(row["authorKind"]), str(row["authorId"]))
	v.allowPerson("user", str(row["approvedById"]))
}
func (v *Invocation) allowPerson(kind, id string) {
	if id == "" || kind == "system" {
		return
	}
	key := kind + ":" + id
	if _, ok := v.people[key]; !ok {
		v.people[key] = v.r.author(kind, id)["name"]
	}
}

var versionKeys = strings.Fields("id docId version title summary contentHash fileId parseStatus parseError authorKind authorId sourceKind sourceId sourceTitle runId proposalId approvedById note createdAt")
var versionFields = projection("kb_doc_versions", versionKeys)
var chunkFields = projection("kb_chunks", strings.Fields("ordinal headingPath anchor lineStart lineEnd charCount"))

func projection(table string, keys []string) []column {
	result := make([]column, 0, len(keys))
	for _, field := range collections[table].fields {
		if slices.Contains(keys, field.key) {
			result = append(result, field)
		}
	}
	return result
}
