package tscli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"nocobase.local/server/internal/config"
)

// ServiceFactory creates a service for one application scope. Factories and
// methods must honor cancellation. Returned values must be safe for the CLI.
type ServiceFactory func(context.Context) (Service, error)

// Service exposes only the methods and results explicitly granted by the host.
// Close must release the service even if command execution was interrupted.
type Service struct {
	Methods map[string]func(context.Context, json.RawMessage) (any, error)
	Close   func(context.Context) error
}

// ApplicationStarter starts the deployment application and returns its shutdown function.
// The starter owns rollback if startup fails.
type ApplicationStarter func(context.Context, config.Config) (func() error, error)

type commandHost struct {
	root       string
	services   map[string]ServiceFactory
	startApp   ApplicationStarter
	active     bool
	nextID     int
	scopes     map[int]*commandScope
	operations []func(context.Context) error
}

type commandScope struct {
	created        bool
	registered     bool
	shutdown       bool
	startRequested bool
	startApp       func(context.Context) (func() error, error)
	closeApp       func() error
	services       map[string]Service
	order          []string
}

func newCommandHost(root string, services map[string]ServiceFactory) (*commandHost, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &commandHost{root: root, services: maps.Clone(services)}, nil
}

func (h *commandHost) rootDir() string {
	if h == nil {
		return ""
	}
	return h.root
}

func (h *commandHost) call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if !h.active {
		return nil, errors.New("application capabilities are unavailable during CLI module loading")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var request struct {
		Scope   int             `json:"scope"`
		Service string          `json:"service"`
		Method  string          `json:"method"`
		Args    json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, errors.New("invalid application capability request")
	}
	if method == "cli.runtime.load" {
		return h.load(ctx)
	}
	scope := h.scopes[request.Scope]
	if scope == nil {
		return nil, errors.New("CLI application scope is closed")
	}
	switch method {
	case "cli.app.create":
		if scope.created {
			return nil, errors.New("CLI application is already created")
		}
		scope.created = true
	case "cli.app.registerProviders":
		if !scope.created || scope.shutdown {
			return nil, errors.New("CLI application is unavailable")
		}
		scope.registered = true
	case "cli.app.start":
		if scope.startApp == nil {
			return nil, errors.New("CLI application startup is not granted to this command")
		}
		if !scope.created || scope.shutdown || scope.startRequested {
			return nil, errors.New("CLI application is unavailable")
		}
		scope.startRequested = true
		return h.schedule(scope.start), nil
	case "cli.app.shutdown", "cli.runtime.destroy":
		closeScope := func(ctx context.Context) error {
			if method == "cli.runtime.destroy" {
				delete(h.scopes, request.Scope)
			}
			return scope.close(ctx)
		}
		if scope.startRequested && !scope.shutdown {
			return h.schedule(closeScope), nil
		}
		return json.RawMessage("null"), closeScope(ctx)
	case "cli.service.resolve", "cli.service.call":
		if !scope.registered || scope.shutdown {
			return nil, errors.New("CLI application services are unavailable")
		}
		if method == "cli.service.resolve" {
			return h.resolve(ctx, scope, request.Service)
		}
		call := scope.services[request.Service].Methods[request.Method]
		if call == nil {
			return nil, errors.New("CLI application service method is not granted")
		}
		value, err := call(ctx, request.Args)
		if err != nil {
			return nil, errors.New("CLI application service call failed")
		}
		return json.Marshal(value)
	default:
		return nil, errors.New("unknown CLI application capability")
	}
	return json.RawMessage("null"), nil
}

func (h *commandHost) load(ctx context.Context) (json.RawMessage, error) {
	cfg, err := config.Load(config.Options{Root: h.root})
	if err != nil {
		return nil, errors.New("could not load the deployment configuration for the CLI application")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	paths := cfg.Paths
	values := cfg.ScriptSettings()
	env := map[string]string{"APP_STORAGE_DIR": paths.Storage, "APP_BASE_PATH": cfg.App.PublicBasePath}
	if cfg.ConfigFile != "" {
		env["APP_CONFIG_FILE"] = cfg.ConfigFile
	}
	services := make([]string, 0, len(h.services))
	for name, factory := range h.services {
		if factory != nil {
			services = append(services, name)
		}
	}
	slices.Sort(services)
	h.nextID++
	data, err := json.Marshal(map[string]any{
		"scope": h.nextID, "appName": cfg.App.Name, "publicBasePath": cfg.App.PublicBasePath,
		"internalBasePath":  cfg.App.InternalBasePath,
		"configurationFile": cfg.ConfigFile, "config": values, "env": env, "services": services,
		"paths": map[string]string{
			"rootDir": paths.Code, "deploymentRootDir": paths.Root, "serverDir": paths.Server,
			"databaseDir": paths.Database, "clientDir": paths.Client, "configDir": paths.Config, "storageDir": paths.Storage,
		},
	})
	if err != nil {
		return nil, err
	}
	if h.scopes == nil {
		h.scopes = make(map[int]*commandScope)
	}
	scope := &commandScope{}
	if h.startApp != nil {
		scope.startApp = func(ctx context.Context) (func() error, error) {
			return h.startApp(ctx, cfg)
		}
	}
	h.scopes[h.nextID] = scope
	return data, nil
}

func (h *commandHost) schedule(operation func(context.Context) error) json.RawMessage {
	h.operations = append(h.operations, operation)
	return json.RawMessage("true")
}

func (s *commandScope) start(ctx context.Context) error {
	closeApp, err := s.startApp(ctx)
	if err != nil {
		return errors.New("could not start the deployment application")
	}
	s.closeApp = closeApp
	s.registered = true
	return nil
}

func (h *commandHost) resolve(ctx context.Context, scope *commandScope, name string) (json.RawMessage, error) {
	factory := h.services[name]
	if factory == nil {
		return nil, fmt.Errorf("service %q is not granted to this CLI command", name)
	}
	service, exists := scope.services[name]
	if !exists {
		var err error
		service, err = factory(ctx)
		if err != nil {
			// A factory may have opened resources before reporting failure.
			return nil, errors.Join(errors.New("could not create CLI application service"), closeService(ctx, service))
		}
		if scope.services == nil {
			scope.services = make(map[string]Service)
		}
		scope.services[name] = service
		scope.order = append(scope.order, name)
	}
	methods := slices.Sorted(maps.Keys(service.Methods))
	return json.Marshal(methods)
}

func closeService(ctx context.Context, service Service) error {
	if service.Close == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if service.Close(cleanupCtx) != nil {
		return errors.New("could not close CLI application service")
	}
	return nil
}

func (s *commandScope) close(ctx context.Context) error {
	if s.shutdown {
		return nil
	}
	s.shutdown = true
	var err error
	for _, name := range slices.Backward(s.order) {
		err = errors.Join(err, closeService(ctx, s.services[name]))
	}
	clear(s.services)
	if s.closeApp != nil && s.closeApp() != nil {
		err = errors.Join(err, errors.New("could not close the deployment application"))
	}
	return err
}

func (h *commandHost) close(ctx context.Context) error {
	var err error
	for _, id := range slices.Sorted(maps.Keys(h.scopes)) {
		err = errors.Join(err, h.scopes[id].close(ctx))
		delete(h.scopes, id)
	}
	return err
}
