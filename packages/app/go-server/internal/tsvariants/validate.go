package tsvariants

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/script"
)

//go:embed adapter.js
var Adapter string

type Issue struct {
	Level, Path, Message, Fix string
	Isolated                  bool `json:"-"`
}

var relativePath = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

func Validate(ctx context.Context, cfg config.Config, snapshot config.StoreSnapshot, changes map[string]config.StoreChange) []Issue {
	if !cfg.HasPluginVariants() {
		return nil
	}
	if len(changes) > 0 {
		entries := make(map[string]config.StoreEntry, len(snapshot.Entries)+len(changes))
		maps.Copy(entries, snapshot.Entries)
		snapshot.Entries = entries
		for path, change := range changes {
			if change.Value == nil && change.SealedValue == "" {
				delete(snapshot.Entries, path)
			} else {
				snapshot.Entries[path] = config.StoreEntry{Value: change.Value, Sealed: change.SealedValue != ""}
			}
		}
	}
	var issues []Issue
	programs := map[string]script.Program{}
	for v, input := range cfg.VariantInputs(snapshot) {
		path := v.Path() + "." + input.Name
		program := programs[v.Owner]
		if program == nil {
			file := filepath.Join(cfg.Paths.Code, "runtime", "plugins", v.Owner, v.Bundle)
			data, err := os.ReadFile(file)
			if err == nil {
				program, err = (moe.Compiler{}).CompileHTTP(file, string(data), "validateConfig")
			}
			if err != nil {
				return append(issues, Issue{Level: "error", Path: path, Message: "could not load the configuration validator."})
			}
			programs[v.Owner] = program
		}
		data, err := json.Marshal(input)
		if err == nil {
			data, err = program.Call(ctx, data)
		}
		var out struct {
			Done   bool
			Issues []Issue
		}
		if err != nil || json.Unmarshal(data, &out) != nil || !out.Done {
			issues = append(issues, Issue{Level: "error", Path: path, Message: "configuration validation did not complete."})
			continue
		}
		for _, issue := range out.Issues {
			if issue.Level != "error" && issue.Level != "warning" || issue.Message == "" || issue.Path != "" && !relativePath.MatchString(issue.Path) {
				issues = append(issues, Issue{Level: "error", Path: path, Message: "invalid configuration validator response."})
				break
			}
			if issue.Path != "" {
				issue.Path = path + "." + issue.Path
			} else {
				issue.Path = path
			}
			issue.Isolated = v.Isolated
			issues = append(issues, issue)
		}
	}
	return issues
}

func CheckStartup(ctx context.Context, cfg config.Config, db *sql.DB) error {
	if !cfg.HasPluginVariants() {
		return nil
	}
	var snapshot config.StoreSnapshot
	if cfg.StoreEnabled() {
		var err error
		snapshot, err = config.LoadStoreAll(ctx, db)
		if err != nil {
			return err
		}
	}
	for _, issue := range Validate(ctx, cfg, snapshot, nil) {
		if issue.Level == "error" && !issue.Isolated {
			return fmt.Errorf("invalid configuration: %s %s", issue.Path, issue.Message)
		}
	}
	return nil
}
