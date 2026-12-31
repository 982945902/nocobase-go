package scheduler

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/language"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/jobs"
	requestlocales "nocobase.local/server/internal/locales"
)

const settingsID = "scheduler.schedules"

var schedulerLocales = []string{"en-US", "de-DE", "es-ES", "fr-FR", "id-ID", "ja-JP", "ko-KR", "pt-BR", "ru-RU", "vi-VN", "zh-CN", "zh-TW"}

var locales = func() language.Matcher {
	tags := make([]language.Tag, 0, len(schedulerLocales))
	for _, locale := range schedulerLocales {
		tags = append(tags, language.MustParse(locale))
	}
	return language.NewMatcher(tags)
}()

func refusal(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "scheduler", Message: message})
}

func scheduleNotFound(id string) error {
	return refusal(apierror.NotFoundStatus, "SCHEDULE_NOT_FOUND", fmt.Sprintf("Schedule %s was not found.", id))
}

func occurrenceNotFound(id string) error {
	return refusal(apierror.NotFoundStatus, "OCCURRENCE_NOT_FOUND", fmt.Sprintf("Run %s was not found.", id))
}

func inactive() error {
	return refusal(apierror.FailedPrecondition, "SCHEDULE_INACTIVE", "This schedule is no longer registered by its code.")
}

func unavailable() error {
	return refusal(apierror.Unavailable, "SCHEDULER_UNAVAILABLE", "The plugin that registers this schedule is not running in this instance.")
}

func access(action string) authorization.Check { return authorization.ActionAccess(settingsID, action) }

type request struct {
	*http.Request
	locale, user string
	permissions  *authorization.Permissions
}

type routeHandler func(request) (object, object, error)

// CredentialResolver resolves a scoped API key. For session requests it should
// return a zero principal and nil permissions so session authentication runs.
type CredentialResolver func(*http.Request) (authorization.Principal, *authorization.Permissions, error)

// Register mounts the scheduler's authenticated routes and permission checks.
// Read and manage are independent grants on scheduler.schedules.
func (s *Service) Register(mux *http.ServeMux, principal func(*http.Request) (authorization.Principal, error), authz *authorization.Service, credential ...CredentialResolver) error {
	if mux == nil || principal == nil || authz == nil || len(credential) > 1 {
		return errors.New("scheduler requires a router, session authentication and authorization")
	}
	var resolveKey CredentialResolver
	if len(credential) == 1 {
		resolveKey = credential[0]
	}
	for _, action := range []string{"read", "manage"} {
		legacy := authorization.Check{Resource: authorization.Resource{Type: "settings", ID: settingsID}, Action: action}
		if err := authz.Register(access(action), authorization.ActionOptions{Aliases: []authorization.Check{legacy}}); err != nil {
			return err
		}
	}
	const schedules = "/api/scheduler/schedules"
	const history = "/api/scheduler/occurrences"
	for _, route := range []struct {
		pattern, action string
		handle          routeHandler
	}{
		{"GET " + schedules, "read", s.listSchedules},
		{"GET " + schedules + "/{scheduleId}", "read", s.detail},
		{"GET " + schedules + "/{scheduleId}/occurrences", "read", s.listOccurrences},
		{"GET " + history, "read", s.listOccurrences},
		{"POST " + schedules + "/{scheduleId}/enable", "manage", s.setEnabled(true)},
		{"POST " + schedules + "/{scheduleId}/disable", "manage", s.setEnabled(false)},
		{"POST " + schedules + "/{scheduleId}/run", "manage", s.run},
		{"POST " + history + "/{occurrenceId}/retry", "manage", s.run},
		{"PATCH /api/scheduler/config", "manage", s.updateSettings},
	} {
		mux.Handle(route.pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Cache-Control", "private, no-store")
			var identity authorization.Principal
			var permissions *authorization.Permissions
			var err error
			if resolveKey != nil {
				identity, permissions, err = resolveKey(r)
				if err != nil {
					return err
				}
			}
			if permissions == nil {
				if identity != (authorization.Principal{}) {
					return apierror.NewHTTP(http.StatusUnauthorized, "Authentication is required.")
				}
				identity, err = principal(r)
				if err != nil {
					return err
				}
				permissions, err = authz.Resolve(r.Context(), identity)
				if err != nil {
					return err
				}
			}
			if !permissions.Can(r.Context(), access(route.action)) {
				if route.action == "read" {
					return refusal(apierror.PermissionDenied, "SCHEDULE_ACCESS_REQUIRED", "Schedule access is required.")
				}
				return refusal(apierror.PermissionDenied, "SCHEDULE_MANAGE_REQUIRED", "Permission to manage Schedules is required.")
			}
			user := ""
			if identity.Type == authorization.UserPrincipal {
				user = identity.ID
			}
			_, locale := language.MatchStrings(locales, requestlocales.Preference(r), s.cfg.DefaultLocale)
			resp, meta, err := route.handle(request{r, schedulerLocales[locale], user, permissions})
			if err != nil {
				return err
			}
			if meta != nil {
				resp["meta"] = meta
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			return json.NewEncoder(w).Encode(resp)
		}))
	}
	return nil
}

