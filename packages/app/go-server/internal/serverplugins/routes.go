package serverplugins

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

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
	"nocobase.local/server/internal/concurrency"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/department"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/explorer"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/inspector"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/knowledge"
 "nocobase.local/server/internal/mail"
	"nocobase.local/server/internal/mailtransport"
	"nocobase.local/server/internal/messagebroker"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/permissionsets"
	"nocobase.local/server/internal/queue"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/reporouter"
	"nocobase.local/server/internal/routeplan"
	"nocobase.local/server/internal/sampledata"
	"nocobase.local/server/internal/scheduler"
	"nocobase.local/server/internal/sqlsyntax"
	"nocobase.local/server/internal/tableviews"
	"nocobase.local/server/internal/tsquery"
	"nocobase.local/server/internal/tsrepository"
	"nocobase.local/server/internal/tsroutes"
	"nocobase.local/server/internal/users"
	"nocobase.local/server/internal/verification"
	"nocobase.local/server/internal/webpush"
)

var workflowCollections = map[string][]string{
	"@nocobase/app-plugin-lifecycle-example": {
		"lifecycleExampleTickets", "lifecycleExampleExpenses", "lifecycleExampleOrders", "lifecycleExampleInvoices", "lifecycleExampleExports",
		"lifecycleExamplePurchases", "lifecycleExampleFulfilments", "lifecycleExampleSubscriptions", "lifecycleExampleTransitions", "lifecycleExampleEffectRuns",
		"lifecycleExampleSandboxObjects", "lifecycleExampleWebhookEvents", "lifecycleExampleCreationRequests", "lifecycleExampleDepartments", "lifecycleExampleMemberships",
		"lifecycleExamplePeople", "lifecycleExampleRoles", "lifecycleExampleWorkflowCatalog", "lifecycleExampleWorkflowCategories", "lifecycleExampleWorkflowParameters", "lifecycleExampleParameterSnapshots",
		"lifecycleExampleParameterHeads", "lifecycleExampleParameterVersions", "lifecycleExampleParameterSelections", "lifecycleExampleParameterRequests", "lifecycleExampleParameterUsages",
	},
	"@nocobase/app-plugin-office-flows-example": {
		"officeFlowsIncoming", "officeFlowsAssignments", "officeFlowsClerkTasks", "officeFlowsCreationRequests", "officeFlowsDataRequests", "officeFlowsDepartments",
		"officeFlowsEffectRuns", "officeFlowsExecutorTasks", "officeFlowsExtractions", "officeFlowsHolidays", "officeFlowsManagementCc", "officeFlowsManagementGroups",
		"officeFlowsNotices", "officeFlowsParameterSnapshots", "officeFlowsSerials", "officeFlowsTaskAssignees", "officeFlowsTeamTasks", "officeFlowsTraces", "officeFlowsTransitions", "officeFlowsWorkflowParameters",
	},
}

type Runtime struct {
	LockBackends                 map[string]concurrency.Implementation
	LockConfig                   any
	OutboxConfig                 any
	Verification                 *verification.Binding
	WebPush                      *webpush.Binding
	LDAP                         *authldap.Binding
	APIKeys                      *apikeys.Binding
	Demo                         *demomode.Service
	Appearance                   *appearance.Binding
	Explorer                     *explorer.Binding
	VerificationConfig           any
	Organization                 bool
	Department                   *department.Binding
	DepartmentDirectory          *tsroutes.DepartmentDirectory
	Users                        *users.Binding
	AgentSubjects                map[string]host.SubjectBinding
	SubjectGrants                any
	Dir, Base, DefaultConnection string
	Pools                        *database.Manager
	Files                        *drive.Service
	MailProviders                *mailtransport.Registry
	Knowledge *knowledge.Binding
 MailCore *mail.Binding
	ApprovalDirectory            approvals.Directory
	ApprovalFunctions            *functions.Registry
	TableViewSources             *tableviews.Registry
	Principal                    func(*http.Request) (string, error)
	AppName                      string
	Production                   bool
	Logger                       *slog.Logger
	Queue                        *queue.Service
	Realtime                     *realtime.Service
	Notifications                *notification.Service

	Jobs                         *jobs.Service
	Scheduler                    *scheduler.Service
	Authorization                *authorization.Service
	Permissions                  func(*http.Request) (*authorization.Permissions, error)
	Config                       map[string]any
	Locales                      []string
	QueueBackend                 any
	Broker                       *messagebroker.Broker
	BrokerPlan                   *BrokerPlan
	QueryGrants                  any
	DemoDatasetOwner             string
	NotificationGrants           any
	SignInGrants                 any
	SignInRegistry               *authsettings.SignInRegistry
	Discovery                    authsettings.Discovery
	AuthProtocol                 *tsroutes.AuthProtocol
	AuthSession                  func(*http.Request) (any, error)
	SampleData                   *sampledata.Service
	servicesMu                   sync.RWMutex
	services                     []*tsroutes.Prepared
}

