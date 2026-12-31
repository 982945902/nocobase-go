package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/realtime"
)

type Space struct {
	Scope   string `json:"scope"`
	ScopeID string `json:"scopeId"`
}
type Level int

const (
	NoAccess Level = iota
	Read
	Propose
	Edit
	Manage
)

var levelNames = [...]string{"none", "read", "propose", "edit", "manage"}

// Queryer is the request's transaction-bound reader when one is active.
// Access and subject providers sharing the host database can use RequestQueries
// to avoid acquiring another connection during a knowledge mutation.
type Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type queryContextKey struct{}

func RequestQueries(ctx context.Context) (Queryer, bool) {
	queries, ok := ctx.Value(queryContextKey{}).(Queryer)
	return queries, ok
}

type AccessProvider interface {
	ResolveSpace(context.Context, Space) (canonical Space, known bool, err error)
	SpaceAccess(context.Context, *authorization.Permissions, Space) (Level, error)
	InheritedSpaces(context.Context, Space) ([]Space, error)
	SpaceTitle(context.Context, Space) (any, error)
}

// RelatedAccessProvider supplies action-specific space relations for scoped credentials.
type RelatedAccessProvider interface {
	RelatedSpace(context.Context, authorization.Principal, Space, Level) (bool, error)
}

type Options struct {
	Access         AccessProvider
	Search         []SearchProvider
	Rerank         []RerankProvider
	Index          SemanticIndexer
	Subjects       []SubjectProvider
	Extractor      TextExtractor
	AuthorizeActor func(context.Context, authorization.Principal, authorization.Principal, string) error
}

type service struct {
	h         *host.Host
	options   Options
	proposals bool
	disk      string // deployment override; an empty value follows Drive's default
	maxBytes  int64
	indexJobs *indexJobs
	rechunk   chan struct{}
	ingest    chan struct{}
	parseRunner atomic.Pointer[chunkRunner]
}

type request struct {
	*http.Request
	w           http.ResponseWriter
	s           *service
	ctx         context.Context
	db          conn
	permissions *authorization.Permissions
	grants      credentialGrants
	runAction   Level
	id          string
	subjects    map[authorization.Subject]bool
	actor       authorization.Principal
	runID       string
	changes     map[knowledgeChange]int
	indexDirty  bool
}

type endpoint func(*request) error

func (r *request) persistentID() (string, error) {
	if generate := r.s.h.GenerateID; generate != nil {
		return generate()
	}
	return newID(), nil
}

// Register installs Knowledge with its stock vector backends and no application spaces.
func Register(mux *http.ServeMux, h *host.Host) error {
	return RegisterWithAccess(mux, h, nil)
}

// RegisterWithAccess installs Knowledge with the host application's space resolver.
func RegisterWithAccess(mux *http.ServeMux, h *host.Host, access AccessProvider) error {
	options, err := stockOptions(h, access)
	if err != nil {
		return err
	}
	return RegisterWithOptions(mux, h, options)
}

func stockOptions(h *host.Host, access AccessProvider) (Options, error) {
	options := Options{Access: access}
	if h.Config.Setting("knowledge.indexingEnabled").Value != false {
		index, err := newStockIndexer(h)
		if err != nil {
			return Options{}, err
		}
		options.Index = index
	}
	return options, nil
}

func newService(h *host.Host, options Options) *service {
	s := &service{h: h, options: options, maxBytes: 100 << 20}
	s.proposals = h.Config.Setting("knowledge.proposals").Value != false
	s.disk = strings.TrimSpace(str(h.Config.Setting("knowledge.disk").Value))
	if n := integer(h.Config.Setting("knowledge.maxFileSize").Value); n > 0 {
		s.maxBytes = int64(n)
	}
	if s.options.Access == nil {
		s.options.Access = unboundAccess{}
	}
	if s.options.Extractor == nil {
		s.options.Extractor = localExtractor{}
	}
	types := make(map[string]int, len(s.options.Subjects)+1)
	s.options.Subjects = []SubjectProvider{users{h.DB}}
	types["user"] = 0
	for _, provider := range options.Subjects {
		typ := provider.Type().Type
		if i, exists := types[typ]; exists {
			s.options.Subjects[i] = provider
			continue
		}
		types[typ] = len(s.options.Subjects)
		s.options.Subjects = append(s.options.Subjects, provider)
	}
	return s
}

