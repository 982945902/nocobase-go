package knowledge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"mime"
	"net/http"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

func proposalMissing() error {
	return failure(404, "PROPOSAL_NOT_FOUND", "Knowledge proposal not found.")
}

type proposalTarget struct {
	ref                Space
	space, doc, parent record
	level              Level
}

func (r *request) target(creating bool, scope, scopeID, docID, parentID string, need Level) (proposalTarget, error) {
	if !creating {
		state, err := r.permitDoc(docID, need)
		if err != nil {
			return proposalTarget{}, err
		}
		return proposalTarget{refOf(state.space), state.space, state.doc, nil, state.level}, nil
	}
	if scope == "" && parentID != "" {
		parent, err := r.permitDoc(parentID, need)
		if err != nil {
			return proposalTarget{}, err
		}
		scope, scopeID = str(parent.space["scope"]), str(parent.space["scopeId"])
	}
	if scope == "" {
		return proposalTarget{}, invalid("SPACE_REQUIRED", "Name the space the proposal belongs to.")
	}
	ref, err := r.scope(scope, scopeID)
	if err != nil {
		return proposalTarget{}, err
	}
	space, err := r.findSpace(ref)
	if err != nil {
		return proposalTarget{}, err
	}
	parent, err := r.verifyParent(space, ref, parentID, need, 1)
	if err != nil {
		return proposalTarget{}, err
	}
	level, err := r.rootAccess(ref)
	if err != nil {
		return proposalTarget{}, err
	}
	if parent != nil {
		level, _, err = r.docAccess(parent, space)
		if err != nil {
			return proposalTarget{}, err
		}
	}
	return proposalTarget{ref, space, nil, parent, level}, nil
}

