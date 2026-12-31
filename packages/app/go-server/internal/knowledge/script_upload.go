package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"strconv"
	"strings"
	"time"
)

type stagedUpload struct {
	fields             map[string]string
	ticket             record
	file               *upload
	name, media        string
	size               int64
	invalid, committed bool
}

func (v *Invocation) IsUpload() bool { return v.upload != nil }

func (v *Invocation) ReleaseUpload() {
	if u := v.upload; u != nil && u.file != nil && !u.committed {
		v.r.discard(u.file)
	}
}

func (v *Invocation) StageUpload() (int, error) {
	r, u := v.r, v.upload
	if r.PathValue("ticketId") != "" {
		return v.stageTicket()
	}
	limit := r.s.maxBytes + (64 << 10)
	if r.ContentLength > limit {
		return int(limit + 1), nil
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "multipart/form-data" {
		return 0, nil
	}
	body := &io.LimitedReader{R: r.Body, N: limit + 1}
	req := r.Request.Clone(r.ctx)
	req.Body = io.NopCloser(body)
	err := req.ParseMultipartForm(1 << 20)
	if req.MultipartForm != nil {
		defer req.MultipartForm.RemoveAll()
	}
	size := int(limit + 1 - body.N)
	if err != nil {
		u.invalid = true
		return size, nil
	}
	u.fields = map[string]string{}
	n := 0
	for key, values := range req.MultipartForm.Value {
		value := values[len(values)-1]
		n += len(key) + len(value)
		if n > 64<<10 {
			u.invalid = true
			return size, nil
		}
		u.fields[key] = value
	}
	files := req.MultipartForm.File["file"]
	if len(files) == 0 {
		return size, nil
	}
	header := files[len(files)-1]
	u.name, u.media, u.size = header.Filename, header.Header.Get("Content-Type"), header.Size
	if u.size > r.s.maxBytes || int64(size) > limit {
		return size, nil
	}
	f, err := header.Open()
	if err != nil {
		return 0, err
	}
	defer f.Close()
	u.file, err = r.acceptFile(f, u.name, u.media)
	return size, err
}

func (v *Invocation) uploadInput() record {
	u := v.upload
	if u.ticket != nil {
		return u.ticketInput()
	}
	in := record{}
	for k, x := range u.fields {
		if k == "baseVersion" || k == "expectedVersion" {
			n, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
			in[k] = n
		} else {
			in[k] = x
		}
	}
	if (v.action == "create" || v.action == "propose" && in["kind"] == "create") && str(in["title"]) == "" {
		in["title"] = truncate(u.name, 200)
	}
	if v.action == "update" && in["expectedVersion"] == nil {
		in["expectedVersion"] = float64(integer(v.state.doc["currentVersion"]))
	}
	return in
}

func fileParseStatus(file record) string {
	switch strings.ToLower(str(file["ext"])) {
	case "pdf", "docx", "doc", "xlsx", "xls", "xlsm", "pptx", "txt", "md", "json", "csv":
		return "parsing"
	}
	return "unsupported"
}

func (v *Invocation) uploadCall(method string, raw json.RawMessage) (any, error) {
	u, r := v.upload, v.r
	if method == "uploadForm" {
		return record{"fields": u.fields, "invalid": u.invalid, "name": u.name, "type": u.media, "size": u.size}, nil
	}
	if u.file == nil {
		return nil, errReadScope
	}
	row := u.file.row
	if method == "attachUpload" {
		var req struct {
			Name     string
			Size     int64
			Uploader struct{ Kind, ID string }
		}
		if json.Unmarshal(raw, &req) != nil || req.Name != u.name || req.Size != u.size || req.Uploader.Kind != row["uploaderKind"] || req.Uploader.ID != row["uploaderId"] || u.file.inserted {
			return nil, errReadScope
		}
		if err := r.insertFile(u.file); err != nil {
			return nil, err
		}
		return record{"id": row["id"], "sha256": row["sha256"]}, nil
	}
	if !u.file.inserted {
		return nil, errReadScope
	}
	if method == "files" {
		var f struct{ IDs []string }
		if json.Unmarshal(raw, &f) != nil || len(f.IDs) != 1 || f.IDs[0] != row["id"] {
			return nil, errReadScope
		}
		return []record{{"id": row["id"], "filename": row["filename"], "size": row["size"], "ext": row["ext"], "mimeType": row["mimeType"], "sha256": row["sha256"], "uploaderId": row["uploaderId"], "uploaderKind": row["uploaderKind"]}}, nil
	}
	var f struct{ FileID string }
	if json.Unmarshal(raw, &f) != nil || f.FileID != row["id"] {
		return nil, errReadScope
	}

	if method == "discardUpload" {
		u.invalid = true
		_, err := r.db.ExecContext(r.ctx, "DELETE FROM kb_files WHERE id=?", f.FileID)
		return true, err
	}
	var table string
	switch method {
	case "uploadedVersions":
		table = "kb_doc_versions"
	case "uploadedProposals":
		table = "kb_proposals"
	default:
		return nil, errReadScope
	}
	return readColumns(r.ctx, r.db, table, projection(table, []string{"id"}), "WHERE file_id=?"+limitRows(r.db, "1"), f.FileID)
}

func (b *Binding) RunIngestion(ctx context.Context, invoke chunkRunner, logger *slog.Logger) {
	s := b.service
	s.parseRunner.Store(&invoke)
	defer s.parseRunner.CompareAndSwap(&invoke, nil)
	for ctx.Err() == nil {
		count, err := s.resumeIngestion(ctx, 10)
		if err != nil && ctx.Err() == nil && logger != nil {
			logger.ErrorContext(ctx, "Knowledge ingestion incomplete", "cause", fmt.Sprintf("%T", err))
		}
		if err == nil && count == 10 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-s.ingest:
		case <-b.sweep:
			if _, err := s.cleanupUploads(ctx, time.Duration(b.graceHours*float64(time.Hour))); err != nil && ctx.Err() == nil && logger != nil {
				logger.ErrorContext(ctx, "Knowledge upload cleanup failed", "cause", fmt.Sprintf("%T", err))
			}
		}
	}
}