func RegisterWithOptions(mux *http.ServeMux, h *host.Host, options Options) error {
	return newService(h, options).register(mux, false)
}

func (s *service) register(mux *http.ServeMux, scripted bool) error {
	if !scripted {
		if err := s.registerAccess(); err != nil {
			return err
		}
		if s.h.Sockets != nil {
			if _, err := s.h.Sockets.DefineTopic("knowledge", realtime.TopicOptions{Authenticated: true}); err != nil {
				return err
			}
		}
	}
	routes := []struct {
		pattern string
		fn      endpoint
		need    Level
	}{
		{"GET /capabilities", (*request).capabilities, Read}, {"GET /spaces", (*request).spaces, Read},
		{"GET /search", (*request).search, Read}, {"GET /subjects", (*request).listSubjects, Manage},
		{"POST /docs", (*request).createDoc, Edit}, {"POST /docs/upload", (*request).uploadDoc, Edit},
		{"GET /docs/{id}", (*request).getDoc, Read}, {"PATCH /docs/{id}", (*request).updateDoc, Edit},
		{"POST /docs/{id}/move", (*request).moveDoc, Edit}, {"POST /docs/{id}/archive", (*request).archiveDoc, Edit},
		{"POST /docs/{id}/restore", (*request).restoreDoc, Edit}, {"POST /docs/{id}/verify", (*request).verifyDoc, Edit},
		{"GET /docs/{id}/versions", (*request).versions, Read}, {"GET /docs/{id}/versions/{version}", (*request).version, Read},
		{"GET /docs/{id}/file", (*request).downloadDoc, Read}, {"POST /docs/{id}/replaceFile", (*request).replaceFile, Edit},
		{"POST /docs/{id}/reparse", (*request).reparse, Edit}, {"GET /docs/{id}/index", (*request).docIndex, Read},
		{"GET /docs/{id}/permissions", (*request).getPermissions, Manage}, {"PUT /docs/{id}/permissions", (*request).replacePermissions, Manage},
		{"GET /docs/{id}/access", (*request).effectiveAccess, Read},
	}
	for _, route := range routes {
		if scripted {
			switch route.pattern {
			case "GET /search", "POST /docs", "POST /docs/upload", "POST /docs/{id}/replaceFile", "POST /docs/{id}/reparse", "PATCH /docs/{id}", "POST /docs/{id}/move", "POST /docs/{id}/archive", "POST /docs/{id}/restore", "POST /docs/{id}/verify", "GET /capabilities", "PUT /docs/{id}/permissions", "GET /subjects", "GET /docs/{id}/permissions", "GET /docs/{id}/access", "GET /spaces", "GET /docs/{id}", "GET /docs/{id}/versions", "GET /docs/{id}/versions/{version}", "GET /docs/{id}/file", "GET /docs/{id}/index":
				continue
			}
		}
		s.route(mux, route.pattern, route.fn, route.need, false)
	}
	if s.proposals {
		if !scripted {
			s.route(mux, "GET /proposals", (*request).listProposals, Read, false)
			s.route(mux, "GET /proposals/{id}", (*request).getProposal, Read, false)
			s.route(mux, "POST /proposals", (*request).createProposal, Propose, false)
			for _, decision := range []string{"accept", "reject", "withdraw"} {
				need := Edit
				if decision == "withdraw" {
					need = Propose
				}
				s.route(mux, "POST /proposals/{id}/"+decision, func(r *request) error { return r.decide(decision) }, need, false)
			}
			s.route(mux, "GET /proposals/{id}/file", (*request).downloadProposal, Read, false)
			s.route(mux, "POST /proposals/upload", (*request).uploadProposal, Propose, false)
			s.route(mux, "POST /tickets/{id}/redeem", (*request).redeem, NoAccess, true)
		}
	}
	if s.options.Index != nil {
		s.indexRoutes(mux, scripted)
	}
	return s.registerWorker()
}

