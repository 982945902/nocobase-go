package skills

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/variables"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/scheduler"
)

const basePath = "/api/agents/skills"

type dataEnvelope struct {
	Data any `json:"data"`
	Meta any `json:"meta,omitempty"`
}

type skillHandler func(http.ResponseWriter, *http.Request, *authorization.Permissions) error

func Register(mux *http.ServeMux, h *host.Host) error {
	return RegisterWithOptions(mux, h, Options{})
}

// RegisterWithOptions adds application policy and scope presentation hooks.
func RegisterWithOptions(mux *http.ServeMux, h *host.Host, options Options) error {
	s := service{h: h, options: options}
	route := func(method, pattern, action string, handler skillHandler) {
		mux.HandleFunc(method+" "+basePath+pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			p, err := h.Permissions(r)
			if err != nil {
				return err
			}
			ctx, id := r.Context(), r.PathValue("skillId")
			if id != "" && textLength(id) > 64 {
				return invalid("Invalid skill identifier.", nil)
			}
			switch action {
			case "edit":
				row, err := loadSkill(ctx, s.h.DB, id)
				if err != nil {
					return err
				}
				if err = authorizeEdit(ctx, p, row); err != nil {
					return err
				}
			case "read", "manage":
				if !allowed(ctx, p, action) {
					return forbidden("This needs agents.skills " + action + " permission.")
				}
			}
			return handler(w, r, p)
		}))
	}
	route("GET", "", "read", s.listHTTP)
	route("POST", "", "manage", s.createHTTP)
	route("POST", "/uploads", "", s.uploadHTTP)
	route("POST", "/import", "", s.importHTTP)
	route("GET", "/{skillId}", "read", s.detailHTTP)
	route("PATCH", "/{skillId}", "edit", s.saveHTTP)
	route("DELETE", "/{skillId}", "manage", s.deleteHTTP)
	route("GET", "/{skillId}/archive", "read", s.archiveHTTP)
	route("GET", "/{skillId}/versions", "read", s.versionsHTTP)
	route("GET", "/{skillId}/versions/{version}", "read", s.versionHTTP)
	route("GET", "/{skillId}/versions/{version}/file", "read", s.fileHTTP)
	route("POST", "/{skillId}/versions/{version}/restore", "edit", s.restoreHTTP)
	route("GET", "/{skillId}/shippedUpdate", "read", s.shippedHTTP)
	route("POST", "/{skillId}/applyShippedUpdate", "edit", s.updateHTTP(true))
	route("POST", "/{skillId}/dismissShippedUpdate", "edit", s.updateHTTP(false))
	for _, prefix := range []string{"/api/me/agents/skillAttachments/", "/api/settings/agents/skillAttachments/"} {
		personal := strings.HasPrefix(prefix, "/api/me/")
		mux.HandleFunc("GET "+prefix+"{scopeKind}/{scopeId}", apierror.HandlerFunc(s.attachmentsHTTP(personal, false)))
		mux.HandleFunc("PUT "+prefix+"{scopeKind}/{scopeId}", apierror.HandlerFunc(s.attachmentsHTTP(personal, true)))
	}
	if h.Scheduler == nil {
		return nil
	}
	const scope = "@nocobase/app-plugin-agents"
	return h.Scheduler.RegisterJob(context.Background(), scheduler.Job{
		Scope: scope, Name: "SkillBlobsCollect", Every: time.Hour, Visibility: "system",
		TitleLabel:       &scheduler.Label{Key: "scheduler.skills.title", Namespace: scope},
		DescriptionLabel: &scheduler.Label{Key: "scheduler.skills.description", Namespace: scope},
		Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
			_, err := CollectGarbage(ctx, h, time.Hour)
			return nil, err
		},
	})
}

func reply(w http.ResponseWriter, status int, data any, total ...int) error {
	body := dataEnvelope{Data: data}
	if len(total) > 0 {
		body.Meta = map[string]int{"total": total[0]}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(body)
}

func decode(w http.ResponseWriter, r *http.Request, value any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 6*maxSkill+(1<<20))
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return invalid("Invalid request body.", nil)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return invalid("Invalid request body.", nil)
	}
	return nil
}