func (r *request) buildProposal(body record, file *upload) (record, error) {
	kind := str(body["kind"])
	if kind != "create" && kind != "update" && (file != nil || kind != "verify") {
		return nil, invalid("INVALID_KIND", "Invalid proposal kind.")
	}
	reason, err := textField(body, "reason", 500, true, true)
	if err != nil {
		return nil, err
	}
	parent, err := parentField(body)
	if err != nil {
		return nil, err
	}
	target, err := r.target(kind == "create", str(body["scope"]), str(body["scopeId"]), str(body["docId"]), parent, Propose)
	if err != nil {
		if err, ok := err.(interface{ HTTPStatus() int }); ok && err.HTTPStatus() == 404 {
			return nil, invalid("DOC_NOT_FOUND", "Knowledge document not found.")
		}
		return nil, err
	}
	space := target.space
	if space == nil {
		space, err = r.ensureSpace(target.ref)
		if err != nil {
			return nil, err
		}
	}
	row := record{"kind": kind, "status": "pending", "spaceId": space["id"], "reason": reason, "proposerKind": "user", "proposerId": r.id, "authorizedById": r.id, "createdAt": now(), "updatedAt": now()}
	if r.actor.ID != "" {
		row["proposerKind"], row["proposerId"], row["runId"] = r.actor.Type, r.actor.ID, nilIfEmpty(r.runID)
	}
	if kind == "create" {
		if file != nil && str(body["title"]) == "" {
			body["title"] = truncate(str(file.row["filename"]), 200)
		}
		title, err := textField(body, "title", 200, true, true)
		if err != nil {
			return nil, err
		}
		slug, err := textField(body, "slug", 64, false, false)
		if err != nil {
			return nil, err
		}
		if slug == "" {
			slug = slugify(title)
		}
		slug, err = r.chooseSlug(space["id"], slug, title)
		if err != nil {
			return nil, err
		}
		row["title"], row["slug"], row["parentId"] = title, slug, nilIfEmpty(parent)
	} else {
		doc := target.doc
		if doc["archivedAt"] != nil {
			return nil, archived()
		}
		if doc["kind"] == "folder" {
			return nil, invalid("INVALID_KIND", "Folders have no content to propose.")
		}
		if kind == "update" && (doc["kind"] == "file") != (file != nil) {
			return nil, invalid("INVALID_FILE", "Use a file to update a file document, and Markdown for an article.")
		}
		row["docId"], row["baseVersion"] = doc["id"], doc["currentVersion"]
		if _, ok := body["baseVersion"]; ok && kind == "update" {
			number, err := numberField(body, "baseVersion", 1)
			if err != nil || number > integer(doc["currentVersion"]) {
				return nil, invalid("INVALID_VERSION", "Invalid proposal base version.")
			}
			row["baseVersion"] = number
		}
		if _, ok := body["title"]; ok && kind == "update" {
			title, err := textField(body, "title", 200, true, true)
			if err != nil {
				return nil, err
			}
			row["title"] = title
		}
	}
	var content string
	if kind != "verify" {
		if _, ok := body["summary"]; ok {
			summary, err := textField(body, "summary", 300, false, true)
			if err != nil {
				return nil, err
			}
			row["summary"] = summary
		}
		if file == nil {
			content, err = textField(body, "content", 200000, false, false)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(content) == "" {
				return nil, invalid("EMPTY_CONTENT", "The proposed content is empty.")
			}
			row["content"] = content
		} else {
			row["fileId"] = file.row["id"]
			content = "file:" + str(file.row["sha256"])
		}
	}
	row["contentHash"] = checksum(kind + "\n" + content)
	where := `WHERE "proposer_kind"=? AND "proposer_id"=? AND `
	args := []any{row["proposerKind"], row["proposerId"]}
	if row["docId"] != nil {
		where += `"doc_id"=?`
		args = append(args, row["docId"])
	} else {
		where += `"doc_id" IS NULL AND "space_id"=? AND "slug"=?`
		args = append(args, row["spaceId"], row["slug"])
	}
	previous, err := one(r.ctx, r.db, "kb_proposals", where+` AND ("status"='pending' OR ("status"='rejected' AND "content_hash"=?)) ORDER BY CASE "status" WHEN 'pending' THEN 0 ELSE 1 END`, append(args, row["contentHash"])...)
	if err != nil {
		return nil, err
	}
	if previous != nil {
		if previous["status"] == "pending" {
			return nil, failure(409, "KNOWLEDGE_PROPOSAL_PENDING", "A proposal for this target is already waiting.")
		}
		return nil, failure(409, "KNOWLEDGE_PROPOSAL_REJECTED", "The same proposal was already rejected.")
	}
	if row["runId"] != nil {
		var count int
		if err := r.db.QueryRowContext(r.ctx, `SELECT count(*) FROM "kb_proposals" WHERE "run_id"=?`, row["runId"]).Scan(&count); err != nil {
			return nil, err
		}
		if count >= 3 {
			return nil, failure(409, "KNOWLEDGE_PROPOSAL_LIMIT", "The run has reached its proposal limit.")
		}
	}
	if file != nil {
		if err := r.insertFile(file); err != nil {
			return nil, err
		}
	}
	id, err := r.persistentID()
	if err != nil {
		return nil, err
	}
	row["id"] = id
	if _, err := set(r.ctx, r.db, "kb_proposals", "", row); err != nil {
		return nil, err
	}
	r.changed(str(row["spaceId"]), str(row["docId"]), str(row["id"]))
	return row, nil
}

func (r *request) createProposal() error {
	body, err := r.body()
	if err != nil {
		return err
	}
	if err := checked(body, "kind reason", "scope scopeId docId parentId slug title summary content baseVersion"); err != nil {
		return err
	}
	return r.submitProposal(body, nil, http.StatusCreated, "")
}
func (r *request) uploadProposal() error {
	body, file, err := r.multipart("kind reason scope scopeId docId parentId slug title summary baseVersion")
	if err != nil {
		return err
	}
	return r.submitProposal(body, file, 200, "")
}
func (r *request) submitProposal(body record, file *upload, status int, ticketID string) error {
	var row record
	err := r.transact(func() error {
		if ticketID != "" {
			stamp := now()
			result, err := set(r.ctx, r.db, "kb_upload_tickets", `WHERE "id"=? AND "used_at" IS NULL AND "expires_at">?`, record{"usedAt": stamp}, ticketID, database.UTCDateTime(stamp))
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return invalidTicket()
			}
		}
		var err error
		row, err = r.buildProposal(body, file)
		return err
	})
	if err != nil {
		if file != nil {
			r.discard(file)
		}
		return err
	}
	data, err := r.proposalView(row, true)
	if err != nil {
		return err
	}
	return r.json(status, data, nil)
}