func (s *service) registerAccess() error {
	if s.h.Authz == nil {
		return errors.New("knowledge requires authorization")
	}
	for _, level := range levelNames[1:] {
		for _, scope := range []string{"related", "all"} {
			name := level + "." + scope
			check := authorization.ActionAccess("kb.knowledge", name)
			options := authorization.ActionOptions{
				Section: "kb", CredentialAllowed: true, HighRisk: level == "edit" || level == "manage",
				Aliases: []authorization.Check{{Resource: authorization.Resource{Type: "kb", ID: "kb.knowledge"}, Action: name}},
			}
			if err := s.h.Authz.Register(check, options); err != nil {
				return err
			}
		}
	}
	if s.options.Index != nil {
		for _, action := range []string{"read", "manage", "rebuild"} {
			alias := action
			if action == "manage" {
				alias = "configure"
			}
			options := authorization.ActionOptions{Section: "settings", CredentialAllowed: true, HighRisk: action == "manage", Aliases: []authorization.Check{{Resource: authorization.Resource{Type: "settings", ID: "kb.indexing"}, Action: alias}}}
			if err := s.h.Authz.Register(authorization.ActionAccess("kb.indexing", action), options); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *service) route(mux *http.ServeMux, pattern string, fn endpoint, need Level, ticket bool) {
	method, path, _ := strings.Cut(pattern, " ")
	mux.HandleFunc(method+" /api/knowledge"+path, apierror.HandlerFunc(func(w http.ResponseWriter, in *http.Request) error {
		r := &request{Request: in, w: w, s: s, ctx: in.Context(), db: s.h.DB}
		if err := r.authenticate(need, ticket); err != nil {
			return err
		}
		return fn(r)
	}))
}

func (r *request) identify(p *authorization.Permissions) error {
	if p == nil {
		return failure(401, "UNAUTHENTICATED", "Sign in to use knowledge.")
	}
	r.permissions = p
	r.id = p.Principal().ID
	subjects, err := r.s.h.Authz.SubjectsFor(r.ctx, p.Principal())
	if err != nil {
		return err
	}
	r.subjects = make(map[authorization.Subject]bool, len(subjects))
	for _, subject := range subjects {
		r.subjects[subject] = true
	}
	return nil
}

func (r *request) transact(run func() error) error {
	tx, err := r.s.h.DB.BeginTx(r.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize structural and authorization changes with document writes across processes.
	oracle := database.IsOracle(r.s.h.DB)
	if oracle || database.IsPostgres(r.s.h.DB) || database.IsMySQL(r.s.h.DB) {
		var id string
		if err = tx.QueryRowContext(r.ctx, `SELECT "id" FROM "kb_indexing_settings" WHERE "id"='global' FOR UPDATE`).Scan(&id); err != nil {
			return err
		}
	} else if _, err = tx.ExecContext(r.ctx, `UPDATE "kb_indexing_settings" SET "lock_nonce"="lock_nonce" WHERE "id"='global'`); err != nil {
		return err
	}
	old, ctx := r.db, r.ctx
	var queries conn = tx
	if oracle {
		queries = oracleTx{tx}
	}
	r.db, r.ctx = queries, context.WithValue(ctx, queryContextKey{}, queries)
	defer func() { r.db, r.ctx = old, ctx }()
	r.changes = nil
	r.indexDirty = false
	if err := run(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for change, count := range r.changes {
		for range count {
			_, _ = r.s.h.Sockets.Publish(ctx, "knowledge", change)
		}
	}
	if r.Request != nil && r.indexDirty && r.s.indexJobs != nil {
		r.s.indexJobs.dispatch(ctx)
	}
	return nil
}

type knowledgeChange struct {
	Kind       string `json:"kind"`
	SpaceID    string `json:"spaceId,omitempty"`
	DocID      string `json:"docId,omitempty"`
	ProposalID string `json:"proposalId,omitempty"`
}

func (r *request) changed(spaceID, docID, proposalID string) {
	r.queueChange(spaceID, docID, proposalID, 1)
}

func (r *request) queueChange(spaceID, docID, proposalID string, count int) {
	if r.s.h.Sockets == nil {
		return
	}
	if docID != "" || proposalID != "" {
		spaceID = ""
	}
	if r.changes == nil {
		r.changes = make(map[knowledgeChange]int)
	}
	r.changes[knowledgeChange{"knowledge.changed", spaceID, docID, proposalID}] = count
}

func failure(status int, reason, message string) error {
	category := apierror.StatusFromHTTP(status)
	if status == http.StatusConflict {
		category = apierror.FailedPrecondition
	}
	switch reason {
	case "KNOWLEDGE_ARCHIVED", "FILES_UNAVAILABLE", "SEMANTIC_SEARCH_UNAVAILABLE", "INDEXING_DISABLED", "INDEXING_INSTANCE_UNAVAILABLE", "INDEXING_UNAVAILABLE", "INDEXING_JOBS_UNAVAILABLE", "INDEXING_MODEL_CHANGED", "INDEXING_TARGET_OWNERSHIP_CONFLICT":
		category = apierror.FailedPrecondition
	case "KNOWLEDGE_VERSION_CONFLICT", "KNOWLEDGE_PROPOSAL_STALE", "INDEXING_REVISION_CONFLICT", "INDEXING_REQUEST_CONFLICT", "INDEXING_SNAPSHOT_CONFLICT":
		category = apierror.Aborted
	case "KNOWLEDGE_SLUG_TAKEN", "KNOWLEDGE_PROPOSAL_PENDING":
		category = apierror.AlreadyExists
	case "KNOWLEDGE_PROPOSAL_LIMIT":
		category = apierror.ResourceExhausted
	}
	return apierror.New(apierror.Options{Status: category, HTTPStatus: status, Domain: "knowledge", Reason: reason, Message: message})
}
func invalid(reason, message string) error { return failure(400, reason, message) }
func forbidden() error {
	return failure(403, "FORBIDDEN", "You do not have permission to do that in knowledge.")
}
func docMissing() error { return failure(404, "DOC_NOT_FOUND", "Knowledge document not found.") }
func versionConflict(current, expected int) error {
	return apierror.New(apierror.Options{
		Status: apierror.Aborted, Domain: "knowledge", Reason: "KNOWLEDGE_VERSION_CONFLICT",
		Message: fmt.Sprintf("The document is at version %d; you edited version %d.", current, expected),
		Metadata: map[string]any{"currentVersion": current, "expectedVersion": expected},
	})
}
func archived() error {
	return failure(http.StatusBadRequest, "KNOWLEDGE_ARCHIVED", "Archived documents are read-only; restore it first.")
}

func (r *request) json(status int, data any, meta record) error {
	response := record{"data": data}
	if meta != nil {
		response["meta"] = meta
	}
	r.w.Header().Set("Content-Type", "application/json")
	r.w.WriteHeader(status)
	return json.NewEncoder(r.w).Encode(response)
}

func (r *request) body() (record, error) {
	d := json.NewDecoder(http.MaxBytesReader(r.w, r.Body, 2<<20))
	var body record
	if err := d.Decode(&body); err != nil || body == nil {
		return nil, invalid("INVALID_ARGUMENT", "Expected a JSON object.")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return nil, invalid("INVALID_ARGUMENT", "Expected one JSON object.")
	}
	return body, nil
}

func checked(body record, required string, optional string) error {
	allowed := map[string]bool{}
	for _, key := range strings.Fields(required) {
		allowed[key] = true
		if _, ok := body[key]; !ok {
			return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{key}, Message: "Required field"}})
		}
	}
	for _, key := range strings.Fields(optional) {
		allowed[key] = true
	}
	for _, key := range keys(body) {
		if !allowed[key] {
			return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{key}, Message: "Unknown field"}})
		}
	}
	return nil
}