func queryIssue(issues *[]apierror.InputIssue, code, message string, path ...any) {
	*issues = append(*issues, apierror.InputIssue{Code: code, Message: message, Path: path})
}

func queryInt(issues *[]apierror.InputIssue, values url.Values, name string, fallback, limit int) int {
	if !values.Has(name) {
		return fallback
	}
	text := strings.TrimSpace(values.Get(name))
	var value float64
	var err error
	if text != "" {
		value, err = strconv.ParseFloat(text, 64)
		if len(text) > 2 && text[0] == '0' && strings.ContainsRune("xXbBoO", rune(text[1])) {
			var integer uint64
			integer, err = strconv.ParseUint(text, 0, 64)
			value = float64(integer)
		}
	}
	switch {
	case err != nil || math.IsNaN(value) || len(values[name]) != 1:
		queryIssue(issues, "invalid_type", "Invalid input: expected number, received NaN", name)
	case math.IsInf(value, 0):
		queryIssue(issues, "invalid_type", "Invalid input: expected number, received number", name)
	case math.Trunc(value) != value || math.Abs(value) > (1<<53)-1:
		queryIssue(issues, "invalid_type", "Invalid input: expected int, received number", name)
	case value < 1:
		queryIssue(issues, "too_small", "Too small: expected number to be >=1", name)
	case value > float64(limit):
		queryIssue(issues, "too_big", fmt.Sprintf("Too big: expected number to be <=%d", limit), name)
	default:
		return int(value)
	}
	return fallback
}

func invalidOption(options []string) string {
	return `Invalid option: expected one of "` + strings.Join(options, `"|"`) + `"`
}