func (r *request) proposalByID(id string) (record, error) {
	return one(r.ctx, r.db, "kb_proposals", `WHERE "id"=?`, id)
}

// A missing parent is considered at the root for display and decisions only.
func (r *request) proposalAccess(row, space record) (Level, record, error) {
	if row["docId"] != nil {
		doc, err := r.findDoc(str(row["docId"]))
		if err != nil {
			return NoAccess, nil, err
		}
		if doc != nil && doc["spaceId"] == space["id"] {
			level, _, err := r.docAccess(doc, space)
			return level, doc, err
		}
		return NoAccess, nil, nil
	}
	if row["parentId"] != nil {
		parent, err := r.findDoc(str(row["parentId"]))
		if err != nil {
			return NoAccess, nil, err
		}
		if parent != nil && parent["archivedAt"] == nil && parent["spaceId"] == space["id"] {
			level, _, err := r.docAccess(parent, space)
			return level, nil, err
		}
	}
	ref, known, err := r.s.options.Access.ResolveSpace(r.ctx, refOf(space))
	if err != nil || !known {
		return NoAccess, nil, err
	}
	level, err := r.rootAccess(ref)
	return level, nil, err
}
func (r *request) ownsProposal(row record) bool {
	if r.actor.ID != "" {
		return row["proposerKind"] == r.actor.Type && row["proposerId"] == r.actor.ID
	}
	return row["authorizedById"] == r.id
}

