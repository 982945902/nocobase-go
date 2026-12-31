package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const (
	retentionField = "retentionDays"
	maxField       = "maxOccurrencesPerSchedule"
	autoPruneField = "autoPrune"
)

var settingsPaths = []string{"scheduler." + retentionField, "scheduler." + maxField}

func (s *Service) loadSettings(ctx context.Context) (config.StoreSnapshot, error) {
	if !s.cfg.StoreEnabled() {
		return config.StoreSnapshot{}, nil
	}
	return config.LoadStore(ctx, s.db, settingsPaths)
}

func (s *Service) settings(ctx context.Context, canManage bool) (object, error) {
	snapshot, err := s.loadSettings(ctx)
	if err != nil {
		return nil, err
	}
	return s.settingsView(snapshot, canManage), nil
}

func (s *Service) settingsView(snapshot config.StoreSnapshot, canManage bool) object {
	view := object{}
	putString(view, "revision", snapshot.Revision)
	for _, field := range []string{retentionField, maxField, autoPruneField} {
		value, source, item, stored := s.settingValue(snapshot, field)
		setting := object{"value": value, "source": source, "stored": stored, "editable": false}
		if source == "environment" {
			putString(setting, "env", item.Variable)
		}
		reason := ""
		switch {
		case field == autoPruneField:
			reason = "notWritable"
		case item.Locked:
			reason = "locked"
		case source == "environment":
			reason = "shadowedByEnv"
		case !s.cfg.StoreEnabled():
			reason = "storeDisabled"
		case !canManage:
			reason = "permission"
		default:
			setting["editable"] = true
		}
		putString(setting, "readonlyReason", reason)
		view[field] = setting
	}
	return view
}

func (s *Service) settingValue(snapshot config.StoreSnapshot, field string) (any, string, config.Setting, bool) {
	path := "scheduler." + field
	item := s.cfg.Setting(path)
	entry, stored := snapshot.Entries[path]
	source := "default"
	if item.Source == "deployment" {
		source = "config"
	} else if item.Source == "env" {
		source = "environment"
	}
	defaults := s.cfg.SchedulerConfig()
	var value any = defaults.AutoPrune
	switch field {
	case retentionField:
		value = defaults.RetentionDays
	case maxField:
		value = defaults.MaxOccurrencesPerSchedule
	}
	if stored && !entry.Sealed && source != "environment" && !item.Locked && field != autoPruneField {
		if n, ok := settingNumber(field, entry.Value); ok {
			value, source = n, "store"
		}
	}
	return value, source, item, stored
}

func settingNumber(field string, value json.RawMessage) (int, bool) {
	var n float64
	if len(value) == 0 || string(value) == "null" || json.Unmarshal(value, &n) != nil {
		return 0, false
	}
	low, high := settingBounds(field)
	if n < float64(low) || n > float64(high) || float64(int(n)) != n {
		return 0, false
	}
	return int(n), true
}

func settingBounds(field string) (int, int) {
	if field == maxField {
		return 100, 50000
	}
	return 1, 3650
}