func pagination(r *request) (page, size int, err error) {
	page, err = parameter(r.URL.Query().Get("page"), 1, 1, 1<<30)
	if err == nil {
		size, err = parameter(r.URL.Query().Get("pageSize"), 20, 1, 100)
	}
	return
}
func parameter(raw string, fallback, lo, hi int) (int, error) {
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		return 0, invalid("INVALID_ARGUMENT", "Invalid numeric parameter.")
	}
	return n, nil
}
func pageOf(items []record, page, size int) ([]record, record) {
	start := min(len(items), (page-1)*size)
	return items[start:min(len(items), start+size)], record{"page": page, "pageSize": size, "total": len(items)}
}

var scopePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

func unknownSpace() error {
	const message = "No such knowledge space."
	return apierror.New(apierror.Options{
		Status: apierror.InvalidArgument, Domain: "knowledge", Reason: "INVALID_SCOPE", Message: message,
		FieldViolations: []apierror.FieldViolation{{Field: "scope", Description: message}},
	})
}

func (r *request) scope(scope, id string) (Space, error) {
	id = strings.TrimSpace(id)
	if !scopePattern.MatchString(scope) || len(id) > 64 {
		return Space{}, unknownSpace()
	}
	ref, ok, err := r.s.options.Access.ResolveSpace(r.ctx, Space{scope, id})
	if err != nil {
		return Space{}, err
	}
	if !ok {
		return Space{}, unknownSpace()
	}
	return ref, nil
}
func (r *request) queryScope() (Space, error) {
	return r.scope(r.URL.Query().Get("scope"), r.URL.Query().Get("scopeId"))
}
func refOf(space record) Space { return Space{str(space["scope"]), str(space["scopeId"])} }
func (r *request) rootAccess(ref Space) (Level, error) {
	ceiling, err := r.accessCeiling(ref)
	if err != nil || ceiling == NoAccess {
		return NoAccess, err
	}
	level, err := r.s.options.Access.SpaceAccess(r.ctx, r.permissions, ref)
	return min(level, ceiling), err
}
func access(level Level) record {
	return record{"read": level >= Read, "propose": level >= Propose, "edit": level >= Edit, "manage": level >= Manage}
}
func parseLevel(raw string) Level {
	for i, name := range levelNames {
		if name == raw {
			return Level(i)
		}
	}
	return NoAccess
}

