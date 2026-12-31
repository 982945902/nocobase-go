package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/mailtransport"
)

const localDraftFolder = "__nocobase_local_drafts__"

var localPartPattern = regexp.MustCompile("^[a-z0-9!#$%&'*+/=?^_`{|}~\\-]+(?:\\.[a-z0-9!#$%&'*+/=?^_`{|}~\\-]+)*$")
var domainLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func normalizeParticipant(value string) (address, domain string) {
	value = strings.ToLower(strings.TrimSpace(value))
	local, tail, ok := strings.Cut(value, "@")
	if !ok || len(value) > 320 || len(local) > 64 || !localPartPattern.MatchString(local) || !validDomain(tail) {
		return "", ""
	}
	return value, tail
}
func validDomain(domain string) bool {
	if len(domain) > 253 || !strings.Contains(domain, ".") {
		return false
	}
	for _, label := range strings.Split(domain, ".") {
		if len(label) > 63 || !domainLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}
func writeParticipants(ctx context.Context, c sqlWriter, message, account string, sender, recipients any) error {
	if _, err := c.ExecContext(ctx, `DELETE FROM mail_message_participants WHERE message_id=?`, message); err != nil {
		return err
	}
	from := jsonValue(sender, nil)
	to := object(jsonValue(recipients, nil))
	seen := map[string]bool{}
	add := func(role string, candidate any) error {
		addr, domain := normalizeParticipant(text(object(candidate)["address"]))
		key := role + ":" + addr
		if addr == "" || seen[key] {
			return nil
		}
		seen[key] = true
		_, err := c.ExecContext(ctx, `INSERT INTO mail_message_participants (message_id,account_id,role,address,domain) VALUES (?,?,?,?,?)`, message, account, role, addr, domain)
		return err
	}
	if err := add("from", from); err != nil {
		return err
	}
	for _, role := range []string{"to", "cc"} {
		list, _ := to[role].([]any)
		for _, p := range list {
			if err := add(role, p); err != nil {
				return err
			}
		}
	}
	return nil
}

type pageCursor struct {
	Stamp string `json:"sortAt"`
	ID    string `json:"id"`
}

func cursorToken(stamp, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(encode(pageCursor{stamp, id})))
}
func decodeCursor(token string) (pageCursor, error) {
	var cursor pageCursor
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err == nil {
		err = json.Unmarshal(raw, &cursor)
	}
	_, timeErr := time.Parse(time.RFC3339Nano, cursor.Stamp)
	if err != nil || timeErr != nil || !isID(cursor.ID) {
		return pageCursor{}, invalid("pageToken", "Mail page cursor is invalid.")
	}
	return cursor, nil
}

