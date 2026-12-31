package mail

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/mailtransport"
)

const maxAttachmentBytes = 25 << 20

func (s *service) useDrive(ctx context.Context, name string) (*drive.Disk, error) {
	manager := s.Drive
	if manager == nil {
		manager = drive.New(s.Config, s.DB)
	}
	if err := manager.Initialize(ctx); err != nil {
		return nil, err
	}
	disk, err := manager.Use(name)
	if err != nil {
		return nil, refusal(apierror.InvalidArgument, "MAIL_ATTACHMENT_STORAGE_NOT_CONFIGURED", "Mail attachment storage is not configured.")
	}
	return disk, nil
}
func safeFilename(value string) string {
	value = path.Base(strings.ReplaceAll(value, "\\", "/"))
	value = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, value)
	if value == "." || value == "/" || value == "" {
		return "attachment"
	}
	runes := []rune(value)
	if len(runes) > 255 {
		return string(runes[:255])
	}
	return value
}
func safeContentType(value string) string {
	mimeType, _, err := mime.ParseMediaType(value)
	if err != nil || !strings.Contains(mimeType, "/") {
		return "application/octet-stream"
	}
	return mimeType
}
func download(w http.ResponseWriter, name, kind string, size int64, stream io.Reader) error {
	w.Header().Set("Content-Type", safeContentType(kind))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": safeFilename(name)}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(200)
	_, err := io.Copy(w, stream)
	return err
}
func (s *service) uploadAttachment(r request) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_MAIL_REQUEST", Domain: "mail", Message: "An attachment upload must be multipart/form-data.", HTTPStatus: 415})
	}
	r.Body = http.MaxBytesReader(r.w, r.Body, 27<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "BODY_TOO_LARGE", Domain: "mail", Message: "The attachment upload is too large.", HTTPStatus: 413})
		}
		return invalid("file", "A valid multipart body is required.")
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("file")
	if err != nil {
		return invalid("file", "Mail attachment file is required.")
	}
	defer file.Close()
	if header.Size > maxAttachmentBytes {
		return invalid("file", "Mail attachments must not exceed 25 MB.")
	}
	disk, err := s.useDrive(r.Context(), "")
	if err != nil {
		return err
	}
	id := newID()
	key := "mail/outbound/" + id
	if err := disk.Put(r.Context(), key, file); err != nil {
		return err
	}
	name, kind, expires := safeFilename(header.Filename), safeContentType(header.Header.Get("Content-Type")), future(24*time.Hour)
	_, err = s.sql.ExecContext(r.Context(), `INSERT INTO mail_outbound_attachments (id,user_id,disk,"key",file_name,content_type,size,created_at,expires_at) VALUES (?,?,?,?,?,?,?,?,?)`, id, r.actor, disk.Name(), key, name, kind, header.Size, now(), expires)
	if err != nil {
		_ = disk.Delete(key)
		return err
	}
	return r.data(201, obj{"id": id, "fileName": name, "contentType": kind, "size": header.Size, "expiresAt": expires})
}
func (s *service) outboundAttachment(ctx context.Context, actor, id string) (obj, error) {
	return s.readOutboundAttachment(ctx, s.sql, actor, id)
}

func (s *service) readOutboundAttachment(ctx context.Context, c reader, actor, id string) (obj, error) {
	if !isID(id) {
		return nil, missing("attachment")
	}
	row, err := readOne(ctx, c, `SELECT * FROM mail_outbound_attachments WHERE id=? AND user_id=?`, id, actor)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, missing("attachment")
	}
	if text(row["expires_at"]) <= string(now()) {
		retained, err := s.attachmentRetained(ctx, c, actor, id)
		if err != nil {
			return nil, err
		}
		if !retained {
			return nil, missing("attachment")
		}
	}
	return row, nil
}