func (s *Runtime) Register(ctx context.Context, api, root *http.ServeMux) error {
	return s.RegisterWithNativeRoutes(ctx, api, root, nil)
}

// RegisterWithNativeRoutes runs native route registration between provider boot
// and script route construction.
func (s *Runtime) RegisterWithNativeRoutes(ctx context.Context, api, root *http.ServeMux, registerNative func() error) (err error) {
	names, err := extensions(s.Dir)
	if err != nil {
		return err
	}
	startup := &tsroutes.AuthorizationStartup{Production: s.Production}
	templatePrint := slices.Contains(names, templatePrintPlugin)
	subjectGrants, err := agentSubjectGrants(s.SubjectGrants, names)
	if err != nil {
		return err
	}
	granted, err := pluginGrants(s.QueryGrants, names)
	if err != nil {
		return err
	}
	if name := s.DemoDatasetOwner; name != "" && (s.Demo == nil || name == demomode.PackageName || len(granted[name]) == 0) {
		return errors.New("pluginDemoDataset requires demo mode and a registered plugin with pluginQueryGrants")
	}
	var demoMode map[string]any
	if s.Demo != nil {
		settings := s.Demo.ScriptSettings()["demoMode"].(map[string]any)
		demoMode = map[string]any{"enabled": s.Demo.Enabled(), "allowCollections": settings["allowCollections"]}
	}
	notifications, err := notificationGrants(s.NotificationGrants, names)
	if err != nil {
		return err
	}
	s.SignInRegistry, err = authsettings.NewSignInRegistry(s.SignInGrants, names)
	if err != nil {
		return err
	}
	var locks *tsroutes.ConcurrencyBinding
	if slices.Contains(names, tsroutes.ConcurrencyPlugin) {
		locks = &tsroutes.ConcurrencyBinding{Backends: s.LockBackends}
	}
	var services []*tsroutes.Prepared
	defer func() {
		if err != nil {
			err = errors.Join(err, shutdown(context.WithoutCancel(ctx), services))
		}
	}()
	var endpoints, public []routeplan.Router
	preparedRoutes := make([]*tsroutes.Prepared, len(names))
	var sales tsroutes.AuthorizationBinding
	catalogs := map[string]*collection.Catalog{}
	loadCatalog := func(name string) (*collection.Catalog, error) {
		if catalogs[name] == nil {
			db, err := s.Pools.Open(ctx, name)
			if err != nil {
				return nil, err
			}
			dialect, err := s.Pools.Dialect(name)
			if err != nil {
				return nil, err
			}
			catalogs[name], err = collection.LoadDialect(ctx, db, dialect, "")
			if err != nil {
				return nil, err
			}
		}
		return catalogs[name], nil
	}
	resolve := func(name, logical string) (*collection.Collection, error) {
		if name == "" {
			name = s.DefaultConnection
		}
		catalog, err := loadCatalog(name)
		if err != nil {
			return nil, err
		}
		item, ok := catalog.Lookup(logical)
		if !ok {
			return nil, fmt.Errorf("unknown collection %q on %s", logical, name)
		}
		return item, nil
	}
	for i, name := range names {
		dir := filepath.Join(s.Dir, "runtime", "plugins", name)
		entry := filepath.Join(dir, "routes.js")
		appRoutes, rootRoutes := routeplan.Router{Owner: name}, routeplan.Router{Owner: name}
		var broker *tsroutes.BrokerBinding
		if s.BrokerPlan != nil {
			broker = s.BrokerPlan.bindings[name]
		}
		if _, err := os.Stat(entry); err == nil {
			options := tsroutes.Options{Entry: entry, Compiler: moe.Compiler{}, AppName: s.AppName, PublicBasePath: s.Base, Queue: s.Queue, AuthenticateUser: s.Principal, Jobs: s.Jobs, Realtime: s.Realtime, SampleData: s.SampleData}
			options.Config, options.Locales = s.Config, s.Locales
			options.DemoMode = demoMode
			options.Concurrency = locks
			if name == tsroutes.ConcurrencyPlugin {
				if err := concurrency.ValidateConfig(s.LockConfig, s.AppName); err != nil {
					return err
				}
				options.Config = tsroutes.ConcurrencyConfig(s.Config, s.LockConfig)
				for key := range s.LockBackends {
					if key != "mutex" {
						options.LockAdapters = append(options.LockAdapters, key)
					}
				}
			}
			options.SignInRegistry = s.SignInRegistry
			if name == tsroutes.AuthenticationPlugin {
				if s.AuthProtocol == nil || s.Discovery == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid authentication host binding")
				}
				options.Discovery, options.Config = s.Discovery, nil
				options.AuthProtocol = s.AuthProtocol
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Authentication: true, Resources: []string{"authentication.settings", "settings.authentication"}}
			}
			options.AgentSubjects, options.SubjectGrants = s.AgentSubjects, subjectGrants[name]
			if name == tsroutes.BrokerPlugin {
				if broker != nil {
					return errors.New("cannot override the broker store grant")
				}
				broker = &tsroutes.BrokerBinding{}
				if s.OutboxConfig != nil {
					options.Config = map[string]any{}
					maps.Copy(options.Config, s.Config)
					section := map[string]any{}
					if source, ok := s.OutboxConfig.(map[string]any); ok {
						for _, k := range []string{"pollInterval", "outboxRetention", "inboxRetention"} {
							if v, exists := source[k]; exists {
								section[k] = v
							}
						}
					} else {
						return errors.New("invalid messageBrokerOutbox configuration")
					}
					options.Config["messageBrokerOutbox"] = section
				}
			}
			if broker != nil {
				if s.Broker == nil {
					return errors.New("message broker service is required")
				}
				broker.Service = s.Broker
				options.Broker = broker
			}
			if notifications[name] != nil || name == inboxPlugin || name == notification.ProvidersPlugin || name == "@nocobase/app-plugin-notification-example" {
				if s.Notifications == nil {
					return fmt.Errorf("%s requires the notification service", name)
				}
				options.Notifications = s.Notifications
				if access := notifications[name]; access != nil {
					options.NotificationGrants = access.kinds
					options.TransientChannels = access.transient
					options.SendChannels = access.send
				}
			}
			options.ApprovalFunctions = s.ApprovalFunctions
			options.TableViewSources = s.TableViewSources
			options.TableViewACL = s.Authorization
			if name == "@nocobase/app-plugin-mail-example" {
				if s.MailProviders == nil {
					return fmt.Errorf("%s requires the mail plugin", name)
				}
				options.MailProviders = s.MailProviders
			}
			if tables, ok := workflowCollections[name]; ok {
				if s.Scheduler == nil || s.Jobs == nil || s.Authorization == nil || s.Permissions == nil || s.Realtime == nil {
					return fmt.Errorf("%s requires jobs, scheduler, realtime and authorization services", name)
				}
				if _, err := resolve("", tables[0]); err != nil {
					return err
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				if !database.IsPostgres(db) {
					return errors.New("workflow repositories require PostgreSQL")
				}
				options.Scheduler = s.Scheduler
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions}
				options.Workflow = true
				options.Query = tsquery.NewWorkflow(db, sqlsyntax.PostgreSQL, catalogs[s.DefaultConnection], tables)
			}
			if name == "@nocobase/app-plugin-jobs-example" {
				if s.Scheduler == nil || s.Jobs == nil || s.Authorization == nil || s.Permissions == nil {
					return fmt.Errorf("%s requires jobs, scheduler and authorization services", name)
				}
				options.Scheduler = s.Scheduler
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Resources: []string{"jobsExample.schedules"}}
			}
			if s.Logger != nil {
				options.Logger = s.Logger.With("plugin", name)
			}
			if templatePrint && name != printExample {
				options.Templates = map[string][]byte{}
			}
			if name == printExample {
				if !templatePrint || !slices.Contains(names, salesExample) || s.Authorization == nil || s.Permissions == nil {
					return errors.New("invoice printing requires the template print and sales authorization plugins")
				}
				for _, table := range []string{"authorizationExampleQuotes", "templatePrintExampleInvoices", "templatePrintExampleInvoiceLines"} {
					if _, err := resolve("", table); err != nil {
						return err
					}
				}
				asset, err := os.ReadFile(filepath.Join(dir, "invoice.docx"))
				if err != nil {
					return err
				}
				options.Templates = map[string][]byte{"invoice.docx": asset}
				options.Authorization = &tsroutes.AuthorizationBinding{
					Service: s.Authorization, Permissions: s.Permissions, Catalog: catalogs[s.DefaultConnection],
					ReadActions: map[authorization.Check]*tsroutes.AuthorizationBinding{authorization.ActionAccess("example.sales.quotes", "view"): &sales},
					LinkedReads: map[string]tsroutes.LinkedRead{
						"templatePrintExampleInvoices":     {Parent: "authorizationExampleQuotes", ForeignKey: "sourceQuoteId", Fields: []string{"id", "number", "customerName", "issuedOn", "sourceQuoteId", "totalCents"}},
						"templatePrintExampleInvoiceLines": {Parent: "templatePrintExampleInvoices", ForeignKey: "invoiceId", Fields: []string{"id", "invoiceId", "description", "quantity", "unitPriceCents"}},
					},
				}
			}
			if name == salesExample {
				if s.Authorization == nil || s.Permissions == nil {
					return errors.New("authorization plugin service required")
				}
				if _, err := resolve("", "authorizationExampleProjects"); err != nil {
					return err
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				if !database.IsPostgres(db) {
					return errors.New("sales authorization requires PostgreSQL")
				}
				catalog := catalogs[s.DefaultConnection]
				dialect, err := sqlsyntax.Parse("postgres")
				if err != nil {
					return err
				}
				options.Authorization = &sales
				sales = tsroutes.AuthorizationBinding{
					Service: s.Authorization, Permissions: s.Permissions, Catalog: catalog,
					Resources:       []string{"example.sales.projects", "example.sales.quotes", "example.sales.orders"},
					Collections:     []string{"authorizationExampleProjects", "authorizationExampleQuotes", "authorizationExampleOrders"},
					RelationTargets: []string{"authorizationExampleCarriers", "authorizationExampleOrderChecks", "authorizationExampleOrderCarriers"},
					Selectors:       []string{"example.sales.prepared", "example.sales.own", "example.sales.region", "example.sales.public"},
					SelectorQuery:   tsquery.New(db, dialect, catalog, tsquery.Grants{"authorizationExampleSalesMembers": {Select: []string{"id", "region"}}}),
					Projections: map[string][]string{
						"authorizationExampleProjects": {"id"}, "authorizationExampleQuotes": {"id", "status", "projectId", "amount"},
						"authorizationExampleOrders": {"id", "status"}, "authorizationExampleCarriers": {"id", "title"},
					},
				}
				grants := tsquery.Grants{
					"user":                              {Select: []string{"id", "username"}},
					"authorizationExampleOrderChecks":   {Delete: []string{"orderId"}},
					"authorizationExampleOrderCarriers": {Delete: []string{"orderId"}},
				}
				for table, fields := range map[string][]string{
					"authorizationExampleProjects": {"id", "title", "region", "ownerId", "confidential", "notes"},
					"authorizationExampleQuotes":   {"id", "projectId", "preparedById", "preparedByName", "title", "notes", "amount", "status"},
					"authorizationExampleOrders":   {"id", "projectId", "quoteId", "title", "status", "deliveryReference", "carrierId"},
				} {
					grants[table] = tsquery.Grant{Select: []string{"id"}, Insert: fields, Update: fields}
				}
				options.Query = tsquery.New(db, dialect, catalog, grants)
			}
			if name == tsroutes.FileExamplePlugin {
				options.FileRepositories = &tsroutes.FileRepositories{Storage: s.Files, Resolve: resolve}
			}
			if name == tsroutes.ApprovalsPlugin {
				if s.Pools == nil || s.ApprovalFunctions == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid approvals host binding")
				}
				options.Config = nil
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Resources: []string{"approvalFlows.flows", "approvalFlows.documents", "settings.approvals"}, ApprovalDirectory: &s.ApprovalDirectory}
			}
			if name == tsroutes.AuthorizationPlugin {
				if s.Pools == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid authorization host binding")
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Resources: []string{"authorization.roles"}, Inspector: &inspector.Binding{DB: db, Authorization: s.Authorization, Keys: s.APIKeys}, Roles: permissionsets.NewReader(db, s.Authorization, s.Organization)}
			}
			if name == knowledge.PackageName {
				if s.Knowledge == nil || s.Authorization == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid Knowledge host binding")
				}
				options.Knowledge = s.Knowledge
				options.Config = map[string]any{"knowledge": s.Knowledge.Settings()}
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Knowledge: true, Resources: []string{"knowledge", "kb.knowledge", "kb.indexing"}}
			}
   if name==mail.PackageName {
    if s.MailCore==nil || s.Authorization==nil||s.Permissions==nil||broker!=nil||len(granted[name])!=0||notifications[name]!=nil{return errors.New("invalid mail host binding")}
    options.MailCore=s.MailCore
    options.Config=map[string]any{"mail":map[string]any{}}
    options.Authorization=&tsroutes.AuthorizationBinding{Service:s.Authorization,Permissions:s.Permissions,Mail:true,Resources:[]string{"mail.workspace","mail.team","mail.admin","mail.settings","settings.mail"}}
   }
			if name == notification.PackageName {
				if s.Notifications == nil || s.Jobs == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid notification binding")
				}
				options.Notifications = s.Notifications
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Resources: []string{"notification", "settings.notifications"}, Notice: true}
			}
			if name == users.PackageName {
				if s.Users == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid users binding")
				}
				options.Users, options.Config = s.Users, s.Users.Settings()
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Resources: []string{"users", "settings.users"}}
			}
			if name == tsroutes.DepartmentPlugin {
				if s.Organization || s.Department == nil || s.DepartmentDirectory == nil || s.Department.ACL != s.Authorization || s.Authorization == nil || s.Permissions == nil || s.Department.Principal == nil || !database.IsPostgres(s.Department.DB) || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid department binding")
				}
				options.Department, options.DepartmentDirectory = s.Department, s.DepartmentDirectory
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Department: true, Resources: []string{"department", "settings.department", "users"}}
			}
			if name == tsroutes.OrganizationPlugin {
				if !s.Organization || s.Pools == nil || s.Authorization == nil || s.Principal == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid organization binding")
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				if !database.IsPostgres(db) {
					return errors.New("organization requires PostgreSQL")
				}
				options.Organization = db
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Resources: []string{"organization", "settings.organization.departments", "settings.organization.members"}}
			}
			if name == demomode.PackageName {
				if s.Demo == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid demo binding")
				}
				options.Demo, options.Config = s.Demo, s.Demo.ScriptSettings()
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Demo: true, Resources: []string{"demoMode.configuration", "demoMode.data"}}
			}
			if name == apikeys.PackageName {
				if s.APIKeys == nil || s.Scheduler == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid API key binding")
				}
				options.APIKeys, options.Config = s.APIKeys, s.APIKeys.Settings()
				options.Scheduler, options.Notifications = s.Scheduler, s.Notifications
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, APIKeys: true, Resources: []string{"apiKeys", "personalApiKeys", "settings.apiKeys"}}
			}
			if name == tsroutes.FilesPlugin {
				if s.Files == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid file storage binding")
				}
				options.Files, options.Config = s.Files, s.Files.ScriptStorage()
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Files: true, Resources: []string{"fileStorage", "settings.fileStorage"}}
			}
			if name == tsroutes.SchedulerPlugin {
				if s.Scheduler == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid scheduler binding")
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				if !database.IsPostgres(db) {
					return errors.New("scheduler plugin requires PostgreSQL")
				}
				options.Scheduler, options.Config = s.Scheduler, s.Scheduler.ScriptSettings()
				options.Query = tsquery.NewScheduler(db, s.AppName)
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Scheduler: true, Resources: []string{"scheduler.schedules", "settings.schedules"}}
			}
			if name == appearance.PackageName {
				if s.Appearance == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid configuration binding")
				}
				options.Appearance, options.Config = s.Appearance, s.Appearance.Settings()
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Appearance: true, Resources: []string{"config.appearance", "settings.appearance"}}
			}
			if name == explorer.PackageName {
				if s.Explorer == nil || s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid database explorer binding")
				}
				options.Explorer, options.Config = s.Explorer, s.Explorer.Settings()
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, ScopedRead: authorization.ActionAccess("databaseExplorer", "read"), Resources: []string{"databaseExplorer", "settings.databaseExplorer"}}
			}
			if name == foundation.PackageName {
				if s.Authorization == nil || s.Permissions == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid Foundation binding")
				}
				options.Config, err = foundation.PluginConfig(s.Dir)
				if err != nil {
					return err
				}
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, ScopedRead: authorization.ActionAccess("foundation.plugins", "read"), Resources: []string{"foundation.plugins", "settings.plugins"}}
			}
			if name == authldap.PackageName {
				if s.LDAP == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid LDAP binding")
				}
				options.LDAP, options.Config = s.LDAP, s.LDAP.Config()
			}
			if name == webpush.PackageName {
				if s.WebPush == nil || s.Notifications == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid Web Push binding")
				}
				options.WebPush = s.WebPush
				options.Notifications = s.Notifications
				options.Config = map[string]any{}
				options.Config["app"] = map[string]any{"publicBasePath": s.Base, "publicApiUrl": strings.TrimRight(s.Base, "/") + "/api"}
			}
			if name == verification.PackageName {
				if s.Verification == nil || s.Notifications == nil || broker != nil || len(granted[name]) != 0 || notifications[name] != nil {
					return errors.New("invalid verification binding")
				}
				catalog, err := loadCatalog(s.DefaultConnection)
				if err != nil {
					return err
				}
				options.Verification = s.Verification
				options.Notifications = s.Notifications
				options.VerificationCatalog = catalog
				options.Config = map[string]any{}
				if s.VerificationConfig != nil {
					options.Config["verification"] = s.VerificationConfig
				}
			}
			if name == tableviews.PackageName {
				if s.TableViewSources == nil || s.Permissions == nil || len(granted[name]) > 0 || broker != nil {
					return errors.New("invalid table settings binding")
				}
				catalog, err := loadCatalog(s.DefaultConnection)
				if err != nil {
					return err
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				options.TableSettings = tableviews.NewBinding(db, s.AppName, s.TableViewSources, catalog, s.Permissions)
				options.TableViewSources = nil
			}
			if resource := accessrules.Resource(name); resource != "" {
				if len(granted[name]) != 0 || broker != nil || s.Permissions == nil {
					return fmt.Errorf("invalid authorization rule binding for %s", name)
				}
				if _, err := resolve("", accessrules.Table(name)); err != nil {
					return err
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				options.Rules, err = accessrules.Bind(name, s.AppName, db, s.Authorization, catalogs[s.DefaultConnection], s.Organization)
				if err != nil {
					return err
				}
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, Resources: []string{resource}}
			}
			if name == appearance.PackageName || name == tsroutes.BrokerPlugin || name == webpush.PackageName || name == inboxPlugin || name == "@nocobase/app-plugin-realtime-example" || name == "@nocobase/app-plugin-notification-example" || name == brokerExample {
				primary := "realtimeExampleExports"
				if name == appearance.PackageName {
					primary = "configNodes"
				} else if name == tsroutes.BrokerPlugin {
					primary = "messageBrokerOutbox"
				} else if name == webpush.PackageName {
					primary = "webPushSubscriptions"
				} else if name == inboxPlugin {
					primary = "notificationInAppItems"
				} else if name == brokerExample {
					primary = "messageBrokerExampleOrders"
				} else if name == "@nocobase/app-plugin-notification-example" {
					primary = "notificationExampleTasks"
				}
				if _, err := resolve("", primary); err != nil {
					return err
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				driver, err := s.Pools.Dialect(s.DefaultConnection)
				if err != nil {
					return err
				}
				dialect, err := sqlsyntax.Parse(driver)
				if err != nil {
					return err
				}
				taskFields := []string{"id", "title", "description", "status", "creatorId", "assigneeId"}
				grants := tsquery.Grants{}
				if name == appearance.PackageName {
					grants = tsroutes.ConfigGrants()
				} else if name == tsroutes.BrokerPlugin {
					fields := []string{"id", "publisher", "messageId", "body", "contentType", "headers", "key", "correlationId", "replyTo", "type", "timestamp", "attempts", "nextAttemptAt", "lastError", "sentAt"}
					grants[primary] = tsquery.Grant{Select: fields, Insert: fields, Update: []string{"id", "attempts", "nextAttemptAt", "lastError", "sentAt"}, Delete: []string{"sentAt"}}
					grants["messageBrokerInbox"] = tsquery.Grant{Insert: []string{"subscription", "messageId", "processedAt"}, Delete: []string{"processedAt"}}
				} else if name == webpush.PackageName {
					grants[primary] = tsroutes.WebPushGrant()
				} else if name == inboxPlugin {
					fields := []string{"id", "deliveryId", "notificationId", "userId", "title", "body", "target", "kind", "category", "sourceType", "sourceId", "readAt", "createdAt", "updatedAt"}
					grants[primary] = tsquery.Grant{Select: fields, Insert: fields, Update: []string{"id", "userId", "readAt", "updatedAt"}, Delete: []string{"id", "userId"}}
					grants["user"] = tsquery.Grant{Select: []string{"id", "deletedAt"}}
				} else if name == brokerExample {
					if !database.IsPostgres(db) {
						return errors.New("transactional plugin subscriptions require PostgreSQL")
					}
					orders := []string{"id", "customer", "total", "status"}
					stats := []string{"customer", "orderCount", "totalSpent"}
					grants[primary] = tsquery.Grant{Select: orders, Insert: orders, Update: []string{"id", "status"}}
					grants["messageBrokerExampleCustomerStats"] = tsquery.Grant{Insert: stats, Update: stats}
					grants["messageBrokerExampleShipments"] = tsquery.Grant{Insert: []string{"orderId", "customer"}}
				} else if name == "@nocobase/app-plugin-notification-example" {
					fields := append(taskFields, "createdAt", "updatedAt")
					grants[primary] = tsquery.Grant{Select: fields, Insert: fields, Update: []string{"id", "title", "description", "status", "assigneeId", "updatedAt"}}
					grants["user"] = tsquery.Grant{Select: []string{"id", "name", "email", "disabledAt", "deletedAt"}}
				} else {
					grants["notificationExampleTasks"] = tsquery.Grant{Select: taskFields}
					fields := []string{"id", "userId", "activeUserId", "status", "processed", "total", "createdAt", "finishedAt", "reason", "content"}
					grants[primary] = tsquery.Grant{Select: fields, Insert: fields, Update: []string{"id", "activeUserId", "status", "processed", "total", "finishedAt", "reason", "content"}, Delete: []string{"id"}}
				}
				options.Query = tsquery.New(db, dialect, catalogs[s.DefaultConnection], grants)
			}
			if name == "@nocobase/app-plugin-queue-example" && s.QueueBackend != nil {
				key, ok := s.QueueBackend.(string)
				if !ok {
					return fmt.Errorf("queueExample.queue must be a string")
				}
				options.Config = map[string]any{"queueExample": map[string]string{"queue": key}}
				maps.Copy(options.Config, s.Config)
			}
			if grants := granted[name]; len(grants) != 0 {
				if options.Query != nil {
					return fmt.Errorf("cannot override built-in query grants for %s", name)
				}
				if err := validateGrants(grants, resolve); err != nil {
					return fmt.Errorf("pluginQueryGrants for %s: %w", name, err)
				}
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				if !database.IsPostgres(db) {
					return errors.New("pluginQueryGrants requires PostgreSQL")
				}
				options.Query = tsquery.New(db, sqlsyntax.PostgreSQL, catalogs[s.DefaultConnection], grants)
			} else if broker != nil && options.Query == nil {
				db, err := s.Pools.Open(ctx, s.DefaultConnection)
				if err != nil {
					return err
				}
				if !database.IsPostgres(db) {
					return errors.New("pluginBrokerGrants requires PostgreSQL")
				}
				options.Query = tsquery.New(db, sqlsyntax.PostgreSQL, nil, nil)
			}
			if options.Authorization == nil && s.Authorization != nil && s.Permissions != nil {
				options.Authorization = &tsroutes.AuthorizationBinding{Service: s.Authorization, Permissions: s.Permissions, OwnResources: true}
			}
			if name == s.DemoDatasetOwner {
				if options.Authorization == nil || !options.Authorization.OwnResources {
					return errors.New("pluginDemoDataset requires an application-owned resource registry")
				}
				options.DemoDataset = &tsroutes.DemoDatasetBinding{Service: s.Demo, Grants: granted[name]}
				options.Authorization.Dataset = options.DemoDataset
			}
			if options.Authorization != nil {
				options.Authorization.Startup = startup
			}
			prepared, err := tsroutes.Prepare(ctx, options)
			if err != nil {
				return err
			}
			if prepared.Owner() != name {
				return fmt.Errorf("plugin %s declared owner %s", name, prepared.Owner())
			}
			if options.DemoDataset != nil && !prepared.Stateful() {
				return errors.New("pluginDemoDataset requires a service provider")
			}
			preparedRoutes[i] = prepared
			if prepared.Stateful() {
				services = append(services, prepared)
			}
		} else if (name == tsroutes.FilesPlugin || name == tsroutes.FileExamplePlugin) && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("file storage requires the server bundle: %w", err)
		} else if name == tsroutes.ApprovalsPlugin && errors.Is(err, fs.ErrNotExist) {
			return errors.New("missing approvals server bundle")
		} else if name == tsroutes.AuthenticationPlugin && errors.Is(err, fs.ErrNotExist) {
			return errors.New("missing authentication server bundle")
		} else if name == tsroutes.AuthorizationPlugin && errors.Is(err, fs.ErrNotExist) {
			return errors.New("missing authorization server bundle")
		} else if name == knowledge.PackageName && errors.Is(err, fs.ErrNotExist) {
			return errors.New("missing Knowledge server bundle")
  }else if name==mail.PackageName&&errors.Is(err,fs.ErrNotExist){
   return errors.New("missing Mail server bundle")
		} else if name == notification.PackageName && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("notification requires the server bundle: %w", err)
		} else if name == users.PackageName && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("users requires the server bundle: %w", err)
		} else if name == tsroutes.DepartmentPlugin && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("department requires the server bundle: %w", err)
		} else if name == tsroutes.OrganizationPlugin && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("organization requires the server bundle: %w", err)
		} else if name == demomode.PackageName && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("demo mode requires the server bundle: %w", err)
		} else if name == apikeys.PackageName && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("API keys require the server bundle: %w", err)
		} else if name == tsroutes.SchedulerPlugin && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("scheduler requires the server bundle: %w", err)
		} else if name == templatePrintPlugin && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("template printing requires the server bundle: %w", err)
		} else if name == appearance.PackageName && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("configuration requires the server bundle: %w", err)
		} else if name == explorer.PackageName && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("database explorer requires the server bundle: %w", err)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		} else {
			if broker != nil {
				return fmt.Errorf("pluginBrokerGrants requires a server route bundle for %s", name)
			}
			if notifications[name] != nil {
				return fmt.Errorf("pluginNotificationGrants requires a server route bundle for %s", name)
			}
			if len(granted[name]) != 0 {
				return fmt.Errorf("pluginQueryGrants requires a server route bundle for %s", name)
			}
			opts, err := tsrepository.Compile(ctx, moe.Compiler{}, filepath.Join(dir, "repository.js"), reporouter.Options{
				Resolve: resolve, Principal: s.AuthSession,
				Idempotency: &reporouter.Idempotency{Required: true, Principal: func(r *http.Request) (string, error) {
					user, err := s.Principal(r)
					if err != nil {
						return "", err
					}
					return s.AppName + ":" + user, nil
				}},
			})
			if err != nil {
				return err
			}

			repositories := http.NewServeMux()
			if err := reporouter.Register(repositories, opts); err != nil {
				return err
			}
			for _, e := range opts.Exposures {
				if e.File != nil {
					rootRoutes.Routes = append(rootRoutes.Routes, routeplan.Route{Pattern: e.File.DownloadPattern(), Handler: repositories})
					for action := range e.File.UploadActions() {
						appRoutes.Routes = append(appRoutes.Routes, routeplan.Route{Pattern: "POST /api/" + e.Name + "/" + action, Handler: repositories})
					}
				}
				for action := range e.Actions {
					appRoutes.Routes = append(appRoutes.Routes, routeplan.Route{Pattern: "POST /api/" + e.Name + "/" + string(action), Handler: repositories})
				}
			}
		}
		endpoints = append(endpoints, appRoutes)
		public = append(public, rootRoutes)
	}
	if err := tsroutes.ConnectLocales(filepath.Join(s.Dir, "runtime", "server-locales.json"), services, s.Notifications); err != nil {
		return err
	}
	for _, prepared := range services {
		if err := prepared.BootProviders(ctx); err != nil {
			return err
		}
	}
	if registerNative != nil {
		if err := registerNative(); err != nil {
			return err
		}
	}
	for i, prepared := range preparedRoutes {
		if prepared == nil {
			continue
		}
		if err := prepared.PrepareRoutes(ctx); err != nil {
			return err
		}
		grantName := ""
		if len(granted[names[i]]) != 0 {
			grantName = "pluginQueryGrants"
		} else if s.BrokerPlan != nil && s.BrokerPlan.bindings[names[i]] != nil {
			grantName = "pluginBrokerGrants"
		} else if notifications[names[i]] != nil {
			grantName = "pluginNotificationGrants"
		}
		if grantName != "" {
			for _, route := range prepared.Routes() {
				if !route.AuthenticationRequired {
					return fmt.Errorf("%s requires authentication for %s %s", grantName, names[i], route.Pattern)
				}
			}
		}
		for _, route := range prepared.OrderedRoutes() {
			if route.Owner != names[i] {
				return fmt.Errorf("invalid owner for %s", route.Pattern)
			}
			router := &endpoints[i]
			if route.Scope == "root" {
				router = &public[i]
			}
			router.Routes = append(router.Routes, routeplan.Route{Pattern: route.Pattern, Handler: route.Handler, Middleware: route.Middleware})
		}
	}
	if len(names) != 0 {
		if err := mount(api, endpoints, "/api", ""); err != nil {
			return err
		}
		if err := mount(root, public, "/", s.Base); err != nil {
			return err
		}
	}
	s.servicesMu.Lock()
	s.services = services
	s.servicesMu.Unlock()
	return nil
}

