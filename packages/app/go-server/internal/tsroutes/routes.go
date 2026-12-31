// Package tsroutes bundles and serves declarative TypeScript routes.
package tsroutes

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"nocobase.local/server/internal/accessrules"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/appearance"
	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/authldap"
	"nocobase.local/server/internal/authsettings"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/department"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/explorer"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/locales"
	"nocobase.local/server/internal/knowledge"
 "nocobase.local/server/internal/mail"
	"nocobase.local/server/internal/mailtransport"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/permissionsets"
	"nocobase.local/server/internal/queue"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/routeplan"
	"nocobase.local/server/internal/sampledata"
	"nocobase.local/server/internal/scheduler"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/session"
	"nocobase.local/server/internal/tableviews"
	"nocobase.local/server/internal/tsquery"
	"nocobase.local/server/internal/users"
	"nocobase.local/server/internal/verification"
	"nocobase.local/server/internal/webpush"
)

// Options identifies a source entry or a self-contained staged plugin bundle.
// Authenticate must return an error unless the request has a valid principal.
type Options struct {
	Concurrency          *ConcurrencyBinding
	LockAdapters         []string
	AgentSubjects        map[string]host.SubjectBinding
	SubjectGrants        []string
	Entry                string
	APIPrefix            string
	AppName              string
	Logger               *slog.Logger
	PublicBasePath       string
	Compiler             script.Compiler
	Authenticate         func(*http.Request) error
	AuthenticateUser     func(*http.Request) (string, error)
	Queue                *queue.Service
	Realtime             *realtime.Service
	Jobs                 *jobs.Service
	Scheduler            *scheduler.Service
	Authorization        *AuthorizationBinding
	Rules                *accessrules.Binding
	SignInRegistry       *authsettings.SignInRegistry
	Discovery            authsettings.Discovery
	AuthProtocol         *AuthProtocol
	Query                *tsquery.Adapter
	Workflow             bool
	Broker               *BrokerBinding
	InspectSubscriptions bool
	Notifications        *notification.Service
	NotificationGrants   map[string][]string
	TransientChannels    map[string]string
	SendChannels         map[string]string
	MailProviders        *mailtransport.Registry
	Knowledge *knowledge.Binding
 MailCore *mail.Binding
	ApprovalFunctions    *functions.Registry
	TableViewSources     *tableviews.Registry
	TableSettings        *tableviews.Binding
	Verification         *verification.Binding
	WebPush              *webpush.Binding
	LDAP                 *authldap.Binding
	APIKeys              *apikeys.Binding
	Demo                 *demomode.Service
	Organization         *sql.DB
	Department           *department.Binding
	DepartmentDirectory  *DepartmentDirectory
	Users                *users.Binding
	DemoDataset          *DemoDatasetBinding
	DemoMode             map[string]any
	Appearance           *appearance.Binding
	Files                *drive.Service
	FileRepositories     *FileRepositories
	Explorer             *explorer.Binding
	VerificationCatalog  *collection.Catalog
	TableViewACL         *authorization.Service
	Templates            map[string][]byte
	Config               map[string]any
	Locales              []string
	SampleData           *sampledata.Service
}

// Route is an application-local ServeMux registration. Its pattern includes
// the API prefix for API routes and omits the external application mount.
type Route struct {
	Owner                  string
	Scope                  string
	Pattern                string
	AuthenticationRequired bool
	Handler                http.Handler
	Middleware             func(http.Handler) http.Handler
}

// Contribution contains the API operations and named schemas declared by a plugin.
type Contribution struct {
	Paths   map[string]map[string]json.RawMessage
	Schemas map[string]json.RawMessage
}

// Prepared is a plugin contribution. Stateful plugins expose routes after Boot.
type Prepared struct {
	owner          string
	database       []string
	services       *serviceRuntime
	routes         []Route
	ordered        []Route
	openAPI        Contribution
	standaloneOnly bool
}

// Routes returns endpoint registrations with same-plugin authentication applied.
func (p *Prepared) Routes() []Route { return append([]Route(nil), p.routes...) }

// OrderedRoutes returns endpoints and standalone middleware for composition
// with other route contributions. Endpoint handlers enforce inline authentication.
func (p *Prepared) OrderedRoutes() []Route { return append([]Route(nil), p.ordered...) }

func (p *Prepared) OpenAPI() Contribution { return p.openAPI }

func (p *Prepared) Owner() string { return p.owner }

func (p *Prepared) DatabaseTasks() []string { return append([]string(nil), p.database...) }

func (p *Prepared) Stateful() bool { return p.services != nil }

func (o Options) application() applicationInput {
	return applicationInput{
		LockAdapters: o.LockAdapters,
		DemoMode:     o.DemoMode,
		AppName:      o.AppName, PublicBasePath: o.PublicBasePath, APIPrefix: o.APIPrefix,
		SampleData: o.SampleData != nil, TableViews: o.TableViewSources != nil,
		Approvals:      o.ApprovalFunctions != nil,
		UserDepartments: o.Users != nil && o.Users.Departments(),
		InspectNotice:   o.InspectSubscriptions,
		LiveTopics:      o.Realtime != nil && !o.InspectSubscriptions,
		PolicyDatabase: o.Authorization != nil && o.Authorization.Catalog != nil,
		Locales:        o.Locales, PublicPaths: config.PublicPaths(),
	}
}

type applicationInput struct {
	LockAdapters   []string `json:"lockAdapters,omitempty"`
	DemoMode       map[string]any `json:"demoMode,omitempty"`
	AppName        string   `json:"appName"`
	PublicBasePath string   `json:"publicBasePath"`
	APIPrefix      string   `json:"apiPrefix"`
	SampleData     bool     `json:"sampleData,omitempty"`
	Approvals      bool     `json:"approvals,omitempty"`
	UserDepartments bool `json:"userDepartments,omitempty"`
	InspectNotice   bool `json:"inspectNotice,omitempty"`
	LiveTopics      bool `json:"liveTopics,omitempty"`
	TableViews     bool     `json:"tableViews,omitempty"`
	PolicyDatabase bool     `json:"policyDatabase,omitempty"`
	Locales        []string `json:"locales,omitempty"`
	PublicPaths    []string `json:"publicPaths,omitempty"`
}

type declaration struct {
	Scope          string `json:"scope"`
	Method         string `json:"method"`
	Path           string `json:"path"`
	Auth           bool   `json:"auth"`
	StandaloneAuth bool   `json:"standaloneAuth"`
	Authz          bool   `json:"authz,omitempty"`
	ScopedKeys     bool   `json:"scopedKeys,omitempty"`
}

type manifest struct {
	TableSources     []tableviews.TableSource `json:"tableSources"`
	TablePermissions bool                     `json:"tablePermissions"`
	TablePlacement   *permissionPlacement     `json:"tablePlacement"`
	MailProviders    []mailDefinition         `json:"mailProviders"`
	Resources        []json.RawMessage        `json:"resources"`
	Headings         permissionHeadings       `json:"headings"`
	Workspace        json.RawMessage          `json:"workspace"`
	Records          []selectorDefinition     `json:"records"`
	Collections      []collectionDefinition   `json:"collections"`
	Kinds            []notification.Kind      `json:"kinds"`
	Subscriptions    []string                 `json:"subscriptions"`
	Database         []string                 `json:"database"`
	Configuration    bool                     `json:"configuration"`
	Owner            string                   `json:"owner"`
	Stateful         bool                     `json:"stateful"`
	Translations     bool                     `json:"translations"`
	LocaleNames      []string                 `json:"localeNames"`
	LocaleError      string                   `json:"localeError"`
	FileExposures    []*fileExposure          `json:"fileExposures"`
	Routes           []struct {
		declaration
		SchedulerAudit *schedulerAudit `json:"schedulerAudit"`
		DepartmentAudit *departmentAudit `json:"departmentAudit"`
		UsersAudit *usersAudit `json:"usersAudit"`
		Hidden bool `json:"hidden"`
		ProbeAudit *protocolLabel `json:"probeAudit"`
		Operation  json.RawMessage  `json:"operation"`
		Repository *repositoryRoute `json:"repository"`
		Index      int              `json:"index"`
	} `json:"routes"`
	Guards []struct {
		Scope string `json:"scope"`
		Path  string `json:"path"`
		Index int    `json:"index"`
		Used  bool   `json:"used"`
	} `json:"guards"`
	Schemas map[string]json.RawMessage `json:"schemas"`
}