func (s *Service) listSchedules(r request) (object, object, error) {
	q := r.URL.Query()
	var issues []apierror.InputIssue
	page := queryInt(&issues, q, "page", 1, 1000)
	size := queryInt(&issues, q, "pageSize", 20, 100)
	visibility := q.Get("visibility")
	if q.Has("visibility") && (len(q["visibility"]) != 1 || (visibility != "system" && visibility != "business")) {
		queryIssue(&issues, "invalid_value", invalidOption([]string{"system", "business"}), "visibility")
	}
	if len(issues) != 0 {
		return nil, nil, apierror.InvalidInput(issues)
	}
	ctx := r.Context()
	now := time.Now()
	counts, err := s.counts(ctx, now)
	if err != nil {
		return nil, nil, err
	}
	filter := ` WHERE d."app_name"=? AND ` + visibleDefinitions
	args := []any{s.app}
	total := counts["all"]
	if visibility != "" {
		filter += ` AND d."visibility"=?`
		args = append(args, visibility)
		total = counts[visibility]
	}
	offset := (page - 1) * size
	pagination := ` LIMIT ? OFFSET ?`
	if s.oracle {
		pagination = ` OFFSET ? ROWS` + s.limit("?")
		args = append(args, offset, size)
	} else {
		args = append(args, size, offset)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+definitionFields+`,(SELECT count(*) FROM "schedule_occurrences" o
 WHERE o."schedule_id"=d."id" AND o."status"='succeeded') FROM "schedule_definitions" d`+filter+`
 ORDER BY d."lifecycle_state",d."title",d."id"`+pagination, args...)
	if err != nil {
		return nil, nil, err
	}
	data := make([]object, 0, size)
	lastIDs := make([]string, 0, size)
	lastViews := make(map[string]object)
	for rows.Next() {
		var d definition
		var succeeded int64
		if err := rows.Scan(append(d.columns(), &succeeded)...); err != nil {
			rows.Close()
			return nil, nil, err
		}
		view := definitionView(d, now, r.locale, succeeded)
		if d.lastOccurrence != "" {
			lastIDs = append(lastIDs, d.lastOccurrence)
			lastViews[d.id] = view
		}
		data = append(data, view)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(lastIDs) > 0 {
		ids, err := json.Marshal(lastIDs)
		if err != nil {
			return nil, nil, err
		}
		rows, err := s.db.QueryContext(ctx, s.clockCTE()+`SELECT `+s.occurrenceFields()+joinedHistory+`WHERE d."app_name"=? AND o."id" IN (`+s.jsonValues()+`)`, s.stamp(now), s.app, string(ids))
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var last occurrence
			if err := rows.Scan(last.columns()...); err != nil {
				rows.Close()
				return nil, nil, err
			}
			if view := lastViews[last.scheduleID]; view != nil {
				view["lastRun"] = last.lastRunView()
			}
		}
		if err := rows.Close(); err != nil {
			return nil, nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	canManage := r.permissions.Can(ctx, access("manage"))
	jobs, err := s.jobsView(ctx, canManage)
	if err != nil {
		return nil, nil, err
	}
	meta := object{"page": page, "pageSize": size, "total": total, "canManage": canManage, "counts": counts, "jobs": jobs}
	return object{"data": data}, meta, nil
}

func (s *Service) detail(r request) (object, object, error) {
	d, err := s.visibleDefinition(r.Context(), s.db, r.PathValue("scheduleId"))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	view, err := s.scheduleView(r.Context(), d, now, r.locale)
	if err != nil {
		return nil, nil, err
	}
	view["upcomingRuns"] = upcoming(d, 3, now)
	return object{"data": view}, nil, nil
}

var occurrenceStatuses = []string{"pending", "running", "succeeded", "failed", "skipped", "interrupted", "waiting", "cancelled", "timed_out", "triggered"}

func (s *Service) listOccurrences(r request) (object, object, error) {
	query := r.URL.Query()
	var issues []apierror.InputIssue
	id := query.Get("scheduleId")
	if len(query["scheduleId"]) > 1 {
		queryIssue(&issues, "invalid_type", "Invalid input: expected string, received array", "scheduleId")
	} else if query.Has("scheduleId") && id == "" {
		queryIssue(&issues, "too_small", "Too small: expected string to have >=1 characters", "scheduleId")
	}
	statuses := query["status"]
	for index, status := range statuses {
		if !slices.Contains(occurrenceStatuses, status) {
			queryIssue(&issues, "invalid_value", invalidOption(occurrenceStatuses), "status", index)
		}
	}
	trigger := query.Get("triggerType")
	if query.Has("triggerType") && (len(query["triggerType"]) != 1 || (trigger != "scheduled" && trigger != "manual")) {
		queryIssue(&issues, "invalid_value", invalidOption([]string{"scheduled", "manual"}), "triggerType")
	}
	from := timeFilter(&issues, query, "from")
	to := timeFilter(&issues, query, "to")
	size := queryInt(&issues, query, "pageSize", 20, 100)
	var cursor *occurrenceCursor
	if len(query["pageToken"]) > 1 {
		queryIssue(&issues, "invalid_type", "Invalid input: expected string, received array", "pageToken")
	} else if token := query.Get("pageToken"); token != "" {
		cursor = decodeCursor(token)
		if cursor == nil {
			queryIssue(&issues, "custom", "The page token is not one this server issued.", "pageToken")
		}
	}
	if len(issues) == 0 && !to.IsZero() && from.After(to) {
		queryIssue(&issues, "custom", "must not be after `to`.", "from")
	}
	if len(issues) != 0 {
		return nil, nil, apierror.InvalidInput(issues)
	}
	ownSchedule := r.PathValue("scheduleId")
	if ownSchedule != "" {
		id = ownSchedule
	}
	ctx := r.Context()
	if id != "" {
		if _, err := s.visibleDefinition(ctx, s.db, id); err != nil {
			return nil, nil, err
		}
	}
	now := time.Now()
	conditions := []string{`d."app_name"=?`, visibleDefinitions}
	args := []any{s.stamp(now), s.app}
	add := func(condition string, value any) {
		conditions, args = append(conditions, condition), append(args, value)
	}
	if id != "" {
		add(`o."schedule_id"=?`, id)
	}
	if trigger != "" {
		add(`o."trigger_type"=?`, trigger)
	}
	if len(statuses) != 0 {
		values, _ := json.Marshal(statuses)
		add(s.effectiveStatus()+` IN (`+s.jsonValues()+`)`, string(values))
	}
	if !from.IsZero() {
		add(`o."scheduled_at">=?`, s.stamp(from))
	}
	if !to.IsZero() {
		add(`o."scheduled_at"<?`, s.stamp(to))
	}
	if cursor != nil {
		stamp := s.stamp(cursor.planned)
		conditions = append(conditions, `(o."scheduled_at"<? OR (o."scheduled_at"=? AND o."id"<?))`)
		args = append(args, stamp, stamp, cursor.id)
	}
	rows, err := s.db.QueryContext(ctx, s.clockCTE()+`SELECT `+s.occurrenceFields()+`,d."title",d."title_i18n",d."job_name"`+
		joinedHistory+`WHERE `+strings.Join(conditions, " AND ")+` ORDER BY `+s.occurrenceOrder()+s.limit("?"), append(args, size+1)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	data := make([]object, 0, size)
	meta := object{}
	for rows.Next() {
		if len(data) == size {
			last := data[size-1]
			value := []any{"runs", last["scheduledAt"], last["id"]}
			encoded, _ := json.Marshal(value)
			meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString(encoded)
			break
		}
		var o occurrence
		var title, titleLabel, jobName string
		if err := rows.Scan(append(o.columns(), &title, (*textValue)(&titleLabel), (*textValue)(&jobName))...); err != nil {
			return nil, nil, err
		}
		view := o.view(now)
		if ownSchedule == "" {
			view["scheduleTitle"] = label(titleLabel, firstNonempty(title, jobName, o.scheduleID), r.locale)
		}
		data = append(data, view)
	}
	return object{"data": data}, meta, rows.Err()
}

func timeFilter(issues *[]apierror.InputIssue, values url.Values, field string) time.Time {
	if !values.Has(field) {
		return time.Time{}
	}
	text := values.Get(field)
	value, err := time.Parse(time.RFC3339Nano, text)
	if len(values[field]) != 1 {
		queryIssue(issues, "invalid_type", "Invalid input: expected string, received array", field)
	} else if err != nil || strings.ContainsRune(text, ',') {
		queryIssue(issues, "invalid_format", "Invalid ISO datetime", field)
	} else {
		return value
	}
	return time.Time{}
}

type occurrenceCursor struct {
	planned time.Time
	id      string
}

func decodeCursor(token string) *occurrenceCursor {
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(token, "="))
	var value []*string
	if err != nil || json.Unmarshal(decoded, &value) != nil || len(value) != 3 ||
		value[0] == nil || *value[0] != "runs" || value[1] == nil || value[2] == nil {
		return nil
	}
	planned := parseDate(*value[1])
	if planned.IsZero() {
		return nil
	}
	return &occurrenceCursor{planned: planned, id: *value[2]}
}

func (s *Service) setEnabled(enabled bool) routeHandler {
	return func(r request) (object, object, error) {
		ctx := r.Context()
		id := r.PathValue("scheduleId")
		d, err := s.visibleDefinition(ctx, s.db, id)
		if err != nil {
			return nil, nil, err
		}
		job, registered := s.callback(d)
		err = s.writeTx(ctx, func(tx *sql.Tx) error {
			current, err := s.visibleDefinition(ctx, tx, id)
			if err != nil {
				return err
			}
			if !current.pausable {
				return refusal(apierror.PermissionDenied, "SCHEDULE_OPERATION_DISABLED", "This schedule cannot be switched on or off: its code does not set meta.pausable.")
			}
			if current.lifecycle != "active" {
				return inactive()
			}
			if !registered || job.hash != current.hash {
				return unavailable()
			}
			d = current
			d.enabled = enabled
			now := time.Now()
			var next time.Time
			if enabled {
				next = parseDate(d.nextRun)
				if next.IsZero() {
					next = firstFiring(d, now)
				}
			}
			_, err = tx.ExecContext(ctx, `UPDATE "schedule_definitions" SET "enabled"=?,"next_run_at"=?,"updated_at"=? WHERE "id"=?`, s.boolean(enabled), s.optionalStamp(next), s.stamp(now), id)
			d.nextRun = ""
			if !next.IsZero() {
				d.nextRun = date(next)
			}
			return err
		})
		if err != nil {
			return nil, nil, err
		}
		if enabled {
			s.signal()
		}
		view, err := s.scheduleView(ctx, d, time.Now(), r.locale)
		return object{"data": view}, nil, err
	}
}

func (s *Service) run(r request) (object, object, error) {
	receipt, err := s.enqueue(r.Context(), r.PathValue("scheduleId"), r.PathValue("occurrenceId"), r.user)
	return object{"data": receipt}, nil, err
}

func (s *Service) jobsView(ctx context.Context, canManage bool) (object, error) {
	settings, err := s.settings(ctx, canManage)
	if err != nil {
		return nil, err
	}
	view := s.jobsConfigurationView()
	s.mu.RLock()
	describe := s.queueProvider
	s.mu.RUnlock()
	queueStatus := "unreachable"
	var queues []jobs.QueueDescription
	if describe != nil {
		queues = describe()
		queueStatus = "reachable"
	}
	if queues == nil {
		queues = []jobs.QueueDescription{}
	}
	backendStatus := "reachable"
	if err := s.db.PingContext(ctx); err != nil {
		backendStatus = "unreachable"
	}
	view["queueStatus"], view["backendStatus"] = queueStatus, backendStatus
	view["queues"], view["settings"] = queues, settings
	return view, nil
}

func (s *Service) jobsConfigurationView() object {
	selected, _ := s.jobBackends[s.schedulerBackend].(map[string]any)
	adapter, _ := selected["adapter"].(string)
	adapter = firstNonempty(adapter, "memory")
	view := object{"configuration": nullable(s.schedulerBackend), "selectedBy": s.selectedBy,
		"adapter": adapter, "multiInstance": adapter != "memory", "concurrency": backendCount(selected["concurrency"]),
		"attempts": backendCount(selected["attempts"])}
	if adapter == "memory" {
		persistence, _ := selected["persistence"].(map[string]any)
		directory, _ := persistence["path"].(string)
		if directory != "" {
			directory, _ = filepath.Abs(directory)
		} else if s.cfg.Paths.Storage != "" {
			directory = filepath.Join(s.cfg.Paths.Storage, "jobs")
		}
		if directory != "" && s.cfg.Paths.Code != "" {
			if relative, err := filepath.Rel(s.cfg.Paths.Code, directory); err == nil && relative != "." && !strings.HasPrefix(relative, "..") && !filepath.IsAbs(relative) {
				view["persistencePath"] = filepath.ToSlash(relative)
			}
		}
	} else {
		namespace, _ := selected["namespace"].(string)
		view["namespace"] = firstNonempty(namespace, s.app)
		putString(view, "connection", backendAddress(selected))
	}
	return view
}

func backendCount(value any) int {
	switch n := value.(type) {
	case int:
		if n > 0 {
			return n
		}
	case int64:
		if n > 0 && int64(int(n)) == n {
			return int(n)
		}
	case float64:
		if n > 0 && float64(int(n)) == n {
			return int(n)
		}
	}
	return 1
}

func backendAddress(selected object) string {
	connection, _ := selected["connection"].(map[string]any)
	address, _ := selected["url"].(string)
	if address == "" {
		address, _ = connection["url"].(string)
	}
	if address != "" {
		parsed, err := url.Parse(address)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return ""
		}
		parsed.User, parsed.RawQuery, parsed.Fragment, parsed.RawFragment, parsed.ForceQuery = nil, "", "", "", false
		return parsed.String()
	}
	host, _ := connection["host"].(string)
	if host == "" {
		return ""
	}
	switch port := connection["port"].(type) {
	case int, int64, float64, string:
		return fmt.Sprintf("%s:%v", host, port)
	}
	return host
}
