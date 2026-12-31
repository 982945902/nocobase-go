package serverplugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"nocobase.local/server/internal/accessrules"
	"nocobase.local/server/internal/appearance"
	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/tableviews"
	"nocobase.local/server/internal/tsroutes"
	"nocobase.local/server/internal/verification"
	"nocobase.local/server/internal/webpush"
)

var packageName = regexp.MustCompile(`^@[a-z0-9][a-z0-9-]*/app-(plugin|portal)-[a-z0-9][a-z0-9-]*$`)

const inboxPlugin = "@nocobase/app-plugin-notification-in-app"
const templatePrintPlugin = "@nocobase/app-plugin-template-print"

func stockDatabaseTasks(name string) bool {
	return name == tsroutes.ApprovalsPlugin || name == tsroutes.AuthenticationPlugin || name == tsroutes.AuthorizationPlugin || name == "@nocobase/app-plugin-knowledge" || name == "@nocobase/app-plugin-mail" || name == "@nocobase/app-plugin-notification" || name == "@nocobase/app-plugin-users" || name == tsroutes.DepartmentPlugin || name == tsroutes.OrganizationPlugin || name == "@nocobase/app-plugin-demo-mode" || name == "@nocobase/app-plugin-api-keys" || name == tsroutes.SchedulerPlugin || name == appearance.PackageName || name == foundation.PackageName || name == inboxPlugin || name == webpush.PackageName || name == tableviews.PackageName || name == verification.PackageName || name == "@nocobase/app-plugin-message-broker" || accessrules.Resource(name) != ""
}

func native(name string) bool {
	short, stock := strings.CutPrefix(name, "@nocobase/app-plugin-")
	if !stock {
		return false
	}
	switch short {
	case "agents":
		return true
	}
	return false
}

type registration struct {
	PackageName string
	Server, CLI bool
}

func registrations(dir string) ([]registration, error) {
	raw, err := os.ReadFile(filepath.Join(dir, foundation.CatalogFilename))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var source struct{ Plugins []registration }
	if err = json.Unmarshal(raw, &source); err != nil {
		return nil, err
	}
	for _, plugin := range source.Plugins {
		if (plugin.Server || plugin.CLI) && !packageName.MatchString(plugin.PackageName) {
			return nil, fmt.Errorf("invalid plugin %q", plugin.PackageName)
		}
	}
	return source.Plugins, nil
}

func extensions(dir string) ([]string, error) {
	plugins, err := registrations(dir)
	if err != nil {
		return nil, err
	}
	var result []string
	for _, plugin := range plugins {
		if plugin.Server && !native(plugin.PackageName) {
			result = append(result, plugin.PackageName)
		}
	}
	return result, nil
}
