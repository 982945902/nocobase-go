package chat

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/database"
)

const messageColumns = `"id","seq","role","content","search_text","attachments","work_context","metadata","run_id","created_at","updated_at"`

type message struct {
	id, role, search                    string
	created, updated                    database.UTCDateTime
	seq                                 int
	content, files, work, metadata, run sql.NullString
}

func readMessage(row scanner) (m message, err error) {
	var search sql.NullString
	err = row.Scan(&m.id, &m.seq, &m.role, &m.content, &search, &m.files, &m.work, &m.metadata, &m.run, &m.created, &m.updated)
	m.search = search.String
	return
}
func findMessage(ctx context.Context, q databaseQuery, id, messageID string) (message, error) {
	m, err := readMessage(q.QueryRowContext(ctx, "SELECT "+messageColumns+` FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "id"=?`, id, messageID))
	if errors.Is(err, sql.ErrNoRows) {
		err = missing("Message")
	}
	return m, err
}
func runnerClientID(db *sql.DB) string {
	switch {
	case database.IsMySQL(db):
		return `JSON_UNQUOTE(JSON_EXTRACT("metadata", '$.clientId'))`
	case database.IsPostgres(db):
		return `(CAST("metadata" AS JSONB) ->> 'clientId')`
	case database.IsOracle(db):
		return `JSON_VALUE("metadata", '$.clientId')`
	default:
		return `CASE WHEN json_valid("metadata") THEN json_extract("metadata", '$.clientId') END`
	}
}

func messageContent(role, value string, parts any) object {
	if parts == nil {
		parts = []object{{"type": "text", "text": value}}
	}
	return object{"type": "text", "content": value, "original": object{"role": role, "parts": parts}}
}

var titleMarkup = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile("(?s)```.*?```"), " "},
	{regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`), " "},
	{regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`), "$1"},
	{regexp.MustCompile(`(?m)^\s*(?:[#>]+|[-*+]\s|\d+\.\s)`), " "},
	{regexp.MustCompile("[*_`~]+"), ""},
}

