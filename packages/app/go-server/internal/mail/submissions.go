package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/mailtransport"
)

type composeInput struct {
	AccountID             string                  `json:"accountId"`
	IdentityID            string                  `json:"identityId"`
	SignatureID           json.RawMessage         `json:"signatureId,omitempty"`
	To                    []mailtransport.Address `json:"to,omitempty"`
	CC                    []mailtransport.Address `json:"cc,omitempty"`
	BCC                   []mailtransport.Address `json:"bcc,omitempty"`
	Recipients            []mailtransport.Address `json:"recipients,omitempty"`
	Subject               string                  `json:"subject"`
	Text                  string                  `json:"text"`
	HTML                  string                  `json:"html,omitempty"`
	AttachmentIDs         []string                `json:"attachmentIds,omitempty"`
	RetainedAttachmentIDs []string                `json:"retainedAttachmentIds,omitempty"`
	AttachmentContentIDs  map[string]string       `json:"attachmentContentIds,omitempty"`
	Reply                 string                  `json:"inReplyToMessageId,omitempty"`
	Forward               string                  `json:"forwardOfMessageId,omitempty"`
	ReplyBodyIncluded     bool                    `json:"replyBodyIncluded,omitempty"`
	ForwardBodyIncluded   bool                    `json:"forwardBodyIncluded,omitempty"`
	Key                   string                  `json:"idempotencyKey"`
	DraftID               string                  `json:"draftMessageId,omitempty"`
	SourceDraftID         string                  `json:"sourceDraftMessageId,omitempty"`
	DraftKey              string                  `json:"draftKey,omitempty"`
	DraftRevision         int                     `json:"draftRevision,omitempty"`
	ScheduledAt           string                  `json:"scheduledAt,omitempty"`
	Bulk                  bool                    `json:"bulk,omitempty"`
	BatchID               string                  `json:"batchId,omitempty"`
	DeliverySnapshot      *mailtransport.Message  `json:"-"`
}

func action(resource, name string) authorization.Check {
	return authorization.ActionAccess(resource, name)
}
func providerFailure(err *mailtransport.ProviderError) obj {
	return obj{"category": err.Category, "code": err.Code, "retryable": err.Retryable}
}