var prefixPattern = regexp.MustCompile(`^(/[a-zA-Z0-9._~-]+)+$`)
var pluginNamePattern = regexp.MustCompile(`^@[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9-]*$`)
var parameterPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Prepare compiles and inspects the bundle in an isolated program call.
// Service providers and their routes are initialized by Boot.
func Prepare(ctx context.Context, options Options) (*Prepared, error) {
	if options.Entry == "" || options.Compiler == nil {
		return nil, errors.New("TS routes require an entry and script compiler")
	}
	if options.APIPrefix == "" {
		options.APIPrefix = "/api"
	}
	if !prefixPattern.MatchString(options.APIPrefix) || path.Clean(options.APIPrefix) != options.APIPrefix {
		return nil, fmt.Errorf("invalid TS routes API prefix %q", options.APIPrefix)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source, err := readEntry(options.Entry)
	if err != nil {
		return nil, err
	}
	compile := options.Compiler.Compile
	if compiler, ok := options.Compiler.(script.HTTPCompiler); ok {
		compile = compiler.CompileHTTP
	}
	program, err := compile(options.Entry, source, "invoke")
	if err != nil {
		return nil, fmt.Errorf("compile TS route plugin %s: %w", options.Entry, err)
	}
	input, err := json.Marshal(struct {
		Describe    bool             `json:"describe"`
		Application applicationInput `json:"application"`
		Config      map[string]any   `json:"config,omitempty"`
	}{true, options.application(), options.Config})
	if err != nil {
		return nil, err
	}
	data, err := program.Call(script.Maintenance(ctx), input)
	if err != nil {
		return nil, fmt.Errorf("inspect TS route plugin %s: %w", options.Entry, err)
	}
	var spec manifest
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("decode TS route plugin %s: %w", options.Entry, err)
	}
	if !pluginNamePattern.MatchString(spec.Owner) {
		return nil, errors.New("TS route plugin requires a scoped package name")
	}
	if spec.Owner == FileExamplePlugin {
		if !options.InspectSubscriptions {
			if err := options.FileRepositories.declare(spec.FileExposures); err != nil {
				return nil, err
			}
		}
	} else if options.FileRepositories != nil || len(spec.FileExposures) > 0 {
		return nil, errors.New("invalid file repository owner")
	}
	prepared := &Prepared{owner: spec.Owner, database: spec.Database}
	if spec.Stateful {
		if spec.LocaleError != "" || spec.Translations && spec.LocaleNames == nil {
			return nil, fmt.Errorf("cannot load locale declarations for %s: %s", spec.Owner, spec.LocaleError)
		}
		runtime := &serviceRuntime{options: options, owner: spec.Owner, translations: spec.Translations}
		if len(spec.LocaleNames) != 0 {
			runtime.namespace = &localeNamespace{Name: spec.Owner, Locales: spec.LocaleNames, program: program}
		}
		if instantiator, ok := program.(script.HostInstantiator); ok {
			runtime.selectorHost = instantiator
		} else {
			if options.Queue != nil || options.Realtime != nil || options.Jobs != nil || options.Query != nil || options.Notifications != nil || options.Broker != nil || options.Scheduler != nil || options.Files != nil || options.Authorization != nil || options.MailProviders != nil || options.TableViewSources != nil || options.Templates != nil {
				return nil, fmt.Errorf("TS providers for %s require a host-enabled script instantiator", spec.Owner)
			}
			instantiator, ok := program.(script.Instantiator)
			if !ok {
				return nil, fmt.Errorf("TS service providers for %s require a script instantiator", spec.Owner)
			}
			runtime.instantiate = instantiator.Instantiate
		}
		runtime.lifetime, runtime.cancel = context.WithCancel(context.WithoutCancel(ctx))
		prepared.services = runtime
		if spec.Owner == ConcurrencyPlugin && options.Concurrency != nil {
			options.Concurrency.provider = runtime
		}
		return prepared, nil
	}
	if !spec.Configuration && len(spec.Routes)+len(spec.Guards)+len(spec.Database) == 0 {
		return nil, errors.New("TS plugin requires routes, providers, database or configuration declarations")
	}
	if err := prepared.collectRoutes(options, spec, program.Call); err != nil {
		return nil, err
	}
	return prepared, nil
}

type invokeScript func(context.Context, json.RawMessage) (json.RawMessage, error)

func roleDefinition(method, path string) bool {
	return method == http.MethodPost && path == "/authorization/permissionSets" ||
		(method == http.MethodPatch || method == http.MethodDelete) && path == "/authorization/permissionSets/:key"
}

func roleAssignment(method, path string) bool {
	return method == http.MethodPost && path == "/authorization/permissionSets/:key/assignments" ||
		method == http.MethodDelete && path == "/authorization/permissionSets/:key/assignments/:assignmentId"
}

type roleLookups struct{ subjects, assignments http.Handler }

func (l *roleLookups) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key, child := r.PathValue("key"), r.PathValue("child")
	switch {
	case key == "subjects":
		r.SetPathValue("type", child)
		l.subjects.ServeHTTP(w, r)
	case child == "assignments":
		l.assignments.ServeHTTP(w, r)
	default:
		apierror.NotFound(w, r)
	}
}

type approvalLookups struct{ events, version http.Handler }

func (l *approvalLookups) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key, section, child := r.PathValue("key"), r.PathValue("section"), r.PathValue("child")
	switch {
	case section == "versions":
		r.SetPathValue("versionNo", child)
		l.version.ServeHTTP(w, r)
	case key == "documents" && child == "events" && strings.Trim(section, "0123456789") == "":
		r.SetPathValue("id", section)
		l.events.ServeHTTP(w, r)
	default:
		apierror.NotFound(w, r)
	}
}

