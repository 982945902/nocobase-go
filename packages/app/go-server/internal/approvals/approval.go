package approvals

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/runtimemodules"
	"nocobase.local/server/internal/script"
)

//go:embed expressions.ts
var expressionSource string

const lifecycleName = "approvalFlows:document:v1"
const lifecycleKey = "approvalFlows:document"
const flowsResource = "approvalFlows.flows"
const documentsResource = "approvalFlows.documents"

var keyPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

type object = map[string]any

type service struct {
	host            *host.Host
	standalone      bool
	mode            string
	conditions      script.Program
	conditionSyntax script.Program
	modules         *runtimemodules.Compiler
	drive           *drive.Service
	notices         *notification.Service
	jobs            *approvalJobs
	hooks           sync.Map
	hookHost        HookServices
	outbox          HookOutbox
	outboxName      string
	functions       *functions.Registry
	catalogMu       sync.Mutex
	catalogVersion  string
	catalogValue    *collection.Catalog
}

type viewer struct {
	id, locale  string
	permissions *authorization.Permissions
	personal    bool
	zone        *time.Location
	catalog     *collection.Catalog
	scopes      map[authorization.Check]authorization.RecordPolicy
}

func (v viewer) can(ctx context.Context, resource, action string) bool {
	return v.permissions.Can(ctx, authorization.ActionAccess(resource, action))
}

func Register(mux *http.ServeMux, h *host.Host) error { return RegisterWithCompiler(mux, h, nil) }

func RegisterWithCompiler(mux *http.ServeMux, h *host.Host, compiler *runtimemodules.Compiler, notices ...*notification.Service) error {
	return RegisterWithHookServices(mux, h, compiler, nil, notices...)
}

func RegisterWithHookServices(mux *http.ServeMux, h *host.Host, compiler *runtimemodules.Compiler, hookHost HookServices, notices ...*notification.Service) error {
	return register(mux, h, compiler, hookHost, nil, nil, notices...)
}

type Directory struct {
	service *service
}

func (d *Directory) RegisterWithFunctions(mux *http.ServeMux, h *host.Host, compiler *runtimemodules.Compiler, hookHost HookServices, registry *functions.Registry, notices ...*notification.Service) error {
	return register(mux, h, compiler, hookHost, registry, d, notices...)
}

func register(mux *http.ServeMux, h *host.Host, compiler *runtimemodules.Compiler, hookHost HookServices, registry *functions.Registry, directory *Directory, notices ...*notification.Service) error {
	standalone := directory == nil
	compilerImpl := moe.Compiler{}
	program, err := CompileCondition(compilerImpl, expressionSource)
	if err != nil {
		return fmt.Errorf("compile approval expressions: %w", err)
	}
	syntax, err := compilerImpl.Compile("expressions.ts", expressionSource+`export function checkSyntax(expression) { parseExpression(expression); return true; }`, "checkSyntax")
	if err != nil {
		return fmt.Errorf("compile approval expression validation: %w", err)
	}
	if standalone && h.Authz != nil {
		for _, resource := range []string{flowsResource, documentsResource} {
			actions := []string{"view", "manage"}
			if resource == flowsResource {
				actions = append(actions, "configure", "delete")
			} else {
				actions = append(actions, "handover")
			}
			for _, action := range actions {
				options := authorization.ActionOptions{CredentialAllowed: true, Aliases: []authorization.Check{{Resource: authorization.Resource{Type: "approvalFlows", ID: resource}, Action: action}}}
				if action != "view" {
					options.Requires = []string{"view"}
				}
				options.HighRisk = resource == flowsResource && (action == "manage" || action == "delete")
				if err := h.Authz.Register(authorization.ActionAccess(resource, action), options); err != nil {
					return err
				}
			}
		}
	}
	s := &service{host: h, standalone: standalone, mode: approvalMode(h.Config), conditions: program, conditionSyntax: syntax, modules: compiler, drive: h.Drive, hookHost: hookHost, functions: registry}
	if outbox, ok := hookHost.(HookOutbox); ok {
		name := outbox.EffectName()
		if registry == nil || strings.TrimSpace(name) == "" || name == noticeEffect {
			return errors.New("approval outbox requires a function registry and a distinct effect name")
		}
		s.outbox, s.outboxName = outbox, name
		registry.OnDeliveryReady(func(ctx context.Context) error { return s.dispatchEffectType(ctx, 0, name) })
	}
	if s.drive == nil {
		s.drive = drive.New(h.Config, h.DB)
	}
	if len(notices) != 0 {
		s.notices = notices[0]
	}
	if h.Sockets != nil {
		_, err := h.Sockets.DefineTopic("approval-flows:versions", realtime.TopicOptions{
			Authenticated: true,
			Authorize: func(ctx context.Context, request realtime.AuthorizationContext) (bool, error) {
				if request.Principal == nil {
					return false, nil
				}
				permissions, err := h.Authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: request.Principal.UserID})
				if err != nil {
					return false, err
				}
				return permissions.Can(ctx, authorization.ActionAccess(flowsResource, "view")), nil
			},
		})
		if err != nil {
			return err
		}
	}
	if err := s.importStartup(context.Background()); err != nil {
		return err
	}
	if err := s.registerJobs(context.Background()); err != nil {
		return err
	}
	if directory != nil {
		directory.service = s
	}
	mux.HandleFunc("/api/approvalFlows", apierror.HandlerFunc(s.serve))
	mux.HandleFunc("/api/approvalFlows/", apierror.HandlerFunc(s.serve))
	return nil
}

