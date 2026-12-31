// Package mail implements the application mail workspace and its persisted jobs.
package mail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/secrets"
)

type obj = map[string]any

type service struct {
	*host.Host
	keys      secrets.Keyring
	storeKeys secrets.Keyring
	postgres  bool
	mysql     bool
	oracle    bool
	sql       sqlWriter
	wakeOutbox chan struct{}
	pruneFolders func(context.Context, *FolderPrune) error
	removeBatch func(context.Context, *Removal) (bool, error)
	wakeRemoval chan struct{}
}
type request struct {
	*http.Request
	w       http.ResponseWriter
	actor   string
	acl     *authorization.Permissions
	managed bool
}
type handler func(request) error

type route struct {
	method, path string
	run          handler
}

const (
	workspace       = "mail.workspace"
	team            = "mail.team"
	admin           = "mail.admin"
	configure       = "mail.settings"
	timestampLayout = "2006-01-02T15:04:05.000Z"
)

func newService(h *host.Host) (*service, error) {
	keys, err := secrets.New(h.Config.SecretKeys, "@nocobase/app-plugin-mail/credentials")
	if err != nil {
		return nil, err
	}
	storeKeys, err := secrets.New(h.Config.SecretKeys, "@nocobase/app-plugin-config/entry")
	if err != nil {
		return nil, err
	}
	oracle := database.IsOracle(h.DB)
	return &service{Host: h, keys: keys, storeKeys: storeKeys, postgres: database.IsPostgres(h.DB), mysql: database.IsMySQL(h.DB), oracle: oracle, sql: wrapMailConn(h.DB, oracle)}, nil
}

func Register(mux *http.ServeMux, h *host.Host) error {
	s, err := newService(h)
	if err != nil {
		return err
	}
	return s.register(mux)
}

