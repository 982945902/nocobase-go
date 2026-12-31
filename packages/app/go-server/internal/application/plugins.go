package application

import (
	"context"
	"net/http"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/knowledge"

	"nocobase.local/server/internal/migration"

	"nocobase.local/server/internal/provider"
	"nocobase.local/server/internal/runtimemodules"
	"nocobase.local/server/internal/serverplugins"
	"nocobase.local/server/internal/tableviews"

	"path/filepath"
)

var AgentAccess = provider.NewToken[*host.AccessProviders]("@nocobase/app-plugin-agents/access")
var AgentEvents = provider.NewToken[*host.EventBus]("@nocobase/app-plugin-agents/events")
var AgentSubjects = provider.NewToken[map[string]host.SubjectBinding]("@nocobase/app-plugin-agents/subjects")
var ApprovalFunctions = provider.NewToken[*functions.Registry]("@nocobase/app-plugin-approvals/functions")
var ApprovalHookServices = provider.NewToken[approvals.HookServices]("@nocobase/app-plugin-approvals/hook-services")
var KnowledgeAccess = provider.NewToken[knowledge.AccessProvider]("@nocobase/app-plugin-knowledge/access")
var TableViewSources = provider.NewToken[*tableviews.Registry]("@nocobase/app-plugin-table-views/sources")

func (a *Application) prepareKnowledge(h *host.Host) error {
	container := a.registry.Container()
	var access knowledge.AccessProvider
	var err error
	if provider.Has(container, KnowledgeAccess) {
		access, err = provider.Resolve(container, KnowledgeAccess)
		if err != nil {
			return err
		}
	}
	a.plugins.Knowledge, err = knowledge.NewBinding(h, access)
	return err
}

func registerApprovalFunctions(_ context.Context, scope *provider.Scope) error {
	return provider.Instance(scope, ApprovalFunctions, &functions.Registry{})
}

type extension struct {
	name     string
	register func(*http.ServeMux, *host.Host) error
}

func (a *Application) registerApprovals(mux *http.ServeMux, h *host.Host) error {
	cfg := a.cfg
	a.modules = runtimemodules.New(runtimemodules.Options{Manifest: runtimemodules.DirectoryManifestSource(filepath.Join(cfg.Paths.Client, "runtime-modules")), PublicBasePath: cfg.App.PublicBasePath, CacheDir: runtimemodules.DefaultCacheDir(cfg.Paths.Root, cfg.App.Name), TailwindDir: filepath.Join(cfg.Paths.Code, "runtime/tailwindcss")})
	var adapter approvals.HookServices
	container := a.registry.Container()
	if provider.Has(container, ApprovalHookServices) {
		var err error
		adapter, err = provider.Resolve(container, ApprovalHookServices)
		if err != nil {
			return err
		}
	}
	return a.plugins.ApprovalDirectory.RegisterWithFunctions(mux, h, a.modules, adapter, a.plugins.ApprovalFunctions, a.notices)
}

func (a *Application) extensions() []extension {
	return []extension{
		{"approvals", a.registerApprovals},

  {"mail",func(mux *http.ServeMux,_ *host.Host)error{return a.plugins.MailCore.RegisterCallbacks(mux)}},
		{"knowledge", func(mux *http.ServeMux, _ *host.Host) error { return a.plugins.Knowledge.RegisterRemaining(mux) }},


	}
}

func (a *Application) migrateExtensions(ctx context.Context, custom []migration.Migration) error {
	migrations := append(serverplugins.NativeMigrations(a.cfg), custom...)
	if len(migrations) == 0 {
		return nil
	}
	runner, err := migration.New(a.db, migration.Options{Migrations: migrations, OnChecksumMismatch: migration.Error, OnMissingSource: migration.Error})
	if err != nil {
		return err
	}
	_, err = runner.Latest(ctx)
	return err
}
