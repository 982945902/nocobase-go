package knowledge

import (
	"crypto/subtle"
	"io"
	"maps"
	"mime"
	"os"
	"strings"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

func (v *Invocation) stageTicket() (int, error) {
	r, u := v.r, v.upload
	limit := r.s.maxBytes
	if r.ContentLength > limit {
		u.size = limit + 1
		return int(u.size), nil
	}
	id := r.PathValue("ticketId")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return 0, nil
	}
	t, err := one(r.ctx, r.db, "kb_upload_tickets", "WHERE id=?", id)
	if err != nil {
		return 0, err
	}
	hash := checksum(token)
	if t == nil || t["usedAt"] != nil || str(t["expiresAt"]) <= now() || subtle.ConstantTimeCompare([]byte(hash), []byte(str(t["tokenHash"]))) != 1 {
		return 0, nil
	}
	body, err := os.CreateTemp("", "kb-ticket-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(body.Name())
	defer body.Close()
	size, err := io.Copy(body, io.LimitReader(r.Body, limit+1))
	if err != nil {
		return 0, err
	}
	u.size = size
	if size > limit {
		return int(size), nil
	}
	if _, err = body.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}

	stamp := now()
	result, err := set(r.ctx, r.db, "kb_upload_tickets", "WHERE id=? AND token_hash=? AND used_at IS NULL AND expires_at>?", record{"usedAt": stamp}, id, hash, database.UTCDateTime(stamp))
	if err != nil {
		return 0, err
	}
	claimed, err := result.RowsAffected()
	if err != nil || claimed != 1 {
		return int(size), err
	}
	p, err := r.s.h.Authz.Resolve(r.ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: str(t["userId"])})
	if err != nil {
		return 0, forbidden()
	}
	if err = r.identify(p); err != nil {
		return 0, err
	}
	if actor := str(t["actorId"]); actor != "" {
		r.actor = authorization.Principal{Type: str(t["actorKind"]), ID: actor}
		r.runID = str(t["runId"])
		if err = r.checkActor(); err != nil {
			return 0, err
		}
	}
	input, _ := t["request"].(map[string]any)
	if input == nil {
		return int(size), nil
	}
	u.name = str(input["filename"])
	if u.name == "" {
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Disposition"))
		u.name = params["filename"]
		if u.name == "" {
			u.name = "file"
		}
	}
	u.file, err = r.acceptFile(body, u.name, "")
	if err != nil {
		return 0, err
	}

	if str(input["scope"]) != "" && input["space"] == nil {
		input["space"] = map[string]any{"scope": input["scope"], "scopeId": str(input["scopeId"])}
	}
	u.ticket = record{"userId": r.id, "actorKind": t["actorKind"], "actorId": t["actorId"], "runId": t["runId"], "request": input}
	return int(size), nil
}

func (u *stagedUpload) ticketInput() record {
	in := maps.Clone(u.ticket["request"].(map[string]any))
	space, _ := in["space"].(map[string]any)
	if space == nil && in["parentId"] == nil {
		space, _ = in["primary"].(map[string]any)
	}
	if space != nil {
		in["scope"], in["scopeId"] = space["scope"], space["scopeId"]
	}
	if in["kind"] == "create" && str(in["title"]) == "" {
		in["title"] = truncate(str(u.file.row["filename"]), 200)
	}
	return in
}
