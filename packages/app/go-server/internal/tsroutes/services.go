package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	"nocobase.local/server/internal/accessrules"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/authldap"
	"nocobase.local/server/internal/authsettings"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/explorer"
	"nocobase.local/server/internal/knowledge"
	"nocobase.local/server/internal/locales"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/sampledata"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/tableviews"
	"nocobase.local/server/internal/users"
	"nocobase.local/server/internal/verification"
	"nocobase.local/server/internal/webpush"
)

type providerPhase uint8

const (
	providersNew providerPhase = iota
	providersBooted
	providersRoutesPrepared
	providersStarted
	providersReady
	providersStopped
)

type serviceRuntime struct {
	instantiate  func(context.Context) (script.Instance, error)
	selectorHost script.HostInstantiator
	options      Options
	owner        string
	translations bool
	namespace    *localeNamespace
	catalog      *localeCatalog
	lifetime     context.Context
	cancel       context.CancelFunc
	kinds        map[string]struct{}
	releases     []func()

	mu            sync.Mutex
	diskChecks    sync.Map
	phase         providerPhase
	current       atomic.Pointer[providerGeneration]
	ready         atomic.Bool
	selectorMu    sync.Mutex
	selectors     script.Instance
	selectorSpec  []selectorDefinition
	bootManifest  json.RawMessage
	routeManifest json.RawMessage
	subscriptions []string
	startupWrites map[startupWrite][]startupReceipt
}

// Boot boots a standalone plugin and constructs its routes.
func (p *Prepared) Boot(ctx context.Context) error {
	if err := p.BootProviders(ctx); err != nil {
		return err
	}
	return p.PrepareRoutes(ctx)
}

// BootProviders registers and boots a plugin's providers in its script instance.
func (p *Prepared) BootProviders(ctx context.Context) error {
	s := p.services
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != providersNew {
		return fmt.Errorf("cannot boot TS service providers for %s after boot or shutdown", p.owner)
	}
	g, err := s.newGeneration(script.Maintenance(ctx))
	if err != nil {
		return fmt.Errorf("instantiate TS service providers for %s: %w", p.owner, err)
	}
	s.current.Store(g)
	booted, err := g.lifecycle(script.Maintenance(ctx), "boot")
	if err == nil {
		s.bootManifest = booted
		err = s.registerDeclarations(ctx, booted)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("boot TS service providers for %s: %w", p.owner, err), s.shutdown(context.WithoutCancel(ctx), p.owner))
	}
	s.phase = providersBooted
	return nil
}