func (s *service) register(mux *http.ServeMux) error {
	h := s.Host
	for _, entry := range []struct {
		id, action           string
		scoped, human, high  bool
		legacyType, legacyID string
	}{
		{workspace, "use", true, false, false, "", ""}, {workspace, "send", true, false, false, "", ""},
		{team, "view", true, false, false, "mail", "mail.management"}, {team, "process", true, false, false, "mail", "mail.management"},
		{admin, "read", true, false, false, "settings", admin}, {admin, "manage", true, false, false, "settings", admin},
		{configure, "manage", true, false, true, "", ""},
	} {
		options := authorization.ActionOptions{CredentialAllowed: entry.scoped, HumanOnly: entry.human, HighRisk: entry.high}
		if entry.legacyType != "" {
			options.Aliases = []authorization.Check{{Resource: authorization.Resource{Type: entry.legacyType, ID: entry.legacyID}, Action: entry.action}}
		}
		if err := h.Authz.Register(authorization.ActionAccess(entry.id, entry.action), options); err != nil {
			return err
		}
	}
	for _, page := range []string{workspace, team, "settings.mail"} {
		if err := h.Authz.Register(authorization.PageAccess(page), authorization.ActionOptions{}); err != nil {
			return err
		}
	}
	if h.Sockets != nil {
		if _, err := h.Sockets.DefineTopic(mailTopic, realtime.TopicOptions{Audience: realtime.AudienceUser}); err != nil {
			return err
		}
	}
	add := func(resource, action string, personal, managed bool, routes ...route) {
		for _, rt := range routes {
			mux.HandleFunc(rt.method+" /api"+rt.path, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
				w.Header().Set("Cache-Control", "no-store")
				if r.Method == http.MethodHead {
					return apierror.NewHTTP(404, "Not found")
				}
				var acl *authorization.Permissions
				var err error
				if h.Permissions == nil {
					acl, err = h.Person(r)
				} else {
					acl, err = h.Permissions(r)
				}
				if err != nil {
					return err
				}
				if acl == nil {
					acl, err = h.Person(r)
					if err != nil {
						return err
					}
				}
				if personal && acl.IsCredential() {
					return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "API_KEY_SESSION_FORBIDDEN", Domain: "apiKeys", Message: "This operation requires a signed-in session."})
				}
				if err := acl.Require(r.Context(), authorization.ActionAccess(resource, action)); err != nil {
					return err
				}
				return rt.run(request{Request: r, w: w, actor: acl.Principal().ID, acl: acl, managed: managed})
			}))
		}
	}
	add(workspace, "use", true, false,
		route{"GET", "/me/mail/providers", s.listProviders}, route{"GET", "/me/mail/accounts", s.listAccounts}, route{"POST", "/me/mail/accounts/connect", s.connectAccount},
		route{"PATCH", "/me/mail/accounts/{accountId}", s.updateAccount}, route{"DELETE", "/me/mail/accounts/{accountId}", s.deleteAccount},
		route{"POST", "/me/mail/accounts/{accountId}/previewSyncFolders", s.previewFolders}, route{"GET", "/me/mail/accounts/{accountId}/folders", s.listFolders},
		route{"POST", "/me/mail/accounts/{accountId}/sync", s.startSync}, route{"GET", "/me/mail/syncRuns/{syncRunId}", s.getSync},
		route{"GET", "/me/mail/accounts/{accountId}/identities", s.listIdentities}, route{"PATCH", "/me/mail/accounts/{accountId}/identities/{identityId}", s.updateIdentity},
		route{"GET", "/me/mail/accounts/{accountId}/signatures", s.listSignatures}, route{"POST", "/me/mail/accounts/{accountId}/signatures", s.saveSignature},
		route{"PATCH", "/me/mail/accounts/{accountId}/signatures/{signatureId}", s.saveSignature}, route{"DELETE", "/me/mail/accounts/{accountId}/signatures/{signatureId}", s.deleteSignature},
		route{"POST", "/me/mail/authorizations", s.startAuthorization},
		route{"GET", "/me/mail/templates", s.namedRecords("template")}, route{"POST", "/me/mail/templates", s.namedRecords("template")},
		route{"PATCH", "/me/mail/templates/{templateId}", s.namedRecords("template")}, route{"DELETE", "/me/mail/templates/{templateId}", s.namedRecords("template")},
		route{"GET", "/me/mail/labels", s.namedRecords("label")}, route{"POST", "/me/mail/labels", s.namedRecords("label")},
		route{"PATCH", "/me/mail/labels/{labelId}", s.namedRecords("label")}, route{"DELETE", "/me/mail/labels/{labelId}", s.namedRecords("label")},
	)
	add(workspace, "use", false, false,
		route{"GET", "/mail/messages", s.listMessages}, route{"GET", "/mail/conversations", s.listMessages}, route{"GET", "/mail/messages/count", s.listMessages},
		route{"GET", "/mail/messages/countUnread", s.listMessages}, route{"GET", "/mail/accounts/{accountId}/conversations/{conversationId}/messages", s.listMessages},
		route{"GET", "/mail/accounts/{accountId}/messages/{messageId}", s.getMessage}, route{"PATCH", "/mail/accounts/{accountId}/messages/{messageId}", s.updateMessage},
		route{"DELETE", "/mail/accounts/{accountId}/messages/{messageId}", s.deleteMessage}, route{"POST", "/mail/accounts/{accountId}/messages/{messageId}/modifyLabels", s.modifyLabels},
		route{"POST", "/mail/accounts/{accountId}/messages/{messageId}/move", s.moveMessage}, route{"POST", "/mail/accounts/{accountId}/messages/{messageId}/retryContent", s.retryContent},
		route{"POST", "/mail/accounts/{accountId}/messages/{messageId}/resolveDraftConflict", s.resolveDraftConflict},
		route{"GET", "/mail/accounts/{accountId}/messages/{messageId}/original", s.downloadOriginal},
		route{"GET", "/mail/accounts/{accountId}/messages/{messageId}/attachments/{attachmentId}", s.downloadMessageAttachment},
		route{"POST", "/mail/attachments", s.uploadAttachment}, route{"GET", "/mail/attachments/{attachmentId}", s.downloadAttachment},
		route{"POST", "/mail/messages/saveDraft", s.saveDraft},
		route{"GET", "/mail/syncRuns", s.listSyncRuns}, route{"POST", "/mail/syncRuns/{syncRunId}/retry", s.retrySync}, route{"POST", "/mail/syncRuns/{syncRunId}/cancel", s.cancelSync},
		route{"GET", "/mail/submissions", s.listSubmissions},
	)
	add(workspace, "send", false, false, route{"POST", "/mail/messages/send", s.send}, route{"POST", "/mail/messages/sendBulk", s.send},
		route{"POST", "/mail/submissions/{submissionId}/retry", s.retrySubmission}, route{"POST", "/mail/submissions/{submissionId}/cancel", s.cancelSubmission})
	add(team, "view", false, true, route{"GET", "/mail/management/accounts", s.listAccounts}, route{"GET", "/mail/management/accounts/{accountId}/folders", s.listFolders},
		route{"GET", "/mail/management/messages", s.listMessages}, route{"GET", "/mail/management/accounts/{accountId}/messages/{messageId}", s.getMessage},
		route{"GET", "/mail/management/accounts/{accountId}/messages/{messageId}/attachments/{attachmentId}", s.downloadMessageAttachment})
	add(team, "process", false, true, route{"POST", "/mail/management/messages/batchApply", s.batchApply})
	add(admin, "read", false, true, route{"GET", "/mail/settings/overview", s.overview}, route{"GET", "/mail/settings/accounts", s.listAccounts},
		route{"GET", "/mail/settings/syncRuns", s.listSyncRuns}, route{"GET", "/mail/settings/submissions", s.listSubmissions})
	add(admin, "manage", false, true, route{"POST", "/mail/settings/syncRuns/{syncRunId}/retry", s.retrySync}, route{"POST", "/mail/settings/syncRuns/{syncRunId}/cancel", s.cancelSync},
		route{"POST", "/mail/settings/submissions/{submissionId}/retry", s.retrySubmission}, route{"POST", "/mail/settings/submissions/{submissionId}/cancel", s.cancelSubmission})
	add(configure, "manage", false, true, route{"POST", "/mail/settings/providers", s.changeProvider}, route{"PATCH", "/mail/settings/providers/{providerName}", s.changeProvider},
		route{"DELETE", "/mail/settings/providers/{providerName}", s.changeProvider}, route{"PATCH", "/mail/settings/runtime", s.changeRuntime})
	s.registerCallbacks(mux, s.oauthCallback, s.pushWebhook)
	return nil
}