func autoTitle(value string) string {
	for _, edit := range titleMarkup {
		value = edit.pattern.ReplaceAllString(value, edit.replacement)
	}
	chars := []rune(cleanTitle(strings.ReplaceAll(value, "|", " ")))
	return strings.TrimSpace(string(chars[:min(len(chars), 30)]))
}
func appendMessage(ctx context.Context, db *sql.DB, tx *sql.Tx, c conversation, role, id string, content, metadata object, files []object, work object, runID string) (int, error) {
	at := now()
	seq := c.lastSeq + 1
	if original := obj(content["original"]); original != nil {
		original["id"] = id
		original["metadata"] = metadata
	}
	var attachments, workContext any
	if len(files) > 0 {
		attachments = encode(files)
	}
	if work != nil {
		workContext = encode(work)
	}
	search := text(content["content"])
	_, err := tx.ExecContext(ctx, `INSERT INTO "ag_conversation_messages" ("id","conversation_id","seq","role","content","search_text","attachments","work_context","metadata","run_id","created_at","updated_at") VALUES (?,?,?,?,?,`+textCLOB(db)+`,?,?,?,?,?,?)`, id, c.id, seq, role, encode(content), search, attachments, workContext, encode(metadata), null(runID), at, at)
	if err != nil {
		return 0, err
	}
	newTitle := any(nil)
	if role == "user" && !c.title.Valid && c.titleSource != "user" {
		newTitle = null(autoTitle(search))
	}
	_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "last_seq"=?,"last_message_at"=?,"updated_at"=?,"title"=COALESCE("title",?),"read"=CASE WHEN ?=TRUE THEN ? ELSE "read" END WHERE "id"=?`, seq, at, at, newTitle, role != "user", false, c.id)
	return seq, err
}
func (s *service) messageView(c conversation, m message, shared bool) object {
	content := jsonObject(m.content)
	original := obj(content["original"])
	metadata := object{"conversationId": c.id, "seq": m.seq, "createdAt": m.created, "revision": m.seq}
	stored := jsonObject(m.metadata)
	if !shared {
		saved := obj(original["metadata"])
		for _, key := range []string{"revision", "executionId", "turnId", "agentId", "sourceUserMessageId", "clientId", "effort", "context", "queue"} {
			if v := saved[key]; v != nil {
				metadata[key] = v
			}
			if v := stored[key]; v != nil {
				metadata[key] = v
			}
		}
		if m.work.Valid {
			work := jsonObject(m.work)
			if _, resolved := work["dropped"]; resolved {
				context := object{}
				for _, key := range []string{"route", "items", "dropped", "filter", "selection"} {
					if v, ok := work[key]; ok {
						context[key] = v
					}
				}
				metadata["context"] = context
			}
		}
		if c.mode == "runner" && m.run.Valid {
			metadata["executionId"], metadata["turnId"] = m.run.String, m.run.String
		}
		if stored["withdrawn"] == true || stored["delivery"] == "withdrawn" {
			metadata["queue"] = "withdrawn"
		} else if stored["unanswered"] == true {
			metadata["queue"] = "unanswered"
		} else if stored["queued"] == true && stored["pickedUp"] != true {
			metadata["queue"] = "queued"
		}
	}
	var parts []any
	switch list := original["parts"].(type) {
	case []any:
		parts = list
		if c.mode == "online" && stored["toolProjection"] != "public" {
			parts = s.projectLegacyTools(parts)
		}
	default:
		if t := text(content["content"]); t != "" {
			parts = []any{object{"type": "text", "text": t}}
		}
	}
	if notice := obj(stored["notice"]); notice != nil && !shared {
		parts = []any{object{"type": "data-business", "id": "record:" + m.id, "data": object{"kind": notice["code"], "id": m.id, "payload": notice}}}
	}
	var sourceRecords []object
	if !shared && c.mode == "runner" {
		for index := range parts {
			sourceRecords = append(sourceRecords, object{"recordId": m.id, "seq": m.seq, "partId": "record:" + m.id + ":" + strconv.Itoa(index), "partIndex": index, "createdAt": m.created})
		}
	}
	var files []object
	_ = json.Unmarshal([]byte(m.files.String), &files)
	for _, file := range files {
		if !attachmentID.MatchString(text(file["id"])) {
			continue
		}
		view := s.attachmentView(file)
		parts = append(parts, object{"type": "file", "url": view["contentUrl"], "mediaType": view["mimeType"], "filename": view["filename"]})
		if !shared && c.mode == "runner" {
			sourceRecords = append(sourceRecords, object{"recordId": m.id, "seq": m.seq, "partId": "file:" + text(file["id"]), "partIndex": len(parts) - 1, "createdAt": m.created})
		}
	}
	if len(sourceRecords) > 0 {
		metadata["sourceRecords"] = sourceRecords
	}
	if shared {
		public := make([]any, 0, len(parts))
		for _, part := range parts {
			p := obj(part)
			typ := text(p["type"])
			if typ == "text" || typ == "reasoning" || typ == "file" || typ == "step-start" {
				public = append(public, part)
			}
		}
		parts = public
	}
	if parts == nil {
		parts = []any{}
	}
	return object{"id": m.id, "role": m.role, "metadata": metadata, "parts": parts}
}
func (s *service) messages(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := queryID(r)
	c, share, err := accessible(ctx, s.h.DB, id, a.id)
	if err != nil {
		return err
	}
	if share == nil && c.mode == "runner" {
		if err := s.syncConversation(ctx, id); err != nil {
			return err
		}
		c, err = owned(ctx, s.h.DB, id, a.id)
		if err != nil {
			return err
		}
	}
	q := r.URL.Query()
	limit, err := pageSize(r, 50, 200)
	if err != nil {
		return err
	}
	last := c.lastSeq
	if share != nil {
		last = share.cutoff
	}
	where := []string{`"conversation_id"=?`, `"seq"<=?`}
	args := []any{id, last}
	order := "DESC"
	after := q.Get("after")
	token := q.Get("pageToken")
	wanted := q.Get("ids")
	var requested []string
	if token != "" {
		data, e := base64.RawURLEncoding.DecodeString(token)
		var in struct {
			Before int `json:"before"`
		}
		if e != nil || json.Unmarshal(data, &in) != nil || in.Before < 1 {
			return invalid("pageToken is not one this API gave.")
		}
		where = append(where, `"seq"<?`)
		args = append(args, in.Before)
	} else if after != "" {
		n, e := strconv.Atoi(after)
		if e != nil || n < 0 {
			return invalid("Invalid after.")
		}
		where = append(where, `"seq">?`)
		args = append(args, n)
		order = "ASC"
	}
	if wanted != "" {
		ids := strings.Split(wanted, ",")
		requested = ids
		if len(ids) > 100 {
			return invalid("Select at most 100 valid message IDs.")
		}
		clauses := []string{}
		for _, key := range ids {
			if key == "" || !length(key, 100) {
				return invalid("Select at most 100 valid message IDs.")
			}
			if c.mode == "runner" && strings.HasPrefix(key, "runner:") {
				run, _, _ := strings.Cut(strings.TrimPrefix(key, "runner:"), ":")
				clauses = append(clauses, `"run_id"=?`)
				args = append(args, run)
			} else if c.mode == "runner" {
				clauses = append(clauses, `("id"=? OR ("role"='user' AND `+runnerClientID(s.h.DB)+"=?))")
				args = append(args, key, key)
			} else {
				clauses = append(clauses, `"id"=?`)
				args = append(args, key)
			}
		}
		where = append(where, "("+strings.Join(clauses, " OR ")+")")
		order = "ASC"
		if share == nil && c.mode == "runner" {
			limit = 2000
		} else {
			limit = len(ids)
		}
	}
	args = append(args, limit+1)
	rows, err := s.h.DB.QueryContext(ctx, "SELECT "+messageColumns+` FROM "ag_conversation_messages" WHERE `+strings.Join(where, " AND ")+` ORDER BY "seq" `+order+pageLimit(s.h.DB, "?"), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var records []message
	var first, lastSeen int
	more := false
	for rows.Next() {
		m, err := readMessage(rows)
		if err != nil {
			return err
		}
		if len(records) == limit {
			more = true
			break
		}
		if len(records) == 0 {
			first = m.seq
		}
		lastSeen = m.seq
		records = append(records, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	meta := object{"lastSeq": last}
	if order == "DESC" {
		slices.Reverse(records)
		if more {
			meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString([]byte(encode(object{"before": lastSeen})))
		}
	} else if after != "" && more {
		meta["nextAfter"] = lastSeen
	} else if after == "" && more {
		meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString([]byte(encode(object{"before": first})))
	}
	result := make([]object, 0, len(records))
	byRun := map[string]object{}
	for _, m := range records {
		if len(requested) > 0 && c.mode == "runner" && m.role != "assistant" && !slices.Contains(requested, m.id) {
			if m.role != "user" || !slices.Contains(requested, text(jsonObject(m.metadata)["clientId"])) {
				continue
			}
		}
		current := s.messageView(c, m, share != nil)
		if c.mode != "runner" || !m.run.Valid || m.role != "assistant" {
			result = append(result, current)
			continue
		}
		runnerID := "runner:" + m.run.String
		if input := text(jsonObject(m.metadata)["turnInput"]); input != "" {
			runnerID += ":" + input
		}
		if len(requested) > 0 && !slices.Contains(requested, runnerID) && !slices.Contains(requested, m.id) {
			continue
		}
		group := byRun[runnerID]
		if group == nil {
			current["id"] = runnerID
			byRun[runnerID] = current
			result = append(result, current)
			continue
		}
		parts := group["parts"].([]any)
		offset := len(parts)
		group["parts"] = append(parts, current["parts"].([]any)...)
		meta := obj(group["metadata"])
		meta["revision"] = m.seq
		if refs, ok := obj(current["metadata"])["sourceRecords"].([]object); ok {
			prior, _ := meta["sourceRecords"].([]object)
			for _, ref := range refs {
				ref["partIndex"] = ref["partIndex"].(int) + offset
				prior = append(prior, ref)
			}
			meta["sourceRecords"] = prior
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	return response(w, 200, result, meta)
}
func (s *service) failure(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := queryID(r)
	if _, err := owned(ctx, s.h.DB, id, a.id); err != nil {
		return err
	}
	m, err := findMessage(ctx, s.h.DB, id, r.PathValue("messageId"))
	if err != nil {
		return err
	}
	c := jsonObject(m.content)
	failure := obj(jsonObject(m.metadata)["modelFailureDetails"])
	if failure == nil {
		failure = obj(obj(obj(c["original"])["metadata"])["modelFailure"])
	}
	if failure == nil {
		failure = obj(c["modelFailure"])
	}
	if failure == nil {
		return missing("Model failure")
	}
	return response(w, 200, failure)
}
