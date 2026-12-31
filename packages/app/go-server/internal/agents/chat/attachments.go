package chat

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"time"

	"nocobase.local/server/internal/drive"
)

var attachmentID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const attachmentColumns = `"id","disk","key","filename","ext","mime_type","size","uploader_id","conversation_id","message_id"`

type attachment struct {
	drive.FileRecord
	uploader              string
	conversation, message sql.NullString
}

func readAttachment(row scanner) (a attachment, err error) {
	err = row.Scan(&a.ID, &a.Disk, &a.Key, &a.Filename, &a.Ext, &a.MIMEType, &a.Size, &a.uploader, &a.conversation, &a.message)
	return
}
func findAttachment(ctx context.Context, q databaseQuery, id string) (attachment, error) {
	if !attachmentID.MatchString(id) {
		return attachment{}, missing("Attachment")
	}
	a, err := readAttachment(q.QueryRowContext(ctx, "SELECT "+attachmentColumns+` FROM "ag_chat_attachments" WHERE "id"=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = missing("Attachment")
	}
	return a, err
}
func attachmentRecord(file drive.FileRecord) object {
	return object{"id": file.ID, "filename": file.Filename, "ext": file.Ext, "mimeType": file.MIMEType, "size": file.Size}
}
func previewable(ext, mimeType string) bool {
	image := map[string]string{"png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg", "gif": "image/gif", "webp": "image/webp", "avif": "image/avif"}[strings.ToLower(ext)]
	return image != "" && image == strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
}
func (s *service) attachmentView(record object) object {
	path := strings.TrimRight(s.h.Config.App.PublicBasePath, "/") + "/api/agents/chatAttachments/" + text(record["id"]) + "/content"
	record["contentUrl"], record["downloadUrl"] = path, path+"?download=true"
	record["previewable"] = previewable(text(record["ext"]), text(record["mimeType"]))
	return record
}
func (s *service) upload(w http.ResponseWriter, r *http.Request, a actor) error {
	if a.runID != "" && a.runConversation == "" {
		return denied("Only a conversation run can upload a chat attachment.")
	}
	var mid string
	if a.runConversation != "" {
		var err error
		mid, err = nextID(s.h)
		if err != nil {
			return err
		}
	}
	files, err := s.files.UploadMultipart(w, r, drive.UploadOptions{AccessPath: "/uploads/ag-chat-attachments"}, 1)
	if err != nil {
		return err
	}
	file := files[0]
	ctx := r.Context()
	if a.runConversation != "" {
		if err := SyncRun(ctx, s.h, a.runID); err != nil {
			s.discard(files)
			return err
		}
	}
	var seq int
	_, err = transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		_, err := tx.ExecContext(ctx, `INSERT INTO "ag_chat_attachments" ("id","disk","key","filename","ext","mime_type","size","uploader_id","created_at","updated_at") VALUES (?,?,?,?,?,?,?,?,?,?)`, file.ID, file.Disk, file.Key, file.Filename, file.Ext, file.MIMEType, file.Size, a.id, stamp(file.CreatedAt), stamp(file.UpdatedAt))
		if err != nil || a.runConversation == "" {
			return err == nil, err
		}
		c, err := lockOwned(ctx, tx, a.runConversation, a.id)
		if err != nil {
			return false, err
		}
		attached, err := attachFiles(ctx, tx, c, mid, []string{file.ID})
		if err != nil {
			return false, err
		}
		seq, err = appendMessage(ctx, s.h.DB, tx, c, "assistant", mid, messageContent("assistant", "", []object{}), object{"agentId": c.agent}, attached, nil, a.runID)
		return err == nil, err
	})
	if err != nil {
		var found bool
		if lookup := s.h.DB.QueryRowContext(context.WithoutCancel(r.Context()), `SELECT EXISTS (SELECT 1 FROM "ag_chat_attachments" WHERE "id"=?)`, file.ID).Scan(&found); lookup == nil && !found {
			_ = s.files.DiscardUploads(files)
		}
		return err
	}
	if seq > 0 {
		s.changed(ctx, a.id, a.runConversation, object{"lastSeq": seq})
	}
	return response(w, 201, s.attachmentView(attachmentRecord(file)))
}
func (s *service) download(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	file, err := findAttachment(ctx, s.h.DB, r.PathValue("attachmentId"))
	if err != nil {
		return err
	}
	if a.runID != "" && (!file.conversation.Valid || a.runConversation != file.conversation.String) {
		return missing("Attachment")
	}
	if !file.conversation.Valid {
		if file.uploader != a.id {
			return missing("Attachment")
		}
	} else {
		_, share, err := accessible(ctx, s.h.DB, file.conversation.String, a.id)
		if err != nil {
			return missing("Attachment")
		}
		if share != nil {
			if a.runID != "" {
				return missing("Attachment")
			}
			var present bool
			if err := s.h.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_conversation_messages" WHERE "id"=? AND "conversation_id"=? AND "seq"<=?)`, nullable(file.message), file.conversation.String, share.cutoff).Scan(&present); err != nil {
				return err
			}
			if !present {
				return missing("Attachment")
			}
		}
	}
	download := r.URL.Query().Get("download")
	if download != "" && download != "true" && download != "false" {
		return invalid("Invalid download value.")
	}
	disk, err := s.files.Use(file.Disk)
	if err != nil {
		return err
	}
	content, err := disk.Open(file.Key)
	if errors.Is(err, fs.ErrNotExist) {
		return missing("Attachment")
	}
	if err != nil {
		return err
	}
	defer content.Close()
	info, err := content.Stat()
	if err != nil {
		return err
	}
	mimeType := drive.ValidMIME(file.MIMEType)
	disposition := drive.AttachmentDisposition(file.Filename)
	if download != "true" && previewable(file.Ext, mimeType) {
		disposition = strings.Replace(disposition, "attachment;", "inline;", 1)
	}
	h := w.Header()
	h.Set("Content-Type", mimeType)
	h.Set("Content-Disposition", disposition)
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	http.ServeContent(w, r, "", info.ModTime(), content)
	return nil
}
func (s *service) deleteAttachment(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := r.PathValue("attachmentId")
	file, err := findAttachment(ctx, s.h.DB, id)
	if err != nil {
		return err
	}
	if file.uploader != a.id {
		return missing("Attachment")
	}
	if file.conversation.Valid {
		return conflict("Only unsent attachments can be deleted.")
	}
	result, err := s.h.DB.ExecContext(ctx, `DELETE FROM "ag_chat_attachments" WHERE "id"=? AND "uploader_id"=? AND "conversation_id" IS NULL`, id, a.id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return conflict("Only unsent attachments can be deleted.")
	}
	s.discard([]drive.FileRecord{file.FileRecord})
	return noContent(w)
}
func (s *service) discard(files []drive.FileRecord) {
	if len(files) > 0 {
		_ = s.files.DiscardUploads(files)
	}
}
func attachFiles(ctx context.Context, tx *sql.Tx, c conversation, message string, ids []string) ([]object, error) {
	seen := map[string]bool{}
	files := make([]object, 0, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if len(seen) > 10 || !attachmentID.MatchString(id) {
			return nil, invalid("Send at most ten distinct attachments.")
		}
		file, err := findAttachment(ctx, tx, id)
		if err != nil || file.uploader != c.owner {
			return nil, invalid("An attachment is unavailable.")
		}
		if file.conversation.Valid {
			if file.conversation.String != c.id {
				return nil, invalid("An attachment is unavailable.")
			}
			var meta sql.NullString
			err = tx.QueryRowContext(ctx, `SELECT "metadata" FROM "ag_conversation_messages" WHERE "id"=? AND "conversation_id"=?`, file.message.String, c.id).Scan(&meta)
			if err != nil || jsonObject(meta)["withdrawn"] != true {
				return nil, invalid("An attachment is unavailable.")
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE "ag_chat_attachments" SET "conversation_id"=?,"message_id"=?,"updated_at"=? WHERE "id"=? AND "uploader_id"=? AND ("conversation_id" IS NULL OR ("conversation_id"=? AND "message_id"=?))`, c.id, message, now(), id, c.owner, c.id, nullable(file.message))
		if err != nil {
			return nil, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n != 1 {
			return nil, invalid("An attachment is unavailable.")
		}
		files = append(files, attachmentRecord(file.FileRecord))
	}
	return files, nil
}
func (s *service) purgeUnsent(ctx context.Context, at time.Time) error {
	cutoff := stamp(at.Add(-24 * time.Hour))
	files, err := transact(ctx, s.h.DB, func(tx *sql.Tx) ([]drive.FileRecord, error) {
		return s.deleteFiles(ctx, tx, `"conversation_id" IS NULL AND "created_at"<?`, ` ORDER BY "created_at","id"`+pageLimit(s.h.DB, "500"), cutoff)
	})
	if err == nil {
		s.discard(files)
	}
	return err
}