func (s *service) authenticate(r *http.Request) (viewer, error) {
	permissions, err := s.host.Person(r)
	personal := err == nil
	if err != nil && s.host.Permissions != nil {
		permissions, err = s.host.Permissions(r)
	}
	if err != nil {
		return viewer{}, err
	}
	locale := r.URL.Query().Get("locale")
	if locale == "" {
		locale = s.host.Config.DefaultLocale
	}
	if locale == "" {
		locale = "en-US"
	}
	zone := time.UTC
	if requested := r.Header.Get("X-Timezone"); requested != "" {
		if local, err := time.LoadLocation(requested); err == nil {
			zone = local
		}
	}
	return viewer{id: permissions.Principal().ID, locale: locale, permissions: permissions, personal: personal, zone: zone}, nil
}

func (s *service) serve(w http.ResponseWriter, r *http.Request) error {
	path := strings.TrimPrefix(r.URL.Path, "/api/approvalFlows")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	v, err := s.authenticate(r)
	if err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Cache-Control", "no-store")
	}
	if path == "" || path == "/" {
		if r.Method != http.MethodGet {
			return apierror.NewHTTP(405, "")
		}
		if !s.standalone {
			return unavailable()
		}
		return s.listFlows(w, r, v)
	}
	if parts[0] == "documents" && (len(parts) == 1 || validID(parts[1])) {
		return s.documentRoute(w, r, v, parts[1:])
	}
	if parts[0] == "tasks" && (len(parts) == 1 || parts[1] == "counts" || parts[1] == "groups" || validID(parts[1])) {
		return s.taskRoute(w, r, v, parts[1:])
	}
	if parts[0] == "attachments" && len(parts) == 1 && r.Method == http.MethodPost {
		return s.upload(w, r, v)
	}
	if parts[0] == "modules" && len(parts) >= 4 && r.Method == http.MethodGet {
		return s.servePage(w, r, v, parts[1:])
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		switch parts[0] {
		case "functions", "people", "roles", "noticeTemplates":
			if !s.standalone {
				return apierror.NewHTTP(http.StatusNotFound, "")
			}
			return s.lookup(w, r, v, parts[0])
		}
	}
	if !keyPattern.MatchString(parts[0]) {
		return missing("APPROVAL_FLOW_NOT_FOUND", "There is no approval with this key.")
	}
	if len(parts) == 2 {
		switch parts[1] {
		case "startForm", "previewPath", "documents", "relationOptions":
			return s.startRoute(w, r, v, parts[0], parts[1])
		}
	}
	return s.management(w, r, v, parts[0], parts[1:])
}

func approvalError(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "approvalFlows", Message: message})
}
func missing(reason, message string) error {
	return approvalError(apierror.NotFoundStatus, reason, message)
}
func conflict(reason, message string) error { return approvalError(apierror.Aborted, reason, message) }
func invalid(reason, message string) error {
	return approvalError(apierror.InvalidArgument, reason, message)
}
func denied() error {
	return approvalError(apierror.PermissionDenied, "FORBIDDEN", "You do not have access to this approval operation.")
}
func notParticipant() error {
	return approvalError(apierror.PermissionDenied, "NOT_PARTICIPANT", "You do not take part in this document.")
}
func notAssignee() error {
	return approvalError(apierror.PermissionDenied, "NOT_ASSIGNEE", "The task is not yours.")
}

func allowKeys(input object, keys ...string) error {
	for key := range input {
		if !slices.Contains(keys, key) {
			return invalid("INVALID_ARGUMENT", "Unexpected request field: "+key)
		}
	}
	return nil
}
func state(reason, message string) error {
	return approvalError(apierror.FailedPrecondition, reason, message)
}
func unavailable() error { return missing("NOT_FOUND", "Approval operation not found.") }

func respond(w http.ResponseWriter, status int, data any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(object{"data": data})
}