func (s *service) attachmentRetained(ctx context.Context, c reader, actor, id string) (bool, error) {
	stored := `SELECT 1 FROM mail_messages m JOIN mail_accounts a ON a.id=m.account_id JOIN json_each(m.attachments) part ON TRUE WHERE (m.draft=TRUE OR a.provider_type NOT IN ('gmail','microsoft','imap-smtp')) AND a.user_id=? AND COALESCE(json_extract(part.value,'$.outboundAttachmentId'), CASE WHEN m.provider_message_id LIKE 'local-draft:%' THEN json_extract(part.value,'$.providerAttachmentId') END)=?`
	pending := `SELECT 1 FROM mail_submissions j JOIN mail_accounts a ON a.id=j.account_id WHERE j.requested_by=? AND a.user_id=j.requested_by AND j.status IN ('pending','submitting','failed') AND (
		EXISTS (SELECT 1 FROM json_each(j.compose_input,'$.attachmentIds') part WHERE part.value=?) OR
		EXISTS (SELECT 1 FROM json_each(j.compose_input,'$.goAttachments') part WHERE json_extract(part.value,'$.providerAttachmentId')=?) OR
		EXISTS (SELECT 1 FROM json_each(j.compose_input,'$.deliverySnapshot.attachments') part WHERE json_extract(part.value,'$.outboundAttachmentId')=?))`
	if s.oracle {
		stored = `SELECT 1 FROM mail_messages m JOIN mail_accounts a ON a.id=m.account_id
			CROSS APPLY JSON_TABLE(m.attachments, '$[*]' COLUMNS (outbound_id VARCHAR2(36) PATH '$.outboundAttachmentId', provider_id VARCHAR2(500) PATH '$.providerAttachmentId')) part
			WHERE (m.draft=TRUE OR a.provider_type NOT IN ('gmail','microsoft','imap-smtp')) AND a.user_id=? AND COALESCE(part.outbound_id, CASE WHEN m.provider_message_id LIKE 'local-draft:%' THEN part.provider_id END)=?`
		pending = `SELECT 1 FROM mail_submissions j JOIN mail_accounts a ON a.id=j.account_id WHERE j.requested_by=? AND a.user_id=j.requested_by AND j.status IN ('pending','submitting','failed') AND (
			JSON_EXISTS(j.compose_input, '$.attachmentIds[*]?(@ == $id)' PASSING ? AS "id") OR
			JSON_EXISTS(j.compose_input, '$.goAttachments[*]?(@.providerAttachmentId == $id)' PASSING ? AS "id") OR
			JSON_EXISTS(j.compose_input, '$.deliverySnapshot.attachments[*]?(@.outboundAttachmentId == $id)' PASSING ? AS "id"))`
	} else if s.mysql {
		stored = `SELECT 1 FROM mail_messages m JOIN mail_accounts a ON a.id=m.account_id
			JOIN JSON_TABLE(m.attachments, '$[*]' COLUMNS (outbound_id VARCHAR(36) PATH '$.outboundAttachmentId', provider_id VARCHAR(500) PATH '$.providerAttachmentId')) AS part ON TRUE
			WHERE (m.draft=TRUE OR a.provider_type NOT IN ('gmail','microsoft','imap-smtp')) AND a.user_id=? AND COALESCE(part.outbound_id, CASE WHEN m.provider_message_id LIKE 'local-draft:%' THEN part.provider_id END)=?`
		pending = `SELECT 1 FROM mail_submissions j JOIN mail_accounts a ON a.id=j.account_id WHERE j.requested_by=? AND a.user_id=j.requested_by AND j.status IN ('pending','submitting','failed') AND (
			JSON_CONTAINS(j.compose_input, JSON_QUOTE(?), '$.attachmentIds') OR
			JSON_CONTAINS(j.compose_input, JSON_OBJECT('providerAttachmentId',?), '$.goAttachments') OR
			JSON_CONTAINS(j.compose_input, JSON_OBJECT('outboundAttachmentId',?), '$.deliverySnapshot.attachments'))`
	} else if s.postgres {
		stored = `SELECT 1 FROM mail_messages m JOIN mail_accounts a ON a.id=m.account_id JOIN LATERAL json_array_elements(m.attachments) part ON TRUE WHERE (m.draft=TRUE OR a.provider_type NOT IN ('gmail','microsoft','imap-smtp')) AND a.user_id=? AND COALESCE(part->>'outboundAttachmentId', CASE WHEN m.provider_message_id LIKE 'local-draft:%' THEN part->>'providerAttachmentId' END)=?`
		pending = `SELECT 1 FROM mail_submissions j JOIN mail_accounts a ON a.id=j.account_id WHERE j.requested_by=? AND a.user_id=j.requested_by AND j.status IN ('pending','submitting','failed') AND (
			EXISTS (SELECT 1 FROM json_array_elements_text(j.compose_input->'attachmentIds') part WHERE part=?) OR
			EXISTS (SELECT 1 FROM json_array_elements(j.compose_input->'goAttachments') part WHERE part->>'providerAttachmentId'=?) OR
			EXISTS (SELECT 1 FROM json_array_elements(j.compose_input->'deliverySnapshot'->'attachments') part WHERE part->>'outboundAttachmentId'=?))`
	}
	statement := `SELECT (EXISTS (` + stored + `) OR EXISTS (` + pending + `)) AS retained`
	if s.oracle {
		statement = `SELECT CASE WHEN EXISTS (` + stored + `) OR EXISTS (` + pending + `) THEN 1 ELSE 0 END AS retained FROM dual`
	}
	row, err := readOne(ctx, c, statement, actor, id, actor, id, "outbound:"+id, id)
	if err != nil {
		return false, err
	}
	return boolean(row["retained"]), nil
}

