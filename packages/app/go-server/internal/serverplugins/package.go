package serverplugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/mailtransport"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/queue"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/tableviews"
	"nocobase.local/server/internal/tsdatabase"
	"nocobase.local/server/internal/tsrepository"
	"nocobase.local/server/internal/tsroutes"
)

const printExample = "@nocobase/app-plugin-template-print-example"
const salesExample = "@nocobase/app-plugin-authorization-example"

func source(root, name, surface string) (string, string, error) {
	for _, dir := range []string{"packages/templates/app-template-default/node_modules", "node_modules"} {
		pkg, err := filepath.EvalSymlinks(filepath.Join(root, dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		data, err := os.ReadFile(filepath.Join(pkg, "package.json"))
		if err != nil {
			return "", "", err
		}
		var manifest struct {
			Name    string
			Exports map[string]any
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			return "", "", err
		}
		value := manifest.Exports["./"+surface]
		if conditions, ok := value.(map[string]any); ok {
			value = conditions["import"]
			if value == nil {
				value = conditions["default"]
			}
		}
		rel, _ := value.(string)
		if manifest.Name != name || !strings.HasPrefix(rel, "./") || !filepath.IsLocal(rel) {
			return "", "", fmt.Errorf("invalid %s export for %s", surface, name)
		}
		return pkg, filepath.Join(pkg, rel), nil
	}
	return "", "", fmt.Errorf("registered %s plugin %s is not installed", surface, name)
}

func Package(ctx context.Context, workspace, dir string) (result error) {
	if err := packageCommands(ctx, workspace, dir); err != nil {
		return err
	}
	names, err := extensions(dir)
	if err != nil || len(names) == 0 {
		return err
	}
	plugins, err := registrations(dir)
	if err != nil {
		return err
	}
	var sources *tableviews.Registry
	var acl *authorization.Service
	var approvals *functions.Registry
	var departmentEntry string
	for _, plugin := range plugins {
		if !plugin.Server {
			continue
		}
		switch plugin.PackageName {
		case tsroutes.DepartmentPlugin:
			_, departmentEntry, err = source(workspace, plugin.PackageName, "server")
			if err != nil {
				return err
			}
		case tableviews.PackageName:
			sources, acl = &tableviews.Registry{}, authorization.New(nil)
		case "@nocobase/app-plugin-approvals":
			approvals = &functions.Registry{}
		}
	}
	q, err := queue.NewService(nil, queue.Defaults{AppName: "package", StoragePath: filepath.Join(dir, "queue")})
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, q.Shutdown(context.WithoutCancel(ctx))) }()
	sockets, err := realtime.NewService(realtime.Options{Namespace: "package"})
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, sockets.Close()) }()
	for _, name := range names {
		pkg, entry, err := source(workspace, name, "server")
		if err != nil {
			return err
		}
		dest := filepath.Join(dir, "runtime", "plugins", name)
		if err := os.MkdirAll(dest, 0755); err != nil {
			return err
		}
		if name == printExample {
			asset, err := os.ReadFile(filepath.Join(pkg, "templates", "invoice.docx"))
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dest, "invoice.docx"), asset, 0644); err != nil {
				return err
			}
		}
		bundle := filepath.Join(dest, "routes.js")
		var routeErr error
		if name == "@nocobase/app-plugin-users" && departmentEntry != "" {
			routeErr = tsroutes.PackageUsersWithDepartments(entry, bundle, departmentEntry)
		} else if name == tsroutes.AuthenticationPlugin {
			_, authzEntry, err := source(workspace, tsroutes.AuthorizationPlugin, "server")
			if err != nil {
				return err
			}
			routeErr = tsroutes.PackageAuthentication(entry, bundle, authzEntry)
		} else {
			routeErr = tsroutes.Package(entry, bundle)
		}
		if routeErr == nil {
			options := tsroutes.Options{Entry: bundle, Compiler: moe.Compiler{}, Queue: q, Realtime: sockets, Authenticate: func(*http.Request) error { return errors.New("requests cannot execute during packaging") }}
			options.ApprovalFunctions = approvals
			options.TableViewSources, options.TableViewACL = sources, acl
			if name == "@nocobase/app-plugin-mail" {
				options.Config = map[string]any{"mail": map[string]any{}}
			}
			if name == "@nocobase/app-plugin-mail-example" {
				options.MailProviders = &mailtransport.Registry{}
			}
			options.InspectSubscriptions = true
			if name == tsroutes.ConcurrencyPlugin {
				options.AppName = "package"
			}
			prepared, err := tsroutes.Prepare(ctx, options)
			if err == nil {
				if prepared.Owner() != name {
					return fmt.Errorf("plugin %s declared owner %s", name, prepared.Owner())
				}
				if tasks := prepared.DatabaseTasks(); !stockDatabaseTasks(name) && len(tasks) > 0 {
					if err := tsdatabase.Package(ctx, pkg, filepath.Join(dest, "database.js"), tasks...); err != nil {
						return err
					}
				}
				if err := prepared.Boot(ctx); err != nil {
					return err
				}
				if err := errors.Join(mergeDocument(dir, prepared.OpenAPI()), prepared.Shutdown(ctx)); err != nil {
					return err
				}
				continue
			}
			routeErr = err
			if err := os.Remove(bundle); err != nil {
				return err
			}
		}
		if name == tsroutes.ApprovalsPlugin || name == tsroutes.AuthenticationPlugin || name == tsroutes.AuthorizationPlugin || name == "@nocobase/app-plugin-knowledge" || name == "@nocobase/app-plugin-mail" || name == "@nocobase/app-plugin-notification" || name == "@nocobase/app-plugin-users" || name == tsroutes.DepartmentPlugin || name == tsroutes.OrganizationPlugin || name == tsroutes.FileExamplePlugin || name == "@nocobase/app-plugin-demo-mode" {
			return fmt.Errorf("package %s: %w", name, routeErr)
		}
		owner, database, err := tsrepository.PackagePlugin(entry, filepath.Join(dest, "repository.js"))
		if err != nil {
			return fmt.Errorf("package %s: %w", name, errors.Join(routeErr, err))
		}
		if owner != name {
			return fmt.Errorf("plugin %s declared another owner %s", name, owner)
		}
		if database {
			if err := tsdatabase.Package(ctx, pkg, filepath.Join(dest, "database.js")); err != nil {
				return err
			}
		}
	}
	return nil
}