func (p *Prepared) collectRoutes(options Options, spec manifest, invoke invokeScript) error {
	var lookups keyLookups
	var approvalPaths approvalLookups
	if spec.Owner == ApprovalsPlugin {
		if !options.InspectSubscriptions && (options.Authorization == nil || options.Authorization.ApprovalDirectory == nil || options.Authorization.Permissions == nil || options.ApprovalFunctions == nil) {
			return errors.New("missing approvals host")
		}
		paths := map[string]bool{
			"/approvalFlows": true,
			"/approvalFlows/:key/startForm": true,
			approvalDocumentsPath: true,
			approvalTasksPath: true,
			approvalTimelinePath: true,
			"/approvalFlows/tasks/counts": true, "/approvalFlows/tasks/groups": true, "/approvalFlows/people": true,
			"/approvalFlows/functions": true, "/approvalFlows/roles": true, "/approvalFlows/noticeTemplates": true,
			"/approvalFlows/:key/settings": true, "/approvalFlows/:key/versions": true, "/approvalFlows/:key/overview": true,
			"/approvalFlows/:key/deliveries": true, approvalVersionPath: true,
			"/approvalFlows/:key/fields": true, "/approvalFlows/:key/initiators": true,
		}
		settings := false
		removals := map[string]bool{approvalFlowPath: true, approvalVersionPath: true}
		for _, e := range spec.Routes {
			patch := e.Method == http.MethodPatch && e.Path == approvalSettingsPath && !settings
			if patch {
				settings = true
			} else if e.Method == http.MethodDelete && removals[e.Path] {
				delete(removals, e.Path)
			} else if !paths[e.Path] || e.Method != http.MethodGet {
				return errors.New("unexpected approvals route: " + e.Path)
			} else {
				delete(paths, e.Path)
			}
			if e.Scope != "api" || !e.Auth || !e.Authz || e.ScopedKeys == patch || e.StandaloneAuth || e.Repository != nil || e.Hidden || len(e.Operation) == 0 {
				return errors.New("invalid approvals route: " + e.Path)
			}
		}
		if !settings || len(removals) != 0 || len(paths) != 0 || len(spec.Guards) != 0 {
			return errors.New("incomplete approvals route manifest")
		}
	} else if options.Authorization != nil && options.Authorization.ApprovalDirectory != nil {
		return errors.New("invalid approvals plugin owner")
	}
	var rolePaths roleLookups
	if spec.Owner == AuthorizationPlugin {
		if !options.InspectSubscriptions && (options.Authorization == nil || options.Authorization.Startup == nil || options.Authorization.Roles == nil || options.Authorization.Inspector == nil || options.Authorization.Permissions == nil) {
			return errors.New("missing authorization host")
		}
		paths := map[string]bool{
			"GET /authorization/permissions":                                     true,
			"GET /authorization/permissionSets/options":                           true,
			"GET /authorization/permissionSets/grantableOptions":                  true,
			"GET /authorization/permissionSets":                                   true,
			"GET /authorization/permissionSets/:key":                              true,
			"GET /authorization/permissionSets/:key/assignments":                  true,
			"GET /authorization/permissionSets/subjects/:type":                    true,
			"POST /authorization/permissionSets/subjects/:type/resolve":           true,
			"POST /authorization/permissionSets/:key/assignments":                 true,
			"DELETE /authorization/permissionSets/:key/assignments/:assignmentId": true,
			"POST /authorization/permissionSets":                                  true,
			"PATCH /authorization/permissionSets/:key":                            true,
			"DELETE /authorization/permissionSets/:key":                           true,
			"GET /authorization/inspector/options": true,
			"GET /authorization/inspector/subjects/:type": true,
			"POST /authorization/inspector/subjects/:type/resolve": true,
			"POST /authorization/inspector/decide": true,
			"POST /authorization/inspector/batchDecide": true,
			"POST /authorization/inspector/records": true,
			"GET /authorization/inspector/configuredAccess": true,
			"GET /authorization/inspector/health": true,
		}
		for _, e := range spec.Routes {
			key := e.Method + " " + e.Path
			if !paths[key] || e.Scope != "api" || !e.Auth || !e.Authz || !e.ScopedKeys || e.StandaloneAuth || e.Repository != nil {
				return errors.New("invalid authorization route")
			}
			delete(paths, key)
		}
		if len(paths) != 0 || len(spec.Guards) != 0 {
			return errors.New("incomplete authorization route manifest")
		}
	} else if options.Authorization != nil && options.Authorization.Roles != nil {
		return errors.New("invalid authorization plugin owner")
	}
	if spec.Owner == knowledge.PackageName {
		if err := validateKnowledge(spec, options); err != nil {
			return err
		}
	} else if options.Knowledge != nil {
		return errors.New("invalid Knowledge plugin owner")
	}
 if spec.Owner==mail.PackageName {if err:=validateMailRoutes(spec,options);err!=nil{return err}}else if options.MailCore!=nil{return errors.New("invalid mail plugin owner")}
	if spec.Owner == notification.PackageName {
		if err := validateNoticeRoutes(spec, options); err != nil {
			return err
		}
	}
	if spec.Owner == users.PackageName {
		if err := validateUsersRoutes(spec, options); err != nil {
			return err
		}
	} else if options.Users != nil {
		return errors.New("invalid users plugin owner")
	}
	if spec.Owner == DepartmentPlugin {
		if err := validateDepartmentRoutes(spec, options); err != nil {
			return err
		}
	} else if options.Department != nil || options.DepartmentDirectory != nil || options.Authorization != nil && options.Authorization.Department {
		return errors.New("invalid department plugin owner")
	}
	if spec.Owner == OrganizationPlugin {
		if err := validateOrganizationRoutes(spec, options); err != nil {
			return err
		}
	} else if options.Organization != nil {
		return errors.New("invalid organization plugin owner")
	}
	if spec.Owner == demomode.PackageName {
		if err := validateDemoRoutes(spec, options); err != nil {
			return err
		}
	} else if options.Demo != nil || options.Authorization != nil && options.Authorization.Demo {
		return errors.New("invalid demo plugin owner")
	}
	if spec.Owner == apikeys.PackageName {
		if err := validateKeyRoutes(spec, options); err != nil {
			return err
		}
		lookups = make(keyLookups)
	} else if options.APIKeys != nil || options.Authorization != nil && options.Authorization.APIKeys {
		return errors.New("invalid API key plugin owner")
	}
	if spec.Owner == FilesPlugin {
		if err := validateFileRoutes(spec, options); err != nil {
			return err
		}
	} else if options.Files != nil || options.Authorization != nil && options.Authorization.Files {
		return errors.New("invalid storage plugin owner")
	}
	if spec.Owner == SchedulerPlugin {
		if err := validateSchedulerRoutes(spec, options); err != nil {
			return err
		}
	} else if options.Authorization != nil && options.Authorization.Scheduler {
		return errors.New("invalid scheduler plugin owner")
	}
	if spec.Owner == appearance.PackageName {
		if err := validateConfigRoutes(spec, options); err != nil {
			return err
		}
	} else if options.Appearance != nil || options.Authorization != nil && options.Authorization.Appearance {
		return errors.New("invalid configuration plugin owner")
	}
	if spec.Owner == explorer.PackageName {
		if err := validateExplorer(spec); err != nil {
			return err
		}
		if !options.InspectSubscriptions && (options.Explorer == nil || options.Authorization == nil || options.Authorization.ScopedRead != authorization.ActionAccess("databaseExplorer", "read")) {
			return errors.New("database explorer requires a scoped read binding")
		}
	}
	routes := make([]Route, 0, len(spec.Routes))
	openAPI := Contribution{Paths: make(map[string]map[string]json.RawMessage), Schemas: spec.Schemas}
	standaloneOnly := false
	type orderedRoute struct {
		index int
		route Route
	}
	ordered := make([]orderedRoute, 0, len(spec.Routes)+len(spec.Guards))
	check := http.NewServeMux()
	for index, entry := range spec.Routes {
		protocol := spec.Owner == AuthenticationPlugin && entry.Path == protocolPath
		if protocol {
			if !entry.Hidden || entry.Scope != "api" || entry.Method != http.MethodGet && entry.Method != http.MethodPost || entry.Auth || entry.Authz || entry.ScopedKeys || entry.StandaloneAuth || entry.Repository != nil || len(entry.Operation) != 0 || !options.InspectSubscriptions && (options.AuthProtocol == nil || options.AuthProtocol.Mux == nil || options.AuthProtocol.ClientAddress == nil) {
				return errors.New("invalid authentication protocol gateway")
			}
		} else if spec.Owner == AuthenticationPlugin {
			public := entry.Path == "/authentication/signIn" || entry.Path == "/authentication/capabilities"
			settings := entry.Path == "/authentication/settings"
			catalog := entry.Path == "/authentication/settings/authenticators"
			item := entry.Path == "/authentication/settings/authenticators/:name"
			probe := entry.Path == "/authentication/settings/authenticators/:name/test"
			allowed := entry.Method == http.MethodGet && (public || settings || catalog || entry.Path == "/authentication/providers") ||
				entry.Method == http.MethodPatch && (item || settings) || entry.Method == http.MethodPost && (catalog || probe) || entry.Method == http.MethodDelete && item
			if entry.Scope != "api" || !allowed || entry.Auth == public || entry.Authz != (settings || catalog || item || probe) || entry.ScopedKeys != settings || (!options.InspectSubscriptions && options.Discovery == nil) {
				return errors.New("invalid authentication discovery route")
			}
		}
		if spec.Owner == knowledge.PackageName && (strings.HasPrefix(entry.Path, "/knowledge/proposals") || entry.Path == "/knowledge/tickets/:ticketId/redeem") {
			settings, _ := options.Config["knowledge"].(map[string]any)
			if settings["proposals"] == false {
				continue
			}
		}
		if spec.Owner == knowledge.PackageName && (knowledgeIndexAdmin(entry.Path) || entry.Path == "/knowledge/chunking" || entry.Path == "/knowledge/indexing" || entry.Path == "/knowledge/docs/:docId/reindex") {
			settings, _ := options.Config["knowledge"].(map[string]any)
			if settings["indexingEnabled"] == false {
				continue
			}
		}
		if entry.ScopedKeys && (!entry.Auth || !entry.Authz || entry.Scope != "api" || !options.InspectSubscriptions && (options.Authorization == nil || options.Authorization.Roles == nil && options.Authorization.ApprovalDirectory == nil && !options.Authorization.OwnResources && !options.Authorization.Authentication && !options.Authorization.Department && !options.Authorization.Notice && !options.Authorization.Mail && options.Users == nil && !(spec.Owner == knowledge.PackageName && options.Authorization.Knowledge && knowledgeIndexAdmin(entry.Path)) || options.Authorization.Permissions == nil)) {
			return errors.New("scoped credentials require an authorized application API route")
		}
		if (entry.Auth || entry.StandaloneAuth) && options.Authenticate == nil && options.AuthenticateUser == nil {
			return fmt.Errorf("TS route %s %s requires the host authentication callback", entry.Method, entry.Path)
		}
		if !protocol && p.Stateful() && entry.Scope == "api" && !entry.Auth && !entry.StandaloneAuth && !entry.localePreference(spec.Owner) && !declaresPublicAccess(entry.Operation) && !demoModelRoute(spec.Owner, entry.declaration) {
			return fmt.Errorf("public TS service route %s %s requires an explicit empty OpenAPI security array", entry.Method, entry.Path)
		}
		if strings.HasSuffix(entry.Path, "/*") && (entry.Path == "/*" || strings.HasPrefix(entry.Path, "/:")) {
			return fmt.Errorf("TS wildcard endpoint %s needs a literal path prefix", entry.Path)
		}
		pattern, docPath, params, err := entry.patterns(options.APIPrefix)
		if err != nil {
			return fmt.Errorf("declare TS route %s %s: %w", entry.Method, entry.Path, err)
		}
		if spec.Owner == FileExamplePlugin {
			if !options.InspectSubscriptions {
				if err := options.FileRepositories.bind(entry.declaration, entry.Repository, options); err != nil {
					return err
				}
			}
		} else if entry.Repository != nil {
			if !entry.Authz || entry.Method != http.MethodPost || entry.Scope != "api" || !strings.HasSuffix(entry.Path, "/"+entry.Repository.Name+"/"+string(entry.Repository.Action)) {
				return fmt.Errorf("invalid repository route %q", entry.Path)
			}
			if options.Authorization != nil {
				if err := entry.Repository.bind(options); err != nil {
					return err
				}
			}
		}
		handler := endpointHandler(invoke, p.services, options, spec.Owner, index, entry.declaration, params, entry.Repository)
		if spec.Owner == ApprovalsPlugin && entry.Method != http.MethodGet {
			handler = approvalAudit(entry.Path, handler)
		}
		if spec.Owner == AuthenticationPlugin && entry.Path == "/authentication/settings/authenticators/:name/test" {
			handler, err = entry.ProbeAudit.probe(handler)
			if err != nil {
				return err
			}
		}
		if spec.Owner == notification.PackageName {
			handler = noticeAudit(entry.Path, entry.Method, handler)
		}
		if spec.Owner == FilesPlugin && entry.Path == checkDiskPath {
			handler = auditDiskCheck(handler)
		}
		if spec.Owner == users.PackageName && entry.UsersAudit != nil {
			handler = entry.UsersAudit.wrap(handler)
		}
		if spec.Owner == DepartmentPlugin && entry.DepartmentAudit != nil {
			handler = entry.DepartmentAudit.wrap(handler)
		}
		if (spec.Owner == SchedulerPlugin || spec.Owner == apikeys.PackageName) && entry.SchedulerAudit != nil {
			handler, err = entry.SchedulerAudit.wrap(entry.Operation, handler)
			if err != nil {
				return err
			}
		}
		if options.LDAP != nil {
			read := entry.Method == http.MethodGet && entry.Path == authldap.SettingsPath
			test := entry.Method == http.MethodPost && entry.Path == authldap.ConnectionPath
			if spec.Owner != authldap.PackageName || !entry.Auth || entry.Scope != "api" || (!read && !test) {
				return errors.New("unprotected LDAP endpoint")
			}
			if test {
				handler = authldap.AuditConnection(handler.ServeHTTP)
			}
		}
		if b := options.Authorization; b != nil && b.ScopedRead.Action != "" && (b.Permissions == nil || !entry.Auth || !entry.Authz || entry.Scope != "api" || entry.Method != http.MethodGet) {
			return errors.New("scoped read requires an authenticated and authorized API GET")
		}
		if options.WebPush != nil && (spec.Owner != webpush.PackageName || entry.Scope == "api" && !entry.Auth || entry.Scope == "root" && (entry.Path != "/push-worker.js" || entry.Method != http.MethodGet)) {
			return errors.New("unprotected Web Push endpoint")
		}
		if options.Verification != nil && (spec.Owner != verification.PackageName || entry.Scope != "api" || !entry.Auth && (entry.Method != http.MethodPost || entry.Path != "/verification/codes/send")) {
			return errors.New("unprotected verification endpoint")
		}
		if options.TableSettings != nil && (spec.Owner != tableviews.PackageName || !entry.Auth || !entry.Authz) {
			return errors.New("unprotected table settings endpoint")
		}
		if options.Rules != nil {
			if !entry.Auth || !entry.Authz {
				return errors.New("unprotected rule endpoint")
			}
			handler = options.Rules.Audit(entry.Method, entry.Path, handler)
		}
		installRoute := true
		if spec.Owner == ApprovalsPlugin && entry.Method == http.MethodGet {
			switch entry.Path {
			case approvalTimelinePath:
				approvalPaths.events = handler
				pattern, handler = "GET "+options.APIPrefix+"/approvalFlows/{key}/{section}/{child}", &approvalPaths
			case approvalVersionPath:
				approvalPaths.version = handler
				installRoute = false
			}
		} else if spec.Owner == AuthorizationPlugin {
			if roleAssignment(entry.Method, entry.Path) || roleDefinition(entry.Method, entry.Path) {
				handler = permissionsets.AuditWrite(entry.Method, entry.Path, handler)
			} else {
				switch entry.Path {
				case "/authorization/permissionSets/subjects/:type":
					rolePaths.subjects = handler
					pattern, handler = "GET "+options.APIPrefix+"/authorization/permissionSets/{key}/{child}", &rolePaths
				case "/authorization/permissionSets/:key/assignments":
					rolePaths.assignments = handler
					installRoute = false
				}
			}
		} else if lookups != nil && entry.Method == http.MethodGet && lookups.match(entry.Path, handler) {
			installRoute = len(lookups) == 1
		}
		if installRoute {
			if len(lookups) == 1 && lookups[entry.Path] != nil {
				pattern, handler = "GET "+options.APIPrefix+"/apiKeys/{section}/{value}", lookups
			}
			if err := install(check, pattern, handler); err != nil {
				return err
			}
			route := Route{Owner: spec.Owner, Scope: entry.Scope, Pattern: pattern, AuthenticationRequired: entry.Auth, Handler: handler}
			ordered = append(ordered, orderedRoute{entry.Index, route})
			route.AuthenticationRequired = entry.Auth || entry.StandaloneAuth
			routes = append(routes, route)
		}
		if entry.Scope == "api" && len(entry.Operation) > 0 {
			if openAPI.Paths[docPath] == nil {
				openAPI.Paths[docPath] = make(map[string]json.RawMessage)
			}
			openAPI.Paths[docPath][strings.ToLower(entry.Method)] = entry.Operation
		}
	}
	for _, guard := range spec.Guards {
		if options.Authenticate == nil && options.AuthenticateUser == nil {
			return fmt.Errorf("TS middleware %s requires the host authentication callback", guard.Path)
		}
		pattern, _, _, err := (declaration{Scope: guard.Scope, Method: "ALL", Path: guard.Path}).patterns(options.APIPrefix)
		if err != nil {
			return fmt.Errorf("declare TS middleware %s: %w", guard.Path, err)
		}
		ordered = append(ordered, orderedRoute{guard.Index, Route{
			Owner: spec.Owner, Scope: guard.Scope, Pattern: pattern, AuthenticationRequired: true,
			Middleware: authenticationMiddleware(options.authenticate),
		}})
		standaloneOnly = standaloneOnly || !guard.Used
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].index < ordered[j].index })
	p.ordered = make([]Route, 0, len(ordered))
	for _, entry := range ordered {
		p.ordered = append(p.ordered, entry.route)
	}
	p.routes, p.openAPI, p.standaloneOnly = routes, openAPI, standaloneOnly
	return nil
}

