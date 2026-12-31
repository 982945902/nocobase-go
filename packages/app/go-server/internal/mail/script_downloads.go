package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/mailtransport"
)

const (
	uploadedFile = "uploaded"
	messageFile  = "attachment"
	originalFile = "original"
)

type mailDownload struct {
	attachmentID string
	command      struct{ Kind, AccountID, ProviderID, AttachmentID, Owner string }
	stream       io.ReadCloser
	size         int64
	reference    string
}

func (m *Metadata) queueDownload(raw json.RawMessage) error {
	d := &m.download
	if d.command.Kind != "" || m.scope.download == "" || m.actor == "" || json.Unmarshal(raw, &d.command) != nil {
		return errMetadataScope
	}
	c := d.command
	switch m.scope.download {
	case uploadedFile:
		if c.Kind == uploadedFile && c.AttachmentID == d.attachmentID && c.Owner == m.actor {
			return nil
		}
	case originalFile:
		if c.Kind == originalFile && c.AccountID == m.accountID && c.ProviderID != "" {
			return nil
		}
	case messageFile:
		if c.Kind == messageFile && c.AccountID == m.accountID && c.ProviderID != "" || c.Kind == uploadedFile && isID(c.AttachmentID) {
			return nil
		}
	}
	return errMetadataScope
}

func (m *Metadata) openDownload(ctx context.Context) (any, error) {
	d := &m.download
	c := d.command
	s := m.job.service
	if c.Kind == "" || d.stream != nil || m.tx != nil {
		return nil, errMetadataScope
	}
	if m.scope.download == uploadedFile {
		return d.openLocal(ctx, s, m.actor)
	}
	account, err := s.lookupAccount(ctx, m.accountID, m.actor, m.scope.teamRead, true, false)
	if err != nil {
		return nil, err
	}
	row, err := readOne(ctx, s.sql, `SELECT id,account_id,provider_message_id,provider_draft_message_id,draft,attachments,imap_id_source,provider_draft_message_id_source FROM mail_messages WHERE account_id=? AND id=?`, m.accountID, m.messageID)
	if err != nil {
		return nil, err
	}
	if row == nil || m.scope.teamRead && boolean(row["draft"]) {
		return nil, missing("message")
	}
	provider := text(row["provider_message_id"])
	if m.scope.download == messageFile {
		var selected obj
		items, _ := jsonValue(row["attachments"], nil).([]any)
		for _, raw := range items {
			item := object(raw)
			id := text(item["providerAttachmentId"])
			if id != "" && (d.attachmentID == id || d.attachmentID == m.messageID+":"+id) {
				selected = item
				break
			}
		}
		if selected == nil {
			return nil, missing("attachment")
		}
		id := text(selected["providerAttachmentId"])
		local := text(selected["outboundAttachmentId"])
		if c.Kind == uploadedFile {
			if local == "" && strings.HasPrefix(provider, "local-draft:") {
				local = id
			}
			if local != c.AttachmentID || c.Owner != text(account["user_id"]) {
				return nil, errMetadataScope
			}
			return d.openLocal(ctx, s, c.Owner)
		}
		if local != "" || id != c.AttachmentID {
			return nil, errMetadataScope
		}
		provider = firstNonblank(text(row["provider_draft_message_id"]), provider)
	}
	if c.ProviderID != provider || strings.HasPrefix(provider, "local-draft:") {
		return nil, errMetadataScope
	}
	remote, err := s.remoteID(ctx, account, row, "")
	if err != nil {
		return nil, err
	}
	client, err := s.accountTransport(ctx, account)
	if err != nil {
		return nil, err
	}
	if c.Kind == originalFile {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		content, err := client.GetOriginal(ctx, transportAccount(account), remote)
		if err != nil {
			return downloadFailure(err, true), nil
		}
		if len(content) > mailtransport.MaxOriginalBytes {
			return downloadFailure(mailtransport.ErrTooLarge, true), nil
		}
		if len(content) == 0 {
			return downloadFailure(io.ErrUnexpectedEOF, true), nil
		}
		return d.content(io.NopCloser(bytes.NewReader(content)), int64(len(content))), nil
	}
	a, err := client.GetAttachment(ctx, transportAccount(account), remote, c.AttachmentID)
	if err != nil {
		return downloadFailure(err, false), nil
	}
	if a.Open == nil {
		return d.content(io.NopCloser(bytes.NewReader(a.Content)), int64(len(a.Content))), nil
	}
	stream, err := a.Open()
	if err != nil {
		return downloadFailure(err, false), nil
	}
	return d.content(stream, a.Size), nil
}

func downloadFailure(err error, original bool) obj {
	failure := publicFailure(err)
	if original {
		if errors.Is(err, mailtransport.ErrNotFound) {
			failure["code"] = "MAIL_ORIGINAL_NOT_FOUND"
		}
		if errors.Is(err, mailtransport.ErrTooLarge) {
			failure["code"] = "MAIL_ORIGINAL_TOO_LARGE"
		}
	}
	return obj{"ok": false, "error": failure}
}

func (d *mailDownload) content(stream io.ReadCloser, size int64) obj {
	d.stream, d.size, d.reference = stream, size, newID()
	content := obj{"reference": d.reference}
	if size >= 0 {
		content["size"] = size
	}
	return obj{"ok": true, "value": content}
}

func (d *mailDownload) openLocal(ctx context.Context, s *service, owner string) (obj, error) {
	row, err := s.outboundAttachment(ctx, owner, d.command.AttachmentID)
	if err != nil {
		return nil, err
	}
	file, err := s.openOutbound(ctx, row)
	if err != nil {
		return nil, err
	}
	result := d.content(file, int64(number(row["size"])))
	result["attachment"] = obj{"fileName": row["file_name"], "contentType": row["content_type"], "size": row["size"]}
	return result, nil
}

func (m *Metadata) TakeDownload(reference []byte, length string) (io.ReadCloser, error) {
	d := &m.download
	if d.stream == nil || d.reference == "" || string(reference) != d.reference || length != "" && (d.size < 0 || length != strconv.FormatInt(d.size, 10)) {
		return nil, errMetadataScope
	}
	stream := d.stream
	d.stream = nil
	return stream, nil
}