func allowed(ctx context.Context, p *authorization.Permissions, action string) bool {
	return p.Can(ctx, authorization.ActionAccess("agents.skills", action))
}

func editLevel(ctx context.Context, p *authorization.Permissions, level string) bool {
	return p.Can(ctx, authorization.ActionAccess("agents.workspace", "edit."+level))
}

func canEdit(ctx context.Context, p *authorization.Permissions, creator *string) bool {
	return allowed(ctx, p, "manage") || editLevel(ctx, p, "all") || (creator != nil && *creator == p.Principal().ID && editLevel(ctx, p, "related"))
}

func authorizeEdit(ctx context.Context, p *authorization.Permissions, row skillRow) error {
	if !canEdit(ctx, p, row.creator) {
		if !allowed(ctx, p, "read") {
			return missing("Skill")
		}
		return forbidden("Only its creator (with the related level of agents.agents edit) or a manager of skills may edit this skill.")
	}
	return nil
}

func (s service) editable(ctx context.Context, q queryer, p *authorization.Permissions, row skillRow) error {
	if err := authorizeEdit(ctx, p, row); err != nil {
		return err
	}
	return s.enforcePolicy(ctx, q, row, s.options.CanEdit, "edited")
}

func forbidden(message string) error {
	return problem(apierror.PermissionDenied, "FORBIDDEN", message, nil)
}

func (s service) replyView(w http.ResponseWriter, status int, ctx context.Context, p *authorization.Permissions, value detail) error {
	if err := s.describeAttachments(ctx, p, value.Attachments); err != nil {
		return err
	}
	canEdit := canEdit(ctx, p, value.CreatedByID) && (s.options.CanEdit == nil || s.options.CanEdit(ctx, value.Skill))
	canDelete := allowed(ctx, p, "manage") && (s.options.CanDelete == nil || s.options.CanDelete(ctx, value.Skill))
	return reply(w, status, view{value, canEdit, canDelete})
}

func actor(p *authorization.Permissions) *string {
	id := p.Principal().ID
	if id == "" {
		return nil
	}
	return &id
}

func positiveVersion(raw string) (int, error) {
	number, err := strconv.Atoi(raw)
	if err != nil || number < 1 {
		return 0, invalid("Invalid skill version.", nil)
	}
	return number, nil
}

func noteOK(note *string) bool {
	if note == nil {
		return true
	}
	*note = strings.TrimSpace(*note)
	return textLength(*note) <= 500 && !strings.ContainsRune(*note, 0)
}

func (s service) listHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	value, err := list(r.Context(), s.h.DB, nil)
	if err != nil {
		return err
	}
	return reply(w, 200, value, len(value))
}

func (s service) detailHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	value, err := s.detailByID(r.Context(), s.h.DB, r.PathValue("skillId"))
	if err != nil {
		return err
	}
	return s.replyView(w, 200, r.Context(), p, value)
}

func (s service) createHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	var input struct {
		Content string      `json:"content"`
		Files   []fileInput `json:"files"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	checked, err := checkMarkdown(input.Content)
	if err != nil {
		return err
	}
	ctx := r.Context()
	value, err := mutate(ctx, s, func(tx *sql.Tx) (detail, error) {
		if err := freeName(ctx, tx, checked.name, ""); err != nil {
			return detail{}, err
		}
		plans, err := s.inputPlans(ctx, tx, input.Files, checked.content)
		if err != nil {
			return detail{}, err
		}
		return s.save(ctx, tx, "", actor(p), nil, 1, checked, plans)
	})
	if err != nil {
		return err
	}
	return reply(w, 201, value)
}

func (s service) saveHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx, id := r.Context(), r.PathValue("skillId")
	var input struct {
		Content  string       `json:"content"`
		Files    *[]fileInput `json:"files"`
		Expected int          `json:"expectedRevision"`
		Note     *string      `json:"note"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	if input.Files == nil || input.Expected < 1 || !noteOK(input.Note) {
		return invalid("Invalid skill save.", nil)
	}
	value, err := mutate(ctx, s, func(tx *sql.Tx) (detail, error) {
		row, err := loadSkill(ctx, tx, id)
		if err != nil {
			return detail{}, err
		}
		if err = s.editable(ctx, tx, p, row); err != nil {
			return detail{}, err
		}
		checked, err := checkMarkdown(input.Content)
		if err != nil {
			return detail{}, err
		}
		if row.version != input.Expected {
			return detail{}, conflict(row.version)
		}
		if err = freeName(ctx, tx, checked.name, id); err != nil {
			return detail{}, err
		}
		plans, err := s.inputPlans(ctx, tx, *input.Files, checked.content)
		if err != nil {
			return detail{}, err
		}
		return s.save(ctx, tx, id, actor(p), input.Note, row.version+1, checked, plans)
	})
	if err != nil {
		return err
	}
	return s.replyView(w, 200, ctx, p, value)
}