func (s *service) pruneAttachments(ctx context.Context) (int, error) {
	rows, err := readRows(ctx, s.sql, `SELECT id,user_id,disk,"key" FROM mail_outbound_attachments WHERE expires_at<=? ORDER BY expires_at,id LIMIT 128`, now())
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, row := range rows {
		retained, err := s.attachmentRetained(ctx, s.sql, text(row["user_id"]), text(row["id"]))
		if err != nil {
			return deleted, err
		}
		if retained {
			continue
		}
		disk, err := s.useDrive(ctx, text(row["disk"]))
		if err != nil {
			return deleted, err
		}
		if err := disk.Delete(text(row["key"])); err != nil && !errors.Is(err, os.ErrNotExist) {
			return deleted, err
		}
		if _, err := s.sql.ExecContext(ctx, `DELETE FROM mail_outbound_attachments WHERE id=? AND expires_at<=?`, row["id"], now()); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}
func (s *service) openOutbound(ctx context.Context, row obj) (*os.File, error) {
	disk, err := s.useDrive(ctx, text(row["disk"]))
	if err != nil {
		return nil, err
	}
	file, err := disk.Open(text(row["key"]))
	if errors.Is(err, os.ErrNotExist) {
		return nil, missing("attachment")
	}
	return file, err
}
func (s *service) downloadAttachment(r request) error {
	row, err := s.outboundAttachment(r.Context(), r.actor, r.PathValue("attachmentId"))
	if err != nil {
		return err
	}
	file, err := s.openOutbound(r.Context(), row)
	if err != nil {
		return err
	}
	defer file.Close()
	return download(r.w, text(row["file_name"]), text(row["content_type"]), int64(number(row["size"])), file)
}
func (s *service) downloadMessageAttachment(r request) error {
	account, row, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	attachmentID := r.PathValue("attachmentId")
	view := messageView(row, true)
	var selected obj
	for _, attachment := range view["attachments"].([]obj) {
		if attachment["id"] == attachmentID {
			selected = attachment
			break
		}
	}
	if selected == nil {
		return missing("attachment")
	}
	outboundID := text(selected["outboundAttachmentId"])
	if providerID := text(selected["providerAttachmentId"]); outboundID == "" && isID(providerID) && strings.HasPrefix(text(row["provider_message_id"]), "local-draft:") {
		outboundID = providerID
	}
	if id := outboundID; id != "" {
		info, err := s.outboundAttachment(r.Context(), text(account["user_id"]), id)
		if err != nil {
			return err
		}
		file, err := s.openOutbound(r.Context(), info)
		if err != nil {
			return err
		}
		defer file.Close()
		return download(r.w, text(info["file_name"]), text(info["content_type"]), int64(number(info["size"])), file)
	}
	remote, err := s.remoteID(r.Context(), account, row, "")
	if err != nil {
		return err
	}
	if remote == "" {
		return missing("attachment")
	}
	client, err := s.accountTransport(r.Context(), account)
	if err != nil {
		return err
	}
	attachment, err := client.GetAttachment(r.Context(), transportAccount(account), remote, text(selected["providerAttachmentId"]))
	if err != nil {
		if errors.Is(err, mailtransport.ErrNotFound) {
			return missing("attachment")
		}
		return providerError(err)
	}
	if attachment.Open != nil {
		stream, err := attachment.Open()
		if err != nil {
			return providerError(err)
		}
		defer stream.Close()
		return download(r.w, attachment.FileName, attachment.ContentType, attachment.Size, stream)
	}
	return download(r.w, attachment.FileName, attachment.ContentType, int64(len(attachment.Content)), bytes.NewReader(attachment.Content))
}
func (s *service) downloadOriginal(r request) error {
	account, row, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	remote, err := s.remoteID(r.Context(), account, row, "")
	if err != nil {
		return err
	}
	if remote == "" {
		return missing("original")
	}
	client, err := s.accountTransport(r.Context(), account)
	if err != nil {
		return err
	}
	data, err := client.GetOriginal(r.Context(), transportAccount(account), remote)
	if err != nil {
		if errors.Is(err, mailtransport.ErrNotFound) {
			return missing("original")
		}
		if errors.Is(err, mailtransport.ErrTooLarge) {
			return refusal(apierror.InvalidArgument, "MAIL_ORIGINAL_TOO_LARGE", "The original mail message exceeds 40 MB.")
		}
		return providerError(err)
	}
	name := strings.TrimSuffix(safeFilename(firstNonblank(text(row["subject"]), "message")), ".eml") + ".eml"
	r.w.Header().Set("Cache-Control", "private, no-store")
	return download(r.w, name, "message/rfc822", int64(len(data)), bytes.NewReader(data))
}
