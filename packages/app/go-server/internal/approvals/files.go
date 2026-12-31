package approvals

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/runtimemodules"
)

func (s *service) upload(w http.ResponseWriter, r *http.Request, v viewer) error {
	ctx, db, q := r.Context(), s.db(), r.URL.Query()
	if !v.personal {
		return denied()
	}
	if key := q.Get("documentId"); key != "" {
		if !validID(key) {
			return invalid("INVALID_ARGUMENT", "Invalid document identifier.")
		}
		doc, err := findDocument(ctx, db, key)
		if err != nil {
			return err
		}
		allowed, err := s.canReadDocument(ctx, db, viewer{id: v.id, personal: true, permissions: v.permissions}, doc)
		if err != nil {
			return err
		}
		if !allowed || !slices.Contains([]string{"draft", "running", "returned"}, doc.Status) {
			return denied()
		}
		if doc.Applicant != v.id {
			var assigned bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM approval_flow_tasks WHERE run_id=? AND assignee_id=? AND status='pending')`, doc.Run.Int64, v.id).Scan(&assigned); err != nil {
				return err
			}
			if !assigned {
				return denied()
			}
		}
	} else if key := q.Get("approvalKey"); key != "" {
		if !keyPattern.MatchString(key) {
			return invalid("INVALID_ARGUMENT", "Invalid approval key.")
		}
		if _, _, err := s.live(ctx, db, key, v); err != nil {
			return err
		}
	} else {
		return invalid("INVALID_ARGUMENT", "Supply approvalKey or documentId.")
	}
	if err := s.drive.Initialize(ctx); err != nil {
		return err
	}
	disk, err := s.drive.Use("")
	if err != nil {
		return invalid("INVALID_ARGUMENT", "Approval file storage is unavailable.")
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "multipart/form-data" {
		return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "UNSUPPORTED_MEDIA_TYPE", Domain: "approvalFlows", Message: "Expected multipart/form-data.", HTTPStatus: 415})
	}
	limit := disk.MaxFileSizeMb() << 20
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := r.ParseMultipartForm(min(limit, 4<<20)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return apierror.NewHTTP(413, "The uploaded file is too large.")
		}
		return invalid("INVALID_ARGUMENT", "Invalid multipart body.")
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["file"]
	if len(files) != 1 || len(r.MultipartForm.Value["file"]) != 0 {
		return invalid("INVALID_ARGUMENT", "Exactly one file is required.")
	}
	item := files[0]
	filename := item.Filename
	ext := strings.ToLower(path.Ext(filename))
	if len(ext) > 32 {
		ext = ""
	}
	file, err := item.Open()
	if err != nil {
		return err
	}
	defer file.Close()
	contentType := item.Header.Get("Content-Type")
	if contentType == "" || len(contentType) > 255 {
		contentType = "application/octet-stream"
	}
	fileID := uuid.NewString()
	storageKey := path.Join("approvals/attachments", fileID+ext)
	if err := disk.Put(ctx, storageKey, file); err != nil {
		return err
	}
	err = s.mutate(ctx, func(tx migration.Conn) error {
		if _, err := tx.ExecContext(ctx, `UPDATE "user" SET id=id WHERE id=?`, v.id); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM approval_flow_attachments WHERE uploaded_by_id=? AND document_id IS NULL AND created_at>=?`, v.id, now().Add(-24*time.Hour)).Scan(&count); err != nil {
			return err
		}
		if count >= 50 {
			return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "ATTACHMENT_LIMIT", Domain: "approvalFlows", Message: "You have 50 unbound attachments. Save or submit the document before uploading more files.", HTTPStatus: 409})
		}
		at := now()
		storedExt := ext
		if approvalOracle(tx) && storedExt == "" {
			// Oracle treats an empty string as NULL, but the stock file schema
			// requires the extension column even for extensionless filenames.
			storedExt = " "
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO approval_flow_attachments (id,uploaded_by_id,disk,key,filename,ext,mime_type,size,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)`, fileID, v.id, disk.Name(), storageKey, filename, storedExt, contentType, item.Size, at, at)
		return err
	})
	if err != nil {
		_ = disk.Delete(storageKey)
		return err
	}
	return respond(w, 201, attachmentRef(fileID, filename, contentType, item.Size))
}

func attachmentRef(fileID, name, contentType string, size int64) object {
	return object{"fileId": fileID, "filename": name, "mimeType": contentType, "size": size}
}

func bindAttachments(ctx context.Context, db migration.Conn, docID int64, actor string, values object) error {
	return visitFileRefs(values, func(ref object) error {
		fileID := asString(ref["fileId"])
		if _, err := uuid.Parse(fileID); err != nil {
			return invalid("INVALID_ARGUMENT", "The attachment is unavailable for this document.")
		}
		var attached sql.NullInt64
		var uploader, name, contentType string
		var size int64
		err := db.QueryRowContext(ctx, `SELECT document_id,uploaded_by_id,filename,mime_type,size FROM approval_flow_attachments WHERE id=?`, fileID).Scan(&attached, &uploader, &name, &contentType, &size)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (attached.Valid && attached.Int64 != docID || !attached.Valid && uploader != actor) {
			return invalid("INVALID_ARGUMENT", "The attachment is unavailable for this document.")
		}
		if err != nil {
			return err
		}
		if !attached.Valid {
			result, err := db.ExecContext(ctx, `UPDATE approval_flow_attachments SET document_id=?,updated_at=? WHERE id=? AND document_id IS NULL AND uploaded_by_id=?`, docID, now(), fileID, actor)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count != 1 {
				return invalid("INVALID_ARGUMENT", "The attachment is unavailable for this document.")
			}
		}
		clear(ref)
		for key, value := range attachmentRef(fileID, name, contentType, size) {
			ref[key] = value
		}
		return nil
	})
}

func visitFileRefs(value any, visit func(object) error) error {
	switch item := value.(type) {
	case object:
		if _, file := item["fileId"]; file {
			return visit(item)
		}
		for _, nested := range item {
			if err := visitFileRefs(nested, visit); err != nil {
				return err
			}
		}
	case []any:
		for _, nested := range item {
			if err := visitFileRefs(nested, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *service) download(w http.ResponseWriter, r *http.Request, doc document, fileID string) error {
	if _, err := uuid.Parse(fileID); err != nil {
		return missing("ATTACHMENT_NOT_FOUND", "There is no such document attachment.")
	}
	ctx := r.Context()
	var diskName, key, filename string
	var size int64
	err := s.db().QueryRowContext(ctx, `SELECT disk,key,filename,size FROM approval_flow_attachments WHERE id=? AND document_id=?`, fileID, doc.ID).Scan(&diskName, &key, &filename, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return missing("ATTACHMENT_NOT_FOUND", "There is no such document attachment.")
	}
	if err != nil {
		return err
	}
	if err := s.drive.Initialize(ctx); err != nil {
		return err
	}
	disk, err := s.drive.Use(diskName)
	if err != nil {
		return err
	}
	file, err := disk.Open(key)
	if errors.Is(err, os.ErrNotExist) {
		return missing("ATTACHMENT_NOT_FOUND", "There is no such document attachment.")
	}
	if err != nil {
		return err
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+strings.ReplaceAll(url.QueryEscape(filename), "+", "%20"))
	w.WriteHeader(200)
	_, err = io.Copy(w, file)
	return err
}

func (s *service) attachPage(ctx context.Context, data object, def version, model workflow, node, scope, locale string) {
	data["ui"] = nil
	entry := "steps/" + node + ".tsx"
	if node == "" || def.Files[entry] == "" {
		return
	}
	build, err := s.compilePage(ctx, def, scope, node)
	if err != nil || build == nil {
		data["uiUnavailable"] = true
		return
	}
	assets, exists := build.Entries[entry]
	if !exists {
		data["uiUnavailable"] = true
		return
	}
	css := ""
	if assets.CSS != nil {
		css = *assets.CSS
	}
	data["ui"] = object{"js": assets.JS, "css": css, "texts": model.texts(locale)}
}

func (s *service) compilePage(ctx context.Context, def version, scope, node string) (*runtimemodules.Build, error) {
	if s.modules == nil {
		return nil, &runtimemodules.UnavailableError{}
	}
	bundle := []string{"lucide-react"}
	for _, name := range stringsOf(s.host.Config.Setting("approvals.ui.packages").Value) {
		if !slices.Contains(bundle, name) {
			bundle = append(bundle, name)
		}
	}
	dir, err := filepath.Abs(filepath.Join(s.host.Config.Paths.Code, "runtime"))
	if err != nil {
		return nil, err
	}
	return s.modules.Compile(ctx, runtimemodules.Source{Scope: "approval:" + id(def.ID) + ":" + scope + ":" + node, Files: def.Files, Entries: []string{"steps/" + node + ".tsx"}, PublicPath: "/api/approvalFlows/modules/" + scope + "/" + node, Bundle: &runtimemodules.Bundle{Packages: bundle, ResolveDir: dir}, StyleScope: "[data-approval-page]"})
}

func (s *service) servePage(w http.ResponseWriter, r *http.Request, v viewer, parts []string) error {
	ctx, db := r.Context(), s.db()
	if len(parts) < 6 {
		return unavailable()
	}
	kind, key, node, hash := parts[0], parts[1], parts[2], parts[3]
	if !keyPattern.MatchString(node) {
		return unavailable()
	}
	var def version
	var err error
	switch kind {
	case "start":
		if node != "start" || !keyPattern.MatchString(key) {
			return unavailable()
		}
		def, _, err = s.live(ctx, db, key, v)
	case "document":
		if !validID(key) {
			return unavailable()
		}
		doc, err := findDocument(ctx, db, key)
		if err != nil {
			return err
		}
		visible, err := s.canReadDocument(ctx, db, v, doc)
		if err != nil {
			return err
		}
		if !visible {
			return unavailable()
		}
		permitted := node == "start" && doc.Applicant == v.id && v.personal && (doc.Status == "draft" || doc.Status == "returned")
		if !permitted && v.personal {
			if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM approval_flow_tasks t JOIN approval_flow_runs r ON r.id=t.run_id WHERE r.document_id=? AND t.assignee_id=? AND t.node_key=? AND t.status NOT IN ('waiting','unassigned','cancelled'))`, doc.ID, v.id, node).Scan(&permitted); err != nil {
				return err
			}
		}
		if !permitted {
			return unavailable()
		}
		def, err = documentVersion(ctx, db, doc)
		if err != nil {
			return err
		}
	default:
		return unavailable()
	}
	if err != nil {
		return err
	}
	if def.Files["steps/"+node+".tsx"] == "" {
		return unavailable()
	}
	build, err := s.compilePage(ctx, def, kind+"/"+key, node)
	if err != nil {
		return unavailable()
	}
	if hash != build.Hash {
		return unavailable()
	}
	runtimemodules.Respond(w, r, build, strings.Join(parts[4:], "/"), false)
	return nil
}

func packageHash(files map[string]string) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	var data strings.Builder
	for _, name := range names {
		fmt.Fprintf(&data, "%s\x00%s\x00", name, files[name])
	}
	return sha(data.String())
}