func publicFailure(err error) obj {
	var failure *mailtransport.ProviderError
	if errors.As(err, &failure) {
		return providerFailure(failure)
	}
	category, code, retry := "provider", "MAIL_PROVIDER_REQUEST_FAILED", true
	if errors.Is(err, mailtransport.ErrCredentials) {
		category, code, retry = "authentication", "MAIL_ACCOUNT_REAUTHORIZATION_REQUIRED", false
	}
	if errors.Is(err, mailtransport.ErrNotFound) {
		category, code, retry = "provider", "MAIL_MESSAGE_NOT_FOUND", false
	}
	if errors.Is(err, mailtransport.ErrUnsupported) {
		category, code, retry = "configuration", "MAIL_PROVIDER_OPERATION_UNSUPPORTED", false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		category, code = "timeout", "MAIL_PROVIDER_TIMEOUT"
	}
	var public *apierror.Error
	if errors.As(err, &public) && public.HTTPStatus() < 500 {
		category, code, retry = "configuration", "MAIL_REQUEST_FAILED", false
	}
	return obj{"category": category, "code": code, "retryable": retry}
}
func publicStoredError(raw any, managed bool) obj {
	v := object(jsonValue(raw, nil))
	if v == nil {
		return nil
	}
	out := obj{"code": firstNonblank(text(v["code"]), "MAIL_PROVIDER_REQUEST_FAILED"), "category": firstNonblank(text(v["category"]), "provider"), "retryable": boolean(v["retryable"])}
	if !managed {
		for _, k := range []string{"reasonCode", "retryAfterMs", "recipients"} {
			if v[k] != nil {
				out[k] = v[k]
			}
		}
	}
	return out
}
func submissionView(row obj) obj {
	out := fields(row, "id", "account_id", "status", "provider_message_id", "scheduled_at")
	if failure := publicStoredError(row["error"], false); failure != nil {
		out["error"] = failure
	}
	return out
}
func logSubmission(row obj, managed, canManage bool) obj {
	view := submissionView(row)
	for k, v := range fields(row, "created_at", "updated_at") {
		view[k] = v
	}
	input := object(jsonValue(row["compose_input"], nil))
	phase := text(row["status"])
	if input["bulk"] != nil {
		view["bulk"] = input["bulk"]
	}
	if input["batchId"] != nil {
		view["batchId"] = input["batchId"]
	}
	canOperate := input != nil && (!managed || canManage)
	view["canRetry"] = canOperate && phase == "failed"
	view["canCancel"] = canOperate && (phase == "pending" || phase == "failed")
	recipients := input["to"]
	if recipients == nil {
		recipients = input["recipients"]
	}
	if managed {
		delete(view, "providerMessageId")
		delete(view, "error")
		if failure := publicStoredError(row["error"], true); failure != nil {
			view["error"] = failure
		}
		to, _ := recipients.([]any)
		cc, _ := input["cc"].([]any)
		bcc, _ := input["bcc"].([]any)
		view["recipientCount"] = len(to) + len(cc) + len(bcc)
		return view
	}
	if recipients != nil {
		view["recipients"] = recipients
	}
	for _, k := range strings.Fields("subject text html cc bcc attachmentIds attachmentContentIds") {
		if input[k] != nil {
			view[k] = input[k]
		}
	}
	return view
}
func (s *service) listSubmissions(r request) error {
	bulk, err := r.flag("bulkOnly")
	if err != nil {
		return err
	}
	group, err := r.flag("groupByBatch")
	if err != nil {
		return err
	}
	if !r.managed && group != nil && *group {
		return s.listSubmissionBatches(r, bulk != nil && *bulk)
	}
	rows, meta, err := s.listJobRows(r, "mail_submissions", func(where string, args []any) (string, []any, error) {
		if !r.managed {
			where += ` AND j.requested_by=?`
			args = append(args, r.actor)
			if bulk != nil && *bulk {
				where += ` AND ` + s.composeJSON("bulk") + `='true'`
			}
		}
		return where, args, nil
	})
	if err != nil {
		return err
	}
	manage := r.managed && r.acl.Can(r.Context(), action(admin, "manage"))
	for i, row := range rows {
		rows[i] = logSubmission(row, r.managed, manage)
	}
	return r.page(rows, meta)
}
func (s *service) composeJSON(field string) string {
	if s.oracle {
		return `JSON_VALUE(j.compose_input,'$.` + field + `' RETURNING VARCHAR2(255))`
	}
	if s.mysql {
		return `NULLIF(JSON_UNQUOTE(JSON_EXTRACT(j.compose_input,'$.` + field + `')),'null')`
	}
	if s.postgres {
		return `(j.compose_input->>'` + field + `')`
	}
	if field == "bulk" {
		return `CASE WHEN json_extract(j.compose_input,'$.bulk')=1 THEN 'true' ELSE 'false' END`
	}
	return `json_extract(j.compose_input,'$.` + field + `')`
}
func (s *service) listSubmissionBatches(r request, bulkOnly bool) error {
	page, err := r.integer("page", 1, 1, 1_000_000)
	if err != nil {
		return err
	}
	size, err := r.integer("pageSize", 20, 1, 100)
	if err != nil {
		return err
	}
	group := `COALESCE(` + s.composeJSON("batchId") + `,` + s.textID("j.id") + `)`
	from := ` FROM mail_submissions j JOIN mail_accounts a ON a.id=j.account_id WHERE j.requested_by=? AND a.user_id=?`
	args := []any{r.actor, r.actor}
	if bulkOnly {
		from += ` AND ` + s.composeJSON("bulk") + `='true'`
	}
	var total int
	if err := s.sql.QueryRowContext(r.Context(), `SELECT count(DISTINCT `+group+`)`+from, args...).Scan(&total); err != nil {
		return err
	}
	groups, err := readRows(r.Context(), s.sql, `SELECT `+group+` AS batch_key,MAX(j.created_at) AS created_at`+from+` GROUP BY `+group+` ORDER BY created_at DESC,batch_key DESC LIMIT ? OFFSET ?`, append(slices.Clone(args), size, (page-1)*size)...)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return r.page([]obj{}, obj{"page": page, "pageSize": size, "total": total})
	}
	keys := make([]any, 0, len(groups))
	for _, g := range groups {
		keys = append(keys, g["batch_key"])
	}
	rows, err := readRows(r.Context(), s.sql, `SELECT j.*`+from+` AND `+group+` IN (`+placeholders(len(groups))+`) ORDER BY j.created_at DESC,j.id DESC`, append(args, keys...)...)
	if err != nil {
		return err
	}
	for i, row := range rows {
		rows[i] = logSubmission(row, false, false)
	}
	return r.page(rows, obj{"page": page, "pageSize": size, "total": total})
}

