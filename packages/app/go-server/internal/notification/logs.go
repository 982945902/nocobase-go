package notification

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const deliveryColumns = `d."id",d."notification_id",d."channel_name",d."channel_type",d."provider_type",d."recipient_key",d."attempt_count",d."status",d."next_run_at",d."last_error",d."retry_resolution",d."provider_idempotency",d."created_at",d."updated_at"`
const deliveryJoin = ` FROM "notification_deliveries" d JOIN "notification_dispatches" n ON n."id"=d."notification_id"`

type DeliveryView struct {
	ID                  string          `json:"id"`
	NotificationID      string          `json:"notificationId"`
	ChannelName         string          `json:"channelName"`
	ChannelType         string          `json:"channelType"`
	ProviderType        string          `json:"providerType"`
	RecipientKey        *string         `json:"recipientKey,omitempty"`
	AttemptCount        int             `json:"attemptCount"`
	Status              string          `json:"status"`
	NextRunAt           *string         `json:"nextRunAt,omitempty"`
	LastError           json.RawMessage `json:"lastError,omitempty"`
	RetryResolution     json.RawMessage `json:"retryResolution,omitempty"`
	ProviderIdempotency json.RawMessage `json:"providerIdempotency,omitempty"`
	CreatedAt           string          `json:"createdAt"`
	UpdatedAt           string          `json:"updatedAt"`
}

type dbTimestamp string

func (t *dbTimestamp) Scan(value any) error {
	if instant, ok := value.(time.Time); ok {
		*t = dbTimestamp(timestamp(instant))
		return nil
	}
	var raw sql.NullString
	if err := raw.Scan(value); err != nil {
		return err
	}
	*t = dbTimestamp(raw.String)
	return nil
}

func (t dbTimestamp) optional() *string {
	if t == "" {
		return nil
	}
	value := string(t)
	return &value
}

func scanDelivery(row interface{ Scan(...any) error }, includeSource bool) (DeliveryView, map[string]any, error) {
	var d DeliveryView
	var kind, sourceID, sourceLabel, sourcePath, key *string
	var source string
	var lastError, resolution, providerID []byte
	var next, created, updated dbTimestamp
	dest := []any{&d.ID, &d.NotificationID, &d.ChannelName, &d.ChannelType, &d.ProviderType, &d.RecipientKey, &d.AttemptCount, &d.Status, &next, &lastError, &resolution, &providerID, &created, &updated}
	if includeSource {
		dest = append(dest, &kind, &source, &sourceID, &sourceLabel, &sourcePath, &key)
	}
	if err := row.Scan(dest...); err != nil {
		return d, nil, err
	}
	d.NextRunAt, d.CreatedAt, d.UpdatedAt = next.optional(), string(created), string(updated)
	d.LastError, d.RetryResolution, d.ProviderIdempotency = safeSnapshot(lastError), resolution, providerID
	if d.RecipientKey != nil {
		if includeSource {
			masked := maskRecipient(*d.RecipientKey)
			d.RecipientKey = &masked
		} else {
			d.RecipientKey = nil
		}
	}
	result := map[string]any{"delivery": d}
	if includeSource {
		result["sourceType"] = source
		putOptional(result, "kind", kind, "sourceReferenceId", sourceID, "sourceLabel", sourceLabel, "sourcePath", sourcePath, "idempotencyKey", key)
	}
	return d, result, nil
}

func putOptional(out map[string]any, entries ...any) {
	for i := 0; i < len(entries); i += 2 {
		if v := entries[i+1].(*string); v != nil {
			out[entries[i].(string)] = *v
		}
	}
}

const sourceColumns = `,n."kind",n."source_type",n."source_reference_id",n."source_label",n."source_path",n."idempotency_key"`

func (s *Service) deliveryDetails(ctx context.Context, id string) (map[string]any, error) {
	d, result, err := scanDelivery(s.db.QueryRowContext(ctx, `SELECT `+deliveryColumns+sourceColumns+deliveryJoin+` WHERE d."id"=?`, id), true)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, problem(apierror.NotFoundStatus, "NOTIFICATION_DELIVERY_NOT_FOUND", "The delivery was not found.")
	}
	if err != nil {
		return nil, err
	}
	return s.detail(ctx, d, result)
}