func (s service) deleteHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx, id := r.Context(), r.PathValue("skillId")
	_, err := mutate(ctx, s, func(tx *sql.Tx) (struct{}, error) {
		row, err := loadSkill(ctx, tx, id)
		if err != nil {
			return struct{}{}, err
		}
		if err = s.enforcePolicy(ctx, tx, row, s.options.CanDelete, "deleted"); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, removeSkill(ctx, tx, id)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s service) uploadHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx := r.Context()
	if !allowed(ctx, p, "manage") && !editLevel(ctx, p, "related") && !editLevel(ctx, p, "all") {
		return forbidden("This needs agents.skills manage, or the edit action on skills.")
	}
	const envelope = maxUpload + (64 << 10)
	if r.ContentLength > envelope {
		return uploadTooLarge()
	}
	r.Body = http.MaxBytesReader(w, r.Body, envelope)
	uploadError := func(err error) error {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			return uploadTooLarge()
		}
		return invalid("Send one file as multipart form data, as `file`.", nil)
	}
	multipart, err := r.MultipartReader()
	if err != nil {
		return uploadError(err)
	}
	part, err := multipart.NextRawPart()
	if err != nil {
		return uploadError(err)
	}
	if part.FormName() != "file" || part.FileName() == "" {
		return uploadError(nil)
	}
	data, err := io.ReadAll(io.LimitReader(part, maxUpload+1))
	if err != nil {
		return uploadError(err)
	}
	if len(data) > maxUpload {
		return uploadTooLarge()
	}
	if _, err = multipart.NextRawPart(); err != io.EOF {
		return uploadError(err)
	}
	if _, err = io.Copy(io.Discard, r.Body); err != nil {
		return uploadError(err)
	}
	info, err := mutate(ctx, s, func(tx *sql.Tx) (uploadInfo, error) { return s.writeBlob(ctx, tx, data) })
	if err != nil {
		return err
	}
	return reply(w, 201, info)
}

func uploadTooLarge() error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, HTTPStatus: 413, Domain: "agents", Reason: "INVALID_REQUEST", Message: "An upload is at most 26214400 bytes.", Metadata: map[string]any{"reason": "FILE_TOO_LARGE", "maxBytes": maxUpload}})
}