func (r *request) capabilities() error {
	return r.json(200, record{"semanticSearch": r.s.options.Index != nil, "proposals": r.s.proposals}, nil)
}

type unboundAccess struct{}

func (unboundAccess) ResolveSpace(context.Context, Space) (Space, bool, error) {
	return Space{}, false, nil
}
func (unboundAccess) SpaceAccess(context.Context, *authorization.Permissions, Space) (Level, error) {
	return NoAccess, nil
}
func (unboundAccess) InheritedSpaces(context.Context, Space) ([]Space, error) { return nil, nil }
func (unboundAccess) SpaceTitle(context.Context, Space) (any, error)        { return nil, nil }

func (r *request) findSpace(ref Space) (record, error) {
	if ref.ScopeID == "" && isOracle(r.db) {
		return one(r.ctx, r.db, "kb_spaces", `WHERE "scope"=? AND "scope_id"=CHR(0)`, ref.Scope)
	}
	return one(r.ctx, r.db, "kb_spaces", `WHERE "scope"=? AND "scope_id"=?`, ref.Scope, ref.ScopeID)
}
func (r *request) spaceByID(id any) (record, error) {
	return one(r.ctx, r.db, "kb_spaces", `WHERE "id"=?`, id)
}
func (r *request) ensureSpace(ref Space) (record, error) {
	space, err := r.findSpace(ref)
	if err != nil || space != nil {
		return space, err
	}
	id, err := r.persistentID()
	if err != nil {
		return nil, err
	}
	t := now()
	space = record{"id": id, "scope": ref.Scope, "scopeId": ref.ScopeID, "createdAt": t, "updatedAt": t}
	if _, err := set(r.ctx, r.db, "kb_spaces", "", space); err != nil {
		return nil, err
	}
	return r.findSpace(ref)
}