func (s *serviceRuntime) registerDeclarations(ctx context.Context, data json.RawMessage) error {
	var declarations struct {
		Functions      []functions.View
		DemoDataset    *datasetSpec
		AgentSubjects  []agentSubject
		KnowledgeUsage json.RawMessage
		KnowledgePrompt bool
		InitialMember   bool
		Channels       []notification.ChannelDefinition
		SignIn         authsettings.SignInView
		Authenticators []string
		Samples        []struct{ Name, PackageName string }
	}
	if err := json.Unmarshal(data, &declarations); err != nil {
		return err
	}
	if s.owner == AuthorizationPlugin && !s.options.InspectSubscriptions {
		binding := s.options.Authorization
		if !declarations.InitialMember || binding == nil || binding.Service == nil {
			return errors.New("missing authorization initializer")
		}
		if err := binding.Service.BindProvider(s.options.Realtime, s.initialMember); err != nil {
			return err
		}
	}
	if b := s.options.Knowledge; b != nil && !s.options.InspectSubscriptions {
		if err := b.RegisterUsage(declarations.KnowledgeUsage); err != nil {
			return err
		}
		if err := b.BindPrompt(declarations.KnowledgePrompt, s.knowledgePrompt); err != nil {
			return err
		}
	}
	if err := s.registerDataset(ctx, declarations.DemoDataset); err != nil {
		return err
	}
	if s.owner == verification.PackageName && !s.options.InspectSubscriptions {
		if s.options.Verification == nil || s.options.VerificationCatalog == nil || s.options.Notifications == nil {
			return errors.New("verification services unavailable")
		}
		release, err := s.options.Notifications.RegisterSMSDirectory(s.smsRecipients)
		if err != nil {
			return err
		}
		s.releases = append(s.releases, release)
	}
	if s.owner == BrokerPlugin && !s.options.InspectSubscriptions {
		if s.options.Broker == nil || s.options.Broker.Service == nil || s.options.Query == nil {
			return errors.New("message broker requires the application transport and database")
		}
		if err := s.options.Broker.Service.BindStore(pluginStore{s}); err != nil {
			return err
		}
	}
	if len(declarations.Channels) != 0 && s.owner != notification.ProvidersPlugin && s.owner != notification.InboxPlugin && s.owner != webpush.PackageName {
		return fmt.Errorf("%s may not register built-in notification channels", s.owner)
	}
	if s.owner == webpush.PackageName {
		if len(declarations.Channels) != 1 || declarations.Channels[0].Type != webpush.Type || declarations.Channels[0].Contributor != s.owner {
			return errors.New("invalid Web Push channel registration")
		}
		if !s.options.InspectSubscriptions {
			b := s.options.WebPush
			if b == nil || b.Service == nil || b.Counter == nil || b.Notices == nil || s.options.Query == nil {
				return errors.New("Web Push requires credential, cache, notification and database services")
			}
			if err := b.Notices.RegisterWebPush(pushTransport{b.Service, s}); err != nil {
				return err
			}
		}
	}
	if s.owner == notification.InboxPlugin {
		if len(declarations.Channels) != 1 || declarations.Channels[0].Type != "in-app" || declarations.Channels[0].Contributor != s.owner || declarations.Channels[0].Label.Namespace != s.owner {
			return errors.New("invalid in-app channel registration")
		}
		if !s.options.InspectSubscriptions {
			if s.options.Notifications == nil || s.options.Query == nil {
				return errors.New("in-app notifications require the notification service and database")
			}
			if err := s.options.Notifications.RegisterInbox(inboxTransport{s, declarations.Channels[0]}); err != nil {
				return err
			}
		}
	} else if s.owner == notification.ProvidersPlugin && !s.options.InspectSubscriptions {
		if s.options.Notifications == nil {
			return errors.New("notification provider registry unavailable")
		}
		if err := s.options.Notifications.RegisterProviderChannels(declarations.Channels, s); err != nil {
			return err
		}
	}
	if err := s.registerSubjects(declarations.AgentSubjects); err != nil {
		return err
	}
	if s.options.SignInRegistry != nil {
		if err := s.options.SignInRegistry.Register(s.owner, declarations.SignIn, s.signInMethods); err != nil {
			return err
		}
		if err := s.options.SignInRegistry.RegisterTypes(s.owner, declarations.Authenticators, s.authenticator); err != nil {
			return err
		}
	}
	if len(declarations.Functions) != 0 {
		if err := s.options.ApprovalFunctions.Register(declarations.Functions, s.invokeApproval); err != nil {
			return err
		}
	}
	if s.options.SampleData == nil {
		return nil
	}
	for _, registration := range declarations.Samples {
		input, err := json.Marshal(struct {
			Sample string `json:"sample"`
		}{registration.Name})
		if err != nil {
			return err
		}
		if err := s.options.SampleData.Register(sampledata.Registration{
			Name: registration.Name, PackageName: registration.PackageName,
			Run: func(ctx context.Context) error {
				if !s.ready.Load() {
					return errors.New("plugin services are not ready")
				}
				instance, err := s.acquire(ctx)
				if err != nil {
					return err
				}
				ctx, cancel := instance.requestContext(ctx)
				defer cancel()
				_, err = invokeService(script.Maintenance(ctx), instance, input)
				return err
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

// PrepareRoutes constructs routes after the application's providers have booted.
func (p *Prepared) PrepareRoutes(ctx context.Context) error {
	s := p.services
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != providersBooted {
		return fmt.Errorf("cannot prepare TS routes for %s out of order", p.owner)
	}
	g := s.current.Load()
	value, err := g.lifecycle(script.Maintenance(ctx), "routes")
	if err == nil {
		var spec manifest
		if err = json.Unmarshal(value, &spec); err == nil {
			if spec.Owner == p.owner {
				err = p.collectRoutes(s.options, spec, nil)
				if err == nil && s.options.Authorization != nil && s.owner != users.PackageName {
					err = s.registerAuthorization(ctx, spec)
					if err == nil && s.options.Department != nil {
						err = s.registerDepartment()
					}
					if err == nil && s.options.Organization != nil {
						err = s.registerOrganization()
					}
				}
				if binding := s.options.Authorization; err == nil && binding != nil && binding.Startup != nil {
					err = binding.Startup.collect(spec.Workspace, binding)
				}
				if err == nil && len(spec.Subscriptions) > 0 && !s.options.InspectSubscriptions {
					s.subscriptions = spec.Subscriptions
					err = g.consumers.bind(s.options.Broker, s.subscriptions)
				}
				if err == nil && (len(spec.TableSources) > 0 || spec.TablePermissions) {
					err = s.registerTableSources(spec)
				}
				if err == nil && len(spec.MailProviders) > 0 {
					err = s.registerMail(spec.MailProviders)
				}
				if err == nil && s.owner == notification.PackageName && !s.options.InspectSubscriptions {
					err = s.options.Notifications.BindDelivery(s.options.Jobs, s.runNotice)
				}
				if err == nil && s.options.Notifications != nil {
					err = s.registerKinds(spec)
				}
			} else {
				err = fmt.Errorf("TS plugin owner changed to %q during startup", spec.Owner)
			}
		}
	}
	if err != nil {
		return errors.Join(fmt.Errorf("prepare TS routes for %s: %w", p.owner, err), s.shutdown(context.WithoutCancel(ctx), p.owner))
	}
	s.routeManifest = value
	s.phase = providersRoutesPrepared
	return nil
}

// Start runs the start hooks after the plugin's routes have been constructed.
func (p *Prepared) Start(ctx context.Context) error {
	return p.advance(ctx, "start", providersRoutesPrepared, providersStarted)
}

// Ready signals to providers that all application services have started.
func (p *Prepared) Ready(ctx context.Context) error {
	return p.advance(ctx, "ready", providersStarted, providersReady)
}

func (p *Prepared) advance(ctx context.Context, command string, from, to providerPhase) error {
	s := p.services
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != from {
		return fmt.Errorf("cannot %s TS service providers for %s out of order", command, p.owner)
	}
	g := s.current.Load()
	if _, err := g.lifecycle(ctx, command); err != nil {
		return errors.Join(fmt.Errorf("%s TS service providers for %s: %w", command, p.owner, err), s.shutdown(context.WithoutCancel(ctx), p.owner))
	}
	s.phase = to
	if to == providersReady {
		s.ready.Store(true)
		if b := s.options.Knowledge; b != nil && !s.options.InspectSubscriptions {
			run := func(ctx context.Context, v *knowledge.Invocation, input, out any) error {
				ctx = context.WithValue(script.Maintenance(ctx), knowledgeRequest{}, v)
				return s.invokeJSON(ctx, map[string]any{"rechunk": input}, out)
			}
			done := make(chan struct{})
			s.releases = append(s.releases, func() { <-done })
			go func() {
				defer close(done)
				b.RunIngestion(s.lifetime, run, s.options.Logger)
			}()
			if b.Settings()["indexingEnabled"] == true {
				ready := make(chan struct{})
				s.releases = append(s.releases, func() { <-ready })
				go func() {
					defer close(ready)
					b.RunRechunk(s.lifetime, run, s.options.Logger)
				}()
			}
		}
		g.consumers.start(g, s.options.Logger)
		if g.statusReady != nil {
			close(g.statusReady)
		}
	}
	return nil
}

// Shutdown runs the provider shutdown hooks and releases the script instance.
func (p *Prepared) Shutdown(ctx context.Context) error {
	s := p.services
	if s == nil {
		return nil
	}
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shutdown(ctx, p.owner)
}

func (s *serviceRuntime) shutdown(ctx context.Context, owner string) error {
	s.cancel()
	s.phase = providersStopped
	s.ready.Store(false)
	var err error
	if g := s.current.Swap(nil); g != nil {
		err = g.shutdown(ctx)
		if g.poisoned.Load() {
			err = errors.Join(err, script.ErrClosed)
		}
	}
	for _, release := range s.releases {
		release()
	}
	s.releases = nil
	s.selectorMu.Lock()
	if s.selectors != nil {
		_, stopErr := invokeService(ctx, s.selectors, json.RawMessage(`{"lifecycle":"shutdown"}`))
		err = errors.Join(err, stopErr, s.selectors.Close())
		s.selectors = nil
	}
	s.selectorMu.Unlock()
	if err != nil {
		return fmt.Errorf("shutdown TS service providers for %s: %w", owner, err)
	}
	return nil
}

type signInReadKey struct{}

func (s *serviceRuntime) authenticator(ctx context.Context, request any, result any) error {
	input, err := json.Marshal(map[string]any{"authenticator": request, "locale": locales.FromContext(ctx), "defaultLocale": locales.DefaultFromContext(ctx)})
	if err != nil {
		return err
	}
	instance, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := instance.requestContext(ctx)
	defer cancel()
	data, err := invokeService(context.WithValue(ctx, signInReadKey{}, true), instance, input)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, result)
}

func (s *serviceRuntime) signInMethods(ctx context.Context, describe bool) (authsettings.SignInView, error) {
	var result authsettings.SignInView
	instance, err := s.acquire(ctx)
	if err != nil {
		return result, err
	}
	ctx, cancel := instance.requestContext(ctx)
	defer cancel()
	input := json.RawMessage(`{"signIn":"hidden"}`)
	if describe {
		input = json.RawMessage(`{"signIn":"describe"}`)
	}
	data, err := invokeService(context.WithValue(ctx, signInReadKey{}, false), instance, input)
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(data, &result)
	return result, err
}

func (s *serviceRuntime) initialMember(ctx context.Context, id, key string) (authorization.InitialAssignment, error) {
	var assignment authorization.InitialAssignment
	err := s.isolatedRead(ctx, map[string]any{"initialMember": map[string]string{"id": id, "key": key}}, &assignment)
	return assignment, err
}

func (s *serviceRuntime) knowledgePrompt(ctx context.Context, strategy string) (string, error) {
	input := struct {
		Strategy string `json:"strategy,omitempty"`
	}{strategy}
	var prompt string
	if err := s.isolatedRead(ctx, map[string]any{"knowledgePrompt": input}, &prompt); err != nil {
		return "", err
	}
	if prompt == "" {
		return "", errors.New("empty Knowledge system prompt")
	}
	return prompt, nil
}

type isolatedReadKey struct{}

func (s *serviceRuntime) isolatedRead(ctx context.Context, input any, out any) error {
	return s.invokeJSON(context.WithValue(ctx, isolatedReadKey{}, true), input, out)
}

func (s *serviceRuntime) invokeJSON(ctx context.Context, input any, out any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	g, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := g.requestContext(ctx)
	defer cancel()
	raw, err := invokeService(ctx, g, data)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (g *providerGeneration) call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if call, _ := ctx.Value(datasetKey{}).(*datasetCall); call != nil {
		return g.datasetHost(ctx, call, method, payload)
	}
	if ids, ok := ctx.Value(phoneDirectoryKey{}).([]string); ok {
		if method != "verification.phones" || g.runtime.owner != verification.PackageName {
			return nil, errors.New("invalid phone directory operation")
		}
		return g.runtime.phoneRows(ctx, ids, payload)
	}
	if ctx.Value(isolatedReadKey{}) != nil {
		return nil, errors.New("host services unavailable during isolated lookup")
	}
	if allowLocales, restricted := ctx.Value(signInReadKey{}).(bool); restricted && !(allowLocales && method == "i18n.load") {
		return nil, errors.New("host services are unavailable while describing sign-in methods")
	}
	if authorization, ok := ctx.Value(realtimeAuthorizationKey{}).(context.Context); ok {
		if method == "realtime.cancelled" || method == "realtime.complete" {
			return g.realtime.call(ctx, method, payload)
		}
		if err := authorization.Err(); err != nil {
			return nil, err
		}
	}
	if strings.HasPrefix(method, "i18n.") {
		return g.runtime.localeCall(ctx, method, payload)
	}
	if call, ok := ctx.Value(approvalCallKey{}).(approvalCall); ok && method != "console.log" && method != "runtime.randomUUID" {
		return call.host(ctx, method, payload)
	}
	if reader, ok := ctx.Value(tableReaderKey{}).(tableviews.Reader); ok && method != "console.log" {
		return tablePermission(ctx, reader, method, payload)
	}
	if use, _ := ctx.Value(selectorUseKey{}).(*selectorUse); use != nil && use.err != nil {
		return nil, use.err
	}
	if g.runtime.owner == SchedulerPlugin && strings.HasPrefix(method, "tsquery.") {
		if !schedulerDatabaseAllowed(ctx, method, payload) {
			return nil, errors.New("scheduler database access not authorized")
		}
		return g.dispatchHost(ctx, method, payload)
	}
	if phase, _ := ctx.Value(startupPhaseKey{}).(*startupPhase); phase != nil && !((g.runtime.owner == BrokerPlugin || g.runtime.options.Appearance != nil) && phase.command == "start") && startupHasEffects(method, payload) {
		return g.startupWrite(ctx, phase, method, payload)
	}
	return g.dispatchHost(ctx, method, payload)
}

func startupHasEffects(method string, payload json.RawMessage) bool {
	switch method {
	case "apiKeys.register", "scheduler.register", "jobs.add", "jobs.schedule.remove", "queue.configure", "queue.publishMany", "broker.publish",
		"realtime.publish", "realtime.disconnectUser", "realtime.disconnectSession",
		"notification.plan", "notification.dispatch", "notification.discard", "notification.transient",
		"notification.send", "notification.retry",
		"tsquery.begin", "tsquery.transactionQuery", "tsquery.commit", "tsquery.rollback",
		"tsquery.savepoint", "tsquery.release", "tsquery.rollbackSavepoint",
		"workflow.begin", "workflow.commit", "workflow.abort", "workflow.savepoint", "workflow.release", "workflow.rollback":
		return true
	case "workflow.repository", "tsquery.repository":
		// Recovery scans use the current lease cutoff. Only standalone reads
		// can run again without replaying a transaction or its side effects.
		var query struct {
			Transaction *string
			Input       struct{ Operation string }
		}
		if json.Unmarshal(payload, &query) == nil && query.Transaction == nil {
			switch query.Input.Operation {
			case "findOne", "findMany", "count", "exists":
				return false
			}
		}
		return true
	case "tsquery.execute":
		var query struct{ Operation string }
		return json.Unmarshal(payload, &query) == nil && query.Operation != "select"
	default:
		return false
	}
}

func (g *providerGeneration) dispatchHost(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	s := g.runtime
	switch {
	case s.options.Knowledge != nil && method == "knowledge.sweep" && s.ready.Load():
		return json.RawMessage("null"), s.options.Knowledge.QueueSweep(payload)
	case s.options.Knowledge != nil && strings.HasPrefix(method, "knowledge."):
		return knowledgeCall(ctx, strings.TrimPrefix(method, "knowledge."), payload)
 case s.options.MailCore!=nil&&strings.HasPrefix(method,"mailCore."):
 return s.mailHost(ctx,method,payload)
	case s.owner == notification.PackageName && s.options.Notifications != nil && strings.HasPrefix(method, "notice."):
		return noticeHost(ctx, method, payload)
	case s.owner == users.PackageName && s.options.Users != nil && strings.HasPrefix(method, "users."):
		return usersCall(ctx, method, payload)
	case s.owner == DepartmentPlugin && s.options.Department != nil && strings.HasPrefix(method, "department."):
		return s.departmentHost(ctx, method, payload)
	case s.owner == OrganizationPlugin && s.options.Organization != nil && strings.HasPrefix(method, "organization."):
		return organizationHost(ctx, method, payload)
	case s.owner == demomode.PackageName && s.options.Demo != nil && strings.HasPrefix(method, "demo."):
		call, _ := ctx.Value(demoRequest{}).(*demomode.Invocation)
		if call == nil {
			return nil, errors.New("demo request unavailable")
		}
		return call.Call(ctx, strings.TrimPrefix(method, "demo."), payload)
	case s.owner == apikeys.PackageName && s.options.APIKeys != nil && strings.HasPrefix(method, "apiKeys."):
		return s.keyHost(ctx, method, payload)
	case s.owner == FilesPlugin && s.options.Files != nil && strings.HasPrefix(method, "file."):
		return s.fileCall(ctx, method, payload)
	case s.owner == SchedulerPlugin && strings.HasPrefix(method, "scheduler."):
		return s.schedulerCall(ctx, method, payload)
	case (s.owner == SchedulerPlugin || s.owner == DepartmentPlugin || s.owner == notification.PackageName || s.options.MailCore!=nil || s.options.Knowledge != nil) && method == "workflow.digest":
		return s.workflowCall(ctx, method, payload)
	case s.owner == explorer.PackageName && method == "explorer.read":
		return beginInspection(ctx, payload)
	case s.owner == authldap.PackageName && strings.HasPrefix(method, "ldap."):
		call, _ := ctx.Value(ldapCallKey{}).(*authldap.Invocation)
		if call == nil || call.Binding != s.options.LDAP {
			return nil, errors.New("authorized LDAP request required")
		}
		return call.Call(ctx, method, payload)
	case s.owner == webpush.PackageName && strings.HasPrefix(method, "webPush."):
		if s.options.InspectSubscriptions && method == "webPush.settings" {
			return json.RawMessage("{}"), nil
		}
		if s.options.WebPush == nil {
			return nil, errors.New("Web Push binding required")
		}
		call, _ := ctx.Value(pushCallKey{}).(*webpush.Invocation)
		return s.options.WebPush.Call(ctx, call, method, payload)
	case s.options.Verification != nil && strings.HasPrefix(method, "verification."):
		call, _ := ctx.Value(verificationKey{}).(*verification.Invocation)
		if call == nil || call.Binding != s.options.Verification {
			return nil, errors.New("verification request required")
		}
		return call.Call(ctx, s.options.VerificationCatalog, method, payload)
	case s.options.TableSettings != nil && (strings.HasPrefix(method, "tableSettings.") || method == "tsquery.repository"):
		table, _ := ctx.Value(tableSettingsKey{}).(*tableviews.SettingsRequest)
		if table == nil || table.Binding != s.options.TableSettings {
			return nil, errors.New("table settings request required")
		}
		return table.Call(ctx, method, payload)
	case strings.HasPrefix(method, "rules.") && s.options.Rules != nil:
		call, _ := ctx.Value(ruleCallKey{}).(*accessrules.Invocation)
		if call == nil || call.Binding != s.options.Rules {
			return nil, errors.New("rule request required")
		}
		return call.Call(ctx, method, payload)
	case strings.HasPrefix(method, "concurrency."):
		return g.concurrencyCall(ctx, method, payload)
	case strings.HasPrefix(method, "workflow.") && s.options.Workflow && s.options.Query != nil:
		return s.workflowCall(ctx, method, payload)
	case method == "mail.utf8" && s.options.MailProviders != nil:
		var input struct{ Text string }
		if err := json.Unmarshal(payload, &input); err != nil {
			return nil, err
		}
		return json.Marshal([]byte(input.Text))
	case method == "console.log":
		var entry struct{ Level, Message string }
		if err := json.Unmarshal(payload, &entry); err != nil {
			return nil, err
		}
		var level slog.Level
		if err := level.UnmarshalText([]byte(entry.Level)); err != nil || len(entry.Message) > 16384 {
			return nil, errors.New("invalid plugin log entry")
		}
		logger := s.options.Logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Log(ctx, level, entry.Message)
		return json.RawMessage(`null`), nil
	case strings.HasPrefix(method, "template.") && s.options.Templates != nil:
		return s.documentCall(ctx, method, payload)
	case method == "repository.execute" && s.options.Authorization != nil:
		return s.options.Authorization.execute(ctx, payload)
	case strings.HasPrefix(method, "config.") && s.options.Appearance != nil:
		return s.appearance(ctx, method, payload)
	case strings.HasPrefix(method, "authorization.") && s.options.Authorization != nil:
		return s.options.Authorization.check(ctx, method, payload)
	case strings.HasPrefix(method, "notification.") && s.options.Notifications != nil:
		return g.notificationCall(ctx, method, payload)
	case strings.HasPrefix(method, "queue.") && g.queue != nil:
		return g.queue.call(ctx, method, payload)
	case strings.HasPrefix(method, "jobs."):
		return g.jobs.Call(ctx, method, payload)
	case method == "broker.publishEncoded" && s.owner == BrokerPlugin && s.options.Broker != nil:
		return s.options.Broker.publishEncoded(ctx, payload)
	case method == "broker.publish" && s.options.Broker != nil:
		return s.options.Broker.publish(ctx, payload)
	case strings.HasPrefix(method, "tsquery.") && s.options.Authorization != nil && s.options.Authorization.Catalog != nil && !unrestricted(ctx):
		return nil, errors.New("direct database access requires an unrestricted user")
	case method != "tsquery.execute" && strings.HasPrefix(method, "tsquery.") && s.options.Query != nil:
		return s.transactionCall(ctx, method, payload)
	case method == "tsquery.execute" && s.options.Query != nil:
		value, err := s.options.Query.Execute(ctx, payload)
		if err != nil {
			return nil, err
		}
		return json.Marshal(value)
	case strings.HasPrefix(method, "realtime.") || strings.HasPrefix(method, "runtime."):
		return g.realtime.call(ctx, method, payload)
	default:
		return nil, fmt.Errorf("unsupported TS host method %q", method)
	}
}

func (g *providerGeneration) lifecycle(ctx context.Context, command string) (json.RawMessage, error) {
	s := g.runtime
	var config map[string]any
	if command == "boot" {
		config = s.options.Config
	}
	if auth := s.options.AuthProtocol; auth != nil && (command == "boot" || command == "ready") {
		var err error
		config, err = auth.ProviderState(ctx, command)
		if err != nil {
			return nil, err
		}
	}
	if command == "start" && s.owner == AuthorizationPlugin && !s.options.InspectSubscriptions {
		var err error
		config, err = s.options.Authorization.startupSnapshot(ctx)
		if err != nil {
			return nil, err
		}
	}
	input, err := json.Marshal(struct {
		Lifecycle   string           `json:"lifecycle"`
		Application applicationInput `json:"application"`
		Config      map[string]any   `json:"config,omitempty"`
	}{command, s.options.application(), config})
	if err != nil {
		return nil, err
	}
	if command != "shutdown" {
		ctx = context.WithValue(ctx, startupPhaseKey{}, &startupPhase{command: command})
	}
	result, err := invokeService(ctx, g, input)
	if err == nil && command == "start" && s.options.Knowledge != nil {
		var resumed []string
		if json.Unmarshal(result, &resumed) != nil || len(resumed) != 2 || resumed[0] != "files" || resumed[1] != "chunking" {
			return nil, errors.New("Knowledge recovery was not requested in provider order")
		}
	}
	return result, err
}

func invokeService(ctx context.Context, instance script.Instance, input json.RawMessage) (json.RawMessage, error) {
	out, err := instance.Invoke(ctx, input)
	if err != nil {
		return nil, err
	}
	return serviceResult(out)
}

func serviceResult(out json.RawMessage) (json.RawMessage, error) {
	var result struct {
		Value json.RawMessage `json:"value"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("decode TS service invocation result: %w", err)
	}
	if result.Error != "" {
		return nil, errors.New(result.Error)
	}
	if result.Value == nil {
		return nil, errors.New("TS service invocation did not complete")
	}
	return result.Value, nil
}
