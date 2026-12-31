package authorization

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"nocobase.local/server/internal/realtime"
)

const (
	UserPrincipal = "user"
	RootSet       = "root"
	MemberSet     = "member"
)

// Principal identifies an account already authenticated by the caller.
type Principal struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// Subject is an authorization membership resolved by an installed provider.
type Subject struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type SubjectSource func(context.Context, Principal) ([]string, error)

type Resource struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type Check struct {
	Resource Resource `json:"resource"`
	Action   string   `json:"action"`
}

func PageAccess(id string) Check { return Check{Resource: Resource{"page", id}, Action: "access"} }
func ActionAccess(id, action string) Check {
	return Check{Resource: Resource{"resource", id}, Action: action}
}

type Grant struct {
	Resource Resource      `json:"resource"`
	Actions  []GrantAction `json:"actions"`
}

type GrantAction struct {
	Action string          `json:"action"`
	Policy json.RawMessage `json:"policy,omitempty"`
}

type Permission struct {
	Resource Resource `json:"resource"`
	Actions  []string `json:"actions"`
}

type Snapshot struct {
	Unrestricted bool         `json:"unrestricted"`
	Permissions  []Permission `json:"permissions"`
}

// Label identifies a translation in the catalogue consumer's locale.
type Label struct {
	Key          string `json:"key"`
	Namespace    string `json:"ns,omitempty"`
	DefaultValue string `json:"defaultValue,omitempty"`
}

// DataScope binds an action slot to a supported operation on a collection.
type DataScope struct {
	Key          string
	Title        Label
	Collection   string
	Operation    string
	RecordAccess []string
	DefaultValue string
}

// ActionOptions describes a supported check. Collection-bound actions return a
// record scope that the caller must enforce in its database operation.
type ActionOptions struct {
	Requires   []string
	Aliases    []Check
	Collection string
	Operation  string
	// ScopeKey names the record slot when it differs from the collection.
	ScopeKey     string
	RecordAccess []string
	// Catalogue metadata is optional and does not grant the resource or its actions.
	Section             string
	Subsection          string
	SubsectionTitle     Label
	Surface             string
	ResourceTitle       Label
	ResourceDescription Label
	Title               Label
	Description         Label
	HumanOnlyReason     Label
	PageLinks           []PageLink
	DefaultFor          []string
	AgentDefault        bool
	Group               string
	PlacementOrder      float64
	CatalogRisk         string
	DataScopes          []DataScope
	// CredentialAllowed opts this action into verified scoped credentials.
	CredentialAllowed bool
	HumanOnly         bool
	// HighRisk requires an explicit grant for credentials with custom scope.
	HighRisk bool
	// Sensitive marks an action for explicit selection in catalogue editors.
	Sensitive bool
}

// Risk returns the action's sensitivity as represented in its catalogue.
func (o ActionOptions) Risk() string {
	if o.HighRisk {
		return "high"
	}
	if o.Sensitive {
		return "sensitive"
	}
	return ""
}

// CredentialScope is supplied by the server's credential verifier. Both
// callbacks must be safe to use throughout a request. Allows receives a
// canonical check and must not call back into the action registry.
type CredentialScope struct {
	KeyID         string
	Allows        func(Check) bool
	Explicit      func(Check) bool
	Records       func(Check, string) (RecordLimit, error)
	RecordsBySlot func(Check, string, string) (RecordLimit, error)
	Personless    bool
	// FollowsPerson is set only for verified personal keys in Same as me mode.
	FollowsPerson bool
}

// RecordLimit is the set of IDs accessible to one credential action. A zero
// value describes an empty scope. All applies only to the requested collection.
type RecordLimit struct {
	All bool
	IDs []string
}

// RecordSelector resolves an installed data scope to collection primary IDs.
type RecordSelector func(context.Context, Principal, DataScope, json.RawMessage) (RecordLimit, error)

type registeredSelector struct {
	title          Label
	collections    []string
	personal       bool
	resolve        RecordSelector
	requiredFields []string
}

