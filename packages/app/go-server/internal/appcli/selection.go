package appcli

import (
	"fmt"
	"regexp"
	"slices"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/serverplugins"
)

var connectionNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func (o options) selectTasks(cfg config.Config, deployment bool) (names []string, err error) {
	primary := cfg.Database.Name
	switch {
	case o.all:
		names = append(names, primary)
		for name := range cfg.Database.Connections {
			if name != primary {
				names = append(names, name)
			}
		}
		slices.Sort(names[1:])
	case o.connection != "":
		names = []string{o.connection}
	default:
		names = []string{primary}
	}
	for _, name := range names {
		definition, ok := cfg.Database.Connections[name]
		if !ok {
			return nil, fmt.Errorf("unknown database connection %q", name)
		}
		if !connectionNamePattern.MatchString(name) {
			return nil, fmt.Errorf("database connection %q must use letters, digits, underscores or hyphens", name)
		}
		switch definition["schemaManagement"] {
		case "external":
			if !o.all {
				return nil, fmt.Errorf("database connection %q is external; migrations and seeds are not supported", name)
			}
			continue
		case nil, "managed":
		default:
			return nil, fmt.Errorf("database connection %q has unsupported schema management", name)
		}
		if !database.IsPostgresDefinition(definition) || name != primary && !deployment {
			return nil, fmt.Errorf("database connection %q is unsupported; a managed PostgreSQL connection is required, and named secondary connections require a built deployment", name)
		}
		if name != primary {
			if _, single := database.ConfiguredSchema(definition); !single {
				return nil, fmt.Errorf("secondary database connection %q requires one PostgreSQL schema with no search-path fallback", name)
			}
			kinds := o.kinds()
			if o.command == "redo" {
				kinds = []string{"migrations", "seeds"}
			}
			for _, kind := range kinds {
				if err := serverplugins.ValidateNamedSource(cfg, name, kind); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := database.ValidatePostgresOwnership(cfg.Database.Connections, names, true); err != nil {
		return nil, err
	}
	return names, nil
}

func planTasks(cfg config.Config, names, kinds []string) []taskResult {
	results := make([]taskResult, 0, len(names)*len(kinds))
	for _, name := range names {
		for _, kind := range kinds {
			task := taskResult{Connection: name, Kind: kind, Status: "not-run"}
			if cfg.Database.Connections[name]["schemaManagement"] == "external" {
				task.skip("external")
			}
			results = append(results, task)
		}
	}
	return results
}

func requiresOwnedSchema(command string) bool {
	switch command {
	case "reset", "rollback", "redo", "repair", "unlock":
		return true
	default:
		return false
	}
}