func settingsJSONType(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "undefined"
	}
	switch raw[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

func readSettingsPatch(r *http.Request) (string, map[string]int, []string, error) {
	var revisionRaw, retentionRaw, maxRaw, restoreRaw json.RawMessage
	var extras []string
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media == "application/json" || strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json") {
		const maxBody = 64 << 10
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil || len(body) > maxBody || !json.Valid(body) {
			return "", nil, nil, apierror.NewHTTP(http.StatusBadRequest, "Malformed JSON in request body")
		}
		body = bytes.TrimSpace(body)
		if received := settingsJSONType(body); received != "object" {
			return "", nil, nil, apierror.InvalidInput([]apierror.InputIssue{{Code: "invalid_type", Message: "Invalid input: expected object, received " + received}})
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		_, _ = decoder.Token()
		for decoder.More() {
			key, _ := decoder.Token()
			name := key.(string)
			var raw json.RawMessage
			_ = decoder.Decode(&raw)
			switch name {
			case "revision":
				revisionRaw = raw
			case retentionField:
				retentionRaw = raw
			case maxField:
				maxRaw = raw
			case "restore":
				restoreRaw = raw
			default:
				if quoted := `"` + name + `"`; !slices.Contains(extras, quoted) {
					extras = append(extras, quoted)
				}
			}
		}
	}

	var issues []apierror.InputIssue
	var revision string
	if received := settingsJSONType(revisionRaw); received != "string" {
		queryIssue(&issues, "invalid_type", "Invalid input: expected string, received "+received, "revision")
		if received == "array" && len(bytes.TrimSpace(revisionRaw[1:len(revisionRaw)-1])) == 0 {
			queryIssue(&issues, "too_small", "Too small: expected array to have >=1 items", "revision")
		}
	} else {
		_ = json.Unmarshal(revisionRaw, &revision)
		if revision == "" {
			queryIssue(&issues, "too_small", "Too small: expected string to have >=1 characters", "revision")
		}
	}
	changes := make(map[string]int, 2)
	for _, item := range []struct {
		field string
		raw   json.RawMessage
	}{{retentionField, retentionRaw}, {maxField, maxRaw}} {
		if len(item.raw) == 0 {
			continue
		}
		if received := settingsJSONType(item.raw); received != "number" {
			queryIssue(&issues, "invalid_type", "Invalid input: expected number, received "+received, item.field)
			continue
		}
		n, _ := strconv.ParseFloat(string(item.raw), 64)
		if math.IsInf(n, 0) {
			received := "Infinity"
			if math.Signbit(n) {
				received = "-Infinity"
			}
			queryIssue(&issues, "invalid_type", "Invalid input: expected number, received "+received, item.field)
			continue
		}
		if math.Trunc(n) != n {
			queryIssue(&issues, "invalid_type", "Invalid input: expected int, received number", item.field)
			continue
		}
		const safeInt = 9007199254740991
		if n < -safeInt {
			queryIssue(&issues, "too_small", "Too small: expected int to be >=-9007199254740991", item.field)
		} else if n > safeInt {
			queryIssue(&issues, "too_big", "Too big: expected int to be <=9007199254740991", item.field)
		}
		low, high := settingBounds(item.field)
		switch {
		case n < float64(low):
			queryIssue(&issues, "too_small", fmt.Sprintf("Too small: expected number to be >=%d", low), item.field)
		case n > float64(high):
			queryIssue(&issues, "too_big", fmt.Sprintf("Too big: expected number to be <=%d", high), item.field)
		default:
			changes[item.field] = int(n)
		}
	}
	var restore []string
	switch string(restoreRaw) {
	case "":
	case "true":
		restore = []string{retentionField, maxField}
	default:
		if json.Unmarshal(restoreRaw, &restore) != nil || restore == nil {
			queryIssue(&issues, "invalid_union", "Invalid input", "restore")
			break
		}
		for _, field := range restore {
			if field != retentionField && field != maxField {
				queryIssue(&issues, "invalid_union", "Invalid input", "restore")
				break
			}
		}
	}
	if len(extras) > 0 {
		label := "Unrecognized key: "
		if len(extras) > 1 {
			label = "Unrecognized keys: "
		}
		issues = append(issues, apierror.InputIssue{Code: "unrecognized_keys", Message: label + strings.Join(extras, ", ")})
	}
	if len(issues) > 0 {
		return "", nil, nil, apierror.InvalidInput(issues)
	}
	return revision, changes, restore, nil
}

func (s *Service) updateSettings(r request) (object, object, error) {
	revision, changes, restore, err := readSettingsPatch(r.Request)
	if err != nil {
		return nil, nil, err
	}
	var conflicts []apierror.FieldViolation
	for _, field := range restore {
		if _, exists := changes[field]; exists {
			conflicts = append(conflicts, apierror.FieldViolation{Field: field, Description: "is both restored and changed."})
		}
	}
	if len(conflicts) != 0 {
		return nil, nil, apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "scheduler", Reason: "INVALID_SETTINGS",
			Message: "Restore a setting or change it, not both.", FieldViolations: conflicts})
	}
	if !s.cfg.StoreEnabled() {
		return nil, nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "config", Reason: "CONFIG_STORE_DISABLED",
			Message: "The application has no writable configuration store."})
	}
	effect := "now"
	snapshot, err := config.UpdateStore(r.Context(), s.db, settingsPaths, revision, firstNonempty(r.user, "unknown"), func(snapshot config.StoreSnapshot) (map[string]json.RawMessage, error) {
		patch := make(map[string]json.RawMessage, 2)
		var locked []string
		for _, field := range []string{retentionField, maxField} {
			want, change := changes[field]
			restoreField := slices.Contains(restore, field)
			if !change && !restoreField {
				continue
			}
			path := "scheduler." + field
			value, _, setting, stored := s.settingValue(snapshot, field)
			base := setting.BaseValue
			if base == nil {
				base = 90
				if field == maxField {
					base = 1000
				}
			}
			saved, _ := settingNumber(field, snapshot.Entries[path].Value)
			if restoreField || want == base {
				if !stored {
					if change && setting.Source == "env" && value != want {
						effect = "shadowed"
					}
					continue
				}
				patch[path] = nil
			} else {
				if value == want && (!stored || saved == want) {
					continue
				}
				patch[path], _ = json.Marshal(want)
			}
			if setting.Locked {
				locked = append(locked, path)
			}
			if setting.Source == "env" {
				effect = "shadowed"
			}
		}
		if len(locked) != 0 {
			return nil, apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "config", Reason: "CONFIG_PATH_NOT_WRITABLE",
				Message: "One or more configuration paths are read-only.", Metadata: object{"paths": locked}})
		}
		return patch, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return object{"data": object{"settings": s.settingsView(snapshot, true), "takesEffect": effect}}, nil, nil
}

