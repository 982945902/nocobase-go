package application

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"path/filepath"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/agents/chat"
	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/mcp"
	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/agents/skills"
	"nocobase.local/server/internal/agents/usage"
	"nocobase.local/server/internal/agents/variables"
	"nocobase.local/server/internal/apidocs"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/apilimits"
	"nocobase.local/server/internal/appearance"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authldap"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/authsettings"
	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/concurrency"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/department"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/explorer"

	"nocobase.local/server/internal/idgenerator"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/inspector"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/locales"
	"nocobase.local/server/internal/logging"
	"nocobase.local/server/internal/mail"
	"nocobase.local/server/internal/mailtransport"
	"nocobase.local/server/internal/messagebroker"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/permissionsets"
	"nocobase.local/server/internal/provider"
	"nocobase.local/server/internal/queue"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/runtimemodules"
	"nocobase.local/server/internal/sampledata"
	"nocobase.local/server/internal/scheduler"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/session"
	"nocobase.local/server/internal/spa"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockdb/snapshot"
	"nocobase.local/server/internal/stockmysql"
	"nocobase.local/server/internal/stockoracle"
	"nocobase.local/server/internal/stockpg"
	"nocobase.local/server/internal/stockseeds"
	"nocobase.local/server/internal/tableviews"
	"nocobase.local/server/internal/tsroutes"
	"nocobase.local/server/internal/tsvariants"
	"nocobase.local/server/internal/users"
	"nocobase.local/server/internal/verification"
	"nocobase.local/server/internal/webpush"
)

var QueueService = provider.NewToken[*queue.Service]("@nocobase/queue/service")
var SampleData = provider.NewToken[*sampledata.Service]("@nocobase/app-server/sample-data")

type Application struct {
	plugins      serverplugins.Runtime
	samples      *sampledata.Service
	sampleMu     sync.Mutex
	logs         *logging.Provider
	queue        *queue.Service
	generator    func() (*idgenerator.Generator, error)
	cache        *caching.Service
	audit        *audit.Service
	auditOptions audit.RequestOptions

	sessions     *session.Manager
	queues       *jobs.Service
	online       *online.Service
	modules      *runtimemodules.Compiler
	demo         *demomode.Service
	http.Handler
	api       *http.ServeMux
	rosterAPI *http.ServeMux
	registry  provider.Registry
	cfg       config.Config
	db        *sql.DB
	pools     *database.Manager
	migrate   bool

	broker       *messagebroker.Broker
	brokerPlan   *serverplugins.BrokerPlan
	jobs         *scheduler.Service
	keys         *apikeys.Service
	sockets      *realtime.Service
	auth         *authentication.Service
	authz        *authorization.Service
	files        *drive.Service
	inbox        *inapp.Store
	push         *webpush.Service
	notices      *notification.Service

}

// Provision runs the same automatic database tasks as Start without starting runtime services.
func Provision(ctx context.Context, cfg config.Config) (err error) {
	a := &Application{cfg: cfg}
	release, err := backup.EnterRunningApplication(ctx, cfg.Paths.Storage)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	defer func() {
		if a.pools != nil {
			err = errors.Join(err, a.pools.Close())
		}
	}()
	return a.openDatabase(ctx, nil)
}