type Service struct {
	db              *sql.DB
	rootSet         string
	mu              sync.RWMutex
	actions         map[Check]ActionOptions
	actionOrder     []Check
	sections        []CatalogHeading
	groups          []CatalogHeading
	aliases         map[Check]Check
	subjectSources  map[string]SubjectSource
	recordSelectors map[string]registeredSelector
	selectorOrder   []string
	sockets         *realtime.Service
	initialize      func(context.Context, string, string) (InitialAssignment, error)
}

func New(db *sql.DB) *Service {
	return newService(db, RootSet)
}

// NewWithRootSet uses the configured unrestricted permission set key.
func NewWithRootSet(db *sql.DB, key string) (*Service, error) {
	if key == "" || key == MemberSet {
		return nil, fmt.Errorf("invalid unrestricted permission set %q", key)
	}
	return newService(db, key), nil
}

func newService(db *sql.DB, key string) *Service {
	s := &Service{
		db: db, rootSet: key, actions: make(map[Check]ActionOptions),
		aliases: make(map[Check]Check), subjectSources: make(map[string]SubjectSource),
		recordSelectors: make(map[string]registeredSelector),
	}
	s.registerBuiltins()
	return s
}

// RegisterSubjectSource registers server-owned membership resolution. The
// source must return only active subjects. Built-in subjects cannot be replaced.
func (s *Service) RegisterSubjectSource(kind string, source SubjectSource) error {
	if kind == "" || kind == UserPrincipal || kind == "authenticated" || source == nil {
		return fmt.Errorf("invalid authorization subject source %q", kind)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.subjectSources[kind]; exists {
		return fmt.Errorf("authorization subject source already registered: %q", kind)
	}
	s.subjectSources[kind] = source
	return nil
}

// RegisterRecordSelector installs a server-owned resolver for a record scope.
// A personal scope contributes no positive access to a personless credential.
// Required fields limit which collections can use the scope in rules.
func (s *Service) RegisterRecordSelector(key string, personal bool, resolve RecordSelector, requiredFields ...string) error {
	return s.registerSelector(key, registeredSelector{personal: personal, resolve: resolve, requiredFields: slices.Clone(requiredFields)})
}

func (s *Service) RegisterCollectionSelector(key string, title Label, collections []string, personal bool, resolve RecordSelector) error {
	if len(collections) == 0 || slices.Contains(collections, "") {
		return fmt.Errorf("missing collections for authorization record selector %q", key)
	}
	return s.registerSelector(key, registeredSelector{title: title, collections: slices.Clone(collections), personal: personal, resolve: resolve})
}

func (s *Service) registerSelector(key string, selector registeredSelector) error {
	if key == "" || selector.resolve == nil || slices.Contains([]string{"allRecords", "users.self", "users.myDepartment", "users.nonProtected", "customFilter", "recordsIOwn", "recordsICreated"}, key) {
		return fmt.Errorf("invalid authorization record selector %q", key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.recordSelectors[key]; exists {
		return fmt.Errorf("authorization record selector already registered: %q", key)
	}
	s.recordSelectors[key] = selector
	s.selectorOrder = append(s.selectorOrder, key)
	return nil
}

// Register adds an exact resource action. Requirements name other actions on
// the same resource. Unknown requirements and cycles deny checks until fixed.
func (s *Service) Register(check Check, options ActionOptions) error {
	if !validCheck(check) || check.Resource.ID == "*" || check.Action == "*" || check.Resource.Type == "*" ||
		(check.Resource.Type == "page" && check.Action != "access") {
		return fmt.Errorf("invalid authorization action: %+v", check)
	}
	if options.Collection == "" && (options.Operation != "" || options.ScopeKey != "" || len(options.RecordAccess) != 0) {
		return fmt.Errorf("collection required for authorization action: %+v", check)
	}
	if options.Collection != "" && len(options.DataScopes) != 0 {
		return fmt.Errorf("authorization action mixes collection and named slots: %+v", check)
	}
	scopes := options.RecordScopes()
	for i, scope := range scopes {
		if scope.Key == "" || scope.Collection == "" || !slices.Contains([]string{"read", "create", "update", "delete"}, scope.Operation) {
			return fmt.Errorf("invalid collection slot: %+v", scope)
		}
		if slices.ContainsFunc(scopes[:i], func(previous DataScope) bool { return previous.Key == scope.Key }) {
			return fmt.Errorf("duplicate collection slot: %q", scope.Key)
		}
		if scope.DefaultValue != "" && (scope.Operation == "create" || scope.RecordAccess != nil && !slices.Contains(scope.RecordAccess, scope.DefaultValue)) {
			return fmt.Errorf("invalid default Record Access for slot: %q", scope.Key)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.actions[check]; exists || s.aliases[check] != (Check{}) {
		return fmt.Errorf("authorization action already registered: %+v", check)
	}
	seen := make(map[Check]bool, len(options.Aliases))
	for _, alias := range options.Aliases {
		if !validCheck(alias) || alias == check || seen[alias] || s.aliases[alias] != (Check{}) {
			return fmt.Errorf("invalid or duplicate authorization alias: %+v", alias)
		}
		if _, exists := s.actions[alias]; exists {
			return fmt.Errorf("authorization alias shadows an action: %+v", alias)
		}
		seen[alias] = true
	}
	s.actions[check] = cloneOptions(options)
	s.actionOrder = append(s.actionOrder, check)
	for _, alias := range options.Aliases {
		s.aliases[alias] = check
	}
	return nil
}

func validCheck(check Check) bool {
	return check.Resource.Type != "" && check.Resource.ID != "" && check.Action != ""
}

func (s *Service) registerBuiltins() {
	add := func(check Check, options ActionOptions) {
		if err := s.Register(check, options); err != nil {
			panic(err)
		}
	}
	for _, page := range []string{"settings.roles", "settings.users"} {
		add(PageAccess(page), ActionOptions{})
	}
	for old, action := range map[string]string{"read": "view", "create": "create", "update": "edit", "delete": "delete", "assign": "assign"} {
		add(ActionAccess("authorization.roles", action), ActionOptions{
			Aliases:           []Check{{Resource{"settings", "authorization.permission-sets"}, old}},
			CredentialAllowed: true, HighRisk: action != "view",
		})
	}
	for page, legacy := range map[string]string{"defaultAccess": "default-access", "sharingRules": "sharing-rules", "restrictionRules": "restriction-rules"} {
		add(PageAccess("settings."+page), ActionOptions{})
		resource := "authorization." + page
		for old, action := range map[string]string{"read": "view", "create": "create", "update": "edit", "delete": "delete"} {
			add(ActionAccess(resource, action), ActionOptions{
				Aliases:           []Check{{Resource{"settings", resource}, old}, {Resource{"settings", "authorization." + legacy}, old}},
				CredentialAllowed: true, HighRisk: action != "view",
			})
		}
	}
	for _, action := range []string{"read", "create", "update", "delete"} {
		add(Check{Resource: Resource{Type: "database.collection", ID: "user"}, Action: action}, ActionOptions{
			ResourceTitle: Label{Key: "management.users", Namespace: "@nocobase/app-plugin-users"}, CredentialAllowed: true,
		})
	}
	for old, action := range map[string]string{
		"read": "view", "invite": "invite", "create": "create", "update": "edit", "delete": "delete", "disable": "disable",
		"enable": "enable", "assign-role": "assignRole", "reset-password": "resetPassword", "revoke-sessions": "revokeSessions",
	} {
		options := ActionOptions{
			Requires:   []string{"view"},
			Aliases:    []Check{{Resource{"user", "*"}, old}},
			Collection: "user", Operation: "update",
			RecordAccess:      []string{"allRecords", "users.self", "users.myDepartment", "users.nonProtected", "customFilter"},
			CredentialAllowed: true, HighRisk: action == "delete" || action == "assignRole",
		}
		switch action {
		case "view":
			options.Requires, options.Operation = nil, "read"
		case "create", "invite":
			options.Operation = "create"
		case "delete":
			options.Operation = "delete"
		}
		add(ActionAccess("users", action), options)
	}
}