func (r *request) maySeeProposal(row record, level Level) bool {
	return level >= Read && (level >= Edit || row["authorizedById"] == r.id || r.ownsProposal(row))
}
func (r *request) readableProposal(id string) (row, space record, level Level, err error) {
	row, err = r.proposalByID(id)
	if err != nil {
		return
	}
	if row == nil {
		err = proposalMissing()
		return
	}
	space, err = r.spaceByID(row["spaceId"])
	if err != nil {
		return
	}
	if space == nil {
		err = proposalMissing()
		return
	}
	level, _, err = r.proposalAccess(row, space)
	if err == nil && !r.maySeeProposal(row, level) {
		err = proposalMissing()
	}
	return
}
func (r *request) proposalView(row record, full bool) (record, error) {
	space, err := r.spaceByID(row["spaceId"])
	if err != nil {
		return nil, err
	}
	if space == nil {
		return nil, proposalMissing()
	}
	level, doc, err := r.proposalAccess(row, space)
	if err != nil {
		return nil, err
	}
	data := record{}
	for _, key := range strings.Fields("id kind status docId parentId title slug summary content baseVersion reason runId decidedAt comment appliedVersion createdAt") {
		data[key] = row[key]
	}
	data["scope"], data["scopeId"] = space["scope"], space["scopeId"]
	data["spaceTitle"], err = r.s.options.Access.SpaceTitle(r.ctx, refOf(space))
	if err != nil {
		return nil, err
	}
	data["docTitle"], data["docSlug"], data["currentVersion"], data["file"] = str(row["title"]), row["slug"], nil, nil
	data["canDecide"], data["stale"] = row["status"] == "pending" && level >= Edit, false
	data["source"], data["proposer"], data["authorizedBy"], data["decidedBy"] = source(row), r.author(row["proposerKind"], row["proposerId"]), r.author("user", row["authorizedById"]), nil
	if row["decidedById"] != nil {
		data["decidedBy"] = r.author("user", row["decidedById"])
	}
	if doc != nil {
		data["docTitle"], data["docSlug"], data["currentVersion"] = doc["title"], doc["slug"], doc["currentVersion"]
		data["stale"] = row["status"] == "pending" && row["kind"] == "update" && row["baseVersion"] != nil && integer(row["baseVersion"]) < integer(doc["currentVersion"])
		if full {
			base, err := r.findVersion(doc["id"], integer(row["baseVersion"]))
			if err != nil {
				return nil, err
			}
			current, err := r.findVersion(doc["id"], integer(doc["currentVersion"]))
			if err != nil {
				return nil, err
			}
			data["baseContent"], data["currentContent"] = base["content"], current["content"]
		}
	}
	if row["fileId"] != nil {
		data["file"], err = r.fileInfo(row["fileId"], nil, r.fileURL("proposals", str(row["id"])))
		if err != nil {
			return nil, err
		}
	}
	return data, nil
}
func (r *request) getProposal() error {
	row, _, _, err := r.readableProposal(r.PathValue("id"))
	if err != nil {
		return err
	}
	data, err := r.proposalView(row, true)
	if err != nil {
		return err
	}
	return r.json(200, data, nil)
}
func (r *request) downloadProposal() error {
	row, _, _, err := r.readableProposal(r.PathValue("id"))
	if err != nil {
		return err
	}
	return r.serveFile(row["fileId"])
}
func (r *request) listProposals() error {
	q := r.URL.Query()
	status := q.Get("status")
	if status == "" {
		status = "pending"
	}
	switch status {
	case "pending", "accepted", "rejected", "withdrawn":
	default:
		return invalid("INVALID_ARGUMENT", "Invalid proposal status.")
	}
	page, size, err := pagination(r)
	if err != nil {
		return err
	}
	clause := `WHERE "status"=?`
	args := []any{status}
	if q.Has("scope") {
		ref, err := r.queryScope()
		if err != nil {
			return err
		}
		space, err := r.findSpace(ref)
		if err != nil {
			return err
		}
		clause += ` AND "space_id"=?`
		args = append(args, space["id"])
	}
	if id := q.Get("docId"); id != "" {
		clause += ` AND "doc_id"=?`
		args = append(args, id)
	}
	rows, err := read(r.ctx, r.db, "kb_proposals", clause+` ORDER BY "created_at" DESC,"id" DESC`, args...)
	if err != nil {
		return err
	}
	filtered := []record{}
	for _, row := range rows {
		space, err := r.spaceByID(row["spaceId"])
		if err != nil {
			return err
		}
		if space == nil {
			continue
		}
		level, _, err := r.proposalAccess(row, space)
		if err != nil {
			return err
		}
		if r.maySeeProposal(row, level) && (q.Get("decidable") != "true" || level >= Edit && status == "pending") {
			filtered = append(filtered, row)
		}
	}
	selected, meta := pageOf(filtered, page, size)
	data := make([]record, 0, len(selected))
	for _, row := range selected {
		view, err := r.proposalView(row, false)
		if err != nil {
			return err
		}
		data = append(data, view)
	}
	return r.json(200, data, meta)
}
func (r *request) decide(action string) error {
	var body record
	var err error
	if action != "withdraw" {
		body, err = r.body()
		if err != nil {
			return err
		}
		allowed := "comment"
		if action == "accept" {
			allowed += " confirmStale"
		}
		if err := checked(body, "", allowed); err != nil {
			return err
		}
	}
	comment, err := textField(body, "comment", 1000, false, true)
	if err != nil {
		return err
	}
	var row record
	id := r.PathValue("id")
	err = r.transact(func() error {
		var space record
		var level Level
		row, space, level, err = r.readableProposal(id)
		if err != nil {
			return err
		}
		if row["status"] != "pending" {
			return failure(409, "KNOWLEDGE_PROPOSAL_DECIDED", "The proposal is no longer pending.")
		}
		if action == "withdraw" {
			if !r.ownsProposal(row) {
				return forbidden()
			}
		} else if level < Edit {
			return forbidden()
		}
		changes := record{"status": action + "ed", "decidedById": r.id, "decidedAt": now(), "updatedAt": now(), "comment": nilIfEmpty(comment)}
		if action == "withdraw" {
			changes["status"] = "withdrawn"
		}
		if action == "accept" {
			docID, version, note, err := r.applyProposal(row, space, body["confirmStale"] == true, comment)
			if err != nil {
				return err
			}
			changes["docId"], changes["appliedVersion"], changes["comment"] = docID, version, nilIfEmpty(note)
		}
		if _, err := set(r.ctx, r.db, "kb_proposals", `WHERE "id"=? AND "status"='pending'`, changes, id); err != nil {
			return err
		}
		for key, value := range changes {
			row[key] = value
		}
		r.changed(str(row["spaceId"]), str(row["docId"]), id)
		return nil
	})
	if err != nil {
		return err
	}
	data, err := r.proposalView(row, true)
	if err != nil {
		return err
	}
	return r.json(200, data, nil)
}
func (r *request) applyProposal(row, space record, confirm bool, comment string) (string, int, string, error) {
	docID := str(row["docId"])
	stale := failure(409, "KNOWLEDGE_PROPOSAL_STALE", "The proposal is stale; acknowledge the current version before accepting.")
	v := versionChange{title: str(row["title"]), summary: str(row["summary"]), content: str(row["content"]), authorKind: str(row["proposerKind"]), authorID: str(row["proposerId"]), proposal: row["id"], approver: r.id, note: nilIfEmpty(comment), provenance: row}
	kind := "article"
	if row["fileId"] != nil {
		row, err := one(r.ctx, r.db, "kb_files", `WHERE "id"=?`, row["fileId"])
		if err != nil {
			return "", 0, "", err
		}
		if row == nil {
			return "", 0, "", stale
		}
		f := &upload{row: row}
		r.prepareFile(f)
		v = f.apply(v)
		kind = "file"
	}
	if row["kind"] == "create" {
		parentID := str(row["parentId"])
		if parentID != "" {
			parent, err := r.findDoc(parentID)
			if err != nil {
				return "", 0, "", err
			}
			if parent == nil || parent["archivedAt"] != nil || parent["spaceId"] != space["id"] {
				parentID = ""
				comment = strings.TrimSpace(comment + " The proposed parent document is no longer available; the document was filed at the root.")
			}
		}
		slug, err := r.freeProposalSlug(space["id"], str(row["slug"]))
		if err != nil {
			return "", 0, "", err
		}
		id, err := r.insertDoc(refOf(space), parentID, kind, slug, v)
		return id, 1, comment, err
	}
	doc, err := r.findDoc(docID)
	if err != nil {
		return "", 0, "", err
	}
	if doc == nil {
		return "", 0, "", stale
	}
	if doc["archivedAt"] != nil {
		return "", 0, "", archived()
	}
	version := integer(doc["currentVersion"])
	if row["kind"] == "verify" {
		_, err := set(r.ctx, r.db, "kb_docs", `WHERE "id"=?`, record{"verifiedAt": now(), "verifiedById": r.id}, docID)
		return docID, version, comment, err
	}
	if row["baseVersion"] != nil && integer(row["baseVersion"]) < version && !confirm {
		return "", 0, "", stale
	}
	if row["title"] == nil {
		v.title = str(doc["title"])
	}
	if row["summary"] == nil {
		v.summary = str(doc["summary"])
	}
	applied, err := r.appendVersion(docState{doc: doc, space: space}, v, version)
	return docID, applied, comment, err
}
func (r *request) freeProposalSlug(space any, base string) (string, error) {
	if base == "" {
		base = "doc"
	}
	for i := 1; i <= 1000; i++ {
		candidate := slugCandidate(base, i)
		row, err := one(r.ctx, r.db, "kb_docs", `WHERE "space_id"=? AND "slug"=?`, space, candidate)
		if err != nil {
			return "", err
		}
		if row == nil {
			return candidate, nil
		}
	}
	return "", failure(409, "KNOWLEDGE_SLUG_TAKEN", "No free slug for the proposal.")
}

