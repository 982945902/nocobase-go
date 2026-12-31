package collectioncli

import (
	"context"
	"database/sql"
	"path/filepath"

	"nocobase.local/server/internal/config"
)

type RefreshResult struct {
	Connection string    `json:"connection"`
	Status     string    `json:"status"`
	Written    *[]string `json:"written,omitempty"`
	Deleted    *[]string `json:"deleted,omitempty"`
	Error      string    `json:"error,omitempty"`
}

func Refresh(ctx context.Context, cfg config.Config, db *sql.DB, name string) RefreshResult {
	item := entry{Connection: name, Directory: filepath.Join(cfg.Paths.Database, name, "collections")}
	if err := (options{command: "generate"}).runDatabase(ctx, cfg, db, cfg.Database.Dialect, &item); err != nil {
		return RefreshResult{Connection: name, Status: "failed", Error: err.Error()}
	}
	return RefreshResult{Connection: name, Status: "completed", Written: item.Written, Deleted: item.Deleted}
}
