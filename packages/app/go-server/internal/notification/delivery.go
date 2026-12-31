package notification

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const leaseDuration = time.Minute

type Dispatch struct {
	ChannelName, Kind, SourceType, SourceID, SourceLabel, SourcePath, IdempotencyKey string
	Message, Context                                                                 map[string]any
	Rendered                                                                         map[string]map[string]string `json:"-"`
	audienceID                                                                       string
	owner                                                                            string
}

type Result struct {
	NotificationID string        `json:"notificationId"`
	Status         string        `json:"status"`
	Delivery       *DeliveryView `json:"delivery,omitempty"`
}

type target struct {
	channel   Channel
	recipient any
	message   map[string]any
}

type messageValidator interface {
	ValidateMessage(string, map[string]any, map[string]any) ([]any, error)
}

type messageSnapshot struct {
	Message map[string]any `json:"message"`
	Context map[string]any `json:"context,omitempty"`
	Owner   string         `json:"owner,omitempty"`
	Direct  bool           `json:"direct,omitempty"`
}

// Send records an explicit channel message and submits its deliveries.
// Run recovers interrupted work and submits due retries.
func (s *Service) Send(ctx context.Context, input Dispatch) (Result, error) {
	_, targets, err := s.resolveMessage(ctx, input.ChannelName, "", input.Message)
	if err != nil {
		return Result{}, err
	}
	return s.dispatch(ctx, input, targets)
}

// SendTransient attempts delivery once without saving the message or any delivery records.
func (s *Service) SendTransient(ctx context.Context, channel string, message map[string]any) (bool, error) {
	return s.SendTransientForType(ctx, channel, "", message)
}

// SendTransientForType requires the resolved channel to have the given transport type.
func (s *Service) SendTransientForType(ctx context.Context, channel, expectedType string, message map[string]any) (bool, error) {
	accepted := true
	err := s.sendTransient(ctx, channel, expectedType, message, func(err error) {
		accepted = accepted && err == nil
	})
	return accepted && err == nil, err
}

type TransientResult struct {
	Status      string         `json:"status"`
	Disposition string         `json:"disposition,omitempty"`
	Error       *DeliveryError `json:"error,omitempty"`
}

func transientResult(err error) TransientResult {
	if err == nil {
		return TransientResult{Status: "accepted"}
	}
	result := TransientResult{Status: "submission_unknown", Error: &DeliveryError{
		Code: "TRANSIENT_DELIVERY_FAILED", Category: "unknown", Message: "Sensitive notification was not confirmed by the provider.",
	}}
	var failure *DeliveryError
	if errors.As(err, &failure) {
		if !failure.Unknown {
			result.Status, result.Disposition = "failed", "never"
		}
		switch failure.Category {
		case "authentication", "channel", "configuration", "content", "network", "provider", "rate_limit", "recipient", "storage", "timeout":
			result.Error.Category = failure.Category
		}
	}
	return result
}

func (s *Service) TransientResults(ctx context.Context, channel, expectedType string, message map[string]any) ([]TransientResult, error) {
	var results []TransientResult
	err := s.sendTransient(ctx, channel, expectedType, message, func(err error) {
		results = append(results, transientResult(err))
	})
	if err != nil {
		var problem *apierror.Error
		if errors.As(err, &problem) && problem.HTTPStatus() != 400 {
			return nil, fmt.Errorf(`Notification Channel "%s" is not enabled.`, channel)
		}
		if expectedType != "in-app" || problem == nil {
			return nil, errors.New("Invalid transient notification message.")
		}
	}
	return results, err
}

func (s *Service) sendTransient(ctx context.Context, channel, expectedType string, message map[string]any, report func(error)) error {
	transport, targets, err := s.resolveMessage(ctx, channel, expectedType, message)
	if err != nil {
		return err
	}
	notificationID := uuid.NewString()
	for _, target := range targets {
		id := uuid.NewString()
		delivery := Delivery{ID: id, NotificationID: notificationID, IdempotencyKey: id, Channel: target.channel, Recipient: target.recipient, Message: target.message}
		delivery.applyMessageSource()
		report(transport.Send(ctx, delivery))
	}
	return nil
}

func (d *Delivery) applyMessageSource() {
	if d.Channel.Type == "in-app" {
		source, _ := d.Message["source"].(map[string]any)
		d.Kind = text(d.Message["kind"])
		d.SourceType, d.SourceID = text(source["type"]), text(source["id"])
	}
}