func (s service) importHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	var input struct {
		Archive  string  `json:"archive"`
		SkillID  *string `json:"skillId"`
		Expected *int    `json:"expectedRevision"`
		Note     *string `json:"note"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	id := stringOf(input.SkillID)
	if !blobHash.MatchString(input.Archive) || (input.SkillID != nil && (id == "" || textLength(id) > 64)) || (input.Expected != nil && *input.Expected < 1) || !noteOK(input.Note) {
		return invalid("Invalid archive import.", nil)
	}
	ctx := r.Context()
	if id == "" && !allowed(ctx, p, "manage") {
		return forbidden("This needs agents.skills manage permission.")
	}
	value, err := mutate(ctx, s, func(tx *sql.Tx) (detail, error) {
		version := 1
		if id != "" {
			row, err := loadSkill(ctx, tx, id)
			if err != nil {
				return detail{}, err
			}
			if err = s.editable(ctx, tx, p, row); err != nil {
				return detail{}, err
			}
			if input.Expected != nil && row.version != *input.Expected {
				return detail{}, conflict(row.version)
			}
			version = row.version + 1
			if input.Note == nil {
				note := "Imported from an archive"
				input.Note = &note
			}
		}
		var size int
		err := tx.QueryRowContext(ctx, `SELECT "size" FROM "ag_skill_blobs" WHERE "hash"=?`, input.Archive).Scan(&size)
		if errors.Is(err, sql.ErrNoRows) {
			return detail{}, invalid("The archive is not uploaded; upload it first.", nil)
		}
		if err != nil {
			return detail{}, err
		}
		if size < 0 || size > maxUpload {
			return detail{}, invalidArchive()
		}
		data, err := s.readBlob(input.Archive, size)
		if err != nil {
			return detail{}, err
		}
		checked, plans, err := readArchive(data)
		if err != nil {
			return detail{}, err
		}
		if err = freeName(ctx, tx, checked.name, id); err != nil {
			return detail{}, err
		}
		return s.save(ctx, tx, id, actor(p), input.Note, version, checked, plans)
	})
	if err != nil {
		return err
	}
	return s.replyView(w, 201, ctx, p, value)
}

func (s service) versionsHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx, id := r.Context(), r.PathValue("skillId")
	if _, err := loadSkill(ctx, s.h.DB, id); err != nil {
		return err
	}
	result, err := s.versions(ctx, id)
	if err != nil {
		return err
	}
	return reply(w, 200, result, len(result))
}

func (s service) versionRequest(r *http.Request, number int) (skillRow, versionRow, error) {
	ctx := r.Context()
	row, err := loadSkill(ctx, s.h.DB, r.PathValue("skillId"))
	if err != nil {
		return row, versionRow{}, err
	}
	if number == 0 {
		number = row.version
	}
	value, err := loadVersion(ctx, s.h.DB, row.id, number)
	return row, value, err
}

func (s service) versionHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	number, err := positiveVersion(r.PathValue("version"))
	if err != nil {
		return err
	}
	row, v, err := s.versionRequest(r, number)
	if err != nil {
		return err
	}
	files, err := s.fileViews(v.manifest)
	if err != nil {
		return err
	}
	return reply(w, 200, versionDetail{v.view(), deliveredMarkdown(row.slug, v.description, v.content), files})
}

func download(w http.ResponseWriter, contentType, name string, data []byte) error {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	_, err := w.Write(data)
	return err
}

func (s service) fileHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	number, err := positiveVersion(r.PathValue("version"))
	if err != nil {
		return err
	}
	filename := r.URL.Query().Get("path")
	if filename == "" || textLength(filename) > 255 {
		return invalid("Invalid skill file path.", nil)
	}
	_, v, err := s.versionRequest(r, number)
	if err != nil {
		return err
	}
	for _, file := range v.manifest {
		if file.Path != filename {
			continue
		}
		data, err := s.readBlob(file.BlobHash, file.Size)
		if err != nil {
			return err
		}
		return download(w, "application/octet-stream", path.Base(filename), data)
	}
	return missing("Skill file")
}

func (s service) archiveHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	var number int
	if r.URL.Query().Has("version") {
		var err error
		number, err = positiveVersion(r.URL.Query().Get("version"))
		if err != nil {
			return err
		}
	}
	row, v, err := s.versionRequest(r, number)
	if err != nil {
		return err
	}
	filename, data, err := s.archive(row, v)
	if err != nil {
		return err
	}
	return download(w, "application/zip", filename, data)
}

func (s service) restoreHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	number, err := positiveVersion(r.PathValue("version"))
	if err != nil {
		return err
	}
	var input struct {
		Expected int `json:"expectedRevision"`
	}
	if err = decode(w, r, &input); err != nil {
		return err
	}
	if input.Expected < 1 {
		return invalid("Invalid skill revision.", nil)
	}
	ctx, id := r.Context(), r.PathValue("skillId")
	result, err := mutate(ctx, s, func(tx *sql.Tx) (detail, error) {
		row, err := loadSkill(ctx, tx, id)
		if err != nil {
			return detail{}, err
		}
		if err = s.editable(ctx, tx, p, row); err != nil {
			return detail{}, err
		}
		if input.Expected != row.version {
			return detail{}, conflict(row.version)
		}
		if number == row.version {
			return detail{}, problem(apierror.FailedPrecondition, "SKILL_VERSION_CURRENT", "That version is already the current one.", nil)
		}
		old, err := loadVersion(ctx, tx, id, number)
		if err != nil {
			return detail{}, err
		}
		checked, err := checkMarkdown(old.content)
		if err != nil {
			checked, err = checkMarkdown(deliveredMarkdown(row.slug, old.description, old.content))
		}
		if err != nil {
			return detail{}, err
		}
		if err = freeName(ctx, tx, checked.name, id); err != nil {
			return detail{}, err
		}
		versionID, err := s.nextID()
		if err != nil {
			return detail{}, err
		}
		note := fmt.Sprintf("Restored version %d", number)
		if _, err = insertVersion(ctx, tx, id, versionID, row.version+1, checked, old.manifest, actor(p), &note, nil); err != nil {
			return detail{}, err
		}
		return s.detailByID(ctx, tx, id)
	})
	if err != nil {
		return err
	}
	return s.replyView(w, 200, ctx, p, result)
}

func (s service) shippedHTTP(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx := r.Context()
	row, err := loadSkill(ctx, s.h.DB, r.PathValue("skillId"))
	if err != nil {
		return err
	}
	result, err := s.readUpdate(ctx, row)
	if err != nil {
		return err
	}
	return reply(w, 200, result)
}

func (s service) updateHTTP(apply bool) skillHandler {
	return func(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
		var input struct {
			Hash     string `json:"hash"`
			Expected *int   `json:"expectedRevision"`
		}
		if err := decode(w, r, &input); err != nil {
			return err
		}
		if !blobHash.MatchString(input.Hash) || (apply && (input.Expected == nil || *input.Expected < 1)) || (!apply && input.Expected != nil) {
			return invalid("Invalid shipped update.", nil)
		}
		ctx, id := r.Context(), r.PathValue("skillId")
		result, err := mutate(ctx, s, func(tx *sql.Tx) (detail, error) {
			row, err := loadSkill(ctx, tx, id)
			if err != nil {
				return detail{}, err
			}
			if err = s.editable(ctx, tx, p, row); err != nil {
				return detail{}, err
			}
			if apply {
				return s.applyUpdate(ctx, tx, row, actor(p), input.Hash, *input.Expected)
			}
			return s.dismissUpdate(ctx, tx, row, input.Hash)
		})
		if err != nil {
			return err
		}
		return s.replyView(w, 200, ctx, p, result)
	}
}

func (s service) attachmentsHTTP(personal, manage bool) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		var p *authorization.Permissions
		var err error
		if personal {
			p, err = s.h.Person(r)
		} else {
			p, err = s.h.Permissions(r)
		}
		if err != nil {
			return err
		}
		ctx := r.Context()
		target := Target{r.PathValue("scopeKind"), r.PathValue("scopeId")}
		if !scopeKey.MatchString(target.Scope) || target.ScopeID == "" || textLength(target.ScopeID) > 64 {
			return invalid("Invalid scope identifier.", nil)
		}
		if personal {
			if target.Scope == "agent" || target.Scope == "global" {
				return missing("Scope")
			}
			if err = variables.PersonalScope(ctx, s.h, variables.Target{Scope: target.Scope, ScopeID: target.ScopeID}, p.Principal().ID, manage); err != nil {
				return err
			}
		} else {
			action := "read"
			if manage {
				action = "manage"
			}
			if !allowed(ctx, p, action) {
				return forbidden("This needs agents.skills " + action + " permission.")
			}
			if target != (Target{"global", "default"}) {
				return missing("Scope")
			}
		}
		var ids []string
		if manage {
			var input struct {
				SkillIDs []string `json:"skillIds"`
			}
			if err = decode(w, r, &input); err != nil {
				return err
			}
			if input.SkillIDs == nil || len(input.SkillIDs) > 100 {
				return invalid("Provide up to 100 skill identifiers.", nil)
			}
			for _, id := range input.SkillIDs {
				if id == "" || textLength(id) > 64 {
					return invalid("Invalid skill identifier.", nil)
				}
			}
			ids, err = mutate(ctx, s, func(tx *sql.Tx) ([]string, error) {
				if err := s.enforceAttachmentPolicy(ctx, tx, target, input.SkillIDs); err != nil {
					return nil, err
				}
				return s.replaceAttachments(ctx, tx, target, input.SkillIDs)
			})
		} else {
			ids, err = attached(ctx, s.h.DB, target)
		}
		if err != nil {
			return err
		}
		return reply(w, 200, map[string]any{"skillIds": ids})
	}
}