func (s *service) readCompose(r request, draft bool) (composeInput, obj, obj, error) {
	var in composeInput
	if err := r.body(&in); err != nil {
		return in, nil, nil, err
	}
	if !isID(in.AccountID) {
		return in, nil, nil, composeMissing("account", "accountId")
	}
	if !isID(in.IdentityID) {
		return in, nil, nil, composeMissing("identity", "identityId")
	}
	account, err := s.account(r, in.AccountID, true)
	if err != nil {
		var e *apierror.Error
		if errors.As(err, &e) && e.HTTPStatus() == 404 {
			err = composeMissing("account", "accountId")
		}
		return in, nil, nil, err
	}
	identity, err := readOne(r.Context(), s.sql, `SELECT * FROM mail_identities WHERE id=? AND account_id=? AND can_send=TRUE`, in.IdentityID, in.AccountID)
	if err != nil {
		return in, nil, nil, err
	}
	if identity == nil {
		return in, nil, nil, composeMissing("identity", "identityId")
	}
	in.Key = strings.TrimSpace(in.Key)
	if in.Key == "" || len(in.Key) > 255 {
		return in, nil, nil, invalid("idempotencyKey", "Enter an idempotency key.")
	}
	if len(in.Subject) > 8000 || len(in.Text) > 2<<20 || len(in.HTML) > 2<<20 || len(in.DraftKey) > 255 || in.DraftRevision < 0 {
		return in, nil, nil, invalid("subject", "Mail composition exceeds supported limits.")
	}
	if draft && in.ScheduledAt != "" {
		return in, nil, nil, invalid("scheduledAt", "A draft cannot be scheduled.")
	}
	if !draft && strings.TrimSpace(in.Text) == "" && strings.TrimSpace(in.HTML) == "" {
		return in, nil, nil, invalid("text", "Mail body must contain text or HTML.")
	}
	if in.Reply != "" && in.Forward != "" {
		return in, nil, nil, invalid("forwardOfMessageId", "A message cannot be both a reply and a forward.")
	}
	if len(in.AttachmentIDs)+len(in.RetainedAttachmentIDs) > 100 {
		return in, nil, nil, invalid("attachmentIds", "Too many mail attachments.")
	}
	for _, field := range []struct {
		key  string
		list []mailtransport.Address
	}{{"to", in.To}, {"cc", in.CC}, {"bcc", in.BCC}, {"recipients", in.Recipients}} {
		if len(field.list) > 200 {
			return in, nil, nil, invalid(field.key, "Too many mail recipients.")
		}
		for i, address := range field.list {
			parsed, e := mail.ParseAddress(address.Address)
			if e != nil || parsed.Name != "" || len(address.Address) > 320 || strings.ContainsAny(address.Name, "\r\n\x00") {
				return in, nil, nil, invalid(field.key+"."+strconv.Itoa(i)+".address", "Enter a valid recipient address.")
			}
			field.list[i].Address = parsed.Address
		}
	}
	if len(in.SignatureID) > 0 && string(in.SignatureID) != "null" {
		var id string
		if json.Unmarshal(in.SignatureID, &id) != nil || !isID(id) {
			return in, nil, nil, composeMissing("signature", "signatureId")
		}
		sig, err := readOne(r.Context(), s.sql, `SELECT id FROM mail_signatures WHERE account_id=? AND id=?`, in.AccountID, id)
		if err != nil {
			return in, nil, nil, err
		}
		if sig == nil {
			return in, nil, nil, composeMissing("signature", "signatureId")
		}
	}
	return in, account, identity, nil
}
func composeMissing(kind, field string) error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "MAIL_" + strings.ToUpper(strings.ReplaceAll(kind, " ", "_")) + "_NOT_FOUND", Domain: "mail", Message: "Mail " + kind + " was not found.", FieldViolations: []apierror.FieldViolation{{Field: field, Description: "Mail " + kind + " was not found."}}})
}
func (s *service) composeSource(ctx context.Context, c reader, in composeInput) (obj, error) {
	id, field := in.Reply, "inReplyToMessageId"
	if id == "" {
		id, field = in.Forward, "forwardOfMessageId"
	}
	if id == "" {
		return nil, nil
	}
	if !isID(id) {
		return nil, composeMissing("related message", field)
	}
	row, err := readOne(ctx, c, `SELECT * FROM mail_messages WHERE id=? AND account_id=?`, id, in.AccountID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, composeMissing("related message", field)
	}
	return row, nil
}
func (s *service) composeDraft(ctx context.Context, c reader, in composeInput) (obj, error) {
	id := firstNonblank(in.DraftID, in.SourceDraftID)
	var row obj
	var err error
	if id != "" {
		if !isID(id) {
			return nil, composeMissing("draft", "draftMessageId")
		}
		row, err = readOne(ctx, c, `SELECT * FROM mail_messages WHERE id=? AND account_id=? AND draft=TRUE`, id, in.AccountID)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, composeMissing("draft", "draftMessageId")
		}
		return row, nil
	}
	if in.DraftKey != "" {
		return readOne(ctx, c, `SELECT * FROM mail_messages WHERE account_id=? AND provider_message_id=? AND draft=TRUE`, in.AccountID, "local-draft:"+in.DraftKey)
	}
	return nil, nil
}
func (s *service) draftAttachments(ctx context.Context, c reader, in composeInput, old obj) ([]mailtransport.Attachment, error) {
	result := make([]mailtransport.Attachment, 0, len(in.AttachmentIDs)+len(in.RetainedAttachmentIDs))
	size := 0
	seen := map[string]bool{}
	if old != nil {
		for _, a := range messageView(old, true)["attachments"].([]obj) {
			if in.RetainedAttachmentIDs != nil && !slices.Contains(in.RetainedAttachmentIDs, text(a["id"])) {
				continue
			}
			id := text(a["providerAttachmentId"])
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			outbound := text(a["outboundAttachmentId"])
			if outbound == "" && isID(id) && strings.HasPrefix(text(old["provider_message_id"]), "local-draft:") {
				outbound = id
			}
			if outbound != "" {
				id = "outbound:" + outbound
				seen[id] = true
			}
			n := number(a["size"])
			size += n
			result = append(result, mailtransport.Attachment{ProviderAttachmentID: id, FileName: text(a["fileName"]), ContentType: text(a["contentType"]), ContentID: text(a["contentId"]), Size: int64(n), Inline: boolean(a["inline"])})
		}
	}
	for _, id := range in.AttachmentIDs {
		key := "outbound:" + id
		if seen[key] {
			continue
		}
		seen[key] = true
		if !isID(id) {
			return nil, composeMissing("attachment", "attachmentIds")
		}
		row, err := s.readOutboundAttachment(ctx, c, textActor(ctx), id)
		if err != nil {
			var api *apierror.Error
			if errors.As(err, &api) && api.HTTPStatus() == 404 {
				return nil, composeMissing("attachment", "attachmentIds")
			}
			return nil, err
		}
		n := number(row["size"])
		size += n
		result = append(result, mailtransport.Attachment{ProviderAttachmentID: key, FileName: text(row["file_name"]), ContentType: text(row["content_type"]), ContentID: in.AttachmentContentIDs[id], Size: int64(n), Inline: in.AttachmentContentIDs[id] != ""})
	}
	if size > maxAttachmentBytes {
		return nil, invalid("attachmentIds", "Mail attachments must not exceed 25 MB in total.")
	}
	return result, nil
}