func (s *Service) resolveMessage(ctx context.Context, name, expectedType string, message map[string]any) (Transport, []target, error) {
	data, _, err := s.settings(ctx)
	if err != nil {
		return nil, nil, err
	}
	channel, ok := s.channels(data)[name]
	if !ok || (expectedType != "" && channel.Type != expectedType) {
		return nil, nil, problem(apierror.NotFoundStatus, "NOTIFICATION_CHANNEL_NOT_FOUND", "The notification channel was not found.")
	}
	if !channel.Enabled {
		return nil, nil, problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_DISABLED", "The notification channel is disabled.")
	}
	tr := s.registry.transport(channel.Type)
	if tr == nil {
		return nil, nil, problem(apierror.FailedPrecondition, "NOTIFICATION_CHANNEL_UNAVAILABLE", "The notification channel is unavailable.")
	}
	var recipients []any
	if v, ok := tr.(interface {
		ValidateContext(context.Context, map[string]any) (map[string]any, []any, error)
	}); ok {
		message, recipients, err = v.ValidateContext(ctx, message)
	} else if v, ok := tr.(messageValidator); ok {
		recipients, err = v.ValidateMessage(channel.Type, channel.Config, message)
	} else if recipient := message["to"]; recipient != nil {
		recipients = []any{recipient}
	}
	if err != nil {
		return nil, nil, problem(apierror.InvalidArgument, "NOTIFICATION_MESSAGE_INVALID", err.Error())
	}
	if len(recipients) == 0 {
		return nil, nil, problem(apierror.InvalidArgument, "NOTIFICATION_MESSAGE_INVALID", "The notification has no recipients.")
	}
	targets := make([]target, 0, len(recipients))
	for _, recipient := range recipients {
		targets = append(targets, target{channel, recipient, message})
	}
	return tr, targets, nil
}

func (s *Service) dispatch(ctx context.Context, input Dispatch, targets []target) (Result, error) {
	if input.SourceType == "" {
		input.SourceType = "notification.send"
	}
	if len(input.SourceType) > 100 || len(input.SourceID) > 191 || len(input.SourceLabel) > 191 || len(input.IdempotencyKey) > 191 || len(input.Kind) > 200 {
		return Result{}, problem(apierror.InvalidArgument, "NOTIFICATION_SOURCE_INVALID", "The notification source is invalid.")
	}
	var fingerprint string
	if input.IdempotencyKey != "" {
		bytes, err := json.Marshal(struct {
			Dispatch
			AudienceID string
		}{input, input.audienceID})
		if err != nil {
			return Result{}, err
		}
		fingerprint = fmt.Sprintf("%x", sha256.Sum256(bytes))
	}
	stored, err := s.persistDispatch(ctx, input, targets, fingerprint, nil)
	if err != nil {
		return Result{}, err
	}
	if !stored.existing {
		if err = s.submitDispatch(ctx, stored.deliveries); err != nil {
			return Result{}, err
		}
	}
	return s.result(ctx, stored.id)
}

type persistedDispatch struct {
	id         string
	deliveries []string
	existing   bool
}