func body(w http.ResponseWriter, r *http.Request) (object, error) {
	var input object
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	decoder.UseNumber()
	if err := decoder.Decode(&input); err != nil || input == nil {
		return nil, invalid("INVALID_ARGUMENT", "A JSON object is required.")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, invalid("INVALID_ARGUMENT", "The request must contain one JSON object.")
	}
	return input, nil
}

func validID(value string) bool {
	id, err := strconv.ParseInt(value, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == value
}
func validRevision(value any) bool {
	number, ok := value.(json.Number)
	if !ok {
		return false
	}
	parsed, err := strconv.ParseInt(number.String(), 10, 32)
	return err == nil && parsed >= 0
}
func asInt(value any) int {
	switch v := value.(type) {
	case json.Number:
		n, _ := strconv.Atoi(v.String())
		return n
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}
func asString(value any) string { result, _ := value.(string); return result }
func asObject(value any) object {
	result, _ := value.(object)
	if result == nil {
		return object{}
	}
	return result
}
func asBool(value any) bool  { result, _ := value.(bool); return result }
func asList(value any) []any { result, _ := value.([]any); return result }
func decodeStoredJSON(raw string, destination any) error {
	if strings.HasPrefix(strings.TrimSpace(raw), `"`) {
		var unwrapped string
		if err := json.Unmarshal([]byte(raw), &unwrapped); err != nil {
			return err
		}
		raw = unwrapped
	}
	return json.Unmarshal([]byte(raw), destination)
}
func jsonText(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}
func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func nullString(value sql.NullString) any {
	if !value.Valid {
		return nil
	}
	return value.String
}
func optionalID(value sql.NullInt64) any {
	if !value.Valid {
		return nil
	}
	return strconv.FormatInt(value.Int64, 10)
}
func id(value int64) string { return strconv.FormatInt(value, 10) }
func now() time.Time        { return time.Now().UTC().Truncate(time.Millisecond) }

func timestamp(t any) any {
	switch value := t.(type) {
	case time.Time:
		return value.UTC().Format("2006-01-02T15:04:05.000Z07:00")
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999"} {
			if parsed, err := time.Parse(layout, value); err == nil {
				return timestamp(parsed)
			}
		}
		return value
	}
	return nil
}

func (s *service) mutate(ctx context.Context, action func(migration.Conn) error) error {
	tx, err := s.host.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	pending := &functionTransaction{Tx: tx}
	var conn migration.Conn = pending
	committed := false
	defer func() {
		for _, finish := range pending.callbacks {
			if err := finish(context.WithoutCancel(ctx), committed); err != nil {
				slog.WarnContext(ctx, "Approval function completion failed", "committed", committed)
			}
		}
	}()
	defer tx.Rollback()
	if database.IsOracle(s.host.DB) {
		conn = oracleApprovalConn{conn}
	} else {
		conn = approvalRuntimeConn(conn, database.IsMySQL(s.host.DB))
	}
	if err := action(conn); err != nil {
		return err
	}
	err = tx.Commit()
	committed = err == nil
	return err
}

func (s *service) lockRow(ctx context.Context, db migration.Conn, table string, id any) error {
	// These names are internal constants. A write also upgrades SQLite's deferred
	// transaction before snapshots of mutable workflow state are read.
	var found int64
	statement := "UPDATE " + table + " SET id=id WHERE id=? RETURNING id"
	if database.IsPostgres(s.host.DB) || approvalMySQL(db) || approvalOracle(db) {
		statement = "SELECT id FROM " + table + " WHERE id=? FOR UPDATE"
	}
	return db.QueryRowContext(ctx, statement, id).Scan(&found)
}

func person(ctx context.Context, db migration.Conn, key string) (object, error) {
	var name string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(name,''),NULLIF(username,''),id) FROM "user" WHERE id=?`, key).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return object{"id": key, "nickname": name}, nil
}

func stringsOf(value any) []string {
	list := asList(value)
	if len(list) == 0 {
		return nil
	}
	result := make([]string, 0, len(list))
	for _, item := range list {
		if s := asString(item); s != "" {
			result = append(result, s)
		}
	}
	return result
}

func queryInt(r *http.Request, key string, fallback, limit int) int {
	value, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil || value < 1 {
		return fallback
	}
	return min(value, limit)
}

func (s *service) versionChanged(ctx context.Context, kind string, def version, paths ...string) {
	if s.host.Sockets == nil {
		return
	}
	if paths == nil {
		paths = []string{}
	}
	_, _ = s.host.Sockets.Publish(ctx, "approval-flows:versions", object{"kind": kind, "key": def.Key, "id": id(def.ID), "no": def.No, "revision": def.Revision, "paths": paths})
}
func (s *service) approvalDir() string {
	return approvalDirectory(s.host.Config)
}