func (s *Runtime) Start(ctx context.Context) error {
	for _, p := range s.services {
		if err := p.Start(ctx); err != nil {
			return err
		}
	}
	return nil
}
func (s *Runtime) Ready(ctx context.Context) error {
	for _, p := range s.services {
		if err := p.Ready(ctx); err != nil {
			return err
		}
	}
	if s.ApprovalFunctions != nil {
		return s.ApprovalFunctions.StartDelivery(ctx)
	}
	return nil
}
func (s *Runtime) Shutdown(ctx context.Context) error {
	s.servicesMu.Lock()
	services := s.services
	s.services = nil
	s.servicesMu.Unlock()
	return shutdown(ctx, services)
}

func shutdown(ctx context.Context, services []*tsroutes.Prepared) error {
	var err error
	for i := len(services) - 1; i >= 0; i-- {
		err = errors.Join(err, services[i].Shutdown(ctx))
	}
	return err
}

func mount(mux *http.ServeMux, routers []routeplan.Router, prefix, base string) error {
	plan, err := routeplan.Build(routeplan.Input{Routers: routers, Prefix: prefix})
	if err != nil {
		return err
	}
	var handler http.Handler = plan
	if prefix == "/" {
		handler = http.StripPrefix(base, apierror.Middleware(plan))
	}
	for _, router := range routers {
		for _, route := range router.Routes {
			if route.Handler == nil {
				continue
			}
			if err := routeplan.RegisterEndpoint(mux, route.Pattern, base, handler); err != nil {
				return fmt.Errorf("registering server plugin routes: %w", err)
			}
		}
	}
	return nil
}
