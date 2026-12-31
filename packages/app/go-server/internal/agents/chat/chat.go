// Package chat serves durable Agents conversations and their personal chat API.
package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/realtime"
)

type object = map[string]any

type service struct {
	h       *host.Host
	files   *drive.Service
	mu      sync.Mutex
	active  map[string]*turn
	topic   *realtime.Topic
	options Options
}

func nextID(h *host.Host) (string, error) {
	if h.GenerateID != nil {
		return h.GenerateID()
	}
	return uuid.NewString(), nil
}

type actor struct {
	id                     string
	perms                  *authorization.Permissions
	runID, runConversation string
}

type handler func(http.ResponseWriter, *http.Request, actor) error

// LinkKind lets an application authorize and present records tied to conversations.
type LinkKind struct {
	Title               any
	Resolve             func(context.Context, *sql.DB, string, string) (map[string]any, error)
	AutoLinkFromContext bool
}

type Options struct {
	Sources   map[string]bool
	LinkKinds map[string]LinkKind
	Tools     map[string]ChatTool
	Online    *online.Service
	Demo      *demomode.Service
}

func Register(mux *http.ServeMux, h *host.Host) error {
	return RegisterWithOptions(mux, h, Options{})
}

func RegisterWithOptions(mux *http.ServeMux, h *host.Host, options Options) error {
	options.Tools = maps.Clone(options.Tools)
	for name, tool := range options.Tools {
		if name != tool.Definition.Name || name == "bash" || name == "skill" || !online.ValidToolName(name) {
			return invalid("Invalid or reserved chat tool name.")
		}
		if tool.Approval && (tool.PublicInput == nil || tool.PublicOutput == nil) {
			return invalid("Approval tools require public input and output projections.")
		}
	}
	if options.Online == nil {
		options.Online = online.New(h, online.Options{Handler: mux})
	}
	s := &service{h: h, files: h.Drive, active: make(map[string]*turn), options: options}
	h.OnRunOutput = s.runnerPreview
	if s.files == nil {
		s.files = drive.New(h.Config, h.DB)
	}
	if h.Sockets != nil {
		topic, err := h.Sockets.DefineTopic("agents:conversations", realtime.TopicOptions{Audience: realtime.AudienceUser})
		if err != nil {
			return err
		}
		s.topic = topic
	}
	if err := s.recoverOnline(context.Background()); err != nil {
		if s.topic != nil {
			s.topic.Close()
		}
		return err
	}
	if h.Scheduler != nil {
		if err := s.registerPurge(); err != nil {
			if s.topic != nil {
				s.topic.Close()
			}
			return err
		}
	}
	const conv = "/conversations/{conversationId}"
	for _, route := range []struct {
		method, path string
		fn           handler
	}{
		{"GET", "/conversations", s.list}, {"POST", "/conversations", s.create},
		{"GET", conv, s.get}, {"PATCH", conv, s.update}, {"DELETE", conv, s.remove},
		{"GET", conv + "/config", s.getConfig}, {"PATCH", conv + "/config", s.patchConfig},
		{"GET", conv + "/events", s.events}, {"POST", conv + "/finalize", s.finalize},
		{"GET", conv + "/messages", s.messages}, {"POST", conv + "/messages", s.send},
		{"POST", conv + "/queue", s.queue}, {"POST", conv + "/resend", s.resend},
		{"POST", conv + "/approval", s.approve}, {"POST", conv + "/stop", s.stop},
		{"POST", conv + "/messages/{messageId}/withdraw", s.withdraw},
		{"GET", conv + "/messages/{messageId}/modelFailure", s.failure},
		{"POST", conv + "/markRead", s.markRead}, {"POST", conv + "/markSeen", s.markSeen},
		{"GET", conv + "/links", s.listLinks}, {"POST", conv + "/links", s.createLink},
		{"DELETE", conv + "/links/{linkId}", s.deleteLink},
		{"GET", conv + "/shareCandidates", s.shareCandidates}, {"GET", conv + "/shares", s.listShares},
		{"PUT", conv + "/shares/{userId}", s.grantShare}, {"DELETE", conv + "/shares/{userId}", s.revokeShare},
		{"GET", conv + "/runners", s.runners}, {"POST", conv + "/switchRunner", s.switchRunner},
		{"POST", conv + "/switchAgent", s.switchAgent}, {"GET", conv + "/usage", s.usage},
		{"GET", "/conversationAttention", s.attention},
		{"GET", "/chatPreferences", s.preferences}, {"PATCH", "/chatPreferences", s.patchPreferences},
		{"POST", "/chatAttachments", s.upload}, {"GET", "/chatAttachments/{attachmentId}/content", s.download},
		{"DELETE", "/chatAttachments/{attachmentId}", s.deleteAttachment},
	} {
		mux.HandleFunc(route.method+" /api/agents"+route.path, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			var action string
			if route.path == "/chatAttachments/{attachmentId}/content" || route.method == "GET" && route.path == conv {
				action = "agents.runs/self"
			}
			if route.path == "/chatAttachments" {
				action = "agents.runs/self"
			}
			onlineAllowed := route.method == "GET" && route.path == "/conversations" ||
				route.path == conv && (route.method == "GET" || route.method == "PATCH")
			a, err := s.requestActor(r, action, onlineAllowed)
			if err != nil {
				return err
			}
			if s.options.Demo.Enabled() {
				var err error
				r, err = s.demoRequest(r, a, route.path)
				if err != nil {
					return err
				}
			}
			return route.fn(w, r, a)
		}))
	}
	return nil
}