func (d declaration) localePreference(owner string) bool {
	return owner == "@nocobase/app-plugin-i18n" && d.Scope == "api" && d.Method == http.MethodPut && d.Path == "/i18n/locale"
}

func declaresPublicAccess(operation json.RawMessage) bool {
	var spec struct {
		Security []json.RawMessage `json:"security"`
	}
	return json.Unmarshal(operation, &spec) == nil && spec.Security != nil && len(spec.Security) == 0
}

func readEntry(entry string) (string, error) {
	switch strings.ToLower(path.Ext(entry)) {
	case ".ts", ".mts", ".cts", ".tsx":
		return bundle(entry, "")
	case ".js":
		data, err := os.ReadFile(entry)
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(string(data), bundleHeader) {
			return bundle(entry, "")
		}
		return string(data), nil
	default:
		return "", fmt.Errorf("unsupported TS route plugin entry %q", entry)
	}
}

func (d declaration) patterns(prefix string) (pattern, docPath string, params []string, err error) {
	switch d.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions, "ALL":
	default:
		return "", "", nil, fmt.Errorf("unsupported method %q", d.Method)
	}
	if !strings.HasPrefix(d.Path, "/") {
		return "", "", nil, fmt.Errorf("expected an absolute route path")
	}
	parts := strings.Split(d.Path[1:], "/")
	for index, part := range parts {
		if strings.HasPrefix(part, ":") {
			param := part[1:]
			if !parameterPattern.MatchString(param) {
				return "", "", nil, fmt.Errorf("invalid path parameter %q", param)
			}
			params = append(params, param)
			parts[index] = "{" + param + "}"
		} else if part == "*" && index == len(parts)-1 {
			continue
		} else if (part != "" || index != len(parts)-1) && (!prefixPattern.MatchString("/"+part) || part == "." || part == "..") {
			return "", "", nil, fmt.Errorf("unsupported path segment %q", part)
		}
	}
	docPath = "/" + strings.Join(parts, "/")
	switch d.Scope {
	case "api":
		if docPath == "/" {
			docPath = prefix
		} else {
			docPath = prefix + docPath
		}
	case "root":
		api := strings.Split(prefix[1:], "/")
		for i, part := range parts {
			if part != "*" && !strings.HasPrefix(part, "{") && part != api[i] {
				break
			}
			if part == "*" || i+1 == len(api) {
				return "", "", nil, fmt.Errorf("root route uses the API prefix %q", prefix)
			}
		}
	default:
		return "", "", nil, fmt.Errorf("unsupported route scope %q", d.Scope)
	}
	pattern = d.Method + " " + docPath
	if strings.HasSuffix(docPath, "/") {
		pattern += "{$}"
	}
	return pattern, docPath, params, nil
}

// Register installs a plugin on the application's API and root routers.
func Register(ctx context.Context, api, root *http.ServeMux, options Options) error {
	prepared, err := Prepare(ctx, options)
	if err != nil {
		return err
	}
	return prepared.Register(api, root)
}

// Register installs the prepared handlers on the supplied muxes. Pass fresh
// muxes or validate conflicts before calling it on existing registrations.
func (p *Prepared) Register(api, root *http.ServeMux) error {
	if p.Stateful() && p.routes == nil {
		return errors.New("TS service providers must boot before route registration")
	}
	if p.standaloneOnly {
		return errors.New("standalone TS authentication middleware requires ordered route registration")
	}
	for _, route := range p.routes {
		if route.Scope == "api" && api == nil || route.Scope == "root" && root == nil {
			return fmt.Errorf("TS route %s needs a %s router", route.Pattern, route.Scope)
		}
	}
	for _, route := range p.routes {
		mux := root
		if route.Scope == "api" {
			mux = api
		}
		if err := install(mux, route.Pattern, route.Handler); err != nil {
			return err
		}
	}
	return nil
}

func install(mux *http.ServeMux, pattern string, handler http.Handler) error {
	return routeplan.RegisterEndpoint(mux, pattern, "", handler)
}

type requestInput struct {
	ApprovalFunctions *[]functions.View `json:"approvalFunctions,omitempty"`
	Protocol      *protocolInput    `json:"protocol,omitempty"`
	ReadID        string            `json:"readID,omitempty"`
	Discovery     any               `json:"discovery,omitempty"`
	File          map[string]any    `json:"file,omitempty"`
	SessionLocale *string           `json:"sessionLocale,omitempty"`
	Method        string            `json:"method"`
	Path          string            `json:"path"`
	URL           string            `json:"url"`
	Params        map[string]string `json:"params"`
	Query         url.Values        `json:"query"`
	Headers       map[string]string `json:"headers"`
	Body          string            `json:"body"`
	Binary        []byte            `json:"binary,omitempty"`
	ByteLength    int               `json:"byteLength"`
	UserID        string            `json:"userId,omitempty"`
	Locale        string            `json:"locale,omitempty"`
	DefaultLocale string            `json:"defaultLocale,omitempty"`
}

type invocation struct {
	Owner       string           `json:"owner"`
	Index       int              `json:"index"`
	Route       declaration      `json:"route"`
	Request     requestInput     `json:"request"`
	Config      map[string]any   `json:"config,omitempty"`
	Application applicationInput `json:"application"`
}

type response struct {
	Status     int                 `json:"status"`
	Headers    map[string][]string `json:"headers"`
	Body       *string             `json:"body"`
	Binary     []byte              `json:"binary"`
	Attachment string              `json:"attachment,omitempty"`
	SettingsPlan *authsettings.SettingsPlan `json:"settingsPlan,omitempty"`
}

// The context value marks successful host authentication, including callers
// that use the legacy error-only authentication callback.
type settingsWriteKey struct{}
type approvalVersionKey struct{}
type approvalFormKey struct{}
type approvalListKey struct{}
type approvalTimelineKey struct{}