type UploadTicket struct {
	ID        string `json:"id"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expiresAt"`
}
type UploadTicketRequest struct {
	Kind, Reason, DocID, Filename, Title, Slug, Summary, ParentID string
	Space                                                         Space
	BaseVersion                                                   int
}

// IssueUploadTicket is called by an authenticated host workflow. A ticket is
// single-use and redemption independently checks the original viewer's access.
func IssueUploadTicket(ctx context.Context, h *host.Host, options Options, p *authorization.Permissions, actor authorization.Principal, runID string, input UploadTicketRequest) (UploadTicket, error) {
	s := newService(h, options)
	if !s.proposals {
		return UploadTicket{}, proposalMissing()
	}
	if _, err := s.uploadDisk(); err != nil {
		return UploadTicket{}, err
	}
	r := &request{s: s, ctx: ctx, db: h.DB, actor: actor, runID: runID}
	if err := r.identify(p); err != nil {
		return UploadTicket{}, err
	}
	if err := r.checkActor(); err != nil {
		return UploadTicket{}, err
	}
	if input.Kind != "create" && input.Kind != "update" {
		return UploadTicket{}, invalid("INVALID_KIND", "A file proposal must create or update a document.")
	}
	body := record{"kind": input.Kind, "reason": input.Reason}
	if _, err := textField(body, "reason", 500, true, true); err != nil {
		return UploadTicket{}, err
	}
	if input.BaseVersion != 0 {
		body["baseVersion"] = input.BaseVersion
	}
	for k, v := range map[string]string{"scope": input.Space.Scope, "scopeId": input.Space.ScopeID, "docId": input.DocID, "filename": truncate(input.Filename, 255), "title": input.Title, "slug": input.Slug, "summary": input.Summary, "parentId": input.ParentID} {
		if v != "" {
			body[k] = v
		}
	}
	target, err := r.target(input.Kind == "create", input.Space.Scope, input.Space.ScopeID, input.DocID, input.ParentID, Propose)
	if err != nil {
		return UploadTicket{}, err
	}
	if target.doc != nil && target.doc["kind"] != "file" {
		return UploadTicket{}, invalid("INVALID_FILE", "This document is not a file.")
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return UploadTicket{}, err
	}
	id, err := r.persistentID()
	if err != nil {
		return UploadTicket{}, err
	}
	t := time.Now()
	ticket := UploadTicket{id, base64.RawURLEncoding.EncodeToString(secret[:]), iso(t.Add(time.Hour))}
	_, err = set(ctx, h.DB, "kb_upload_tickets", "", record{"id": ticket.ID, "tokenHash": checksum(ticket.Token), "userId": r.id, "actorKind": nilIfEmpty(actor.Type), "actorId": nilIfEmpty(actor.ID), "runId": nilIfEmpty(runID), "request": body, "expiresAt": ticket.ExpiresAt, "createdAt": iso(t)})
	if err != nil {
		return UploadTicket{}, err
	}
	return ticket, nil
}
func (r *request) checkActor() error {
	if r.actor.ID == "" {
		return nil
	}
	if r.actor.Type == "" || r.s.options.AuthorizeActor == nil {
		return forbidden()
	}
	return r.s.options.AuthorizeActor(r.ctx, r.permissions.Principal(), r.actor, r.runID)
}