func (s *service) messageFilters(r request) (string, []any, error) {
	query := r.URL.Query()
	where := `a.status='active'`
	args := []any{}
	if !r.managed {
		where += ` AND a.user_id=?`
		args = append(args, r.actor)
	} else if owner := query.Get("userId"); owner != "" {
		where += ` AND a.user_id=?`
		args = append(args, owner)
	}
	account := firstNonblank(r.PathValue("accountId"), query.Get("accountId"))
	if account != "" {
		if !isID(account) {
			where += ` AND 1=0`
		} else {
			where += ` AND m.account_id=?`
			args = append(args, account)
		}
		if r.PathValue("accountId") != "" {
			if _, err := s.account(r, account, true); err != nil {
				return "", nil, err
			}
		}
	}
	folder := query.Get("folderId")
	drafts := false
	switch {
	case folder == localDraftFolder:
		where += ` AND m.draft=TRUE AND m.provider_message_id LIKE 'local-draft:%'`
		drafts = true
	case strings.HasPrefix(folder, "__nocobase_default_") && strings.HasSuffix(folder, "__"):
		kind := strings.TrimSuffix(strings.TrimPrefix(folder, "__nocobase_default_"), "__")
		drafts = kind == "drafts"
		where += ` AND (EXISTS (SELECT 1 FROM mail_message_folders mf JOIN mail_folders f ON f.account_id=m.account_id AND f.provider_folder_id=mf.provider_folder_id WHERE mf.message_id=m.id AND f.type=?)`
		args = append(args, kind)
		if drafts {
			where += ` OR (m.draft=TRUE AND m.provider_message_id LIKE 'local-draft:%')`
		}
		where += `)`
	case folder != "":
		where += ` AND (EXISTS (SELECT 1 FROM mail_message_folders mf WHERE mf.message_id=m.id AND mf.provider_folder_id=?) OR (m.draft=TRUE AND m.provider_message_id LIKE 'local-draft:%' AND EXISTS (SELECT 1 FROM mail_folders f WHERE f.account_id=m.account_id AND f.provider_folder_id=? AND f.type='drafts'))) `
		args = append(args, folder, folder)
		drafts = true
	}
	if !drafts || r.managed {
		where += ` AND m.draft=FALSE`
	} else {
		where += ` AND (m.draft=FALSE OR m.provider_message_id LIKE 'local-draft:%' OR NOT EXISTS (SELECT 1 FROM mail_messages local WHERE local.account_id=m.account_id AND local.provider_draft_message_id=m.provider_message_id AND local.provider_message_id LIKE 'local-draft:%'))`
	}
	if label := query.Get("labelId"); label != "" && !r.managed {
		if !isID(label) {
			where += ` AND 1=0`
		} else {
			where += ` AND EXISTS (SELECT 1 FROM mail_message_labels ml JOIN mail_labels l ON l.id=ml.label_id WHERE ml.message_id=m.id AND l.owner_id=? AND l.id=?)`
			args = append(args, r.actor, label)
		}
	}
	if conversation := firstNonblank(r.PathValue("conversationId"), query.Get("conversationId")); conversation != "" {
		where += ` AND m.provider_conversation_id=?`
		args = append(args, conversation)
	}
	for _, pair := range [][2]string{{"unread", "read"}, {"starred", "starred"}} {
		v, err := r.flag(pair[0])
		if err != nil {
			return "", nil, err
		}
		if v != nil {
			b := *v
			if pair[0] == "unread" {
				b = !b
			}
			where += ` AND m."` + pair[1] + `"=?`
			args = append(args, b)
		}
	}
	if search := query.Get("q"); search != "" {
		where += ` AND (LOWER(m.subject) LIKE ? OR LOWER(m.preview) LIKE ? OR LOWER(m.sender_search) LIKE ? OR LOWER(m.recipients_search) LIKE ?)`
		v := "%" + strings.ToLower(search) + "%"
		args = append(args, v, v, v, v)
	}
	if query.Has("participant") {
		input := strings.ToLower(strings.TrimSpace(query.Get("participant")))
		column := "address"
		if strings.HasPrefix(input, "@") {
			column = "domain"
			input = strings.TrimPrefix(input, "@")
			if !validDomain(input) {
				return "", nil, invalid("participant", "Mail participant must be a full email address or @domain.")
			}
		} else if key, _ := normalizeParticipant(input); key == "" {
			return "", nil, invalid("participant", "Mail participant must be a full email address or @domain.")
		}
		where += ` AND EXISTS (SELECT 1 FROM mail_message_participants p WHERE p.message_id=m.id AND p.account_id=m.account_id AND p.` + column + `=?)`
		args = append(args, input)
	}
	return where, args, nil
}