const approvalTimelinePath = "/approvalFlows/documents/:id/events"
const approvalTasksPath = "/approvalFlows/tasks"
const approvalDocumentsPath = "/approvalFlows/documents"
type authenticatorWriteKey struct{}
type ruleCallKey struct{}
type tableSettingsKey struct{}
type verificationKey struct{}
type routeUserKey struct{}

func (o Options) authenticate(r *http.Request) (string, error) {
	if userID, ok := r.Context().Value(routeUserKey{}).(string); ok {
		return userID, nil
	}
	if o.AuthenticateUser != nil {
		userID, err := o.AuthenticateUser(r)
		if err == nil && userID == "" {
			err = apierror.NewHTTP(http.StatusUnauthorized, "Authentication is required.")
		}
		return userID, err
	}
	return "", o.Authenticate(r)
}

func authenticationMiddleware(authenticate func(*http.Request) (string, error)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			userID, err := authenticate(r)
			if err != nil {
				return err
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routeUserKey{}, userID)))
			return nil
		})
	}
}

type ldapCallKey struct{}

func endpointHandler(stateless invokeScript, services *serviceRuntime, options Options, owner string, index int, route declaration, params []string, repository *repositoryRoute) http.Handler {
	var settings map[string]any
	if services == nil {
		settings = options.Config
	}
	return apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		var inspection *inspectionRequest
		var branding *appearanceCall
		if owner == explorer.PackageName || owner == SchedulerPlugin || owner == FilesPlugin {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		var table *tableviews.SettingsRequest
		var userID string
		var verificationCall *verification.Invocation
		var pushCall *webpush.Invocation
		var ldapCall *authldap.Invocation
		var keys *apikeys.Invocation
		var permissions *authorization.Permissions
		var demo *demomode.Invocation
		var directory *departmentRequest
		var people *users.Invocation
		var notice *noticeRequest
		var mailbox *mailRequest
		var kb *knowledge.Invocation
		if owner == knowledge.PackageName {
			var err error
			kb, userID, err = options.Knowledge.Open(r, route.Path)
			if err != nil { return err }
			if route.Authz && knowledgeIndexAdmin(route.Path) { permissions = kb.IndexPermissions() }
		} else if owner == mail.PackageName {
 var err error
 permissions,err=options.Authorization.Permissions(r)
 if err!=nil{return err}
 if permissions==nil{return apierror.NewHTTP(401,"Authentication required.")}
 if !route.ScopedKeys && permissions.IsCredential(){return apierror.New(apierror.Options{Status:apierror.PermissionDenied,Reason:"API_KEY_SESSION_FORBIDDEN",Domain:"apiKeys",Message:"This operation requires a signed-in session."})}
			resource, action := "mail.workspace", "use"
			if strings.HasPrefix(route.Path, "/mail/management/") {
				resource, action = "mail.team", "view"
				if route.Method == http.MethodPost { action = "process" }
			} else if strings.HasPrefix(route.Path, "/mail/settings/") {
				resource, action = "mail.admin", "read"
				if strings.HasPrefix(route.Path, "/mail/settings/providers") || route.Path == "/mail/settings/runtime" {
					resource, action = "mail.settings", "manage"
				} else if route.Method == http.MethodPost {
					action = "manage"
				}
			} else if route.Method == http.MethodPost && (strings.HasPrefix(route.Path, "/mail/submissions/") || route.Path == "/mail/messages/sendBulk" || route.Path == "/mail/messages/send") {
				action = "send"
			}
			if err := permissions.Require(r.Context(), authorization.ActionAccess(resource, action)); err != nil {
				return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "MAIL_ACCESS_DENIED", Domain: "mail", Message: "The " + resource + "/" + action + " permission is required."})
			}
 userID=permissions.Principal().ID
 w.Header().Set("Cache-Control","no-store")
 }else if owner == notification.PackageName {
			var err error
			notice, permissions, err = openNotice(r, options, route)
			if err != nil {
				return err
			}
			userID = notice.actor
		} else if options.Users != nil {
			var err error
			people, err = options.Users.Open(w, r, users.Operation(route.Method, route.Path))
			if err != nil {
				return err
			}
			userID, permissions = people.Identity()
			w.Header().Set("Cache-Control", "private, no-store")
		} else if options.Department != nil {
			action := departmentRoutes[route.Method+" "+route.Path]
			var err error
			permissions, err = options.Department.Permissions(r, !route.ScopedKeys)
			if err != nil {
				return err
			}
			userID = permissions.Principal().ID
			directory = &departmentRequest{action: action, acl: options.Department.ACL}
			if route.ScopedKeys {
				if err := permissions.Require(r.Context(), authorization.ActionAccess("department", action)); err != nil {
					return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "AUTHORIZATION_DENIED", Domain: "authorization", Message: "Authorization denied"})
				}
			}
		} else if options.Demo != nil {
			var err error
			w.Header().Set("Cache-Control", "private, no-store")
			demo, permissions, err = options.Demo.Open(r, demoOperation(route.Method, route.Path), options.Authorization.Service.RootPermissionSet(), options.AuthenticateUser, options.Authorization.Permissions)
			if err != nil {
				return err
			}
			if permissions != nil {
				userID = permissions.Principal().ID
			}
		} else if options.APIKeys != nil {
			var err error
			keys, err = options.APIKeys.Open(r, route.Method, route.Path)
			if err != nil {
				return err
			}
			userID, permissions = keys.UserID(), keys.Permissions()
		} else if options.Appearance != nil {
			branding = &appearanceCall{binding: options.Appearance, route: route, file: r.PathValue("file")}
			if route.Auth {
				var err error
				permissions, err = options.Authorization.Permissions(r)
				if err != nil {
					return err
				}
				if err := branding.authorize(r.Context(), permissions); err != nil {
					return err
				}
				userID = branding.actor
			}
		} else if options.LDAP != nil {
			var err error
			ldapCall, err = options.LDAP.Open(r, route.Path == authldap.ConnectionPath)
			if err != nil {
				return err
			}
			userID = ldapCall.UserID
		} else if options.WebPush != nil && route.Scope == "api" {
			w.Header().Set("Cache-Control", "no-store")
			var err error
			pushCall, err = options.WebPush.Open(r, options.authenticate, route.Method == http.MethodPost && route.Path == "/webPush/subscriptions/:id/test")
			if err != nil {
				return err
			}
			userID = pushCall.UserID
		} else if options.Verification != nil {
			w.Header().Set("Cache-Control", "no-store")
			var err error
			verificationCall, err = options.Verification.Open(r, !route.Auth)
			if err != nil {
				return err
			}
			userID = verificationCall.UserID
		} else if options.TableSettings != nil {
			var err error
			table, err = options.TableSettings.Open(r)
			if err != nil {
				return err
			}
			defer table.Close()
			userID = table.Reader().UserID
		} else if b := options.Authorization; b != nil && (b.ScopedRead.Action != "" || b.Scheduler || b.Files || route.ScopedKeys || owner == ApprovalsPlugin || owner == AuthenticationPlugin && route.Auth) {
			var err error
			permissions, err = b.Permissions(r)
			if err != nil {
				return err
			}
			userID = permissions.Principal().ID
		} else if route.Auth || route.StandaloneAuth {
			var err error
			if userID, err = options.authenticate(r); err != nil {
				return err
			}
		}
		ctx := r.Context()
		if kb != nil { ctx = context.WithValue(ctx, knowledgeRequest{}, kb) }
		if owner == explorer.PackageName && r.PathValue("connection") != "" {
			inspection = &inspectionRequest{connection: r.PathValue("connection"), collection: r.PathValue("collection")}
			ctx = context.WithValue(ctx, inspectionKey{}, inspection)
		}
		if demo != nil {
			ctx = context.WithValue(ctx, demoRequest{}, demo)
		}
		if keys != nil {
			ctx = context.WithValue(ctx, keyRequest{}, keys)
		}
		if ldapCall != nil {
			ctx = context.WithValue(ctx, ldapCallKey{}, ldapCall)
		}
		if pushCall != nil {
			ctx = context.WithValue(ctx, pushCallKey{}, pushCall)
		}
		if verificationCall != nil {
			ctx = context.WithValue(ctx, verificationKey{}, verificationCall)
		}
		if userID != "" && options.Notifications != nil {
			ctx = context.WithValue(ctx, routeUserKey{}, userID)
		}
		var rules *accessrules.Invocation
		var frame *permissionFrame
		if table != nil {
			ctx = context.WithValue(ctx, tableSettingsKey{}, table)
		} else if route.Authz || options.Workflow && userID != "" {
			if options.Authorization == nil || options.Authorization.Permissions == nil || userID == "" {
				return apierror.NewHTTP(http.StatusForbidden, "Authorization unavailable")
			}
			var err error
			if owner == OrganizationPlugin {
				permissions, err = options.Authorization.Service.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: userID})
				if err != nil {
					return err
				}
			} else if permissions == nil {
				permissions, err = options.Authorization.Permissions(r)
				if err != nil {
					return err
				}
			}
			if owner == ApprovalsPlugin && !route.ScopedKeys {
				if permissions.IsCredential() && !permissions.CredentialFollowsPerson() {
					return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "SCOPED_KEY_FORBIDDEN", Domain: "authentication", Message: "This endpoint does not accept scoped API keys or service-account keys."})
				}
				permissions.SetAuditScope(ctx)
			}
			if owner == AuthenticationPlugin && route.ScopedKeys && (!permissions.Can(ctx, authorization.ActionAccess("authentication.settings", "read")) || route.Method == http.MethodPatch && !permissions.Can(ctx, authorization.ActionAccess("authentication.settings", "configure"))) {
				return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "AUTHORIZATION_DENIED", Domain: "authorization", Message: "Authorization denied"})
			}
			ctx = context.WithValue(ctx, permissionsKey{}, permissions)
			if owner == AuthorizationPlugin {
				permissions.SetAuditScope(ctx)
				ctx = context.WithValue(ctx, roleRequestKey{}, route.Path)
				if strings.HasPrefix(route.Path, "/authorization/inspector/") {
					ctx = context.WithValue(ctx, roleInspectionKey{}, options.Authorization.Inspector.Open(ctx, route.Path))
				}
			}
			if owner == mail.PackageName {
				meta := options.MailCore.Open(userID, route.Method, route.Path, r)
				defer meta.Close()
				mailbox = &mailRequest{meta: meta, providers: route.Path == "/me/mail/providers"}
				ctx = context.WithValue(ctx, mailKey{}, mailbox)
			}
			if directory != nil && directory.action == "viewUsers" {
				policy, err := permissions.Policy(ctx, authorization.ActionAccess("users", "view"))
				if err != nil {
					return err
				}
				ctx = context.WithValue(ctx, departmentPolicyKey{}, policy)
			}
			if owner == SchedulerPlugin {
				actor := userID
				if permissions.Principal().Type != authorization.UserPrincipal {
					actor, userID = "unknown", ""
				}
				ctx = context.WithValue(ctx, schedulerKey{}, &schedulerInvocation{method: route.Method, actor: actor})
			}
			if options.Rules != nil {
				rules, err = options.Rules.Open(r, permissions)
				if err != nil {
					return err
				}
				defer rules.Close()
				ctx = context.WithValue(ctx, ruleCallKey{}, rules)
			}
			if options.Authorization.Catalog != nil || options.Workflow {
				frame = &permissionFrame{route: repository}
				if r.Method == http.MethodGet && options.Authorization.Catalog != nil {
					frame.selectors = make(map[string]authorization.RecordLimit)
				}
				ctx = context.WithValue(ctx, frameKey{}, frame)
			}
		}
		if branding != nil {
			ctx = branding.bind(ctx)
		}
		target := *r.URL
		if target.Scheme == "" {
			target.Scheme = "http"
			if r.TLS != nil {
				target.Scheme = "https"
			}
		}
		if target.Host == "" {
			target.Host = r.Host
		}
		var read deferredRead
		var input requestInput
		if owner == ApprovalsPlugin {
			target.RawQuery, target.ForceQuery, target.User = "", false, nil
			input = requestInput{Method: r.Method, Path: r.URL.EscapedPath(), URL: target.String(), UserID: userID, Locale: locales.FromContext(ctx), DefaultLocale: locales.DefaultFromContext(ctx), Params: map[string]string{}, Headers: map[string]string{}, Query: url.Values{}}
			if route.Path == approvalTimelinePath {
				input.Params["id"] = r.PathValue("id")
			} else if len(params) != 0 {
				input.Params["key"] = r.PathValue("key")
				if route.Path == approvalVersionPath {
					input.Params["versionNo"] = r.PathValue("versionNo")
				}
			}
			var names []string
			switch route.Path {
			case approvalDocumentsPath:
				names = []string{"mine", "includePluginDrafts", "refKey", "q", "page", "pageSize", "approvalKey", "status", "versionNo", "sort", "locale"}
			case approvalTasksPath:
				names = []string{"box", "page", "pageSize", "pageToken", "locale", "q", "approvalKey", "result", "read", "status"}
			case approvalTimelinePath:
				names = []string{"locale", "pageSize", "pageToken"}
			case "/approvalFlows/:key/startForm":
				names = []string{"requestId", "draftId", "locale"}
			case "/approvalFlows":
				names = []string{"startable", "q", "category"}
			case "/approvalFlows/people":
				names = []string{"q", "pageSize", "disabled", "approvalKey"}
			case "/approvalFlows/:key/versions", "/approvalFlows/:key/deliveries":
				names = []string{"page", "pageSize"}
			case "/approvalFlows/:key/initiators":
				names = []string{"from", "page", "pageSize"}
			case "/approvalFlows/:key/fields":
				names = []string{"version"}
			case "/approvalFlows/tasks/groups":
				names = []string{"locale"}
			}
			if len(names) != 0 {
				query := r.URL.Query()
				for _, name := range names {
					if values := query[name]; len(values) != 0 {
						input.Query[name] = values
					}
				}
			}
			personal := route.Path == approvalTasksPath || route.Path == "/approvalFlows/:key/startForm" || route.Path == "/approvalFlows" && input.Query.Get("startable") == "true" || route.Path == "/approvalFlows/people" || strings.HasPrefix(route.Path, "/approvalFlows/tasks/")
			allowed := personal || permissions.Can(ctx, authorization.ActionAccess("approvalFlows.flows", "view"))
			if route.Path == approvalTasksPath || route.Path == approvalDocumentsPath {
				page := new(approvals.ListPage)
				ctx = context.WithValue(ctx, approvalListKey{}, page)
				list := options.Authorization.ApprovalDirectory.Tasks
				if route.Path == approvalDocumentsPath {
					list = options.Authorization.ApprovalDirectory.Documents
				}
				read = func(ctx context.Context) (map[string]any, error) {
					return list(ctx, permissions, input.Query, input.Locale, input.DefaultLocale, page)
				}
			} else if route.Path == approvalTimelinePath {
				page := new(approvals.Timeline)
				ctx = context.WithValue(ctx, approvalTimelineKey{}, page)
				read = func(ctx context.Context) (map[string]any, error) {
					return options.Authorization.ApprovalDirectory.Events(ctx, input.Params["id"], permissions, input.Query, input.Locale, page)
				}
			} else if route.Method == http.MethodDelete {
				permissions.SetAuditScope(ctx)
				removal := new(approvals.Removal)
				defer removal.Close()
				ctx = context.WithValue(ctx, approvalRemovalKey{}, removal)
				read = func(ctx context.Context) (map[string]any, error) {
					return options.Authorization.ApprovalDirectory.PrepareRemoval(ctx, input.Params["key"], input.Params["versionNo"], permissions, removal)
				}
			} else if route.Method == http.MethodPatch && route.Path == approvalSettingsPath {
				if err := approvalSettingsBody(r, &input); err != nil {
					return err
				}
				write := new(approvals.SettingsWrite)
				defer write.Close()
				ctx = context.WithValue(ctx, approvalSettingsKey{}, write)
				read = func(ctx context.Context) (map[string]any, error) {
					return options.Authorization.ApprovalDirectory.PrepareSettings(ctx, input.Params["key"], permissions, input.Body, write)
				}
			} else if allowed && route.Path == "/approvalFlows/functions" {
				views := options.ApprovalFunctions.List()
				input.ApprovalFunctions = &views
			} else if allowed && route.Path == "/approvalFlows/:key/startForm" {
				form := new(approvals.StartForm)
				ctx = context.WithValue(ctx, approvalFormKey{}, form)
				read = func(ctx context.Context) (map[string]any, error) {
					return options.Authorization.ApprovalDirectory.StartForm(ctx, input.Params["key"], permissions, input.Query, r.Header.Get("X-Timezone"), form)
				}
			} else if allowed && route.Path == approvalVersionPath {
				source := new(approvals.VersionFiles)
				ctx = context.WithValue(ctx, approvalVersionKey{}, source)
				read = func(ctx context.Context) (map[string]any, error) {
					return options.Authorization.ApprovalDirectory.Version(ctx, input.Params["key"], input.Params["versionNo"], permissions, source)
				}
			} else if allowed {
				read = func(ctx context.Context) (map[string]any, error) {
					return options.Authorization.ApprovalDirectory.Read(ctx, route.Path, input.Params["key"], permissions, input.Query)
				}
			}
		} else if owner == AuthenticationPlugin && route.Path == protocolPath {
			r = protocolRequest(r)
			input = options.AuthProtocol.request(r)
		} else if owner == AuthenticationPlugin {
			view, err := options.Discovery(r, route.Path, permissions)
			if err != nil {
				return err
			}
			target.RawQuery, target.ForceQuery, target.User = "", false, nil
			input = requestInput{Method: r.Method, Path: r.URL.EscapedPath(), URL: target.String(), Discovery: view,
				Params: map[string]string{}, Headers: map[string]string{}, Query: url.Values{},
				Locale: locales.FromContext(ctx), DefaultLocale: locales.DefaultFromContext(ctx)}
			if probe, ok := view.(*authsettings.AuthenticatorProbe); ok {
				data, body, err := probe.Request(ctx)
				if err != nil {
					return err
				}
				input.Discovery, input.Body, input.ByteLength = data, body, len(body)
				input.Headers["content-type"] = "application/json"
				input.Params["name"], input.UserID = r.PathValue("name"), userID
				read = func(ctx context.Context) (map[string]any, error) { return probe.Run(ctx), nil }
			} else if mutation, ok := view.(*authsettings.AuthenticatorWrite); ok {
				input.Discovery, input.Body, err = mutation.Request(ctx)
				if err != nil {
					return err
				}
				if route.Method != http.MethodPost {
					input.Params["name"] = r.PathValue("name")
				}
				if route.Method == http.MethodDelete {
					input.Query["revision"] = r.URL.Query()["revision"]
				} else {
					input.Headers["content-type"] = "application/json"
				}
				input.ByteLength, input.UserID = len(input.Body), userID
				ctx = context.WithValue(ctx, authenticatorWriteKey{}, mutation)
			} else if route.Method == http.MethodPatch {
				write, ok := view.(*authsettings.SettingsWrite)
				if !ok {
					return errors.New("missing authentication settings write")
				}
				input.Discovery, input.Body, err = write.Request(ctx)
				if err != nil {
					return err
				}
				input.Headers["content-type"] = "application/json"
				input.ByteLength, input.UserID = len(input.Body), userID
				ctx = context.WithValue(ctx, settingsWriteKey{}, write)
			}
		} else {
			input = requestInput{
				Method: r.Method, Path: r.URL.EscapedPath(), URL: target.String(), Query: r.URL.Query(), UserID: userID,
				Locale: locales.FromContext(ctx), DefaultLocale: locales.DefaultFromContext(ctx),
				Params: make(map[string]string, len(params)), Headers: make(map[string]string, len(r.Header)),
			}
			if route.localePreference(owner) {
				if active := session.FromContext(ctx); active != nil {
					data, err := active.Get()
					if err != nil {
						return err
					}
					stored, _ := data["locale"].(string)
					input.SessionLocale = &stored
				}
			}
			for _, name := range params {
				input.Params[name] = r.PathValue(name)
			}
			for name, values := range r.Header {
				name = strings.ToLower(name)
				switch name {
				case "x-verification-token":
					if verificationCall == nil || route.Method != http.MethodPut || route.Path != "/verification/me/phone" {
						continue
					}
				case "authorization", "proxy-authorization", "cookie", "x-api-key":
					continue
				}
				input.Headers[name] = strings.Join(values, ", ")
			}
			if r.Host != "" {
				input.Headers["host"] = r.Host
			}
		}
		var body []byte
		var file *fileSession
		if options.FileRepositories != nil {
			var err error
			file, input.File, err = options.FileRepositories.session(route, repository)
			if err != nil {
				return err
			}
			if r.ContentLength >= 0 {
				input.Headers["content-length"] = strconv.FormatInt(r.ContentLength, 10)
			}
		} else if kb != nil && kb.IsUpload() {
			defer kb.ReleaseUpload()
			var err error
			input.ByteLength, err = kb.StageUpload()
			if err != nil { return err }
		} else if mailbox != nil && route.Method == http.MethodPost && route.Path == "/mail/attachments" {
			var err error
			input.ByteLength, err = mailbox.meta.StageUpload(r)
			if err != nil {
				return err
			}
		} else if owner != AuthenticationPlugin && owner != ApprovalsPlugin && r.Body != nil {
			maxBodyBytes := int64(1 << 20)
 if owner==mail.PackageName {maxBodyBytes=8<<20}
			if directory != nil && route.Path == removeDepartmentPath {
				maxBodyBytes = 4 << 20
			}
			if demo != nil && route.Auth {
				maxBodyBytes = 64 << 10
			}
			upload := branding != nil && route.Path == brandingPath
			if upload {
				maxBodyBytes = appearance.UploadLimit
			}
			var err error
			body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
			if err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					if directory != nil && route.Path == removeDepartmentPath {
						return department.BodyTooLarge(r)
					}
					if upload {
						return appearance.UploadTooLarge()
					}
					return apierror.NewHTTP(http.StatusRequestEntityTooLarge, "Request body is too large.")
				}
				return apierror.NewHTTP(http.StatusBadRequest, "Request body could not be read.")
			}
			if mailbox != nil {
				body = mailbox.meta.ProtectBody(body)
			} else if notice != nil {
				ctx, body, err = notice.protect(ctx, r, body)
				if err != nil {
					return err
				}
			} else if demo != nil {
				body = demo.ProtectBody(body)
			} else if people != nil {
				body, err = people.Protect(body)
				if err != nil {
					return err
				}
			}
			if upload {
				branding.upload = body
			} else if utf8.Valid(body) {
				input.Body = string(body)
			} else {
				input.Binary = body
			}
			input.ByteLength = len(body)
		}
		if keys != nil && route.Path == "/apiKeys/:keyId/catalog" {
			read = keys.Catalog
		}
		schedulerRead := owner == SchedulerPlugin && route.Method == http.MethodGet
		if read != nil || schedulerRead {
			input.ReadID = strconv.FormatUint(nextReadID.Add(1), 10)
		}
		payload, err := json.Marshal(invocation{Owner: owner, Index: index, Route: route, Request: input, Application: options.application(), Config: settings})
		if err != nil {
			return err
		}
		invoke := stateless
		var generation *providerGeneration
		if services != nil {
			generation, err = services.acquire(ctx)
			if err != nil {
				return routeExecutionError(r, err)
			}
			var cancel context.CancelFunc
			ctx, cancel = generation.requestContext(ctx)
			defer cancel()
			invoke = generation.Invoke
		}
		if owner == AuthorizationPlugin && roleAssignment(route.Method, route.Path) {
			write := options.Authorization.Roles.Assignment(ctx, r, body)
			defer write.Close()
			ctx = context.WithValue(ctx, assignmentKey{}, write)
		} else if owner == AuthorizationPlugin && roleDefinition(route.Method, route.Path) {
			write := options.Authorization.Roles.Definition(r.WithContext(ctx), options.AppName, permissions, body)
			defer write.Close()
			ctx = context.WithValue(ctx, definitionKey{}, write)
		}
		if file != nil {
			return file.serve(w, r.WithContext(ctx), invoke, payload, route)
		}
		var output json.RawMessage
		if schedulerRead {
			output, err = generation.readSchedules(ctx, input.ReadID, route.Path == "/scheduler/schedules", payload)
		} else if read != nil {
			output, err = read.invoke(ctx, input.ReadID, invoke, payload)
		} else if kb != nil && route.Method == http.MethodGet && strings.HasPrefix(route.Path, "/knowledge/proposals") {
			output, err = kb.ReadProposals(ctx, func() (json.RawMessage, error) {
				return invoke(ctx, payload)
			})
		} else if kb != nil && route.Path == "/knowledge/search" {
			output, err = runKnowledgeSearch(ctx, kb, invoke, payload)
		} else if kb != nil && (route.Method == http.MethodPatch || route.Method == http.MethodPut || route.Method == http.MethodPost) {
			output, err = kb.Mutate(ctx, body, func() (json.RawMessage, error) {
				return invoke(ctx, payload)
			})
		} else if mailbox != nil {
			mailbox.meta.BindMessageBody(body)
			output, err = mailbox.execute(ctx, invoke, payload)
		} else if notice != nil {
			output, err = notice.execute(ctx, invoke, payload)
		} else if people != nil {
			req := &usersRequest{in: people, invoke: invoke}
			ctx = context.WithValue(ctx, usersKey{}, req)
			defer req.close(ctx)
			output, err = req.execute(ctx, payload)
		} else if directory != nil {
			if err := directory.open(ctx, options.Department.DB); err != nil {
				return err
			}
			defer directory.tx.Rollback()
			ctx = context.WithValue(ctx, departmentKey{}, directory)
			output, err = directory.execute(ctx, invoke, payload)
		} else if owner == OrganizationPlugin {
			source := strings.HasPrefix(route.Path, "/organization/departmentSources/")
			org := &organizationRequest{ctx: ctx, db: options.Organization, acl: options.Authorization.Service, source: source, write: !source && route.Method != http.MethodGet}
			defer org.close()
			ctx = context.WithValue(ctx, organizationKey{}, org)
			output, err = org.execute(ctx, invoke, payload)
		} else if owner == FilesPlugin {
			output, err = services.serveFiles(ctx, invoke, payload, r.PathValue("disk"))
		} else {
			output, err = invoke(ctx, payload)
		}
		if inspection != nil && inspection.pending != "" {
			if err == nil {
				output, err = inspection.resume(ctx, options.Explorer, invoke)
			} else if generation != nil && !generation.poisoned.Load() {
				err = errors.Join(err, inspection.discard(ctx, invoke))
			}
		}
		if frame != nil && frame.document.conversion != "" {
			if err == nil {
				output, err = frame.document.resume(ctx, invoke)
			} else if generation != nil && !generation.poisoned.Load() {
				err = errors.Join(err, frame.document.discard(ctx, invoke))
			}
		}
		if err == nil && generation != nil && generation.poisoned.Load() {
			err = script.ErrClosed
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return routeExecutionError(r, fmt.Errorf("execute TS route %s %s: %w", owner, route.Path, err))
		}
		if input.Protocol != nil {
			return options.AuthProtocol.dispatch(w, r.WithContext(ctx), input, output)
		}
		if table != nil {
			if err := table.Finish(ctx, output); err != nil {
				return err
			}
		}
		if rules != nil {
			if err := rules.Finish(ctx, w, output); err != nil {
				return err
			}
		}
		return writeRouteOutput(w, r.WithContext(ctx), frame, repository, owner, route, body, output)
	})
}