type mailActorKey struct{}

func textActor(ctx context.Context) string {
	actor, _ := ctx.Value(mailActorKey{}).(string)
	return actor
}

func (s *service) saveDraft(r request) error {
	in, account, identity, err := s.readCompose(r, true)
	if err != nil {
		return err
	}
	if len(in.Recipients) > 0 || in.Bulk || in.BatchID != "" || in.SourceDraftID != "" {
		return invalid("recipients", "Invalid draft composition.")
	}
	ctx := context.WithValue(r.Context(), mailActorKey{}, r.actor)
	draft, err := s.composeDraft(ctx, s.sql, in)
	if err != nil {
		return err
	}
	if draft == nil && in.DraftID == "" && in.DraftKey == "" {
		draft, err = s.composeDraft(ctx, s.sql, composeInput{AccountID: in.AccountID, DraftKey: in.Key})
		if err != nil {
			return err
		}
	}
	related, err := s.composeSource(ctx, s.sql, in)
	if err != nil {
		return err
	}
	attachments, err := s.draftAttachments(ctx, s.sql, in, draft)
	if err != nil {
		return err
	}
	var saved obj
	err = s.atomic(ctx, func(tx sqlWriter) error {
		if err := s.lockActiveMailbox(ctx, tx, in.AccountID, r.actor); err != nil {
			return err
		}
		id := text(draft["id"])
		provider := firstNonblank(text(draft["provider_message_id"]), "local-draft:"+firstNonblank(in.DraftKey, in.Key))
		if id != "" {
			current, err := readOne(ctx, tx, `SELECT * FROM mail_messages WHERE id=? AND account_id=? AND draft=TRUE`, id, in.AccountID)
			if err != nil {
				return err
			}
			if current == nil {
				return composeMissing("draft", "draftMessageId")
			}
			draft = current
			if draft["scheduled_submission_id"] != nil {
				return refusal(apierror.FailedPrecondition, "MAIL_DRAFT_SCHEDULED", "Cancel delivery before editing this draft.")
			}
			if !strings.HasPrefix(provider, "local-draft:") {
				provider = "local-draft:" + id
				if _, err := tx.ExecContext(ctx, `UPDATE mail_messages SET provider_message_id=?,provider_draft_message_id=? WHERE id=? AND account_id=?`, provider, draft["provider_message_id"], id, in.AccountID); err != nil {
					return err
				}
				draft["provider_draft_message_id"] = draft["provider_message_id"]
			}
		}
		state, err := readOne(ctx, tx, `SELECT revision,closed FROM mail_draft_states WHERE account_id=? AND provider_message_id=?`, in.AccountID, provider)
		if err != nil {
			return err
		}
		revision := in.DraftRevision
		if revision == 0 {
			revision = number(state["revision"]) + 1
		}
		if boolean(state["closed"]) || revision <= number(state["revision"]) {
			return refusal(apierror.Aborted, "MAIL_DRAFT_REVISION_CONFLICT", "This draft was edited or sent elsewhere.")
		}
		message := mailtransport.Message{ProviderMessageID: provider, ProviderDraftID: text(draft["provider_draft_id"]), ProviderDraftMessageID: text(draft["provider_draft_message_id"]), ProviderFolderIDs: []string{localDraftFolder}, From: &mailtransport.Address{Address: text(identity["address"]), Name: text(identity["display_name"])}, To: in.To, CC: in.CC, BCC: in.BCC, Subject: in.Subject, Preview: preview(in.Text), Text: in.Text, HTML: in.HTML, Read: true, Starred: boolean(draft["starred"]), Draft: true, Attachments: attachments}
		if in.Reply != "" {
			message.ProviderConversationID = text(related["provider_conversation_id"])
			message.InReplyTo = text(related["internet_message_id"])
			message.References, _ = storedStrings(related["references"])
			if message.InReplyTo != "" && !slices.Contains(message.References, message.InReplyTo) {
				message.References = append(message.References, message.InReplyTo)
			}
		}
		if err := s.upsertMessage(ctx, tx, account, message, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_draft_states (id,account_id,provider_message_id,revision,closed) VALUES (?,?,?,?,FALSE) ON CONFLICT (account_id,provider_message_id) DO UPDATE SET revision=excluded.revision`), newID(), in.AccountID, provider, revision); err != nil {
			return err
		}
		if in.Reply != "" || in.Forward != "" {
			source := obj{}
			if in.Reply != "" {
				source["replyToMessageId"] = in.Reply
			}
			if in.Forward != "" {
				source["forwardOfMessageId"] = in.Forward
			}
			if _, err := tx.ExecContext(ctx, `UPDATE mail_messages SET draft_source=? WHERE account_id=? AND provider_message_id=?`, encode(source), in.AccountID, provider); err != nil {
				return err
			}
		}
		saved, err = readOne(ctx, tx, `SELECT * FROM mail_messages WHERE account_id=? AND provider_message_id=?`, in.AccountID, provider)
		return err
	})
	if err != nil {
		return err
	}
	s.changed(r.Context(), r.actor)
	return s.sendMessageView(r, saved)
}
func preview(value string) string {
	characters := []rune(value)
	if len(characters) > 240 {
		return string(characters[:240])
	}
	return value
}

func (s *service) send(r request) error {
	in, account, identity, err := s.readCompose(r, false)
	if err != nil {
		return err
	}
	bulk := strings.HasSuffix(r.URL.Path, "/sendBulk")
	if in.Bulk || in.BatchID != "" {
		return invalid("bulk", "Invalid mail composition.")
	}
	if bulk {
		if len(in.Recipients) == 0 || len(in.To)+len(in.CC)+len(in.BCC) > 0 || in.DraftID != "" {
			return invalid("recipients", "Select bulk recipients.")
		}
	} else if len(in.To) == 0 || len(in.Recipients) > 0 || in.SourceDraftID != "" {
		return invalid("to", "Enter a recipient.")
	}
	if in.ScheduledAt != "" {
		stamp, err := time.Parse(time.RFC3339Nano, in.ScheduledAt)
		if err != nil {
			return invalid("scheduledAt", "Enter an ISO date and time.")
		}
		in.ScheduledAt = stamp.UTC().Format(timestampLayout)
	}
	key := in.Key
	fingerprint := hash(encode(in))
	count := 1
	if bulk {
		count = len(in.Recipients)
	}
	batch := ""
	if bulk {
		batch = hash(in.AccountID + "\x00" + key)[:32]
	}
	out := make([]obj, 0, count)
	ctx := context.WithValue(r.Context(), mailActorKey{}, r.actor)
	err = s.atomic(ctx, func(tx sqlWriter) error {
		if err := s.lockActiveMailbox(ctx, tx, in.AccountID, r.actor); err != nil {
			return err
		}
		draft, err := s.composeDraft(ctx, tx, in)
		if err != nil && in.DraftKey != "" {
			return err
		}
		// Replays are checked before evaluating mutable scheduling, draft or attachment state.
		for i := range count {
			receiptKey := key
			if bulk {
				receiptKey = "bulk:" + batch + ":" + strconv.Itoa(i)
			}
			old, err := readOne(ctx, tx, `SELECT * FROM mail_submissions WHERE account_id=? AND idempotency_key=?`, in.AccountID, receiptKey)
			if err != nil {
				return err
			}
			if old == nil {
				break
			}
			if old["request_fingerprint"] != fingerprint {
				return refusal(apierror.Aborted, "MAIL_IDEMPOTENCY_CONFLICT", "The idempotency key was used for a different mail request.")
			}
			out = append(out, submissionView(old))
		}
		if len(out) == count {
			return nil
		}
		if len(out) != 0 {
			return refusal(apierror.Aborted, "MAIL_IDEMPOTENCY_CONFLICT", "The idempotency key was used for a different recipient list.")
		}
		if in.DraftKey == "" && (in.DraftID != "" || in.SourceDraftID != "") && draft == nil {
			return composeMissing("draft", "draftMessageId")
		}
		related, err := s.composeSource(ctx, tx, in)
		if err != nil {
			return err
		}
		if draft["scheduled_submission_id"] != nil {
			return refusal(apierror.FailedPrecondition, "MAIL_DRAFT_SCHEDULED", "Cancel delivery before sending this draft.")
		}
		if in.ScheduledAt != "" && in.ScheduledAt <= string(now()) {
			return invalid("scheduledAt", "Scheduled delivery must be in the future.")
		}
		if draft != nil && in.DraftRevision > 0 {
			state, err := readOne(ctx, tx, `SELECT revision,closed FROM mail_draft_states WHERE account_id=? AND provider_message_id=?`, in.AccountID, draft["provider_message_id"])
			if err != nil {
				return err
			}
			if boolean(state["closed"]) || number(state["revision"]) > in.DraftRevision {
				return refusal(apierror.Aborted, "MAIL_DRAFT_REVISION_CONFLICT", "This draft was edited or sent elsewhere.")
			}
		}
		attachmentList, err := s.draftAttachments(ctx, tx, in, draft)
		if err != nil {
			return err
		}
		stamp := now()
		available := database.UTCDateTime(firstNonblank(in.ScheduledAt, string(stamp)))
		if len(attachmentList) != 0 && in.ScheduledAt != "" {
			scheduled, _ := time.Parse(time.RFC3339Nano, in.ScheduledAt)
			expiry := database.UTCDateTime(scheduled.Add(24 * time.Hour).UTC().Format(timestampLayout))
			for _, attachment := range attachmentList {
				if id, ok := strings.CutPrefix(attachment.ProviderAttachmentID, "outbound:"); ok {
					if _, err := tx.ExecContext(ctx, `UPDATE mail_outbound_attachments SET expires_at=? WHERE id=? AND user_id=? AND expires_at<?`, expiry, id, r.actor, expiry); err != nil {
						return err
					}
				}
			}
		}
		if !bulk && in.ScheduledAt != "" {
			draft, err = s.saveScheduledDraft(ctx, tx, account, identity, draft, related, in, attachmentList)
			if err != nil {
				return err
			}
		}
		for i := range count {
			id := newID()
			compose := in
			compose.DraftID = text(draft["id"])
			receiptKey := key
			if bulk {
				receiptKey = "bulk:" + batch + ":" + strconv.Itoa(i)
				compose.Bulk = true
				compose.BatchID = batch
				compose.To = []mailtransport.Address{in.Recipients[i]}
				compose.Recipients = nil
			}
			delivery := obj{}
			if err := json.Unmarshal([]byte(encode(compose)), &delivery); err != nil {
				return err
			}
			delivery["goAttachments"] = attachmentList
			row := obj{"id": id, "account_id": in.AccountID, "status": "pending", "scheduled_at": nullable(in.ScheduledAt)}
			if _, err := tx.ExecContext(ctx, `INSERT INTO mail_submissions (id,account_id,idempotency_key,request_fingerprint,status,scheduled_at,requested_by,compose_input,created_at,updated_at) VALUES (?,?,?,?,'pending',?,?,?,?,?)`, id, in.AccountID, receiptKey, fingerprint, optionalTime(in.ScheduledAt), r.actor, encode(delivery), stamp, stamp); err != nil {
				return err
			}
			if err := s.insertOutbox(ctx, tx, "sendScheduledMail", id, "scheduled-send:"+id, sendTask{Version: 1, SubmissionID: id}, available); err != nil {
				return err
			}
			if i == 0 && draft != nil && in.ScheduledAt != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE mail_messages SET scheduled_submission_id=? WHERE id=? AND account_id=?`, id, draft["id"], in.AccountID); err != nil {
					return err
				}
			}
			out = append(out, submissionView(row))
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.changed(r.Context(), text(account["user_id"]))
	if bulk {
		return r.data(200, out)
	}
	return r.data(200, out[0])
}
func (s *service) saveScheduledDraft(ctx context.Context, tx sqlWriter, account, identity, draft, related obj, in composeInput, attachments []mailtransport.Attachment) (obj, error) {
	id := text(draft["id"])
	providerID := text(draft["provider_message_id"])
	remote := text(draft["provider_draft_message_id"])
	if id == "" {
		providerID = "local-draft:" + firstNonblank(in.DraftKey, in.Key)
	} else if !strings.HasPrefix(providerID, "local-draft:") {
		remote, providerID = providerID, "local-draft:"+id
		if _, err := tx.ExecContext(ctx, `UPDATE mail_messages SET provider_message_id=? WHERE id=? AND account_id=? AND draft=TRUE`, providerID, id, in.AccountID); err != nil {
			return nil, err
		}
	}
	m := mailtransport.Message{
		ProviderMessageID: providerID, ProviderDraftID: text(draft["provider_draft_id"]), ProviderDraftMessageID: remote,
		ProviderFolderIDs: []string{localDraftFolder}, From: &mailtransport.Address{Address: text(identity["address"]), Name: text(identity["display_name"])},
		To: in.To, CC: in.CC, BCC: in.BCC, Subject: in.Subject, Text: in.Text, HTML: in.HTML, Preview: preview(in.Text),
		Read: true, Starred: boolean(draft["starred"]), Draft: true, Attachments: attachments,
	}
	if in.Reply != "" {
		m.ProviderConversationID, m.InReplyTo = text(related["provider_conversation_id"]), text(related["internet_message_id"])
		m.References, _ = storedStrings(related["references"])
		if m.InReplyTo != "" && !slices.Contains(m.References, m.InReplyTo) {
			m.References = append(m.References, m.InReplyTo)
		}
	}
	if err := s.upsertMessage(ctx, tx, account, m, id); err != nil {
		return nil, err
	}
	return readOne(ctx, tx, `SELECT id FROM mail_messages WHERE account_id=? AND provider_message_id=?`, in.AccountID, providerID)
}

func (s *service) retrySubmission(r request) error  { return s.controlSubmission(r, true) }
func (s *service) cancelSubmission(r request) error { return s.controlSubmission(r, false) }
func (s *service) controlSubmission(r request, retry bool) error {
	row, err := s.jobByID(r, "mail_submissions", "submission", r.PathValue("submissionId"))
	if err != nil {
		return err
	}
	ctx := r.Context()
	id := text(row["id"])
	if row["compose_input"] == nil || !r.managed && row["requested_by"] != r.actor {
		return missing("submission")
	}
	err = s.atomic(ctx, func(tx sqlWriter) error {
		var result sql.Result
		var err error
		if retry {
			result, err = tx.ExecContext(ctx, `UPDATE mail_submissions SET status='pending',error=NULL,updated_at=? WHERE id=? AND compose_input IS NOT NULL AND status='failed'`, now(), id)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE mail_submissions SET status='cancelled',updated_at=? WHERE id=? AND compose_input IS NOT NULL AND status IN ('pending','failed')`, now(), id)
		}
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return refusal(apierror.InvalidArgument, "MAIL_SUBMISSION_STATE_INVALID", "This mail submission cannot change state.")
		}
		if err := s.retireSendEvents(ctx, tx, id); err != nil {
			return err
		}
		if retry {
			return s.insertOutbox(ctx, tx, "sendScheduledMail", id, "manual-send:"+id+":"+newID(), sendTask{Version: 1, SubmissionID: id}, now())
		}
		_, err = tx.ExecContext(ctx, `UPDATE mail_messages SET scheduled_submission_id=NULL WHERE account_id=? AND scheduled_submission_id=?`, row["account_id"], id)
		return err
	})
	if err != nil {
		return err
	}
	row, err = s.jobByID(r, "mail_submissions", "submission", id)
	if err != nil {
		return err
	}
	return r.data(200, logSubmission(row, r.managed, true))
}

func (s *service) deliverStored(ctx context.Context, row obj) (result mailtransport.SendResult, in composeInput, err error) {
	raw := text(row["compose_input"])
	if err = json.Unmarshal([]byte(raw), &in); err != nil {
		return
	}
	actor := text(row["requested_by"])
	ctx = context.WithValue(ctx, mailActorKey{}, actor)
	account, err := s.lookupAccount(ctx, text(row["account_id"]), actor, false, true, false)
	if err != nil {
		return result, in, err
	}
	if in.AccountID != text(account["id"]) || !isID(in.IdentityID) {
		return result, in, fmt.Errorf("invalid queued mail account")
	}
	identity, err := readOne(ctx, s.sql, `SELECT * FROM mail_identities WHERE account_id=? AND id=? AND can_send=TRUE`, in.AccountID, in.IdentityID)
	if err != nil {
		return result, in, err
	}
	if identity == nil {
		return result, in, composeMissing("identity", "identityId")
	}
	client, err := s.accountTransport(ctx, account)
	if err != nil {
		return result, in, err
	}
	provider, custom := s.registeredProvider(text(account["provider_type"]))
	if custom && !provider.Capabilities["send"] {
		return result, in, &mailtransport.ProviderError{Code: "MAIL_SEND_NOT_SUPPORTED", Category: "configuration"}
	}
	send := mailtransport.Submission{TrackingID: text(row["id"]), Identity: mailtransport.Address{Address: text(identity["address"]), Name: text(identity["display_name"])}, To: in.To, CC: in.CC, BCC: in.BCC, Subject: in.Subject, Text: in.Text, HTML: in.HTML, ReplyBodyIncluded: in.ReplyBodyIncluded, ForwardBodyIncluded: in.ForwardBodyIncluded}
	if len(send.To) == 0 {
		send.To = in.Recipients
	}
	if err := s.applySignature(ctx, in, &send); err != nil {
		return result, in, err
	}
	related, err := s.composeSource(ctx, s.sql, in)
	if err != nil {
		return result, in, err
	}
	if related != nil {
		remote, err := s.remoteID(ctx, account, related, "")
		if err != nil {
			return result, in, err
		}
		if in.Reply != "" {
			send.ReplyToProviderMessageID = remote
			send.InReplyTo = text(related["internet_message_id"])
			send.ProviderConversationID = text(related["provider_conversation_id"])
			send.References, _ = storedStrings(related["references"])
			if send.InReplyTo != "" && !slices.Contains(send.References, send.InReplyTo) {
				send.References = append(send.References, send.InReplyTo)
			}
		} else {
			send.ForwardOfProviderMessageID = remote
		}
		if in.Forward != "" && !in.ForwardBodyIncluded || in.Reply != "" && !in.ReplyBodyIncluded {
			if body := text(related["text"]); body != "" {
				send.Text += "\n\n" + body
			}
			if body := text(related["html"]); body != "" && send.HTML != "" {
				send.HTML += "<br><blockquote>" + body + "</blockquote>"
			}
		}
	}
	var metadata struct {
		Attachments []mailtransport.Attachment `json:"goAttachments"`
		Snapshot    obj                        `json:"deliverySnapshot"`
	}
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
		return result, in, err
	}
	if metadata.Attachments == nil {
		if strings.HasPrefix(in.Key, "bulk:") {
			in.SourceDraftID = ""
			in.DraftKey = ""
		}
		var draft obj
		if metadata.Snapshot != nil {
			draft = obj{"id": metadata.Snapshot["id"], "attachments": encode(metadata.Snapshot["attachments"])}
		} else {
			draft, err = s.composeDraft(ctx, s.sql, in)
			if err != nil {
				return result, in, err
			}
		}
		metadata.Attachments, err = s.draftAttachments(ctx, s.sql, in, draft)
		if err != nil {
			return result, in, err
		}
	}
	var total int64
	for _, a := range metadata.Attachments {
		if id, ok := strings.CutPrefix(a.ProviderAttachmentID, "outbound:"); ok {
			data, err := s.outboundAttachment(ctx, actor, id)
			if err != nil {
				return result, in, err
			}
			a.Open = func() (io.ReadCloser, error) { return s.openOutbound(ctx, data) }
			a.Size = int64(number(data["size"]))
		} else {
			draft, err := s.composeDraft(ctx, s.sql, in)
			if err != nil || draft == nil {
				if err == nil {
					err = missing("attachment")
				}
				return result, in, err
			}
			remote, err := s.remoteID(ctx, account, draft, "")
			if err != nil {
				return result, in, err
			}
			attachment, err := client.GetAttachment(ctx, transportAccount(account), remote, a.ProviderAttachmentID)
			if err != nil {
				return result, in, err
			}
			a = attachment
		}
		total += a.Size
		if total > maxAttachmentBytes {
			return result, in, invalid("attachmentIds", "Mail attachments must not exceed 25 MB in total.")
		}
		send.Attachments = append(send.Attachments, a)
	}
	result, err = client.Send(ctx, transportAccount(account), send)
	if custom && result.Status == "accepted" && result.ProviderMessageID != "" && result.SentCopyError == nil {
		in.DeliverySnapshot = &mailtransport.Message{
			ProviderMessageID: result.ProviderMessageID, InternetMessageID: firstNonblank(result.InternetMessageID, send.InternetMessageID),
			ProviderConversationID: send.ProviderConversationID, From: &send.Identity, To: send.To, CC: send.CC, BCC: send.BCC,
			InReplyTo: send.InReplyTo, References: send.References, Subject: send.Subject, Text: send.Text, HTML: send.HTML,
			Preview: preview(send.Text), SentAt: string(now()), Read: true, Attachments: metadata.Attachments,
		}
	}
	return
}
func (s *service) applySignature(ctx context.Context, in composeInput, send *mailtransport.Submission) error {
	if string(in.SignatureID) == "null" {
		return nil
	}
	query := `SELECT text,html FROM mail_signatures WHERE account_id=? AND (default_for_identity_id=? OR default_for_account_id=?) ORDER BY CASE WHEN default_for_identity_id IS NULL THEN 1 ELSE 0 END LIMIT 1`
	args := []any{in.AccountID, in.IdentityID, in.AccountID}
	if len(in.SignatureID) > 0 {
		var id string
		if json.Unmarshal(in.SignatureID, &id) != nil || !isID(id) {
			return composeMissing("signature", "signatureId")
		}
		query = `SELECT text,html FROM mail_signatures WHERE account_id=? AND id=?`
		args = []any{in.AccountID, id}
	}
	row, err := readOne(ctx, s.sql, query, args...)
	if err != nil {
		return err
	}
	if row == nil {
		return nil
	}
	if signature := text(row["text"]); signature != "" {
		send.Text += "\n\n" + signature
		if send.HTML != "" && row["html"] == nil {
			send.HTML += "<br><br>" + strings.ReplaceAll(html.EscapeString(signature), "\n", "<br>")
		}
	}
	if signature := text(row["html"]); signature != "" && send.HTML != "" {
		send.HTML += "<br><br>" + signature
	}
	return nil
}