func invalidTicket() error {
	return failure(401, "INVALID_TICKET", "The upload ticket is invalid, used or expired.")
}
func (r *request) redeem() error {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return invalidTicket()
	}
	id := r.PathValue("id")
	ticket, err := one(r.ctx, r.db, "kb_upload_tickets", `WHERE "id"=?`, id)
	if err != nil {
		return err
	}
	stamp := now()
	if ticket == nil || ticket["usedAt"] != nil || subtle.ConstantTimeCompare([]byte(checksum(token)), []byte(str(ticket["tokenHash"]))) != 1 || str(ticket["expiresAt"]) <= stamp {
		return invalidTicket()
	}
	principal := authorization.Principal{Type: authorization.UserPrincipal, ID: str(ticket["userId"])}
	p, err := r.s.h.Authz.Resolve(r.ctx, principal)
	if err != nil {
		return forbidden()
	}
	if err := r.identify(p); err != nil {
		return err
	}
	if actorID := str(ticket["actorId"]); actorID != "" {
		r.actor = authorization.Principal{Type: str(ticket["actorKind"]), ID: actorID}
		r.runID = str(ticket["runId"])
		if err := r.checkActor(); err != nil {
			return err
		}
	}
	body, _ := ticket["request"].(map[string]any)
	if body == nil {
		return invalidTicket()
	}
	name := str(body["filename"])
	if name == "" {
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Disposition"))
		name = params["filename"]
	}
	file, err := r.acceptFile(r.Body, name, r.Header.Get("Content-Type"))
	if err != nil {
		return err
	}
	return r.submitProposal(body, file, 200, id)
}