func routeExecutionError(r *http.Request, err error) error {
	switch r.Context().Err() {
	case context.Canceled:
		return nil
	case context.DeadlineExceeded:
		return apierror.NewHTTP(http.StatusGatewayTimeout, "Request deadline exceeded.")
	default:
		return err
	}
}

func writeRouteOutput(w http.ResponseWriter, r *http.Request, frame *permissionFrame, repository *repositoryRoute, owner string, route declaration, body []byte, output json.RawMessage) error {
	ctx := r.Context()
	var result struct {
		Response      *response              `json:"response"`
		SessionLocale *string                `json:"sessionLocale"`
		Error         string                 `json:"error"`
		Invalid       *[]apierror.InputIssue `json:"invalid"`
		Malformed     bool                   `json:"malformed"`
		Problem       *apierror.Options      `json:"problem"`
		RetryAfter    string                 `json:"retryAfter"`
		Repository    bool                   `json:"repository"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return fmt.Errorf("decode TS route response: %w", err)
	}
	if result.Problem != nil {
		if (owner == AuthenticationPlugin && result.Problem.Reason == "AUTHENTICATION_AUTHENTICATOR_TEST_LIMITED" || owner == notification.PackageName || owner == verification.PackageName && result.Problem.Domain == "verification" || owner == authldap.PackageName && result.Problem.Domain == "authLdap") && result.Problem.Status == apierror.ResourceExhausted {
			if seconds, err := strconv.Atoi(result.RetryAfter); err == nil && seconds > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(seconds))
			}
		}
		return apierror.New(*result.Problem)
	}
	if result.Error != "" {
		return fmt.Errorf("execute TS route %s %s: %s", owner, route.Path, result.Error)
	}
	if result.Invalid != nil {
		return apierror.InvalidInput(*result.Invalid)
	}
	if result.Malformed {
		return apierror.NewHTTP(http.StatusBadRequest, "Malformed JSON in request body.")
	}
	if result.Repository {
		if repository == nil || repository.handler == nil || frame == nil || frame.constraint == nil {
			return apierror.NewHTTP(http.StatusForbidden, "Repository access denied.")
		}
		next := r.WithContext(frame.constrained(ctx))
		next.Body = io.NopCloser(bytes.NewReader(body))
		repository.handler.ServeHTTP(w, next)
		return nil
	}
	if result.Response == nil {
		return fmt.Errorf("TS route %s %s did not complete", owner, route.Path)
	}
	if value := result.SessionLocale; value != nil {
		active := session.FromContext(ctx)
		if !route.localePreference(owner) || active == nil || *value == "" || len(*value) > 255 {
			return errors.New("invalid locale session update")
		}
		if result.Response.Status >= 200 && result.Response.Status < 300 {
			if err := active.Set("locale", *value); err != nil {
				return err
			}
		}
	}
	reply := result.Response
	if owner == ApprovalsPlugin && (route.Path == approvalTasksPath || route.Path == approvalDocumentsPath) && reply.Status == http.StatusOK {
		page, _ := ctx.Value(approvalListKey{}).(*approvals.ListPage)
		if page == nil {
			return errors.New("missing approval list context")
		}
		if err := page.Complete(reply.Body); err != nil {
			return err
		}
	}
	if owner == ApprovalsPlugin && route.Path == approvalTimelinePath && reply.Status == http.StatusOK {
		page, _ := ctx.Value(approvalTimelineKey{}).(*approvals.Timeline)
		if page == nil {
			return errors.New("missing timeline context")
		}
		if err := page.Complete(reply.Body); err != nil {
			return err
		}
	}
	if write, _ := ctx.Value(approvalSettingsKey{}).(*approvals.SettingsWrite); write != nil {
		if err := write.Finish(ctx, reply.Status, reply.Body); err != nil {
			return err
		}
	}
	if owner == ApprovalsPlugin && route.Path == "/approvalFlows/:key/startForm" && reply.Status == http.StatusOK {
		form, _ := ctx.Value(approvalFormKey{}).(*approvals.StartForm)
		if form == nil {
			return errors.New("missing authorized approval start form")
		}
		if err := form.Complete(reply.Body); err != nil {
			return err
		}
	}
	if owner == ApprovalsPlugin && route.Path == approvalVersionPath && reply.Status == http.StatusOK {
		source, _ := ctx.Value(approvalVersionKey{}).(*approvals.VersionFiles)
		if source == nil {
			return errors.New("missing authorized approval version")
		}
		if err := source.Complete(reply.Body); err != nil {
			return err
		}
	}
	if demo, _ := ctx.Value(demoRequest{}).(*demomode.Invocation); demo != nil {
		for name := range reply.Headers {
			if strings.EqualFold(name, "Set-Cookie") || strings.EqualFold(name, "Cache-Control") {
				delete(reply.Headers, name)
			}
		}
		if handled, err := demo.Complete(w, reply.Status, reply.Body); handled || err != nil {
			return err
		}
	}
	if keys, _ := ctx.Value(keyRequest{}).(*apikeys.Invocation); keys != nil && keys.Issues() {
		if err := keys.Complete(reply.Status, reply.Body); err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		delete(reply.Headers, "cache-control")
	}
	if owner == mail.PackageName && route.Path == "/me/mail/authorizations" && reply.Status == http.StatusCreated {
		call := ctx.Value(mailKey{}).(*mailRequest)
		if err := call.meta.BindAuthorizationCookie(reply.Headers); err != nil {
			return err
		}
	}
	if reply.Binary != nil && (owner == mail.PackageName || owner == knowledge.PackageName && reply.Status == http.StatusOK && strings.HasSuffix(route.Path, "/file")) {
		if reply.Status != http.StatusOK || reply.Attachment != "" || reply.Body != nil {
			return errors.New("invalid download response")
		}
		length := ""
		if values := reply.Headers["content-length"]; len(values) > 0 { length = values[0] }
		var stream io.ReadCloser
		var err error
		if owner == knowledge.PackageName {
			call, _ := ctx.Value(knowledgeRequest{}).(*knowledge.Invocation)
			if call == nil { return errors.New("missing Knowledge download") }
			stream, err = call.TakeDownload(ctx, reply.Binary, length)
		} else {
			call, _ := ctx.Value(mailKey{}).(*mailRequest)
			if call == nil || call.meta == nil { return errors.New("missing mail download") }
			stream, err = call.meta.TakeDownload(reply.Binary, length)
		}
		if err != nil { return err }
		defer stream.Close()
		reply.Binary = nil
		delete(reply.Headers, "content-length")
		if length != "" { w.Header().Set("Content-Length", length) }
		if len(reply.Headers["cache-control"]) != 0 { w.Header().Del("Cache-Control") }
		if err := reply.write(w, r); err != nil || r.Method == http.MethodHead { return err }
		_, err = io.Copy(w, stream)
		return err
	}
	if owner == appearance.PackageName && reply.Attachment != "" {
		if call, ok := r.Context().Value(appearanceKey{}).(*appearanceCall); ok {
			return call.writeAsset(w, r, *reply)
		}
	}
	if reply.Attachment != "" {
		if frame == nil || frame.document.conversion != reply.Attachment || frame.document.pdf == nil || reply.Binary != nil || reply.Body != nil {
			return errors.New("invalid document attachment")
		}
		reply.Binary, frame.document.pdf = frame.document.pdf, nil
	}
	return reply.write(w, r)
}

func invalidHeaderNameRune(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r))
}

func (reply response) write(w http.ResponseWriter, r *http.Request) error {
	if reply.Status < 200 || reply.Status > 599 {
		return fmt.Errorf("invalid TS route response status %d", reply.Status)
	}
	for name, values := range reply.Headers {
		if name == "" || strings.IndexFunc(name, invalidHeaderNameRune) >= 0 {
			return fmt.Errorf("invalid TS route response header %q", name)
		}
		switch strings.ToLower(name) {
		case "connection", "content-length", "keep-alive", "proxy-connection", "te", "trailer", "transfer-encoding", "upgrade":
			return fmt.Errorf("TS route cannot set transport response header %q", name)
		}
		for _, value := range values {
			if strings.IndexFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 127 }) >= 0 {
				return fmt.Errorf("invalid TS route response header value for %q", name)
			}
		}
	}
	if removal, _ := r.Context().Value(approvalRemovalKey{}).(*approvals.Removal); removal != nil && reply.Status < 400 {
		if reply.Status != http.StatusNoContent || reply.Body != nil || reply.Binary != nil || reply.Attachment != "" {
			return errors.New("invalid approval removal response")
		}
		if err := removal.Commit(r.Context()); err != nil {
			return err
		}
	}
	if write, _ := r.Context().Value(authenticatorWriteKey{}).(*authsettings.AuthenticatorWrite); write != nil && reply.Status < 300 {
		if reply.Attachment != "" || reply.Binary != nil {
			return errors.New("invalid authenticator response")
		}
		permissions := r.Context().Value(permissionsKey{}).(*authorization.Permissions)
		if err := write.Finish(r.Context(), permissions.Principal().ID, reply.SettingsPlan, reply.Status, reply.Body); err != nil {
			return err
		}
	}
	if write, _ := r.Context().Value(settingsWriteKey{}).(*authsettings.SettingsWrite); write != nil && reply.Status < 300 {
		if reply.Status != http.StatusOK || reply.Attachment != "" || reply.Binary != nil {
			return errors.New("invalid authentication settings response")
		}
		permissions := r.Context().Value(permissionsKey{}).(*authorization.Permissions)
		if err := write.Finish(r.Context(), permissions.Principal().ID, reply.SettingsPlan, reply.Body); err != nil {
			return err
		}
	}
	if write, _ := r.Context().Value(definitionKey{}).(*permissionsets.DefinitionWrite); write != nil {
		if err := write.Finish(r.Context(), w.Header(), reply.Status, reply.Body); err != nil {
			return err
		}
	}
	if write, _ := r.Context().Value(assignmentKey{}).(*permissionsets.AssignmentWrite); write != nil {
		if err := write.Finish(r.Context(), reply.Status, reply.Body); err != nil {
			return err
		}
	}
	if req, _ := r.Context().Value(usersKey{}).(*usersRequest); req != nil {
		if err := req.finish(r.Context(), &reply); err != nil {
			return err
		}
	}
	if directory, _ := r.Context().Value(departmentKey{}).(*departmentRequest); directory != nil {
		if err := directory.finish(r.Context(), reply.Status); err != nil {
			return err
		}
	}
	if org, _ := r.Context().Value(organizationKey{}).(*organizationRequest); org != nil {
		if err := org.finish(r.Context(), reply); err != nil {
			return err
		}
	}
	for name, values := range reply.Headers {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(reply.Status)
	if r.Method != http.MethodHead && reply.Status != http.StatusNoContent && reply.Status != http.StatusNotModified && reply.Status != http.StatusResetContent {
		if reply.Body != nil {
			_, _ = io.WriteString(w, *reply.Body)
		} else if reply.Binary != nil {
			_, _ = w.Write(reply.Binary)
		}
	}
	return nil
}
