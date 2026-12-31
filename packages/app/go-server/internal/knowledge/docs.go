package knowledge

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
	"nocobase.local/server/internal/authorization"
)

const maxDepth = 4

func newID() string { return uuid.NewString() }
func checksum(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func textField(body record, key string, limit int, required, trim bool) (string, error) {
	raw, exists := body[key]
	if !exists && !required {
		return "", nil
	}
	value, ok := raw.(string)
	if trim {
		value = strings.TrimSpace(value)
	}
	if !ok || (required && value == "") || chars(value) > limit {
		return "", invalid("INVALID_"+strings.ToUpper(key), key+" has an invalid value.")
	}
	if key == "content" {
		value = strings.ReplaceAll(value, "\r\n", "\n")
	}
	return value, nil
}
func numberField(body record, key string, min int) (int, error) {
	n, ok := body[key].(float64)
	if !ok || n < float64(min) || n > 1<<31-1 || n != float64(int(n)) {
		return 0, invalid("INVALID_ARGUMENT", key+" must be an integer.")
	}
	return int(n), nil
}
func parentField(body record) (string, error) {
	if body["parentId"] == nil {
		return "", nil
	}
	id, ok := body["parentId"].(string)
	if !ok || len(id) > 64 {
		return "", invalid("INVALID_PARENT", "Invalid parent document.")
	}
	return id, nil
}

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(title string) string {
	text := strings.Map(func(c rune) rune {
		if unicode.IsMark(c) {
			return -1
		}
		return unicode.ToLower(c)
	}, norm.NFKD.String(title))
	text = strings.Trim(nonSlug.ReplaceAllString(text, "-"), "-")
	if len(text) > 64 {
		text = strings.TrimRight(text[:64], "-")
	}
	if text == "" {
		return "doc"
	}
	return text
}

type docState struct {
	doc, space record
	level      Level
	source     record
}

func (r *request) findDoc(id string) (record, error) {
	return one(r.ctx, r.db, "kb_docs", `WHERE "id"=?`, id)
}
func (r *request) findVersion(id any, version int) (record, error) {
	return one(r.ctx, r.db, "kb_doc_versions", `WHERE "doc_id"=? AND "version"=?`, id, version)
}

func (r *request) permitDoc(id string, required Level) (docState, error) {
	doc, err := r.findDoc(id)
	if err != nil {
		return docState{}, err
	}
	if doc == nil {
		return docState{}, docMissing()
	}
	space, err := r.spaceByID(doc["spaceId"])
	if err != nil {
		return docState{}, err
	}
	if space == nil {
		return docState{}, docMissing()
	}
	level, source, err := r.docAccess(doc, space)
	if err != nil {
		return docState{}, err
	}
	if level < Read {
		return docState{}, docMissing()
	}
	if level < required {
		message := "You may not change the knowledge here."
		switch required {
		case Propose:
			message = "You may not propose knowledge changes here."
		case Manage:
			message = "You may not change who may access this."
		}
		return docState{}, failure(http.StatusForbidden, "FORBIDDEN", message)
	}
	return docState{doc, space, level, source}, nil
}

func (r *request) ancestors(doc record) ([]record, error) {
	chain := []record{}
	seen := map[string]bool{str(doc["id"]): true}
	for id := str(doc["parentId"]); id != "" && !seen[id]; {
		seen[id] = true
		parent, err := r.findDoc(id)
		if err != nil {
			return nil, err
		}
		if parent == nil || parent["spaceId"] != doc["spaceId"] {
			break
		}
		chain = append(chain, parent)
		id = str(parent["parentId"])
	}
	return chain, nil
}

func (r *request) docAccess(doc, space record) (Level, record, error) {
	ref, known, err := r.s.options.Access.ResolveSpace(r.ctx, refOf(space))
	if err != nil {
		return NoAccess, nil, err
	}
	if !known {
		return NoAccess, record{"kind": "none"}, nil
	}
	ceiling, err := r.accessCeiling(ref)
	if err != nil || ceiling == NoAccess {
		return NoAccess, record{"kind": "none"}, err
	}
	level, err := r.s.options.Access.SpaceAccess(r.ctx, r.permissions, ref)
	if err != nil {
		return NoAccess, nil, err
	}
	level = min(level, ceiling)
	if level >= Manage {
		return Manage, record{"kind": "manager"}, nil
	}
	source := record{"kind": "none"}
	if level > 0 {
		source["kind"] = "space"
	}
	// A null access key guarantees every ancestor inherits the space's access.
	if doc["aclKey"] == nil {
		return level, source, nil
	}
	chain, err := r.ancestors(doc)
	if err != nil {
		return NoAccess, nil, err
	}
	chain = append([]record{doc}, chain...)
	principals := [2]authorization.Principal{r.permissions.Principal(), r.actor}
	levels := [2]Level{level, level}
	sources := [2]record{source, source}
	for i := len(chain) - 1; i >= 0; i-- {
		node := chain[i]
		if node["accessMode"] == "custom" {
			levels = [2]Level{}
			none := record{"kind": "none"}
			sources = [2]record{none, none}
		}
		if node["aclKey"] != node["id"] {
			continue
		}
		entries, err := read(r.ctx, r.db, "kb_doc_access", `WHERE "doc_id"=? ORDER BY "subject_type","subject_id"`, node["id"])
		if err != nil {
			return NoAccess, nil, err
		}
		for _, entry := range entries {
			typ, id := str(entry["subjectType"]), str(entry["subjectId"])
			granted := parseLevel(str(entry["level"]))
			for party, principal := range principals {
				if principal.ID == "" || granted <= levels[party] {
					continue
				}
				matches, err := r.matchesSubject(principal, typ, id, ref)
				if err != nil {
					return NoAccess, nil, err
				}
				if matches {
					levels[party] = granted
					subject, err := r.describeSubject(typ, id, ref)
					if err != nil {
						return NoAccess, nil, err
					}
					sources[party] = record{"kind": "entry", "docId": node["id"], "docTitle": node["title"], "subject": subject}
				}
			}
		}
	}
	party := 0
	if r.actor.ID != "" && levels[1] < levels[0] {
		party = 1
	}
	return min(levels[party], ceiling), sources[party], nil
}

func (r *request) verifyParent(space record, ref Space, id string, need Level, height int) (record, error) {
	if id == "" {
		level, err := r.rootAccess(ref)
		if err != nil {
			return nil, err
		}
		if level < need {
			return nil, forbidden()
		}
		return nil, nil
	}
	parent, err := r.permitDoc(id, need)
	if err != nil {
		return nil, err
	}
	if space != nil && parent.space["id"] != space["id"] || refOf(parent.space) != ref {
		return nil, invalid("INVALID_PARENT", "The parent belongs to another knowledge space.")
	}
	if parent.doc["kind"] == "file" {
		return nil, invalid("INVALID_PARENT", "Nothing goes under a file.")
	}
	if parent.doc["archivedAt"] != nil {
		return nil, archived()
	}
	ancestors, err := r.ancestors(parent.doc)
	if err != nil {
		return nil, err
	}
	if len(ancestors)+1+height > maxDepth {
		return nil, invalid("INVALID_PARENT", "The document tree is too deep.")
	}
	return parent.doc, nil
}

func (r *request) nextSort(spaceID, parentID any) (int, error) {
	query := `SELECT coalesce(max("sort_order")+1,0) FROM "kb_docs" WHERE "space_id"=? AND `
	args := []any{spaceID}
	if parentID == nil {
		query += `"parent_id" IS NULL`
	} else {
		query += `"parent_id"=?`
		args = append(args, parentID)
	}
	var next int
	err := r.db.QueryRowContext(r.ctx, query, args...).Scan(&next)
	return max(0, next), err
}

func (r *request) chooseSlug(spaceID any, wanted, title string) (string, error) {
	base := wanted
	if base == "" {
		base = slugify(title)
	} else if !slugPattern.MatchString(base) {
		return "", invalid("INVALID_SLUG", "Use up to 64 lowercase letters, digits or hyphens.")
	}
	for attempt := 1; attempt <= 1000; attempt++ {
		candidate := slugCandidate(base, attempt)
		var id string
		err := r.db.QueryRowContext(r.ctx, `SELECT "id" FROM "kb_docs" WHERE "space_id"=? AND "slug"=?`, spaceID, candidate).Scan(&id)
		if err == sql.ErrNoRows {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
		if wanted != "" {
			break
		}
	}
	return "", failure(409, "KNOWLEDGE_SLUG_TAKEN", "This slug already exists in the space.")
}

func slugCandidate(base string, attempt int) string {
	if attempt <= 1 {
		return base
	}
	suffix := "-" + strconv.Itoa(attempt)
	return base[:min(len(base), 64-len(suffix))] + suffix
}

type versionChange struct {
	title, summary, content, hash                           string
	file, parseStatus, parseError, note, proposal, approver any
	authorKind, authorID                                    string
	provenance                                              record
}

func articleFields(body record, kind string) (versionChange, error) {
	var v versionChange
	var err error
	if v.title, err = textField(body, "title", 200, true, true); err != nil {
		return v, err
	}
	if kind != "folder" {
		if v.summary, err = textField(body, "summary", 300, false, true); err != nil {
			return v, err
		}
		if v.content, err = textField(body, "content", 200000, false, false); err != nil {
			return v, err
		}
	}
	return v, nil
}

func (r *request) insertDoc(ref Space, parentID, kind, wantedSlug string, v versionChange) (string, error) {
	space, err := r.ensureSpace(ref)
	if err != nil {
		return "", err
	}
	parent, err := r.verifyParent(space, ref, parentID, Edit, 1)
	if err != nil {
		return "", err
	}
	slug, err := r.chooseSlug(space["id"], wantedSlug, v.title)
	if err != nil {
		return "", err
	}
	order, err := r.nextSort(space["id"], nilIfEmpty(parentID))
	if err != nil {
		return "", err
	}
	var aclKey any
	if parent != nil {
		aclKey = parent["aclKey"]
	}
	id, err := r.persistentID()
	if err != nil {
		return "", err
	}
	t := now()
	if v.authorKind == "" {
		author := r.authorIdentity()
		v.authorKind, v.authorID = author.Type, author.ID
		if r.runID != "" {
			v.provenance = record{"runId": r.runID}
		}
	}
	version := 1
	if kind == "folder" {
		version = 0
		v.hash = ""
	} else if v.hash == "" {
		v.hash = checksum(v.content)
	}
	doc := record{"id": id, "kind": kind, "spaceId": space["id"], "parentId": nilIfEmpty(parentID), "slug": slug, "sortOrder": order, "title": v.title, "summary": v.summary, "currentVersion": version, "contentHash": v.hash, "createdAt": t, "createdById": r.id, "updatedAt": t, "updatedByKind": v.authorKind, "updatedById": v.authorID, "aclKey": aclKey}
	if _, err := set(r.ctx, r.db, "kb_docs", "", doc); err != nil {
		return "", err
	}
	if version > 0 {
		if err := r.writeVersion(doc, space, v, version, t); err != nil {
			return "", err
		}
	} else {
		r.changed(str(space["id"]), id, "")
	}
	return id, nil
}

func (r *request) writeVersion(doc, space record, v versionChange, version int, t string) error {
	id, err := r.persistentID()
	if err != nil {
		return err
	}
	row := record{"id": id, "docId": doc["id"], "version": version, "title": v.title, "summary": v.summary, "content": v.content, "contentHash": v.hash, "fileId": v.file, "parseStatus": v.parseStatus, "parseError": v.parseError, "authorKind": v.authorKind, "authorId": v.authorID, "note": v.note, "proposalId": v.proposal, "approvedById": v.approver, "createdAt": t}
	for _, key := range []string{"sourceKind", "sourceId", "sourceTitle", "runId"} {
		row[key] = v.provenance[key]
	}
	if _, err := set(r.ctx, r.db, "kb_doc_versions", "", row); err != nil {
		return err
	}
	content := v.content
	if v.file != nil && v.parseStatus != "ready" {
		content = ""
	}
	return r.replaceChunks(doc, space, version, content)
}

func (r *request) appendVersion(state docState, v versionChange, expected int) (int, error) {
	doc := state.doc
	current := integer(doc["currentVersion"])
	if current != expected {
		return 0, versionConflict(current, expected)
	}
	if v.authorKind == "" {
		author := r.authorIdentity()
		v.authorKind, v.authorID = author.Type, author.ID
		if r.runID != "" {
			v.provenance = record{"runId": r.runID}
		}
	}
	if v.hash == "" {
		v.hash = checksum(v.content)
	}
	if v.file == nil && v.title == doc["title"] && v.summary == doc["summary"] && v.hash == doc["contentHash"] {
		return current, nil
	}
	t := now()
	version := expected + 1
	updates := record{"title": v.title, "summary": v.summary, "contentHash": v.hash, "currentVersion": version, "updatedAt": t, "updatedByKind": v.authorKind, "updatedById": v.authorID}
	result, err := set(r.ctx, r.db, "kb_docs", `WHERE "id"=? AND "current_version"=?`, updates, doc["id"], expected)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n != 1 {
		return 0, versionConflict(current, expected)
	}
	return version, r.writeVersion(doc, state.space, v, version, t)
}

func (r *request) createDoc() error {
	body, err := r.body()
	if err != nil {
		return err
	}
	if err := checked(body, "scope title", "scopeId kind parentId slug summary content"); err != nil {
		return err
	}
	ref, err := r.scope(str(body["scope"]), str(body["scopeId"]))
	if err != nil {
		return err
	}
	parent, err := parentField(body)
	if err != nil {
		return err
	}
	kind := str(body["kind"])
	if kind == "" {
		kind = "article"
	}
	if kind != "article" && kind != "folder" {
		return invalid("INVALID_KIND", "Use article or folder.")
	}
	v, err := articleFields(body, kind)
	if err != nil {
		return err
	}
	slug, err := textField(body, "slug", 64, false, false)
	if err != nil {
		return err
	}
	var id string
	if err := r.transact(func() error { var err error; id, err = r.insertDoc(ref, parent, kind, slug, v); return err }); err != nil {
		return err
	}
	return r.sendDoc(id, http.StatusCreated)
}

func (r *request) updateDoc() error {
	body, err := r.body()
	if err != nil {
		return err
	}
	if err := checked(body, "", "expectedVersion title summary content note"); err != nil {
		return err
	}
	expected, err := numberField(body, "expectedVersion", 0)
	if err != nil {
		return invalid("VERSION_REQUIRED", "expectedVersion is required.")
	}
	note, err := textField(body, "note", 500, false, true)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	err = r.transact(func() error {
		state, err := r.permitDoc(id, Edit)
		if err != nil {
			return err
		}
		doc := state.doc
		if doc["archivedAt"] != nil {
			return archived()
		}
		title := str(doc["title"])
		if _, ok := body["title"]; ok {
			title, err = textField(body, "title", 200, true, true)
			if err != nil {
				return err
			}
		}
		if doc["kind"] == "folder" {
			if title == doc["title"] {
				return nil
			}
			_, err := set(r.ctx, r.db, "kb_docs", `WHERE "id"=?`, record{"title": title, "updatedAt": now()}, id)
			r.changed(str(doc["spaceId"]), id, "")
			return err
		}
		if current := integer(doc["currentVersion"]); current != expected {
			return versionConflict(current, expected)
		}
		current, err := r.findVersion(id, expected)
		if err != nil {
			return err
		}
		if current == nil {
			return failure(404, "VERSION_NOT_FOUND", "Knowledge document version not found.")
		}
		v := versionChange{title: title, summary: str(doc["summary"]), content: str(current["content"]), note: nilIfEmpty(note)}
		if _, ok := body["summary"]; ok {
			v.summary, err = textField(body, "summary", 300, false, true)
			if err != nil {
				return err
			}
		}
		if _, ok := body["content"]; ok {
			if doc["kind"] == "file" {
				return invalid("INVALID_CONTENT", "Replace a file to change its content.")
			}
			v.content, err = textField(body, "content", 200000, false, false)
			if err != nil {
				return err
			}
		}
		if doc["kind"] == "file" {
			v.file, v.parseStatus, v.parseError = current["fileId"], current["parseStatus"], current["parseError"]
			v.hash = str(current["contentHash"])
			if title == doc["title"] && v.summary == doc["summary"] {
				return nil
			}
		}
		_, err = r.appendVersion(state, v, expected)
		return err
	})
	if err != nil {
		return err
	}
	return r.sendDoc(id, 200)
}

func (r *request) moveDoc() error {
	body, err := r.body()
	if err != nil {
		return err
	}
	if err := checked(body, "parentId", "sortOrder"); err != nil {
		return err
	}
	parentID, err := parentField(body)
	if err != nil {
		return err
	}
	var order int
	_, explicit := body["sortOrder"]
	if explicit {
		order, err = numberField(body, "sortOrder", -1<<31)
		if err != nil {
			return err
		}
	}
	id := r.PathValue("id")
	err = r.transact(func() error {
		state, err := r.permitDoc(id, Edit)
		if err != nil {
			return err
		}
		if state.doc["archivedAt"] != nil {
			return archived()
		}
		if parentID == id {
			return failure(409, "KNOWLEDGE_INVALID_MOVE", "A document cannot go under itself or a descendant.")
		}
		var height int
		recursive := "WITH RECURSIVE "
		if isOracle(r.db) {
			recursive = "WITH "
		}
		err = r.db.QueryRowContext(r.ctx, recursive+`tree("id",depth) AS (SELECT "id",1 FROM "kb_docs" WHERE "id"=? UNION ALL SELECT d."id",depth+1 FROM "kb_docs" d JOIN tree t ON d."parent_id"=t."id" WHERE depth<=4) SELECT max(depth) FROM tree`, id).Scan(&height)
		if err != nil {
			return err
		}
		parent, err := r.verifyParent(state.space, refOf(state.space), parentID, Edit, 1)
		if err != nil {
			return err
		}
		if parent != nil {
			chain, err := r.ancestors(parent)
			if err != nil {
				return err
			}
			for _, node := range append(chain, parent) {
				if node["id"] == id {
					return failure(409, "KNOWLEDGE_INVALID_MOVE", "A document cannot go under itself or a descendant.")
				}
			}
			if len(chain)+1+height > maxDepth {
				return invalid("INVALID_PARENT", "The document tree is too deep.")
			}
		}
		if !explicit {
			order = integer(state.doc["sortOrder"])
			if str(state.doc["parentId"]) != parentID {
				order, err = r.nextSort(state.doc["spaceId"], nilIfEmpty(parentID))
				if err != nil {
					return err
				}
			}
		}
		if _, err := set(r.ctx, r.db, "kb_docs", `WHERE "id"=?`, record{"parentId": nilIfEmpty(parentID), "sortOrder": order}, id); err != nil {
			return err
		}
		r.changed(str(state.space["id"]), id, "")
		return r.refreshACL(state.space["id"])
	})
	if err != nil {
		return err
	}
	return r.sendDoc(id, 200)
}

func (r *request) archiveDoc() error { return r.changeState("archive") }
func (r *request) restoreDoc() error { return r.changeState("restore") }
func (r *request) verifyDoc() error  { return r.changeState("verify") }
func (r *request) changeState(action string) error {
	id := r.PathValue("id")
	err := r.transact(func() error {
		state, err := r.permitDoc(id, Edit)
		if err != nil {
			return err
		}
		doc := state.doc
		changes := record{}
		switch action {
		case "archive":
			if doc["archivedAt"] != nil {
				return nil
			}
			var count int
			if err := r.db.QueryRowContext(r.ctx, `SELECT count(*) FROM "kb_docs" WHERE "parent_id"=? AND "archived_at" IS NULL`, id).Scan(&count); err != nil {
				return err
			}
			if count != 0 {
				return failure(409, "KNOWLEDGE_HAS_CHILDREN", "Archive or move the children first.")
			}
			changes["archivedAt"] = now()
		case "restore":
			if doc["archivedAt"] == nil {
				return nil
			}
			changes["archivedAt"] = nil
			if parent := str(doc["parentId"]); parent != "" {
				found, err := r.findDoc(parent)
				if err != nil {
					return err
				}
				if found == nil || found["archivedAt"] != nil {
					changes["parentId"] = nil
				}
			}
		case "verify":
			if doc["archivedAt"] != nil {
				return archived()
			}
			if doc["kind"] == "folder" {
				return invalid("INVALID_KIND", "Folders have no content to verify.")
			}
			changes["verifiedAt"], changes["verifiedById"] = now(), r.id
		}
		if _, err := set(r.ctx, r.db, "kb_docs", `WHERE "id"=?`, changes, id); err != nil {
			return err
		}
		if _, ok := changes["parentId"]; ok {
			if err := r.refreshACL(doc["spaceId"]); err != nil {
				return err
			}
		}
		if action != "verify" && doc["kind"] != "folder" {
			return r.indexChange(id, str(doc["spaceId"]), action == "archive", false)
		}
		r.changed(str(doc["spaceId"]), id, "")
		return nil
	})
	if err != nil {
		return err
	}
	return r.sendDoc(id, 200)
}

func (r *request) getDoc() error { return r.sendDoc(r.PathValue("id"), 200) }
func (r *request) sendDoc(id string, status int) error {
	state, err := r.permitDoc(id, Read)
	if err != nil {
		return err
	}
	view, err := r.docView(state, true)
	if err != nil {
		return err
	}
	return r.json(status, view, nil)
}

func (r *request) docCounts(id any) (int, int, int, error) {
	var children, pending, entries int
	counts := `SELECT (SELECT count(*) FROM "kb_docs" WHERE "parent_id"=? AND "archived_at" IS NULL), (SELECT count(*) FROM "kb_proposals" WHERE "doc_id"=? AND "status"='pending'), (SELECT count(*) FROM "kb_doc_access" WHERE "doc_id"=?)`
	if isOracle(r.db) {
		counts += " FROM dual"
	}
	if err := r.db.QueryRowContext(r.ctx, counts, id, id, id).Scan(&children, &pending, &entries); err != nil {
		return 0, 0, 0, err
	}
	return children, pending, entries, nil
}

func (r *request) docView(state docState, detailed bool) (record, error) {
	d, space := state.doc, state.space
	view := record{}
	for _, key := range strings.Fields("id kind spaceId parentId sortOrder slug title summary verifiedAt archivedAt updatedAt accessMode") {
		view[key] = d[key]
	}
	view["scope"], view["scopeId"] = space["scope"], space["scopeId"]
	view["access"], view["version"], view["file"] = access(state.level), integer(d["currentVersion"]), nil
	view["updatedBy"] = r.author(d["updatedByKind"], d["updatedById"])
	children, pending, entries, err := r.docCounts(d["id"])
	if err != nil {
		return nil, err
	}
	view["childCount"], view["pendingProposals"], view["accessEntries"] = children, pending, entries
	if detailed {
		view["content"], view["contentHash"], view["verifiedBy"] = "", d["contentHash"], nil
		if d["verifiedById"] != nil {
			view["verifiedBy"] = r.author("user", d["verifiedById"])
		}
		chain, err := r.breadcrumbs(d, space)
		if err != nil {
			return nil, err
		}
		view["breadcrumbs"] = chain
	}
	if d["kind"] == "file" || detailed && d["kind"] != "folder" {
		v, err := r.findVersion(d["id"], integer(d["currentVersion"]))
		if err != nil {
			return nil, err
		}
		if v != nil {
			if detailed {
				view["content"] = v["content"]
			}
			if v["fileId"] != nil {
				view["file"], err = r.fileInfo(v["fileId"], v, r.docFileURL(str(d["id"]), 0))
				if err != nil {
					return nil, err
				}
			}
		}
	}
	return view, nil
}

func (r *request) breadcrumbs(doc, space record) ([]record, error) {
	chain, err := r.ancestors(doc)
	if err != nil {
		return nil, err
	}
	result := []record{}
	for i := len(chain) - 1; i >= 0; i-- {
		parent := chain[i]
		level, _, err := r.docAccess(parent, space)
		if err != nil {
			return nil, err
		}
		if level >= Read {
			result = append(result, record{"id": parent["id"], "slug": parent["slug"], "title": parent["title"]})
		}
	}
	return result, nil
}

func (r *request) author(kind, id any) record {
	if kind == nil || kind == "" {
		kind = "system"
	}
	var name sql.NullString
	if id != nil {
		switch kind {
		case "user":
			_ = r.db.QueryRowContext(r.ctx, `SELECT "name" FROM "user" WHERE "id"=?`, id).Scan(&name)
		case "agent":
			_ = r.db.QueryRowContext(r.ctx, `SELECT "name" FROM "ag_agents" WHERE "id"=?`, id).Scan(&name)
		}
	}
	return record{"kind": kind, "id": id, "name": nilIfEmpty(name.String)}
}

func (r *request) versionView(v record, current int, full bool) (record, error) {
	data := record{}
	for _, key := range strings.Fields("docId version title summary contentHash runId proposalId note createdAt") {
		data[key] = v[key]
	}
	if full {
		data["content"] = v["content"]
	}
	data["author"], data["source"], data["approvedBy"], data["file"] = r.author(v["authorKind"], v["authorId"]), source(v), nil, nil
	if v["approvedById"] != nil {
		data["approvedBy"] = r.author("user", v["approvedById"])
	}
	if v["fileId"] != nil {
		number := integer(v["version"])
		if number == current {
			number = 0
		}
		file, err := r.fileInfo(v["fileId"], v, r.docFileURL(str(v["docId"]), number))
		if err != nil {
			return nil, err
		}
		data["file"] = file
	}
	return data, nil
}

func (r *request) versions() error {
	state, err := r.permitDoc(r.PathValue("id"), Read)
	if err != nil {
		return err
	}
	page, size, err := pagination(r)
	if err != nil {
		return err
	}
	clause := `WHERE "doc_id"=? ORDER BY "version" DESC`
	pageArgs := []any{state.doc["id"], size, (page - 1) * size}
	if isOracle(r.db) {
		clause += " OFFSET ? ROWS FETCH NEXT ? ROWS ONLY"
		pageArgs[1], pageArgs[2] = pageArgs[2], pageArgs[1]
	} else {
		clause += " LIMIT ? OFFSET ?"
	}
	rows, err := read(r.ctx, r.db, "kb_doc_versions", clause, pageArgs...)
	if err != nil {
		return err
	}
	data := make([]record, 0, len(rows))
	for _, row := range rows {
		view, err := r.versionView(row, integer(state.doc["currentVersion"]), false)
		if err != nil {
			return err
		}
		data = append(data, view)
	}
	return r.json(200, data, record{"page": page, "pageSize": size, "total": integer(state.doc["currentVersion"])})
}

func (r *request) version() error {
	state, err := r.permitDoc(r.PathValue("id"), Read)
	if err != nil {
		return err
	}
	n, err := parameter(r.PathValue("version"), 0, 1, 1<<31-1)
	if err != nil {
		return err
	}
	v, err := r.findVersion(state.doc["id"], n)
	if err != nil {
		return err
	}
	if v == nil {
		return failure(404, "VERSION_NOT_FOUND", "Knowledge document version not found.")
	}
	data, err := r.versionView(v, integer(state.doc["currentVersion"]), true)
	if err != nil {
		return err
	}
	return r.json(200, data, nil)
}

func source(row record) any {
	if row["sourceKind"] == nil || row["sourceId"] == nil {
		return nil
	}
	out := record{"kind": row["sourceKind"], "id": row["sourceId"], "title": row["sourceTitle"]}
	if row["sourceUrl"] != nil {
		out["url"] = row["sourceUrl"]
	}
	return out
}