func (s *service) listMessages(r request) error {
	if strings.HasSuffix(r.URL.Path, "/countUnread") {
		var count int
		err := s.sql.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mail_messages m JOIN mail_accounts a ON a.id=m.account_id WHERE a.user_id=? AND a.status NOT IN ('suspended','removing') AND m."read"=FALSE`, r.actor).Scan(&count)
		if err != nil {
			return err
		}
		return r.data(200, count)
	}
	where, args, err := s.messageFilters(r)
	if err != nil {
		return err
	}
	from := ` FROM mail_messages m JOIN mail_accounts a ON a.id=m.account_id WHERE ` + where
	if strings.HasSuffix(r.URL.Path, "/count") {
		var n int
		if err := s.sql.QueryRowContext(r.Context(), `SELECT COUNT(*)`+from, args...).Scan(&n); err != nil {
			return err
		}
		return r.data(200, n)
	}
	if strings.HasSuffix(r.URL.Path, "/conversations") {
		return s.listConversations(r, from, args)
	}
	size, err := r.integer("pageSize", 20, 1, 100)
	if err != nil {
		return err
	}
	token := r.URL.Query().Get("pageToken")
	meta := obj{}
	if token == "" || r.managed {
		var total int
		if err := s.sql.QueryRowContext(r.Context(), `SELECT COUNT(*)`+from, args...).Scan(&total); err != nil {
			return err
		}
		meta["total"] = total
	}
	if token != "" && !r.managed {
		cursor, err := decodeCursor(token)
		if err != nil {
			return err
		}
		from += ` AND (m.sort_at<? OR (m.sort_at=? AND m.id<?))`
		args = append(args, optionalTime(cursor.Stamp), optionalTime(cursor.Stamp), cursor.ID)
	}
	sqlQuery := `SELECT m.*` + from + ` ORDER BY m.sort_at DESC,m.id DESC LIMIT ?`
	args = append(args, size+1)
	if r.managed {
		page, err := r.integer("page", 1, 1, 1_000_000)
		if err != nil {
			return err
		}
		meta["page"], meta["pageSize"] = page, size
		sqlQuery += ` OFFSET ?`
		args = append(args, (page-1)*size)
	}
	rows, err := readRows(r.Context(), s.sql, sqlQuery, args...)
	if err != nil {
		return err
	}
	if len(rows) > size {
		rows = rows[:size]
		if !r.managed {
			last := rows[len(rows)-1]
			meta["nextPageToken"] = cursorToken(text(last["sort_at"]), text(last["id"]))
		}
	}
	views, err := s.messageViews(r, rows, r.PathValue("conversationId") != "")
	if err != nil {
		return err
	}
	return r.page(views, meta)
}

func (s *service) listConversations(r request, from string, args []any) error {
	size, err := r.integer("pageSize", 20, 1, 100)
	if err != nil {
		return err
	}
	token := r.URL.Query().Get("pageToken")
	meta := obj{}
	group := `CASE WHEN m.draft=TRUE OR m.provider_conversation_id IS NULL OR m.provider_conversation_id='' THEN ` + s.textID("m.id") + ` ELSE m.provider_conversation_id END`
	cte := `WITH ranked AS (SELECT m.id,m.sort_at,m.account_id,` + group + ` AS group_id, ROW_NUMBER() OVER (PARTITION BY m.account_id,` + group + ` ORDER BY m.sort_at DESC,m.id DESC) AS thread_rank` + from + `) `
	context := r.Context()
	if token == "" {
		var n int
		if err := s.sql.QueryRowContext(context, cte+`SELECT count(*) FROM ranked WHERE thread_rank=1`, args...).Scan(&n); err != nil {
			return err
		}
		meta["total"] = n
	}
	headsQuery := cte + `SELECT id,sort_at,account_id,group_id FROM ranked WHERE thread_rank=1`
	headArgs := slices.Clone(args)
	if token != "" {
		cur, err := decodeCursor(token)
		if err != nil {
			return err
		}
		headsQuery += ` AND (sort_at<? OR (sort_at=? AND id<?))`
		headArgs = append(headArgs, optionalTime(cur.Stamp), optionalTime(cur.Stamp), cur.ID)
	}
	heads, err := readRows(context, s.sql, headsQuery+` ORDER BY sort_at DESC,id DESC LIMIT ?`, append(headArgs, size+1)...)
	if err != nil {
		return err
	}
	if len(heads) > size {
		heads = heads[:size]
		last := heads[len(heads)-1]
		meta["nextPageToken"] = cursorToken(text(last["sort_at"]), text(last["id"]))
	}
	result := make([]obj, 0, len(heads))
	for _, head := range heads {
		q := `SELECT m.*` + from + ` AND m.account_id=? AND ` + group + `=? ORDER BY m.sort_at DESC,m.id DESC`
		// Participant filters select whole threads rather than dropping other replies.
		threadArgs := append(slices.Clone(args), head["account_id"], head["group_id"])
		if r.URL.Query().Has("participant") {
			participantCondition := strings.LastIndex(from, ` AND EXISTS (SELECT 1 FROM mail_message_participants`)
			if participantCondition >= 0 {
				q = `SELECT m.*` + from[:participantCondition] + ` AND m.account_id=? AND ` + group + `=? ORDER BY m.sort_at DESC,m.id DESC`
				threadArgs = append(slices.Clone(args[:len(args)-1]), head["account_id"], head["group_id"])
			}
		}
		rows, err := readRows(context, s.sql, q, threadArgs...)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			continue
		}
		views, err := s.messageViews(r, rows, false)
		if err != nil {
			return err
		}
		var leading obj
		for _, view := range views {
			if view["id"] == head["id"] {
				leading = view
				break
			}
		}
		if leading == nil {
			leading = views[0]
		}
		summary := obj{}
		for k, v := range leading {
			summary[k] = v
		}
		labels := []string{}
		summary["read"], summary["starred"], summary["hasAttachments"], summary["todo"] = true, false, false, false
		for _, view := range views {
			summary["read"] = boolean(summary["read"]) && boolean(view["read"])
			for _, flag := range []string{"starred", "hasAttachments", "todo"} {
				summary[flag] = boolean(summary[flag]) || boolean(view[flag])
			}
			for _, label := range view["labelIds"].([]string) {
				if !slices.Contains(labels, label) {
					labels = append(labels, label)
				}
			}
		}
		count := len(views)
		summary["labelIds"], summary["subjectCount"] = labels, count
		kind := "conversation"
		if head["id"] == head["group_id"] {
			kind = "message"
		}
		key := text(head["account_id"]) + ":" + kind + ":" + text(head["group_id"])
		result = append(result, obj{"key": key, "message": summary, "messages": views, "subjectCount": count})
	}
	return r.page(result, meta)
}

func (s *service) messageViews(r request, rows []obj, detail bool) ([]obj, error) {
	result := make([]obj, len(rows))
	if len(rows) == 0 {
		return result, nil
	}
	byID := map[string]obj{}
	ids := make([]any, 0, len(rows))
	for i, row := range rows {
		ids = append(ids, row["id"])
		v := messageView(row, detail)
		byID[text(row["id"])] = v
		result[i] = v
	}
	for start := 0; start < len(ids); start += 200 {
		chunk := ids[start:min(start+200, len(ids))]
		folders, err := readRows(r.Context(), s.sql, `SELECT message_id,provider_folder_id FROM mail_message_folders WHERE message_id IN (`+placeholders(len(chunk))+`) ORDER BY provider_folder_id`, chunk...)
		if err != nil {
			return nil, err
		}
		for _, f := range folders {
			v := byID[text(f["message_id"])]
			v["folderIds"] = append(v["folderIds"].([]string), text(f["provider_folder_id"]))
		}
		if !r.managed {
			args := append(slices.Clone(chunk), r.actor)
			labels, err := readRows(r.Context(), s.sql, `SELECT ml.message_id,ml.label_id FROM mail_message_labels ml JOIN mail_labels l ON l.id=ml.label_id WHERE ml.message_id IN (`+placeholders(len(chunk))+`) AND l.owner_id=? ORDER BY ml.label_id`, args...)
			if err != nil {
				return nil, err
			}
			for _, l := range labels {
				v := byID[text(l["message_id"])]
				v["labelIds"] = append(v["labelIds"].([]string), text(l["label_id"]))
			}
		}
	}
	for i, row := range rows {
		v := result[i]
		if r.managed {
			delete(v, "note")
			v["todo"] = false
			delete(v, "draftConflict")
		}
		if id := text(row["scheduled_submission_id"]); id != "" && isID(id) && !r.managed {
			sub, err := readOne(r.Context(), s.sql, `SELECT * FROM mail_submissions WHERE id=? AND account_id=?`, id, row["account_id"])
			if err != nil {
				return nil, err
			}
			if sub != nil {
				v["scheduledSend"] = submissionView(sub)
			}
		}
		if boolean(row["draft"]) && !r.managed {
			state, err := readOne(r.Context(), s.sql, `SELECT revision FROM mail_draft_states WHERE account_id=? AND provider_message_id=?`, row["account_id"], row["provider_message_id"])
			if err != nil {
				return nil, err
			}
			if state != nil {
				v["draftRevision"] = state["revision"]
			}
		}
	}
	return result, nil
}

func messageView(row obj, detail bool) obj {
	v := fields(row, "id", "account_id", "provider_message_id", "provider_draft_id", "provider_draft_message_id", "internet_message_id", "subject", "preview", "received_at", "sent_at", "content_status", "content_error", "size", "note")
	if row["provider_conversation_id"] != nil {
		v["conversationId"] = row["provider_conversation_id"]
	}
	for _, name := range []string{"read", "starred", "draft", "todo"} {
		v[name] = boolean(row[name])
	}
	v["folderIds"], v["labelIds"] = []string{}, []string{}
	if raw := jsonValue(row["sender"], nil); raw != nil {
		v["from"] = raw
	}
	recipients := object(jsonValue(row["recipients"], nil))
	for _, role := range []string{"to", "cc", "bcc"} {
		list := recipients[role]
		if list == nil {
			list = []any{}
		}
		v[role] = list
	}
	attachments, _ := jsonValue(row["attachments"], nil).([]any)
	visible := false
	transformed := make([]obj, 0)
	for _, raw := range attachments {
		a := object(raw)
		if a == nil {
			continue
		}
		if !boolean(a["inline"]) {
			visible = true
		}
		if detail {
			a["id"] = text(row["id"]) + ":" + text(a["providerAttachmentId"])
			a["messageId"] = row["id"]
			transformed = append(transformed, a)
		}
	}
	v["hasAttachments"] = visible
	if conflict := jsonValue(row["draft_conflict"], nil); conflict != nil {
		v["draftConflict"] = conflict
	}
	if detail {
		for k, value := range fields(row, "updated_at", "in_reply_to", "text", "html", "remote_draft_fingerprint") {
			v[k] = value
		}
		v["replyTo"] = jsonValue(row["reply_to"], []any{})
		v["references"] = jsonValue(row["references"], []any{})
		v["attachments"] = transformed
		if source := jsonValue(row["draft_source"], nil); source != nil {
			v["draftSource"] = source
		}
	}
	return v
}

func (s *service) lookupMessage(r request, accountID, messageID string) (account, msg obj, err error) {
	account, err = s.account(r, accountID, true)
	if err != nil {
		return
	}
	if !isID(messageID) {
		return account, nil, missing("message")
	}
	q := `SELECT * FROM mail_messages WHERE account_id=? AND id=?`
	if r.managed {
		q += ` AND draft=FALSE`
	}
	msg, err = readOne(r.Context(), s.sql, q, accountID, messageID)
	if err == nil && msg == nil {
		err = missing("message")
	}
	return
}
func (s *service) sendMessageView(r request, row obj) error {
	views, err := s.messageViews(r, []obj{row}, true)
	if err != nil {
		return err
	}
	return r.data(200, views[0])
}
func (s *service) getMessage(r request) error {
	_, row, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	return s.sendMessageView(r, row)
}

type messagePatch struct {
	Read    *bool           `json:"read"`
	Starred *bool           `json:"starred"`
	Todo    *bool           `json:"todo"`
	Note    json.RawMessage `json:"note"`
}

func (s *service) updateMessage(r request) error {
	account, row, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	var in messagePatch
	if err := r.body(&in); err != nil {
		return err
	}
	row, err = s.patchMessage(r.Context(), account, row, in)
	if err != nil {
		return err
	}
	s.changed(r.Context(), text(account["user_id"]))
	return s.sendMessageView(r, row)
}
func (s *service) patchMessage(ctx context.Context, account, row obj, in messagePatch) (obj, error) {
	sets := []string{"updated_at=?"}
	args := []any{now()}
	if len(in.Note) > 0 {
		var note *string
		if json.Unmarshal(in.Note, &note) != nil || note != nil && len(*note) > 5000 {
			return nil, invalid("note", "Invalid mail note.")
		}
		sets = append(sets, "note=?")
		var value any
		if note != nil {
			value = *note
		}
		args = append(args, value)
	}
	if in.Todo != nil {
		sets = append(sets, "todo=?")
		args = append(args, *in.Todo)
	}
	if in.Read != nil || in.Starred != nil {
		providerID, err := s.remoteID(ctx, account, row, "")
		if err != nil {
			return nil, err
		}
		if providerID != "" {
			client, err := s.accountTransport(ctx, account)
			if err != nil {
				return nil, err
			}
			a := transportAccount(account)
			if in.Read != nil && *in.Read != boolean(row["read"]) {
				if err := client.SetRead(ctx, a, providerID, *in.Read); err != nil {
					return nil, providerError(err)
				}
			}
			if in.Starred != nil && *in.Starred != boolean(row["starred"]) {
				if err := client.SetStarred(ctx, a, providerID, *in.Starred); err != nil {
					return nil, providerError(err)
				}
			}
		}
		if in.Read != nil {
			sets = append(sets, `"read"=?`)
			args = append(args, *in.Read)
		}
		if in.Starred != nil {
			sets = append(sets, "starred=?")
			args = append(args, *in.Starred)
		}
	}
	args = append(args, row["account_id"], row["id"])
	if _, err := s.sql.ExecContext(ctx, `UPDATE mail_messages SET `+strings.Join(sets, ",")+` WHERE account_id=? AND id=?`, args...); err != nil {
		return nil, err
	}
	next, err := readOne(ctx, s.sql, `SELECT * FROM mail_messages WHERE account_id=? AND id=?`, row["account_id"], row["id"])
	if err != nil {
		return nil, err
	}
	if next == nil {
		return nil, missing("message")
	}
	return next, nil
}

func (s *service) modifyLabels(r request) error {
	_, msg, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	var in struct {
		Add    []string `json:"addLabelIds"`
		Remove []string `json:"removeLabelIds"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	if len(in.Add)+len(in.Remove) > 200 {
		return invalid("addLabelIds", "Too many mail labels.")
	}
	err = s.atomic(r.Context(), func(tx sqlWriter) error {
		for _, id := range in.Add {
			if !isID(id) {
				return invalid("addLabelIds", "A mail label was not found.")
			}
			row, err := readOne(r.Context(), tx, `SELECT id FROM mail_labels WHERE owner_id=? AND id=?`, r.actor, id)
			if err != nil {
				return err
			}
			if row == nil {
				return invalid("addLabelIds", "A mail label was not found.")
			}
			if _, err := tx.ExecContext(r.Context(), upsertSQL(s.mysql, `INSERT INTO mail_message_labels (message_id,label_id) VALUES (?,?) ON CONFLICT DO NOTHING`), msg["id"], id); err != nil {
				return err
			}
		}
		for _, id := range in.Remove {
			if !isID(id) {
				continue
			}
			if _, err := tx.ExecContext(r.Context(), `DELETE FROM mail_message_labels WHERE message_id=? AND label_id IN (SELECT id FROM mail_labels WHERE owner_id=? AND id=?)`, msg["id"], r.actor, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.changed(r.Context(), r.actor)
	return s.sendMessageView(r, msg)
}

func (s *service) remoteID(ctx context.Context, account, msg obj, folder string) (string, error) {
	provider := text(msg["provider_message_id"])
	if strings.HasPrefix(provider, "local-draft:") {
		provider = text(msg["provider_draft_message_id"])
	}
	if account["provider_type"] != "imap-smtp" {
		return provider, nil
	}
	q := `SELECT provider_folder_id,uid_validity,uid FROM mail_message_imap_locations WHERE account_id=? AND message_id=? AND status='valid'`
	args := []any{account["id"], msg["id"]}
	if folder != "" {
		q += ` AND provider_folder_id=?`
		args = append(args, folder)
	}
	rows, err := readRows(ctx, s.sql, q+` ORDER BY provider_folder_id LIMIT 2`, args...)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		if strings.HasPrefix(provider, "imap:") && msg["imap_id_source"] == nil && msg["provider_draft_message_id_source"] == nil && folder == "" {
			return provider, nil
		}
		if strings.HasPrefix(text(msg["provider_message_id"]), "local-draft:") && provider == "" {
			return "", nil
		}
		return "", refusal(apierror.InvalidArgument, "MAIL_IMAP_LOCATION_UNAVAILABLE", "No current IMAP location was found for this message.")
	}
	row := rows[0]
	return "imap:" + base64.RawURLEncoding.EncodeToString([]byte(encode(obj{"folder": row["provider_folder_id"], "uidValidity": row["uid_validity"], "uid": row["uid"]}))), nil
}

func (s *service) deleteMessage(r request) error {
	account, row, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	permanent, err := r.flag("permanently")
	if err != nil {
		return err
	}
	if err := s.removeMessage(r.Context(), account, row, r.URL.Query().Get("sourceProviderFolderId"), permanent != nil && *permanent); err != nil {
		return err
	}
	return r.empty()
}
func (s *service) removeMessage(ctx context.Context, account, row obj, source string, permanent bool) error {
	remote, err := s.remoteID(ctx, account, row, source)
	if err != nil {
		return err
	}
	if remote != "" {
		client, err := s.accountTransport(ctx, account)
		if err != nil {
			return err
		}
		if err := client.Delete(ctx, transportAccount(account), remote, permanent); err != nil {
			return providerError(err)
		}
	}
	_, err = s.sql.ExecContext(ctx, `DELETE FROM mail_messages WHERE account_id=? AND id=?`, account["id"], row["id"])
	return err
}
func (s *service) moveMessage(r request) error {
	account, row, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	var in struct {
		Destination string `json:"providerFolderId"`
		Source      string `json:"sourceProviderFolderId"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	row, err = s.moveStored(r.Context(), account, row, in.Destination, in.Source)
	if err != nil {
		return err
	}
	s.changed(r.Context(), text(account["user_id"]))
	return s.sendMessageView(r, row)
}
func (s *service) moveStored(ctx context.Context, account, row obj, destination, source string) (obj, error) {
	folder, err := readOne(ctx, s.sql, `SELECT provider_folder_id FROM mail_folders WHERE account_id=? AND provider_folder_id=?`, account["id"], destination)
	if err != nil {
		return nil, err
	}
	if folder == nil {
		return nil, invalid("providerFolderId", "Select a folder of this mail account.")
	}
	remote, err := s.remoteID(ctx, account, row, source)
	if err != nil {
		return nil, err
	}
	if remote == "" {
		return nil, invalid("providerFolderId", "A local draft cannot be moved.")
	}
	client, err := s.accountTransport(ctx, account)
	if err != nil {
		return nil, err
	}
	moved, err := client.Move(ctx, transportAccount(account), remote, destination)
	if err != nil {
		return nil, providerError(err)
	}
	err = s.atomic(ctx, func(tx sqlWriter) error {
		if account["provider_type"] == "imap-smtp" {
			old, err := decodeLocator(remote)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM mail_message_imap_locations WHERE account_id=? AND message_id=? AND provider_folder_id=? AND uid_validity=? AND uid=?`, account["id"], row["id"], old.Folder, old.UIDValidity, old.UID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM mail_message_folders WHERE message_id=? AND provider_folder_id=?`, row["id"], old.Folder); err != nil {
				return err
			}
			if moved != "" {
				l, err := decodeLocator(moved)
				if err != nil {
					return err
				}
				if err := insertLocation(ctx, tx, s.mysql, text(account["id"]), text(row["id"]), l, boolean(row["read"]), boolean(row["starred"]), row["received_at"], now(), now(), true); err != nil {
					return err
				}
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM mail_message_folders WHERE message_id=?`, row["id"]); err != nil {
				return err
			}
			if moved != "" && moved != remote {
				if _, err := tx.ExecContext(ctx, `UPDATE mail_messages SET provider_message_id=?,updated_at=? WHERE id=?`, moved, now(), row["id"]); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_message_folders (account_id,message_id,provider_folder_id) VALUES (?,?,?) ON CONFLICT DO NOTHING`), account["id"], row["id"], destination)
		return err
	})
	if err != nil {
		return nil, err
	}
	return readOne(ctx, s.sql, `SELECT * FROM mail_messages WHERE id=? AND account_id=?`, row["id"], account["id"])
}
func (s *service) batchApply(r request) error {
	var in struct {
		Action string `json:"action"`
		Items  []struct {
			Account string `json:"accountId"`
			Message string `json:"messageId"`
		} `json:"items"`
		Destination string `json:"providerFolderId"`
		Permanent   bool   `json:"permanently"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	if !slices.Contains(strings.Fields("markRead markUnread star unstar archive move delete"), in.Action) {
		return invalid("action", "Invalid mail operation.")
	}
	if len(in.Items) == 0 || len(in.Items) > 200 {
		return invalid("items", "Select messages.")
	}
	result := make([]obj, 0, len(in.Items))
	succeeded := 0
	for _, item := range in.Items {
		account, row, err := s.lookupMessage(r, item.Account, item.Message)
		if err == nil {
			switch in.Action {
			case "markRead", "markUnread":
				value := in.Action == "markRead"
				_, err = s.patchMessage(r.Context(), account, row, messagePatch{Read: &value})
			case "star", "unstar":
				value := in.Action == "star"
				_, err = s.patchMessage(r.Context(), account, row, messagePatch{Starred: &value})
			case "delete":
				err = s.removeMessage(r.Context(), account, row, "", in.Permanent)
			case "move", "archive":
				dest := in.Destination
				if in.Action == "archive" {
					var f obj
					f, err = readOne(r.Context(), s.sql, `SELECT provider_folder_id FROM mail_folders WHERE account_id=? AND type='archive' ORDER BY id LIMIT 1`, account["id"])
					dest = text(f["provider_folder_id"])
				}
				if err == nil {
					_, err = s.moveStored(r.Context(), account, row, dest, "")
				}
			}
		}
		out := obj{"accountId": item.Account, "messageId": item.Message, "status": "succeeded"}
		if err != nil {
			out["status"] = "failed"
			out["error"] = publicFailure(err)
		} else {
			succeeded++
		}
		result = append(result, out)
	}
	return r.data(200, obj{"items": result, "succeeded": succeeded, "failed": len(result) - succeeded})
}
func (s *service) retryContent(r request) error {
	account, row, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	if row["content_status"] == "complete" {
		return s.sendMessageView(r, row)
	}
	remote, err := s.remoteID(r.Context(), account, row, "")
	if err != nil {
		return err
	}
	client, err := s.accountTransport(r.Context(), account)
	if err != nil {
		return err
	}
	payload, err := client.GetMessage(r.Context(), transportAccount(account), remote)
	if err != nil {
		return providerError(err)
	}
	payload.ProviderMessageID = text(row["provider_message_id"])
	if err := s.atomic(r.Context(), func(tx sqlWriter) error { return s.upsertMessage(r.Context(), tx, account, payload, text(row["id"])) }); err != nil {
		return err
	}
	return s.getMessage(r)
}
func (s *service) resolveDraftConflict(r request) error {
	account, row, err := s.lookupMessage(r, r.PathValue("accountId"), r.PathValue("messageId"))
	if err != nil {
		return err
	}
	var in struct {
		Action string `json:"action"`
	}
	if err := r.body(&in); err != nil {
		return err
	}
	if in.Action != "useRemote" && in.Action != "keepLocal" {
		return invalid("action", "Choose how to resolve this draft.")
	}
	if row["draft_conflict"] == nil {
		return invalid("messageId", "The draft has no conflict.")
	}
	if in.Action == "useRemote" {
		remote := object(object(jsonValue(row["draft_conflict"], nil))["remote"])
		raw := encode(remote)
		var msg mailtransport.Message
		if json.Unmarshal([]byte(raw), &msg) != nil || msg.ProviderMessageID == "" {
			return fmt.Errorf("invalid stored mail draft conflict")
		}
		msg.ProviderMessageID = text(row["provider_message_id"])
		msg.Draft = true
		if err := s.atomic(r.Context(), func(tx sqlWriter) error { return s.upsertMessage(r.Context(), tx, account, msg, text(row["id"])) }); err != nil {
			return err
		}
	}
	if _, err := s.sql.ExecContext(r.Context(), `UPDATE mail_messages SET draft_conflict=NULL,updated_at=? WHERE id=?`, now(), row["id"]); err != nil {
		return err
	}
	return s.getMessage(r)
}