func (s *Service) prune(ctx context.Context) (object, error) {
	snapshot, err := s.loadSettings(ctx)
	if err != nil {
		return nil, err
	}
	retention, _, _, _ := s.settingValue(snapshot, retentionField)
	maxRuns, _, _, _ := s.settingValue(snapshot, maxField)
	keepDays, keepRuns := retention.(int), maxRuns.(int)
	now := time.Now()
	stamp := s.stamp(now)
	closed, err := s.pruneBatches(ctx, `UPDATE "schedule_occurrences" SET "status"='interrupted',"reason"='lease-expired',
 "finished_at"=?,"updated_at"=?,"lease_token"=NULL,"lease_expires_at"=NULL`, s.clockCTE()+`SELECT o."id"`+joinedHistory+`
 WHERE d."app_name"=? AND `+s.lostLease(), stamp, stamp, stamp, s.app)
	if err != nil {
		return nil, err
	}
	pending, err := s.pruneBatches(ctx, `UPDATE "schedule_occurrences" SET "status"='interrupted',"reason"='never-started',"finished_at"=?,"updated_at"=?`,
		`SELECT o."id"`+joinedHistory+`WHERE d."app_name"=? AND o."status"='pending' AND o."created_at"<?`, stamp, stamp, s.app, s.stamp(now.Add(-24*time.Hour)))
	if err != nil {
		return nil, err
	}
	const deleteOccurrences = `DELETE FROM "schedule_occurrences"`
	expired, err := s.pruneBatches(ctx, deleteOccurrences, `SELECT o."id"`+joinedHistory+`
 WHERE d."app_name"=? AND o."status" NOT IN ('running','pending') AND o."scheduled_at"<?`, s.app, s.stamp(now.UTC().AddDate(0, 0, -keepDays)))
	if err != nil {
		return nil, err
	}
	over, err := s.pruneBatches(ctx, deleteOccurrences, `SELECT "id" FROM (SELECT o."id",row_number() OVER (PARTITION BY o."schedule_id" ORDER BY `+s.occurrenceOrder()+`) AS row_num`+joinedHistory+`
 WHERE d."app_name"=? AND o."status" NOT IN ('running','pending','failed','interrupted')) ranked WHERE row_num>?`, s.app, keepRuns)
	return object{"retentionDays": keepDays, "maxOccurrencesPerSchedule": keepRuns, "deletedExpired": expired, "deletedOverLimit": over, "closedRuns": closed + pending}, err
}

func (s *Service) pruneBatches(ctx context.Context, mutation, selectIDs string, args ...any) (int64, error) {
	// The derived table's LIMIT forces materialization on MySQL-family engines,
	// which permit reading the target table from a materialized derived table.
	statement := mutation + ` WHERE "id" IN (SELECT "id" FROM (` + selectIDs + s.limit("500") + `) batch)`
	var total int64
	for {
		var count int64
		if err := s.writeTx(ctx, func(tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, statement, args...)
			if err != nil {
				return err
			}
			count, err = result.RowsAffected()
			return err
		}); err != nil {
			return total, err
		}
		total += count
		if count < 500 {
			return total, nil
		}
	}
}
