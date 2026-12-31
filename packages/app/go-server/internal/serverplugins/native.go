package serverplugins

import (
	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/knowledge"
	"nocobase.local/server/internal/mail"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/organization"
	"nocobase.local/server/internal/tableviews"
	"nocobase.local/server/internal/verification"
)

func NativeMigrations(cfg config.Config) []migration.Migration {
	var tasks []migration.Migration
	for _, plugin := range []struct {
		name string
		load func() []migration.Migration
	}{
		{"approvals", approvals.Migrations},
		{"mail", mail.Migrations},
		{"knowledge", knowledge.Migrations},
		{"demo-mode", demomode.Migrations},
		{"organization", organization.Migrations},
		{"table-views", tableviews.Migrations},
		{"verification", verification.Migrations},
	} {
		if cfg.HasPlugin(plugin.name) {
			tasks = append(tasks, plugin.load()...)
		}
	}
	return tasks
}