const mailTopic = "mail:messages"

func (s *service) changed(ctx context.Context, user string) {
	if s.Sockets == nil || user == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_, _ = s.Sockets.Publish(ctx, mailTopic, obj{"kind": "mail.changed"}, realtime.PublishOptions{UserID: user})
}
func (r request) data(status int, v any) error { return respond(r.w, status, obj{"data": v}) }
func (r request) list(items []obj) error       { return r.page(items, obj{"total": len(items)}) }
func (r request) page(items []obj, meta obj) error {
	return respond(r.w, 200, obj{"data": items, "meta": meta})
}
func (r request) empty() error { r.w.WriteHeader(204); return nil }
func (r request) body(out any) error {
	dec := json.NewDecoder(http.MaxBytesReader(r.w, r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return apierror.NewHTTP(413, "Mail request is too large.")
		}
		return invalid("", "Invalid mail request.")
	}
	if dec.Decode(new(any)) != io.EOF {
		return invalid("", "Invalid mail request.")
	}
	return nil
}

func respond(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}
func refusal(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "mail", Message: message})
}
func invalid(field, message string) error {
	options := apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_MAIL_REQUEST", Domain: "mail", Message: message}
	if field != "" {
		options.FieldViolations = []apierror.FieldViolation{{Field: field, Description: message}}
	}
	return apierror.New(options)
}
func missing(kind string) error {
	return refusal(apierror.NotFoundStatus, "MAIL_"+strings.ToUpper(strings.ReplaceAll(kind, " ", "_"))+"_NOT_FOUND", "Mail "+kind+" was not found.")
}
func newID() string             { return uuid.NewString() }
func isID(v string) bool        { _, err := uuid.Parse(v); return err == nil && len(v) == 36 }
func now() database.UTCDateTime { return future(0) }
func future(d time.Duration) database.UTCDateTime {
	return database.UTCDateTime(time.Now().Add(d).UTC().Format(timestampLayout))
}
func optionalTime(stamp string) any {
	if stamp == "" {
		return nil
	}
	return database.UTCDateTime(stamp)
}
func encode(v any) string {
	value, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(value)
}
func text(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case []byte:
		return string(value)
	case time.Time:
		return value.UTC().Format(timestampLayout)
	case json.Number:
		return string(value)
	case database.UTCDateTime:
		return string(value)
	}
	return ""
}
func boolean(v any) bool {
	switch value := v.(type) {
	case bool:
		return value
	case int64:
		return value != 0
	case int:
		return value != 0
	case string:
		return value == "1" || value == "true"
	}
	return false
}
func number(v any) int {
	switch value := v.(type) {
	case int:
		return value
	case int64:
		return int(value)
	case int32:
		return int(value)
	case uint64:
		return int(value)
	case float64:
		return int(value)
	}
	return 0
}
func firstNonblank(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func object(v any) obj {
	if record, ok := v.(map[string]any); ok {
		return record
	}
	return nil
}
func jsonValue(v any, fallback any) any {
	if v == nil {
		return fallback
	}
	var result any
	if err := json.Unmarshal([]byte(text(v)), &result); err != nil {
		return fallback
	}
	return result
}
func fields(row obj, keys ...string) obj {
	out := obj{}
	for _, key := range keys {
		v := row[key]
		if v == nil {
			continue
		}
		if stamp, ok := v.(time.Time); ok {
			v = text(stamp)
		}
		out[camel(key)] = v
	}
	return out
}
func camel(s string) string {
	sections := strings.Split(s, "_")
	for i := 1; i < len(sections); i++ {
		sections[i] = strings.ToUpper(sections[i][:1]) + sections[i][1:]
	}
	return strings.Join(sections, "")
}
func (r request) integer(key string, fallback, minValue, maxValue int) (int, error) {
	v := r.URL.Query().Get(key)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minValue || n > maxValue {
		return 0, invalid(key, "Invalid "+key+".")
	}
	return n, nil
}
func (r request) flag(key string) (*bool, error) {
	switch r.URL.Query().Get(key) {
	case "":
		return nil, nil
	case "true":
		v := true
		return &v, nil
	case "false":
		v := false
		return &v, nil
	default:
		return nil, invalid(key, "Invalid "+key+".")
	}
}

type reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readRows(ctx context.Context, c reader, query string, args ...any) ([]obj, error) {
	rows, err := c.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	result := make([]obj, 0)
	_, oracle := c.(oracleMailConn)
	var types []*sql.ColumnType
	if oracle {
		types, err = rows.ColumnTypes()
		if err != nil {
			return nil, err
		}
	}
	values := make([]any, len(columns))
	ptrs := make([]any, len(columns))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		item := make(obj, len(columns))
		for i, key := range columns {
			value := values[i]
			if data, ok := value.([]byte); ok {
				value = string(data)
			}
			if oracle {
				key = strings.ToLower(key)
				if raw, ok := value.(string); ok && types[i].DatabaseTypeName() == "NUMBER" {
					if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
						value = n
					}
				}
				if value != nil && oracleMailBooleans[key] {
					value = boolean(value)
				} else if value == "\x00" {
					value = ""
				}
			}
			item[key] = value
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
func readOne(ctx context.Context, c reader, query string, args ...any) (obj, error) {
	rows, err := readRows(ctx, c, query, args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }
func (s *service) atomic(ctx context.Context, fn func(sqlWriter) error) error {
	return atomic(ctx, s.DB, func(tx *sql.Tx) error {
		return fn(wrapMailConn(tx, s.oracle))
	})
}

func atomic(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