func (s *service) requestActor(r *http.Request, action string, onlineAllowed bool) (actor, error) {
	identity, err := s.options.Online.Admit(r, online.RoutePolicy{Accept: onlineAllowed, Action: online.AgentsView})
	if err != nil {
		return actor{}, err
	}
	if identity != nil {
		return actor{id: identity.UserID, perms: identity.Permissions}, nil
	}
	if r.Header.Get(online.TokenHeader) == "" {
		p, err := s.h.Person(r)
		if err != nil {
			return actor{}, err
		}
		return actor{id: p.Principal().ID, perms: p}, nil
	}
	if action == "" || s.h.ResolveRun == nil {
		return actor{}, denied("This action requires a person.")
	}
	runID, principal, actions, err := s.h.ResolveRun(r)
	if err != nil {
		return actor{}, err
	}
	if runID == "" || !slices.Contains(actions, action) {
		return actor{}, denied("This run cannot perform the action.")
	}
	var kind, id string
	err = s.h.DB.QueryRowContext(r.Context(), `SELECT "subject_kind","subject_id" FROM "ag_runs" WHERE "id"=? AND "actor_user_id"=?`, runID, principal.ID).Scan(&kind, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return actor{}, missing("Run")
	}
	if err != nil {
		return actor{}, err
	}
	if kind != "conversation" {
		id = ""
	}
	return actor{id: principal.ID, runID: runID, runConversation: id}, nil
}

func failure(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "agents", Message: message})
}
func invalid(message string) error {
	return failure(apierror.InvalidArgument, "INVALID_REQUEST", message)
}
func missing(thing string) error {
	reason := "NOT_FOUND"
	if thing != "Attachment" {
		reason = strings.ToUpper(strings.ReplaceAll(thing, " ", "_")) + "_NOT_FOUND"
	}
	return failure(apierror.NotFoundStatus, reason, thing+" not found.")
}
func conflict(message string) error {
	return failure(apierror.FailedPrecondition, "CONVERSATION_CONFLICT", message)
}
func denied(message string) error { return failure(apierror.PermissionDenied, "FORBIDDEN", message) }
func response(w http.ResponseWriter, status int, data any, meta ...object) error {
	result := object{"data": data}
	if len(meta) > 0 {
		result["meta"] = meta[0]
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(result)
}
func noContent(w http.ResponseWriter) error { w.WriteHeader(http.StatusNoContent); return nil }
func body(w http.ResponseWriter, r *http.Request, input any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(input); err != nil {
		return invalid("Invalid request body.")
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return invalid("Invalid request body.")
	}
	return nil
}
func optional[T any](input object, key string, dest *T) (bool, error) {
	value, ok := input[key]
	if !ok {
		return false, nil
	}
	if value == nil {
		return true, invalid("Invalid " + key + ".")
	}
	err := json.Unmarshal([]byte(encode(value)), dest)
	if err != nil {
		return true, invalid("Invalid " + key + ".")
	}
	return true, nil
}
func encode(value any) string { b, _ := json.Marshal(value); return string(b) }
func jsonObject(value sql.NullString) object {
	var result object
	_ = json.Unmarshal([]byte(value.String), &result)
	if result == nil {
		return object{}
	}
	return result
}
func obj(value any) object  { m, _ := value.(map[string]any); return m }
func text(value any) string { s, _ := value.(string); return s }
func null(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func now() database.UTCDateTime { return stamp(time.Now()) }
func stamp(t time.Time) database.UTCDateTime {
	return database.UTCDateTime(t.UTC().Format("2006-01-02T15:04:05.000Z"))
}
func length(s string, max int) bool  { return len([]rune(s)) <= max }
func cleanTitle(s string) string     { return strings.Join(strings.Fields(s), " ") }
func queryID(r *http.Request) string { return r.PathValue("conversationId") }

func (s *service) changed(ctx context.Context, user, id string, fields object) {
	if s.topic == nil {
		return
	}
	event := object{"kind": "conversation.changed", "conversationId": id}
	for k, v := range fields {
		event[k] = v
	}
	if event["lastSeq"] != nil && fields["kind"] == nil {
		event["kind"] = "conversation.messages"
	}
	_, _ = s.topic.PublishFor(ctx, user, event)
}

// Oracle treats empty strings as NULL. Preserve empty text in required CLOBs.
func textCLOB(db *sql.DB) string {
	if database.IsOracle(db) {
		return `COALESCE(TO_CLOB(?), EMPTY_CLOB())`
	}
	return `?`
}

// pageLimit takes a SQL literal or bind marker supplied by the caller.
func pageLimit(db *sql.DB, count string) string {
	if database.IsOracle(db) {
		return " FETCH FIRST " + count + " ROWS ONLY"
	}
	return " LIMIT " + count
}

type databaseQuery interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func transact[T any](ctx context.Context, db *sql.DB, fn func(*sql.Tx) (T, error)) (T, error) {
	var empty T
	var opts *sql.TxOptions
	if database.IsMySQL(db) {
		opts = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	result, err := fn(tx)
	if err != nil {
		return empty, err
	}
	return result, tx.Commit()
}