func Start(ctx context.Context, cfg config.Config, extensions ...provider.Provider) (*Application, error) {
	a := &Application{cfg: cfg, samples: sampledata.New()}
	a.generator = sync.OnceValues(func() (*idgenerator.Generator, error) { return idgenerator.New(cfg) })
	var release func() error
	for _, p := range []provider.Provider{
		{Name: "@nocobase/app-server/storage", Boot: func(ctx context.Context, _ *provider.Scope) error {
			var err error
			release, err = backup.EnterRunningApplication(ctx, cfg.Paths.Storage)
			return err
		}, Shutdown: func(context.Context, *provider.Scope) error {
			if release != nil {
				return release()
			}
			return nil
		}},
		{Name: "@nocobase/app-server/logging", Boot: func(context.Context, *provider.Scope) error {
			var err error
			a.logs, err = logging.FromConfig(cfg)
			return err
		}, Shutdown: func(context.Context, *provider.Scope) error { return a.logs.Close() }},
		{Name: "@nocobase/app-server/database", Register: func(_ context.Context, scope *provider.Scope) error {
			return provider.Instance(scope, SampleData, a.samples)
		}, Boot: a.openDatabase, Shutdown: func(context.Context, *provider.Scope) error {
			if a.pools != nil {
				return a.pools.Close()
			}
			return nil
		}},
		{Name: "@nocobase/app-server/caching", Boot: func(context.Context, *provider.Scope) error {
			raw := cfg.Setting("caching").Value
			section, ok := raw.(map[string]any)
			if raw != nil && !ok {
				return fmt.Errorf("caching must be a mapping")
			}
			var err error
			a.cache, err = caching.New(section, cfg.App.Name)
			return err
		}, Shutdown: func(context.Context, *provider.Scope) error {
			if a.cache != nil {
				return a.cache.Close()
			}
			return nil
		}},
		{Name: "@nocobase/app-server/session", Boot: func(context.Context, *provider.Scope) error {
			var err error
			a.sessions, err = session.New(cfg)
			return err
		}, Shutdown: func(context.Context, *provider.Scope) error {
			if a.sessions != nil {
				return a.sessions.Close()
			}
			return nil
		}},

		{Name: "@nocobase/app-plugin-message-broker", Boot: func(ctx context.Context, _ *provider.Scope) error {
			var err error
			a.brokerPlan, err = serverplugins.PrepareBroker(cfg.Paths.Code, cfg.Setting("messageBroker").Value, cfg.PluginBrokerGrants)
			if err != nil {
				return err
			}
			a.broker, err = messagebroker.New(ctx, a.db, messagebroker.Options{SkipSchemaInstall: !a.migrate, PublisherTopics: a.brokerPlan.PublisherTopics, GenerateID: func() (int64, error) {
				g, err := a.generator()
				if err != nil {
					return 0, err
				}
				return g.Generate()
			}})
			return err
		}, Start: func(ctx context.Context, _ *provider.Scope) error { return a.broker.Start(ctx) }, Shutdown: func(ctx context.Context, _ *provider.Scope) error {
			if a.broker != nil {
				return a.broker.Close(ctx)
			}
			return nil
		}},
		{Name: "@nocobase/app-server/realtime", Boot: func(ctx context.Context, _ *provider.Scope) error {
			rc, err := realtime.ParseConfig(cfg.Setting("realtime").Value, cfg.App.Name)
			if err != nil {
				return err
			}
			switch rc.Adapter {
			case realtime.AdapterInMemory:
			case realtime.AdapterRedis:
				rc.Options.Broker, err = rc.NewRedisBroker()
				if err != nil {
					return err
				}
			default:
				if rc.Adapter != cfg.Database.Dialect {
					return fmt.Errorf("unsupported realtime adapter %q", rc.Adapter)
				}
				rc.Options.Broker = a.broker.Realtime(rc.Options.Namespace)
			}
			service, err := realtime.NewService(rc.Options)
			if err != nil {
				return err
			}
			a.sockets = service
			return nil
		}, Start: func(ctx context.Context, _ *provider.Scope) error { return a.sockets.Setup(ctx) }, Shutdown: func(context.Context, *provider.Scope) error {
			if a.sockets != nil {
				return a.sockets.Close()
			}
			return nil
		}},
		{Name: "@nocobase/app-server/ts-plugins", Shutdown: func(ctx context.Context, _ *provider.Scope) error {
			return a.plugins.Shutdown(ctx)
		}},
		{Name: "@nocobase/app-server/queue", Register: func(_ context.Context, scope *provider.Scope) error {
			var err error
			a.queue, err = queue.NewService(cfg.Setting("queue").Value, queue.Defaults{AppName: cfg.App.Name, StoragePath: filepath.Join(cfg.Paths.Storage, "queue"), NodeEnv: cfg.NodeEnv()})
			if err != nil {
				return err
			}
			return provider.Instance(scope, QueueService, a.queue)
		}, Start: func(ctx context.Context, _ *provider.Scope) error { return a.queue.Setup(ctx) }, Shutdown: func(ctx context.Context, _ *provider.Scope) error {
			if a.queue == nil {
				return nil
			}
			return a.queue.Shutdown(ctx)
		}},
		{Name: "@nocobase/app-server/jobs", Boot: func(context.Context, *provider.Scope) error {
			var err error
			a.queues, err = jobs.NewService(cfg)
			return err
		}, Shutdown: func(context.Context, *provider.Scope) error {
			if a.queues != nil {
				return a.queues.Shutdown()
			}
			return nil
		}},
		{Name: "@nocobase/app-server/audit", Boot: func(context.Context, *provider.Scope) error {
			settings, options, err := audit.FromConfig(cfg)
			if err != nil {
				return err
			}
			a.auditOptions = options
			a.audit = audit.New(func(message, destination string) { slog.Warn(message, "destination", destination) })
			return a.audit.Start(settings, cfg.Paths.Storage)
		}, Shutdown: func(context.Context, *provider.Scope) error {
			if a.audit != nil {
				a.audit.Close()
			}
			return nil
		}},
		{Name: "@nocobase/app-plugin-notification", Boot: a.bootDelivery},
		{Name: "@nocobase/app-plugin-authorization", Boot: func(context.Context, *provider.Scope) error { a.authz = authorization.New(a.db); return nil }},
		{Name: "@nocobase/app-plugin-authentication", Boot: a.bootAuth},
		{Name: "@nocobase/app-plugin-api-keys", Boot: func(context.Context, *provider.Scope) error { a.keys = apikeys.New(a.db, a.authz, cfg); return nil }},
		{Name: "@nocobase/app-plugin-scheduler", Boot: func(context.Context, *provider.Scope) error {
			var err error
			a.jobs, err = scheduler.New(a.db, cfg)
			if err == nil {
				a.jobs.SetQueueProvider(a.queues.DescribeQueues)
			}
			return err
		}, Start: func(ctx context.Context, _ *provider.Scope) error {
			var scopes []string
			for _, plugin := range []string{"agents", "api-keys", "approvals", "knowledge", "mail"} {
				if cfg.HasPlugin(plugin) {
					scopes = append(scopes, "@nocobase/app-plugin-"+plugin)
				}
			}
			if err := a.jobs.ReconcileScopes(ctx, scopes...); err != nil {
				return err
			}
			return a.jobs.StartWorkers(ctx)
		}, Shutdown: func(context.Context, *provider.Scope) error {
			if a.jobs != nil {
				a.jobs.Close()
			}
			return nil
		}},
	} {
		if err := a.registry.Add(p); err != nil {
			return nil, err
		}
	}
	if cfg.HasPlugin("agents") {
		if err := a.registry.Add(provider.Provider{Name: "@nocobase/app-plugin-agents/access", Register: func(_ context.Context, scope *provider.Scope) error {
			if err := provider.Instance(scope, AgentEvents, &host.EventBus{}); err != nil {
				return err
			}
			if err := provider.Instance(scope, AgentSubjects, map[string]host.SubjectBinding{}); err != nil {
				return err
			}
			return provider.Instance(scope, AgentAccess, &host.AccessProviders{})
		}}); err != nil {
			return nil, err
		}
	}
	if cfg.HasPlugin("approvals") {
		if err := a.registry.Add(provider.Provider{Name: "@nocobase/app-plugin-approvals", Register: registerApprovalFunctions}); err != nil {
			return nil, err
		}
	}
	if cfg.HasPlugin("table-views") {
		if err := a.registry.Add(provider.Provider{Name: tableviews.PackageName, Register: func(_ context.Context, scope *provider.Scope) error {
			return provider.Instance(scope, TableViewSources, &tableviews.Registry{})
		}}); err != nil {
			return nil, err
		}
	}
	for _, p := range extensions {
		if err := a.registry.Add(p); err != nil {
			return nil, err
		}
	}
	for _, phase := range []func(context.Context) error{a.registry.RegisterAll, func(ctx context.Context) error { return a.registry.BootAll(ctx, nil) }, a.routes, a.registry.StartAll, a.plugins.Start, a.registry.ReadyAll, a.plugins.Ready, a.buildSamples} {
		if err := phase(ctx); err != nil {
			return nil, errors.Join(err, a.Close())
		}
	}
	if a.demo.Enabled() {
		a.demo.StartWorkers(ctx)
	}
	return a, nil
}
func (a *Application) Close() error {
 if a.plugins.MailCore != nil { a.plugins.MailCore.Close() }
	if a.demo.Enabled() {
		a.demo.StopWorkers()
	}
	if a.modules != nil {
		a.modules.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var err error
	if a.online != nil {
		err = a.online.Shutdown(ctx)
	}
	return errors.Join(err, a.registry.Shutdown(ctx))
}
func (a *Application) openDatabase(ctx context.Context, _ *provider.Scope) error {
	db := a.cfg.Database
	managed := db.SchemaManagement != "external"
	migrate := managed && (db.MigrationsAutoRun == nil || *db.MigrationsAutoRun)
	seed := managed && (db.SeedsAutoRun == nil || *db.SeedsAutoRun)
	a.migrate = migrate
	var guard database.SQLGuard
	if a.cfg.HasPlugin("demo-mode") {
		demo, err := demomode.New(a.cfg)
		if err != nil {
			return err
		}
		a.demo = demo
		if demo.Enabled() {
			guard = demo.CheckSQL
		}
	}
	manager, err := database.NewGuardedManager(db, a.cfg.Paths.Storage, guard)
	if err != nil {
		return err
	}
	a.pools = manager
	runNamed, err := serverplugins.AutomaticNamedTasks(ctx, a.cfg, manager)
	if err != nil {
		return err
	}
	conn, err := manager.Open(ctx, "")
	if err != nil {
		return err
	}
	a.db = conn
	if migrate {
		if err := a.installStockSchema(ctx); err != nil {
			return err
		}
	}
	if err := tsvariants.CheckStartup(ctx, a.cfg, conn); err != nil {
		return err
	}
	var tasks migration.Options
	if migrate || seed {
		tasks, err = serverplugins.Tasks(a.cfg.Paths.Code, conn)
		if err != nil {
			return err
		}
	}
	if migrate {
		if err := a.migrateExtensions(ctx, tasks.Migrations); err != nil {
			return err
		}
	}
	if a.demo.Enabled() {
		if err := a.demo.Probe(ctx, manager); err != nil {
			return err
		}
	}
	if !seed {
		return runNamed()
	}
	runner, err := migration.New(conn, migration.Options{Seeds: append(stockseeds.Seeds(a.cfg), tasks.Seeds...), OnChecksumMismatch: migration.Error})
	if err != nil {
		return err
	}
	if _, err := runner.Seed(ctx, migration.SeedOptions{SamplesEnabled: a.cfg.App.SampleData}); err != nil {
		return err
	}
	if a.samples != nil {
		a.samples.Prepare(sampledata.State{Ledger: runner, Enabled: a.cfg.App.SampleData})
	}
	return runNamed()
}

func (a *Application) installStockSchema(ctx context.Context) error {
	var install func(context.Context, *sql.DB, snapshot.Profile) (bool, error)
	switch a.cfg.Database.Dialect {
	case "sqlite":
		install = stockdb.InstallProfile
	case "postgres":
		install = stockpg.InstallProfile
	case "mysql", "mariadb":
		install = stockmysql.InstallProfile
	case "oracle":
		install = stockoracle.InstallProfile
	default:
		return fmt.Errorf("unsupported primary database dialect %q", a.cfg.Database.Dialect)
	}
	_, err := install(ctx, a.db, snapshot.Profile{Organization: a.cfg.HasPlugin("organization")})
	return err
}

// RunSampleData builds outstanding provider samples for an explicit database sample command.
// The caller controls where the development-only command is allowed to run.
func (a *Application) RunSampleData(ctx context.Context) (sampledata.RunResult, error) {
	a.sampleMu.Lock()
	defer a.sampleMu.Unlock()
	a.samples.RerunSkipped()
	return a.samples.Run(ctx)
}

func (a *Application) buildSamples(ctx context.Context) error {
	result, err := a.samples.Run(ctx)
	logger := slog.Default()
	if a.logs != nil {
		logger = a.logs.Logger("app")
	}
	for _, name := range result.Executed {
		logger.Info("Sample data built", "sample", name)
	}
	for _, failure := range result.Failed {
		logger.Error("Sample data could not be built", "sample", failure.Name, "error", failure.Error)
	}
	return err
}
func (a *Application) generateID() (string, error) {
	g, err := a.generator()
	if err != nil {
		return "", err
	}
	return g.GenerateString()
}

func (a *Application) authHooks() authsettings.Hooks {
	hooks := authsettings.Hooks{ExternalAuth: a.auth, BrowserPrincipal: func(r *http.Request) (authorization.Principal, error) {
		id, err := a.auth.BrowserOnly(r)
		if err != nil {
			return authorization.Principal{}, err
		}
		return authorization.Principal{Type: authorization.UserPrincipal, ID: id.UserID}, nil
	}}
	if a.cfg.HasPlugin("auth-ldap") {
		hooks.SignInMethod = authldap.SignInMethod
	}
	hooks.SignInRegistry = a.plugins.SignInRegistry
	hooks.Discovery = a.plugins.Discovery
	hooks.Credential = a.credentialAccess
	hooks.Caching = a.cache
	hooks.MailSettings = a.notices.AccountMailers
	hooks.MailSenderAvailable = a.notices.CanSendAccountMail
	return hooks
}
func (a *Application) bootAuth(_ context.Context, _ *provider.Scope) error {
	opts, err := authentication.FromConfig(a.cfg)
	if err != nil {
		return err
	}
	if opts.PublicOrigin != "" {
		opts.MailSenderAvailable = a.notices.CanSendAccountMail
		opts.SendPasswordReset = a.notices.SendPasswordReset
		opts.SendEmailVerification = a.notices.SendEmailVerification
		opts.SendChangeEmailConfirmation = a.notices.SendChangeEmailConfirmation
	}
	opts.Authorization = a.authz
	opts.EnableDemoPasswordSessions = a.demo.Enabled()
	opts.Caching = a.cache
	opts.GenerateID = a.generateID
	opts.SignInProviders = func(ctx context.Context, locale string) ([]map[string]any, error) {
		return authsettings.SignIn(ctx, a.db, a.cfg, locale, a.authHooks())
	}
	opts.ProviderAccountOperation = func(r *http.Request, operation, providerID, accountID, userID string) (any, bool, error) {
		return authsettings.ProviderAccountOperation(r, a.db, a.cfg, operation, providerID, accountID, userID, a.authHooks())
	}
	opts.CheckDeviceAPIKey = func(r *http.Request) (bool, error) { key, err := a.resolveKey(r); return key != nil, err }
	opts.OnSignOut = func(ctx context.Context, id authentication.Identity) { a.sockets.DisconnectSession(ctx, id.SessionID) }
	a.auth, err = authentication.New(a.db, opts)
	return err
}
func (a *Application) resolveKey(r *http.Request) (*apikeys.Credential, error) {
	key, err := a.keys.Resolve(r)
	if scope := audit.ScopeFrom(r.Context()); scope != nil && key != nil && err == nil {
		scope.Actor = audit.Actor{Type: "apiKey", APIKeyID: key.ID, UserID: key.Principal.ID}
	}
	return key, err
}
func (a *Application) credentialAccess(r *http.Request) (authorization.Principal, *authorization.Permissions, error) {
	key, err := a.resolveKey(r)
	if err != nil || key == nil {
		return authorization.Principal{}, nil, err
	}
	return key.Principal, key.ACL, nil
}
func (a *Application) credential(r *http.Request) (*authorization.Permissions, error) {
	key, err := a.resolveKey(r)
	if err != nil || key == nil {
		return nil, err
	}
	return key.ACL, nil
}
func (a *Application) permissions(r *http.Request) (*authorization.Permissions, error) {
	acl, err := a.credential(r)
	if err != nil || acl != nil {
		return acl, err
	}
	actor, err := a.principal(r)
	if err != nil {
		return nil, err
	}
	return a.authz.Resolve(r.Context(), actor)
}
func (a *Application) principal(r *http.Request) (authorization.Principal, error) {
	id, err := a.auth.Required(r)
	if err != nil {
		return authorization.Principal{}, err
	}
	if scope := audit.ScopeFrom(r.Context()); scope != nil {
		scope.Actor = audit.Actor{Type: "user", UserID: id.UserID}
	}
	return authorization.Principal{Type: authorization.UserPrincipal, ID: id.UserID}, nil
}
func (a *Application) socket(w http.ResponseWriter, r *http.Request) {
	var c realtime.ConnectionContext
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		headers := r.Header.Clone()
		id, err := a.auth.Identity(r.Context(), headers)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if id != nil {
			c.Principal = &realtime.Principal{UserID: id.UserID, SessionID: id.SessionID}
			c.ValidatePrincipal = func(ctx context.Context) (bool, error) {
				current, err := a.auth.Identity(ctx, headers)
				return current != nil && current.SessionID == id.SessionID && current.UserID == id.UserID, err
			}
		}
	}
	a.sockets.ServeWebSocket(w, r, c)
}
func (a *Application) useRoster(r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/api/agents") && !strings.HasPrefix(r.URL.Path, "/api/settings/agents") && !strings.HasPrefix(r.URL.Path, "/api/me/agents") {
		return false
	}
	if _, pattern := a.api.Handler(r); pattern != "" {
		return false
	}
	_, pattern := a.rosterAPI.Handler(r)
	return pattern != ""
}
func (a *Application) routes(ctx context.Context) error {
	cfg := a.cfg
	base := cfg.App.PublicBasePath
	a.files = drive.New(cfg, a.db)
	if err := a.files.Initialize(ctx); err != nil {
		return err
	}
	if err := a.files.RegisterAgentsUsage(); err != nil {
		return err
	}
	if err := a.files.RegisterExtensionUsages(); err != nil {
		return err
	}
	rt := cfg.RuntimeConfig()
	client, err := spa.New(cfg.Paths.Client, base, rt.Config, rt.Public, func(ctx context.Context) (map[string]any, map[string]any, error) {
		current, err := appearance.Project(ctx, a.db, cfg)
		if err != nil {
			return nil, nil, err
		}
		if limits := a.files.PublicUploadLimits(); limits != nil {
			current.Public["drive"] = map[string]any{"uploadLimits": limits}
		} else {
			delete(current.Public, "drive")
		}
		return current.Config, current.Public, err
	})
	if err != nil {
		return err
	}
	declared := []string{"en-US", "zh-CN", "ja-JP"}
	api := http.NewServeMux()
	a.api = api
	defaultLocale := func(ctx context.Context) (string, error) {
		current, err := appearance.Project(ctx, a.db, cfg)
		if err != nil {
			return "", err
		}
		return appearance.DefaultLocale(current), nil
	}

	api.HandleFunc("GET /api/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "app": map[string]string{"name": cfg.App.Name, "basePath": base}, "basePath": base})
	})
	if err := host.RegisterAccess(ctx, moe.Compiler{}, filepath.Join(cfg.Paths.Code, "runtime"), a.authz); err != nil {
		return err
	}
	a.auth.SetLegacyKeyPolicy(a.keys.LegacyOwnKeyPolicy)
	authMux := api
	if cfg.HasPlugin(tsroutes.AuthenticationPlugin) {
		authMux = http.NewServeMux()
		a.auth.RegisterProtocol(authMux)
	} else {
		a.auth.Register(api)
	}
	if !cfg.HasPlugin(tsroutes.AuthorizationPlugin) {
		if err := a.authz.RegisterRealtime(a.sockets); err != nil {
			return err
		}
		a.authz.RegisterRoutes(api, a.principal)
		if err := permissionsets.RegisterWithResolver(api, a.db, a.principal, a.authz, cfg, a.permissions); err != nil {
			return err
		}
		if err := inspector.Register(api, a.db, a.principal, a.permissions, a.authz, cfg); err != nil {
			return err
		}
	}

	var directory users.DepartmentDirectory
	var departmentDirectory *tsroutes.DepartmentDirectory
	if cfg.HasPlugin("department") {
		departmentDirectory = &tsroutes.DepartmentDirectory{}
		directory = departmentDirectory
	}
	var invite func(context.Context, users.InvitationMail) error
	if cfg.App.PublicOrigin != "" {
		invite = a.notices.SendInvitation
	}
	people := users.NewBinding(a.db, a.principal, a.authz, users.Options{
		SendInvitation:     invite,
		VisitorPreferences: a.demo.VisitorPreferences,
		AppName:            cfg.App.Name, PublicOrigin: cfg.App.PublicOrigin, PublicBasePath: base,
		DefaultLocale: cfg.DefaultLocale, Locales: declared, Departments: directory,
		PasswordPolicy:       a.auth.PasswordPolicy,
		ResolveCredential:    a.credential,
		RevokeCachedSessions: a.auth.RevokeCachedSessions,
		DisconnectUser:       func(id string) { a.sockets.DisconnectUser(ctx, id) },
	})


	if err := apidocs.Register(api, apidocs.Options{
		DocumentPath:      filepath.Join(cfg.Paths.Code, "openapi.json"),
		SwaggerUIDir:      filepath.Join(cfg.Paths.Code, "swagger-ui"),
		PublicBasePath:    base,
		SessionCookieName: a.auth.SessionCookieName(),
		CanRead: func(r *http.Request) (bool, error) {
			id, err := a.auth.Identity(r.Context(), r.Header)
			if id != nil || err != nil {
				return id != nil, err
			}
			return a.keys.CanReadDocs(r)
		},
	}); err != nil {
		return err
	}
	mux := http.NewServeMux()
	webpush.RegisterManifest(mux, base, func() string { return cfg.Title })
	agents := &host.Host{DB: a.db, Config: cfg, Authz: a.authz, Principal: a.principal, Permissions: a.permissions, Sockets: a.sockets, Scheduler: a.jobs, Jobs: a.queues, Drive: a.files, Inbox: a.inbox, GenerateID: a.generateID}
	if cfg.HasPlugin("agents") {
		access, err := provider.Resolve(a.registry.Container(), AgentAccess)
		if err != nil {
			return err
		}
		agents.Access = access
		agents.Subjects, err = provider.Resolve(a.registry.Container(), AgentSubjects)
		if err != nil {
			return err
		}
		agents.Events, err = provider.Resolve(a.registry.Container(), AgentEvents)
		if err != nil {
			return err
		}
	}
	if cfg.HasPlugin("mail") {
		agents.MailProviders = &mailtransport.Registry{}
	}
	agents.ResolveRun = func(r *http.Request) (string, authorization.Principal, []string, error) {
		return runs.ResolveRun(r, agents)
	}
	agents.OnRunChanged = chat.SyncRun
	a.online = online.New(agents, online.Options{Handler: apierror.ServeMux(api)})
	agents.ResolveOnline = func(r *http.Request, accept bool) (*host.OnlineIdentity, error) {
		id, err := a.online.Admit(r, online.RoutePolicy{Accept: accept})
		if err != nil || id == nil {
			return nil, err
		}
		return &host.OnlineIdentity{ExecutionID: id.ExecutionID, Permissions: id.Permissions}, nil
	}
	if err := runners.Register(api, agents, runs.RevokeRunner); err != nil {
		return err
	}
	for _, register := range []func(*http.ServeMux, *host.Host) error{
		distribution.Register, usage.Register, variables.Register, models.Register, skills.Register,
		func(mux *http.ServeMux, h *host.Host) error {
			return chat.RegisterWithOptions(mux, h, chat.Options{Demo: a.demo, Online: a.online})
		},
		runs.Register, runs.RegisterWorkspace,
	} {
		if err := register(api, agents); err != nil {
			return err
		}
	}
	registerNative := func() error {
		if a.plugins.LDAP != nil {
			a.plugins.LDAP.RegisterSignIn(authMux)
		}
		if err := authsettings.Register(authMux, a.db, a.principal, a.permissions, a.authz, cfg, a.authHooks()); err != nil {
			return err
		}
		for _, ext := range a.extensions() {
			if cfg.HasPlugin(ext.name) {
				if err := ext.register(api, agents); err != nil {
					return err
				}
			}
		}
		if a.demo != nil {
			return a.demo.BindAppModel(ctx, agents)
		}
		return nil
	}
	// A literal plugin prefix (skills/{id}) takes precedence over an agent ID
	// with a literal suffix ({agentId}/history). ServeMux rejects their overlap.
	a.rosterAPI = http.NewServeMux()
	if err := roster.Register(a.rosterAPI, agents); err != nil {
		return err
	}
	a.plugins = serverplugins.Runtime{Dir: cfg.Paths.Code, Base: base, AppName: cfg.App.Name, Config: cfg.ScriptSettings(), Locales: declared, Logger: a.logs.Logger("app"), Queue: a.queue, Realtime: a.sockets, Notifications: a.notices, Jobs: a.queues, Scheduler: a.jobs, Authorization: a.authz, Permissions: a.permissions, Files: a.files, Broker: a.broker, BrokerPlan: a.brokerPlan, QueueBackend: cfg.Setting("queueExample.queue").Value, DefaultConnection: cfg.Database.Name, Pools: a.pools, SampleData: a.samples, AuthSession: func(r *http.Request) (any, error) {
		id, err := a.auth.Required(r)
		if err != nil {
			return nil, err
		}
		return map[string]any{"user": map[string]string{"id": id.UserID}, "session": map[string]string{"id": id.SessionID, "userId": id.UserID}}, nil
	}, Principal: func(r *http.Request) (string, error) {
		p, err := a.principal(r)
		if err != nil {
			return "", err
		}
		return p.ID, nil
	}}
	if cfg.HasPlugin(tsroutes.AuthenticationPlugin) {
		a.plugins.Discovery = authsettings.NewDiscovery(a.db, cfg, a.authHooks)
		a.plugins.AuthProtocol = &tsroutes.AuthProtocol{Mux: authMux, ClientAddress: a.auth.ClientAddress, ProviderState: func(ctx context.Context, phase string) (map[string]any, error) {
			return authsettings.ProviderState(ctx, a.db, cfg, a.authHooks(), phase)
		}}
	}
	a.plugins.ApprovalFunctions, _ = provider.ResolveIfCreated(a.registry.Container(), ApprovalFunctions)
	a.plugins.TableViewSources, _ = provider.ResolveIfCreated(a.registry.Container(), TableViewSources)
	if cfg.HasPlugin("knowledge") {
		if err := a.prepareKnowledge(agents); err != nil {
			return err
		}
	}
	a.plugins.MailProviders = agents.MailProviders
 if agents.MailProviders != nil {
 a.plugins.MailCore,err=mail.NewBinding(ctx,agents)
 if err!=nil{return err}
 }

	a.plugins.QueryGrants = cfg.PluginQueryGrants
	a.plugins.DemoDatasetOwner = cfg.PluginDemoDataset
	a.plugins.NotificationGrants = cfg.PluginNotificationGrants
	a.plugins.SignInGrants = cfg.PluginSignInGrants
	a.plugins.LockBackends = concurrency.NativeImplementations(a.db, concurrency.Options{SkipSchemaInstall: !a.migrate})
	a.plugins.LockConfig = cfg.Setting("concurrency").Value
	if cfg.HasPlugin(appearance.PackageName) {
		a.plugins.Appearance = appearance.NewBinding(a.db, cfg)
	}
	if cfg.HasPlugin(explorer.PackageName) {
		a.plugins.Explorer = explorer.NewBinding(a.pools, cfg.Database)
	}
	if cfg.HasPlugin("auth-ldap") {
		a.plugins.LDAP, err = authldap.NewBinding(agents, a.auth)
		if err != nil {
			return err
		}
	}
	if cfg.HasPlugin(webpush.PackageName) {
		counter, err := a.cache.GetCounter("web-push-test", "")
		if err != nil {
			return err
		}
		a.plugins.WebPush = &webpush.Binding{Service: a.push, Credential: a.credential, Counter: counter, Notices: a.notices}
	}
	a.plugins.OutboxConfig = cfg.Setting("messageBrokerOutbox").Value
	if cfg.HasPlugin(verification.PackageName) {
		a.plugins.Verification, err = verification.NewBinding(verification.Access{Principal: a.principal, Credential: a.credential, ClientAddress: a.auth.ClientAddress}, cfg.SecretKeys, a.cache, a.notices, a.plugins.Logger)
		if err != nil {
			return err
		}
		a.plugins.VerificationConfig = cfg.Setting("verification").Value
	}
	a.plugins.Organization = cfg.HasPlugin("organization")
	a.plugins.Users = people
	if departmentDirectory != nil {
		a.plugins.Department = &department.Binding{DB: a.db, ACL: a.authz, Principal: a.principal, ResolveKey: a.resolveKey}
		a.plugins.DepartmentDirectory = departmentDirectory
	}
	if a.demo != nil {
		a.plugins.Demo = a.demo
		a.demo.PasswordSession = a.auth.IsDemoPasswordSession
		a.demo.PreferenceOrigin = a.auth.CheckMutationOrigin
		a.demo.IssueVisitorSession = a.auth.IssueDemoVisitorSession
		if a.auth.SecondaryStorage() != nil {
			a.demo.RevokeCachedSessions = a.auth.RevokeCachedSessions
		}
	}
	if a.keys != nil {
		a.plugins.APIKeys = &apikeys.Binding{Service: a.keys, Principal: a.principal, ResolveKey: a.resolveKey, Organization: a.plugins.Organization}
	}
	a.plugins.Production = cfg.NodeEnv() == "production"
	a.plugins.AgentSubjects, a.plugins.SubjectGrants = agents.Subjects, cfg.PluginAgentSubjectGrants
	if err := a.plugins.RegisterWithNativeRoutes(ctx, api, mux, registerNative); err != nil {
		return err
	}
	primary, fallback := apierror.ServeMux(api), apierror.ServeMux(a.rosterAPI)
	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.useRoster(r) {
			fallback.ServeHTTP(w, r)
			return
		}
		primary.ServeHTTP(w, r)
	})
	routePattern := func(r *http.Request) string {
		mux := api
		if a.useRoster(r) {
			mux = a.rosterAPI
		}
		if authMux != api && strings.HasPrefix(r.URL.Path, "/api/auth/") {
			mux = authMux
		}
		_, pattern := mux.Handler(r)
		return pattern
	}
	protected := mcp.Wrap(agents, a.resolveKey, distribution.ExternalCLI(agents, dispatch), routePattern)
	settings, err := cfg.APILimits(ctx, a.db)
	if err != nil {
		return err
	}
	limits, err := apilimits.Resolve(settings)
	if err != nil {
		return err
	}
	observed := a.logs.Middleware(a.audit.Middleware(limits.Wrap(protected), a.auditOptions), logging.RequestOptions{App: cfg.App.Name, RoutePattern: routePattern})
	backend := http.StripPrefix(base, apierror.Middleware(observed))
	mux.Handle(base+"/api", backend)
	mux.Handle(base+"/api/", backend)
	if cfg.HasPlugin("mail") {
		callbacks := http.StripPrefix(base, apierror.Middleware(a.audit.Middleware(protected, a.auditOptions)))
		mux.Handle(base+mail.CallbackPath(cfg), callbacks)
		mux.Handle(base+"/mail/webhooks/", callbacks)
	}
	mux.Handle(base+"/ws", http.StripPrefix(base, http.HandlerFunc(a.socket)))
	mux.Handle("/", client)
	a.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != base && !strings.HasPrefix(r.URL.Path, base+"/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(404)
			w.Write([]byte(`{"error":"Not found"}`))
			return
		}
		mux.ServeHTTP(w, r)
	})
	if a.demo.Enabled() {
		a.Handler = a.demo.Wrap(a.Handler)
	}
	root := a.Handler
	localized := a.sessions.Middleware(locales.Middleware(declared, defaultLocale)(root))
	apiRoot := base + "/api"
	a.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == apiRoot || strings.HasPrefix(r.URL.Path, apiRoot+"/") {
			localized.ServeHTTP(w, r)
			return
		}
		root.ServeHTTP(w, r)
	})
	return nil
}