func (s *Service) detail(ctx context.Context, d DeliveryView, result map[string]any) (map[string]any, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT "id","sequence","provider_type","status","started_at","finished_at","provider_message_id","error_category","error_code","error_message","retry_resolution" FROM "notification_delivery_attempts" WHERE "delivery_id"=? ORDER BY "sequence","id"`, d.ID)
	if err != nil {
		return nil, err
	}
	attempts := []map[string]any{}
	for rows.Next() {
		var id, provider, status string
		var started, finished dbTimestamp
		var seq int
		var providerID, category, code, message *string
		var resolution []byte
		if err = rows.Scan(&id, &seq, &provider, &status, &started, &finished, &providerID, &category, &code, &message, &resolution); err != nil {
			rows.Close()
			return nil, err
		}
		item := map[string]any{"id": id, "deliveryId": d.ID, "sequence": seq, "providerType": provider, "status": status, "startedAt": string(started)}
		putOptional(item, "finishedAt", finished.optional(), "providerMessageId", providerID)
		if message != nil {
			var codeValue, categoryValue string
			if code != nil {
				codeValue = *code
			}
			if category != nil {
				categoryValue = *category
			}
			codeValue, categoryValue, messageValue := safeFailure(codeValue, categoryValue)
			snapshot := map[string]any{"message": messageValue, "category": categoryValue}
			if codeValue != "" {
				snapshot["code"] = codeValue
			}
			item["error"] = snapshot
		}
		if len(resolution) > 0 {
			item["retryResolution"] = json.RawMessage(resolution)
		}
		attempts = append(attempts, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT "id","resolution","provider_idempotency","created_at" FROM "notification_delivery_retry_audits" WHERE "delivery_id"=? ORDER BY "created_at","id"`, d.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	audits := []map[string]any{}
	for rows.Next() {
		var id string
		var created dbTimestamp
		var resolution, provider []byte
		if err = rows.Scan(&id, &resolution, &provider, &created); err != nil {
			return nil, err
		}
		item := map[string]any{"id": id, "deliveryId": d.ID, "resolution": json.RawMessage(resolution), "createdAt": string(created)}
		if len(provider) > 0 {
			item["providerIdempotency"] = json.RawMessage(provider)
		}
		audits = append(audits, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	result["attempts"], result["retryAudits"] = attempts, audits
	return result, nil
}

type listCursor struct {
	CreatedAt string `json:"createdAt"`
	ID        string `json:"id"`
}

func (c listCursor) encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func pagination(query url.Values) (size, page int, c listCursor, err error) {
	size, page = 20, 1
	for _, field := range []string{"pageSize", "page"} {
		if raw := query.Get(field); raw != "" {
			value, e := strconv.Atoi(raw)
			if e != nil || value < 1 || (field == "pageSize" && value > 100) || value > 10000000 {
				return 0, 0, c, problem(apierror.InvalidArgument, "NOTIFICATION_INVALID_PAGE", "Invalid pagination.")
			}
			if field == "pageSize" {
				size = value
			} else {
				page = value
			}
		}
	}
	if token := query.Get("pageToken"); token != "" {
		bytes, e := base64.RawURLEncoding.DecodeString(token)
		if len(token) > 2048 || e != nil || json.Unmarshal(bytes, &c) != nil || c.ID == "" || len(c.ID) > 191 || strings.ContainsRune(c.ID, 0) {
			return 0, 0, c, invalidCursor()
		}
		t, e := time.Parse(time.RFC3339Nano, c.CreatedAt)
		if e != nil || t.Year() < 1 || t.Year() > 9999 {
			return 0, 0, c, invalidCursor()
		}
		c.CreatedAt = timestamp(t)
	}
	return size, page, c, nil
}
func invalidCursor() error {
	return problem(apierror.InvalidArgument, "INVALID_PAGE_TOKEN", "pageToken is not a token this list returned.")
}

func (s *Service) listDeliveries(ctx context.Context, q url.Values) ([]map[string]any, map[string]any, error) {
	size, page, cursor, err := pagination(q)
	if err != nil {
		return nil, nil, err
	}
	conditions := []string{"1=1"}
	args := []any{}
	for key, column := range map[string]string{"channel": `d."channel_name"`, "kind": `n."kind"`} {
		if v := q.Get(key); v != "" {
			conditions = append(conditions, column+"=?")
			args = append(args, v)
		}
	}
	for _, key := range []string{"from", "to"} {
		if v := q.Get(key); v != "" {
			t, e := time.Parse(time.RFC3339Nano, v)
			if e != nil {
				return nil, nil, problem(apierror.InvalidArgument, "NOTIFICATION_INVALID_DATE", "Invalid delivery date filter.")
			}
			op := ">="
			if key == "to" {
				op = "<="
			}
			conditions = append(conditions, `d."created_at"`+op+"?")
			args = append(args, s.dbTime(t))
		}
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		term := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(v)) + "%"
		conditions = append(conditions, `(LOWER(d."id") LIKE ? ESCAPE '!' OR LOWER(d."notification_id") LIKE ? ESCAPE '!' OR LOWER(d."recipient_key") LIKE ? ESCAPE '!' OR LOWER(n."source_label") LIKE ? ESCAPE '!')`)
		args = append(args, term, term, term, term)
	}
	base := deliveryJoin + ` WHERE ` + strings.Join(conditions, " AND ")
	rows, err := s.db.QueryContext(ctx, `SELECT d."status",COUNT(*)`+base+` GROUP BY d."status"`, args...)
	if err != nil {
		return nil, nil, err
	}
	counts := map[string]int{"accepted": 0, "failed": 0, "unknown": 0, "retrying": 0, "pending": 0}
	for rows.Next() {
		var status string
		var n int
		if err = rows.Scan(&status, &n); err != nil {
			rows.Close()
			return nil, nil, err
		}
		counts[outcome(status)] += n
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if status := q.Get("status"); status != "" {
		count, ok := counts[status]
		if !ok {
			return nil, nil, problem(apierror.InvalidArgument, "NOTIFICATION_INVALID_STATUS", "Invalid delivery status.")
		}
		total = count
		if status == "pending" {
			base += ` AND d."status" IN ('pending','preparing','submitting')`
		} else {
			base += ` AND d."status"=?`
			args = append(args, status)
		}
	}
	if cursor.ID != "" {
		base += ` AND (d."created_at"<? OR (d."created_at"=? AND d."id"<?))`
		before := s.cursorTime(cursor.CreatedAt)
		args = append(args, before, before, cursor.ID)
		page = 1
	}
	query := `SELECT ` + deliveryColumns + sourceColumns + base + ` ORDER BY d."created_at" DESC,d."id" DESC`
	offset := (page - 1) * size
	if database.IsOracle(s.db) {
		query += ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`
		args = append(args, offset, size+1)
	} else {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, size+1, offset)
	}
	rows, err = s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	entries := []map[string]any{}
	meta := map[string]any{"total": total, "pageSize": size, "statusCounts": counts}
	if cursor.ID == "" && q.Has("page") {
		meta["page"] = page
	}
	var last listCursor
	for rows.Next() {
		d, item, e := scanDelivery(rows, true)
		if e != nil {
			return nil, nil, e
		}
		if len(entries) == size {
			meta["nextPageToken"] = last.encode()
			break
		}
		last = listCursor{d.CreatedAt, d.ID}
		entries = append(entries, item)
	}
	return entries, meta, rows.Err()
}

func outcome(status string) string {
	switch status {
	case "preparing", "submitting":
		return "pending"
	default:
		return status
	}
}

func (s *Service) log(ctx context.Context, id string, details bool) (map[string]any, []DeliveryView, error) {
	var source string
	var created, updated dbTimestamp
	var sourceID, sourceLabel, sourcePath, kind, key, fingerprint *string
	err := s.db.QueryRowContext(ctx, `SELECT "source_type","source_reference_id","source_label","source_path","kind","idempotency_key","request_fingerprint","created_at","updated_at" FROM "notification_dispatches" WHERE "id"=?`, id).Scan(&source, &sourceID, &sourceLabel, &sourcePath, &kind, &key, &fingerprint, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, problem(apierror.NotFoundStatus, "NOTIFICATION_LOG_NOT_FOUND", "The notification log was not found.")
	}
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM "notification_deliveries" d WHERE d."notification_id"=? ORDER BY d."created_at",d."id"`, id)
	if err != nil {
		return nil, nil, err
	}
	deliveries := []DeliveryView{}
	for rows.Next() {
		d, _, e := scanDelivery(rows, false)
		if e != nil {
			rows.Close()
			return nil, nil, e
		}
		deliveries = append(deliveries, d)
		if d.UpdatedAt > string(updated) {
			updated = dbTimestamp(d.UpdatedAt)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	log := map[string]any{"id": id, "sourceType": source, "createdAt": string(created), "updatedAt": string(updated), "status": summarize(deliveries)}
	putOptional(log, "sourceReferenceId", sourceID, "sourceLabel", sourceLabel, "sourcePath", sourcePath, "kind", kind, "idempotencyKey", key, "requestFingerprint", fingerprint)
	result := map[string]any{"log": log}
	entries := []map[string]any{}
	if details {
		for _, d := range deliveries {
			item, e := s.detail(ctx, d, map[string]any{"delivery": d})
			if e != nil {
				return nil, nil, e
			}
			entries = append(entries, item)
		}
	}
	result["deliveries"] = entries
	return result, deliveries, nil
}

func summarize(deliveries []DeliveryView) string {
	if len(deliveries) == 0 {
		return "completed"
	}
	counts := map[string]int{}
	for _, d := range deliveries {
		counts[d.Status]++
	}
	switch {
	case counts["pending"] == len(deliveries):
		return "pending"
	case counts["pending"]+counts["preparing"]+counts["submitting"]+counts["retrying"] > 0:
		return "processing"
	case counts["unknown"] > 0:
		return "unknown"
	case counts["accepted"] == len(deliveries):
		return "completed"
	case counts["failed"] == len(deliveries):
		return "failed"
	default:
		return "partial"
	}
}

func (s *Service) result(ctx context.Context, id string) (Result, error) {
	_, deliveries, err := s.log(ctx, id, false)
	if err != nil {
		return Result{}, err
	}
	result := Result{NotificationID: id, Status: summarize(deliveries)}
	for i := range deliveries {
		if result.Delivery == nil || deliveries[i].Status == "failed" {
			result.Delivery = &deliveries[i]
		}
	}
	return result, nil
}

func (s *Service) listLogs(ctx context.Context, q url.Values) ([]map[string]any, map[string]any, error) {
	size, _, cursor, err := pagination(q)
	if err != nil {
		return nil, nil, err
	}
	stmt := `SELECT "id","created_at" FROM "notification_dispatches"`
	args := []any{}
	if cursor.ID != "" {
		stmt += ` WHERE "created_at"<? OR ("created_at"=? AND "id"<?)`
		before := s.cursorTime(cursor.CreatedAt)
		args = append(args, before, before, cursor.ID)
	}
	stmt += ` ORDER BY "created_at" DESC,"id" DESC`
	if database.IsOracle(s.db) {
		stmt += ` FETCH FIRST ? ROWS ONLY`
	} else {
		stmt += ` LIMIT ?`
	}
	rows, err := s.db.QueryContext(ctx, stmt, append(args, size+1)...)
	if err != nil {
		return nil, nil, err
	}
	cursors := make([]listCursor, 0, size+1)
	for rows.Next() {
		var c listCursor
		var created dbTimestamp
		if err = rows.Scan(&c.ID, &created); err != nil {
			rows.Close()
			return nil, nil, err
		}
		c.CreatedAt = string(created)
		cursors = append(cursors, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	meta := map[string]any{}
	if len(cursors) > size {
		meta["nextPageToken"] = cursors[size-1].encode()
		cursors = cursors[:size]
	}
	entries := make([]map[string]any, 0, len(cursors))
	for _, c := range cursors {
		entry, _, e := s.log(ctx, c.ID, true)
		if e != nil {
			return nil, nil, e
		}
		entries = append(entries, entry)
	}
	return entries, meta, nil
}
