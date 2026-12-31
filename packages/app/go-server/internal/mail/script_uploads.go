package mail

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"nocobase.local/server/internal/drive"
)

const uploadBodyLimit = 27 << 20

type mailUpload struct {
	file               *os.File
	invalid            bool
	name, kind, handle string
	size               int64
	disk               *drive.Disk
	key                string
	published, stored  bool
}

func (u *mailUpload) close() {
	if u.file != nil {
		_ = u.file.Close()
		_ = os.Remove(u.file.Name())
		u.file = nil
	}
	if u.published && !u.stored {
		_ = u.discard()
	}
}

func (u *mailUpload) discard() error {
	if !u.published || u.stored {
		return errMetadataScope
	}
	if err := u.disk.Delete(u.key); err != nil {
		return err
	}
	u.published = false
	return nil
}

func (m *Metadata) StageUpload(r *http.Request) (int, error) {
	if !m.scope.upload || m.actor == "" || m.upload != nil {
		return 0, errMetadataScope
	}
	u := &mailUpload{}
	m.upload = u
	if r.ContentLength > uploadBodyLimit {
		return uploadBodyLimit + 1, nil
	}
	if r.Body == nil {
		u.invalid = true
		return 0, nil
	}
	input := &io.LimitedReader{R: r.Body, N: uploadBodyLimit + 1}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "multipart/form-data" || params["boundary"] == "" {
		u.invalid = true
	} else {
		reader := multipart.NewReader(input, params["boundary"])
		found := false
		for {
			part, err := reader.NextRawPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				u.invalid = true
				break
			}
			if found || part.FormName() != "file" {
				continue
			}
			found = true
			_, fields, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
			if err != nil {
				u.invalid = true
				break
			}
			name, ok := fields["filename"]
			if !ok {
				continue
			}
			u.name = name
			u.kind = strings.ToLower(part.Header.Get("Content-Type"))
			if strings.IndexFunc(u.kind, func(r rune) bool { return r < 0x20 || r > 0x7e }) >= 0 {
				u.kind = ""
			}
			if u.kind == "" {
				u.kind = "application/octet-stream"
			}
			u.file, err = os.CreateTemp("", "mail-upload-*")
			if err != nil {
				return 0, err
			}
			u.size, err = io.Copy(u.file, part)
			if err != nil {
				var fileError *os.PathError
				if errors.As(err, &fileError) {
					return 0, err
				}
				u.invalid = true
				break
			}
			u.handle = newID()
		}
	}
	if _, err := io.Copy(io.Discard, input); err != nil {
		u.invalid = true
	}
	return uploadBodyLimit + 1 - int(input.N), nil
}

func (m *Metadata) uploadCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	u := m.upload
	if u == nil || m.actor == "" || m.job.service == nil {
		return nil, errMetadataScope
	}
	if method == "uploadForm" {
		return obj{"invalid": u.invalid, "name": u.name, "type": u.kind, "size": u.size, "handle": u.handle}, nil
	}
	if u.invalid || u.file == nil || u.stored {
		return nil, errMetadataScope
	}
	switch method {
	case "uploadDisk":
		if u.disk == nil {
			disk, err := m.job.service.useDrive(ctx, "")
			if err != nil {
				return nil, nil
			}
			u.disk = disk
		}
		return u.disk.Name(), nil
	case "provider":
		var in struct {
			Key, Handle, Disk, Type string
			Size                    int64
		}
		if u.size > maxAttachmentBytes || u.disk == nil || u.key != "" || json.Unmarshal(raw, &in) != nil || in.Disk != u.disk.Name() || in.Handle != u.handle || in.Size != u.size || in.Type != u.kind || !strings.HasPrefix(in.Key, "mail/outbound/") || !isID(strings.TrimPrefix(in.Key, "mail/outbound/")) {
			return nil, errMetadataScope
		}
		u.key = in.Key
		return nil, nil
	case "discardUpload":
		var in struct{ Key string }
		if json.Unmarshal(raw, &in) != nil || in.Key != u.key {
			return nil, errMetadataScope
		}
		if !u.published {
			return nil, errMetadataScope
		}
		return nil, nil
	case "query":
		var q metadataQuery
		if !u.published || json.Unmarshal(raw, &q) != nil || q.Table != "mailOutboundAttachments" || q.Operation != "insert" || q.Transaction || q.Batch != nil {
			return nil, errMetadataScope
		}
		d := q.Data
		created, e1 := time.Parse(time.RFC3339Nano, text(d["createdAt"]))
		expires, e2 := time.Parse(time.RFC3339Nano, text(d["expiresAt"]))
		if len(d) != 9 || e1 != nil || e2 != nil || expires.Sub(created) != 24*time.Hour || time.Since(created).Abs() > time.Minute || d["id"] != strings.TrimPrefix(u.key, "mail/outbound/") || d["userId"] != m.actor || d["disk"] != u.disk.Name() || d["key"] != u.key || d["size"] != float64(u.size) || d["contentType"] != u.kind || text(d["fileName"]) == "" {
			return nil, errMetadataScope
		}
		_, err := m.db.ExecContext(ctx, `INSERT INTO mail_outbound_attachments (id,user_id,disk,"key",file_name,content_type,size,created_at,expires_at) VALUES (?,?,?,?,?,?,?,?,?)`, d["id"], m.actor, u.disk.Name(), u.key, d["fileName"], u.kind, u.size, d["createdAt"], d["expiresAt"])
		if err != nil {
			return nil, errors.New("mail attachment insert failed")
		}
		u.stored = true
		return obj{"insertedCount": 1}, nil
	}
	return nil, errMetadataScope
}

func (u *mailUpload) run(ctx context.Context) (any, error) {
	if u == nil || u.disk == nil || u.key == "" || u.stored {
		return nil, errMetadataScope
	}
	if u.published {
		return true, u.discard()
	}
	if err := u.disk.PutPrivate(ctx, u.key, io.NewSectionReader(u.file, 0, u.size), u.size); err != nil {
		return nil, err
	}
	u.published = true
	return true, nil
}