func (s *Service) persistDispatch(ctx context.Context, input Dispatch, targets []target, fingerprint string, skipped []NotificationSkip) (persistedDispatch, error) {
	var savedSkipped any
	if len(skipped) != 0 {
		raw, err := json.Marshal(skipped)
		if err != nil {
			return persistedDispatch{}, err
		}
		savedSkipped = string(raw)
	}
	now := s.dbTime(time.Now())
	id := uuid.NewString()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return persistedDispatch{}, err
	}
	defer tx.Rollback()
	query := `INSERT INTO "notification_dispatches"
  ("id","source_type","source_reference_id","source_label","source_path","created_at","updated_at","idempotency_key","request_fingerprint","kind","skipped")
  VALUES (?,?,?,?,?,?,?,?,?,?,?)`
	isMySQL, isOracle := database.IsMySQL(s.db), database.IsOracle(s.db)
	if !isMySQL && !isOracle {
		query += ` ON CONFLICT DO NOTHING`
	}
	sourcePath := nullable(input.SourcePath)
	if isOracle && sourcePath != nil {
		sourcePath = goora.Clob{String: input.SourcePath, Valid: true}
	}
	row, err := tx.ExecContext(ctx, query, id, input.SourceType, nullable(input.SourceID), nullable(input.SourceLabel), sourcePath, now, now, nullable(input.IdempotencyKey), nullable(fingerprint), nullable(input.Kind), savedSkipped)
	var inserted int64
	if err == nil {
		inserted, err = row.RowsAffected()
	} else if input.IdempotencyKey != "" {
		var duplicate *mysql.MySQLError
		if isMySQL && errors.As(err, &duplicate) && duplicate.Number == 1062 || isOracle && oracleDuplicate(err) {
			err = nil
		}
	}
	if err != nil {
		return persistedDispatch{}, err
	}
	if inserted == 0 {
		var saved sql.NullString
		if err = tx.QueryRowContext(ctx, `SELECT "id","request_fingerprint" FROM "notification_dispatches" WHERE "idempotency_key"=?`, input.IdempotencyKey).Scan(&id, &saved); err != nil {
			return persistedDispatch{}, err
		}
		if saved.String != fingerprint {
			return persistedDispatch{}, idempotencyConflict()
		}
		return persistedDispatch{id: id, existing: true}, tx.Commit()
	}
	ids := make([]string, 0, len(targets))
	for _, target := range targets {
		recipient, err := json.Marshal(target.recipient)
		if err != nil {
			return persistedDispatch{}, err
		}
		payload, err := json.Marshal(messageSnapshot{Message: target.message, Context: input.Context, Owner: input.owner, Direct: input.owner != "" && strings.HasPrefix(fingerprint, "v2:")})
		if err != nil {
			return persistedDispatch{}, err
		}
		deliveryID := uuid.NewString()
		if s.keyring.Ready() {
			sealed, err := s.keyring.Seal(string(payload), "delivery", deliveryID)
			if err != nil {
				return persistedDispatch{}, err
			}
			payload, err = json.Marshal(sealed)
			if err != nil {
				return persistedDispatch{}, err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO "notification_deliveries"
   ("id","notification_id","recipient_snapshot","message_snapshot","provider_type","status","next_run_at","created_at","updated_at","channel_name","channel_type","recipient_key")
   VALUES (?,?,?,?,?,'pending',?,?,?,?,?,?)`, deliveryID, id, string(recipient), string(payload), target.channel.Type, now, now, now, target.channel.Name, s.registry.family(target.channel.Type), nullable(recipientKey(target.recipient)))
		if err != nil {
			return persistedDispatch{}, err
		}
		ids = append(ids, deliveryID)
	}
	if err := tx.Commit(); err != nil {
		return persistedDispatch{}, err
	}
	s.statusChanged(id, input.IdempotencyKey)
	return persistedDispatch{id: id, deliveries: ids}, nil
}

func idempotencyConflict() error {
	return problem(apierror.AlreadyExists, "NOTIFICATION_IDEMPOTENCY_CONFLICT", "This idempotency key is already used for a different notification.")
}

func (s *Service) submitDispatch(ctx context.Context, ids []string) error {
	for _, deliveryID := range ids {
		if err := s.submit(ctx, deliveryID); err != nil {
			s.signal()
			if s.jobs == nil {
				return err
			}
			slog.Warn("Could not enqueue notification delivery", "deliveryId", deliveryID, "error", err)
		}
	}
	s.signal()
	return nil
}

func oracleDuplicate(err error) bool {
	var duplicate *network.OracleError
	return errors.As(err, &duplicate) && duplicate.ErrCode == 1
}

func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func recipientKey(recipient any) string {
	value := text(recipient)
	if r, ok := recipient.(map[string]any); ok {
		for _, key := range []string{"id", "userId", "address", "email", "phone"} {
			if value = text(r[key]); value != "" {
				break
			}
		}
	}
	runes := []rune(value)
	if len(runes) > 191 {
		return string(runes[:191])
	}
	return value
}

func (s *Service) process(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, leaseDuration-5*time.Second)
	defer cancel()
	settings, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	lease := uuid.NewString()
	attempt := uuid.NewString()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var d Delivery
	var channelName, provider string
	var sequence int
	var recipient, message []byte
	claimed, err := tx.ExecContext(ctx, `UPDATE "notification_deliveries" SET "status"='submitting',"lease_token"=?,"lease_expires_at"=?,
  "attempt_count"="attempt_count"+1,"updated_at"=? WHERE "id"=? AND "status" IN ('pending','retrying') AND ("next_run_at" IS NULL OR "next_run_at"<=?)`, lease, s.dbTime(now.Add(leaseDuration)), s.dbTime(now), id, s.dbTime(now))
	if err != nil {
		return err
	}
	count, err := claimed.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT "notification_id","channel_name","provider_type","attempt_count","recipient_snapshot","message_snapshot" FROM "notification_deliveries" WHERE "id"=?`, id).Scan(&d.NotificationID, &channelName, &provider, &sequence, &recipient, &message)
	if err != nil {
		return err
	}
	d.ID, d.IdempotencyKey = id, id
	var kind, sourceID, key sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT "kind","source_type","source_reference_id","idempotency_key" FROM "notification_dispatches" WHERE "id"=?`, d.NotificationID).Scan(&kind, &d.SourceType, &sourceID, &key)
	if err != nil {
		return err
	}
	d.Kind, d.SourceID = kind.String, sourceID.String
	_, err = tx.ExecContext(ctx, `INSERT INTO "notification_delivery_attempts" ("id","delivery_id","sequence","provider_type","status","started_at","retry_resolution")
  SELECT ?,"id",?,?,'submitting',?,"retry_resolution" FROM "notification_deliveries" WHERE "id"=?`, attempt, sequence, provider, s.dbTime(now), id)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	var failed *DeliveryError
	channel, ok := s.channels(settings)[channelName]
	tr := s.registry.transport(provider)
	var snapshot messageSnapshot
	message, snapshotErr := s.openMessage(id, message)
	switch {
	case !ok || !channel.Enabled || channel.Type != provider || tr == nil:
		failed = &DeliveryError{Code: "CHANNEL_UNAVAILABLE", Category: "channel", Message: "The notification channel is unavailable."}
	case snapshotErr != nil || json.Unmarshal(recipient, &d.Recipient) != nil || json.Unmarshal(message, &snapshot) != nil:
		failed = &DeliveryError{Code: "INVALID_SNAPSHOT", Category: "storage", Message: "The saved notification could not be read."}
	default:
		d.Channel = channel
		d.Message = snapshot.Message
		d.Context = snapshot.Context
		if snapshot.Direct {
			d.applyMessageSource()
		}
		// Earlier installations store a provider-specific message object directly.
		if d.Message == nil {
			if err = json.Unmarshal(message, &d.Message); err != nil {
				return err
			}
		}
		if err = tr.Send(ctx, d); err != nil && (!errors.As(err, &failed) || failed == nil) {
			failed = &DeliveryError{Code: "PROVIDER_ERROR", Category: "provider", Message: "The notification could not be sent.", Unknown: true}
		}
	}
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	if err := s.finish(finishCtx, settings, d.ID, attempt, lease, sequence, failed); err != nil {
		return err
	}
	s.statusChanged(d.NotificationID, key.String)
	return nil
}

func (s *Service) finish(ctx context.Context, settings storedSettings, id, attempt, lease string, sequence int, failure *DeliveryError) error {
	now := time.Now()
	status := "accepted"
	attemptStatus := status
	var next, raw, category, code, message any
	if failure != nil {
		status, attemptStatus = "failed", "failed"
		maxAttempts, interval, _ := s.retrySettings(settings)
		switch {
		case failure.Unknown:
			status, attemptStatus = "unknown", "unknown"
		case failure.Retryable && sequence < maxAttempts:
			status = "retrying"
			next = s.dbTime(now.Add(time.Duration(interval) * time.Millisecond))
		}
		bytes, err := json.Marshal(failure)
		if err != nil {
			return err
		}
		safeCode, safeCategory, safeMessage := safeFailure(failure.Code, failure.Category)
		raw, category, code, message = string(safeSnapshot(bytes)), safeCategory, nullable(safeCode), safeMessage
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE "notification_deliveries" SET "status"=?,"next_run_at"=?,"retry_resolution"=NULL,"lease_token"=NULL,"lease_expires_at"=NULL,"last_error"=?,"updated_at"=? WHERE "id"=? AND "lease_token"=?`, status, next, raw, s.dbTime(now), id, lease)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE "notification_delivery_attempts" SET "status"=?,"finished_at"=?,"error_category"=?,"error_code"=?,"error_message"=? WHERE "id"=?`, attemptStatus, s.dbTime(now), category, code, message, attempt)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Run drains persisted deliveries until ctx is canceled. Multiple workers may
// share the database. An expired submitting lease becomes unknown.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.drain(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("Notification worker could not process persisted deliveries", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

func (s *Service) drain(ctx context.Context) error {
	now := s.dbTime(time.Now())
	var options *sql.TxOptions
	if database.IsMySQL(s.db) {
		// A poll should not take gap locks that block concurrent dispatch inserts.
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	expired, err := tx.ExecContext(ctx, `UPDATE "notification_deliveries" SET "status"='unknown',"lease_token"=NULL,"lease_expires_at"=NULL,"next_run_at"=NULL,"retry_resolution"=NULL,"last_error"=?,"updated_at"=? WHERE "status"='submitting' AND "lease_expires_at"<=?`, `{"code":"DELIVERY_LEASE_EXPIRED","category":"unknown","message":"The delivery outcome could not be determined."}`, now, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE "notification_delivery_attempts" SET "status"='unknown',"finished_at"=?,"error_category"='unknown',"error_code"='DELIVERY_LEASE_EXPIRED',"error_message"='The delivery outcome could not be determined.'
  WHERE "status"='submitting' AND "delivery_id" IN (SELECT "id" FROM "notification_deliveries" WHERE "status"='unknown' AND "updated_at"=? AND "lease_token" IS NULL)`, now, now)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if count, err := expired.RowsAffected(); err == nil && count > 0 {
		s.statusChanged("", "")
	}
	query := `SELECT "id" FROM "notification_deliveries" WHERE "status" IN ('pending','retrying') AND ("next_run_at" IS NULL OR "next_run_at"<=?) ORDER BY "next_run_at"`
	if database.IsOracle(s.db) {
		query += ` NULLS FIRST,"id" FETCH FIRST 50 ROWS ONLY`
	} else {
		query += `,"id" LIMIT 50`
	}
	rows, err := s.db.QueryContext(ctx, query, now)
	if err != nil {
		return err
	}
	ids := make([]string, 0, 50)
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	var failures []error
	for _, id := range ids {
		if err := s.submit(ctx, id); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Service) retry(ctx context.Context, id, userID, reason string) (map[string]any, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len([]rune(reason)) > 500 {
		return nil, problem(apierror.InvalidArgument, "NOTIFICATION_RETRY_REASON_INVALID", "A retry reason is required.")
	}
	settings, _, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	instant := time.Now()
	now := s.dbTime(instant)
	resolution, err := json.Marshal(map[string]string{"type": "terminal_failure", "reason": reason, "requestedAt": timestamp(instant), "requestedBy": userID})
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var previousProvider, lastError []byte
	var status, channelName, provider, notificationID string
	var key sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT d."status",d."channel_name",d."provider_type",d."provider_idempotency",d."last_error",n."id",n."idempotency_key"`+deliveryJoin+` WHERE d."id"=?`, id).Scan(&status, &channelName, &provider, &previousProvider, &lastError, &notificationID, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, problem(apierror.NotFoundStatus, "NOTIFICATION_DELIVERY_NOT_FOUND", "The delivery was not found.")
	}
	if err != nil {
		return nil, err
	}
	if status != "failed" {
		return nil, notRetryable()
	}
	var failure DeliveryError
	if len(lastError) != 0 && json.Unmarshal(lastError, &failure) == nil && failure.Code == "RECIPIENT_UNSUPPORTED" {
		return nil, problem(apierror.Aborted, "NOTIFICATION_DELIVERY_RETRY_NOT_ALLOWED", "An unsupported recipient must be corrected with a new logical send.")
	}
	channel, ok := s.channels(settings)[channelName]
	if !ok || !channel.Enabled || channel.Type != provider || s.registry.transport(provider) == nil {
		return nil, problem(apierror.Aborted, "NOTIFICATION_TRANSPORT_UNAVAILABLE", "The delivery channel is unavailable or has changed.")
	}
	updated, err := tx.ExecContext(ctx, `UPDATE "notification_deliveries" SET "status"='retrying',"next_run_at"=?,"retry_resolution"=?,"updated_at"=?,"provider_idempotency"=NULL,"last_error"=NULL,"lease_token"=NULL,"lease_expires_at"=NULL
  WHERE "id"=? AND "status"='failed' AND "next_run_at" IS NULL`, now, string(resolution), now, id)
	if err != nil {
		return nil, err
	}
	changed, err := updated.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed == 0 {
		return nil, notRetryable()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "notification_delivery_retry_audits" ("id","delivery_id","resolution","provider_idempotency","created_at") VALUES (?,?,?,?,?)`, uuid.NewString(), id, string(resolution), nullable(string(previousProvider)), now)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	s.statusChanged(notificationID, key.String)
	if err := s.submit(ctx, id); err != nil {
		slog.Warn("Could not submit notification delivery retry", "deliveryId", id)
	}
	s.signal()
	return s.deliveryDetails(ctx, id)
}

func notRetryable() error {
	return problem(apierror.Aborted, "NOTIFICATION_DELIVERY_RETRY_NOT_ALLOWED", "Only failed deliveries can be retried.")
}
