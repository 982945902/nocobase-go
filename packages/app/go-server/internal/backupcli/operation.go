// Package backupcli exposes the application and standalone backup commands.
package backupcli

import (
	"context"
	"errors"

	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/config"
)

type operation struct {
	command, file          string
	config                 config.Options
	archiveOnly, filesOnly bool
	create                 backup.CreateOptions
	verify                 backup.VerifyOptions
	restore                backup.RestoreOptions
}

type schemaCapability struct {
	SchemaBackup  bool `json:"schemaBackup"`
	SchemaRestore bool `json:"schemaRestore"`
}

type capabilities struct {
	Postgres schemaCapability `json:"postgres"`
	Kingbase schemaCapability `json:"kingbase"`
}

// A tenant override is used by the standalone --tenant flag. The application
// commands obtain tenant mode from the deployment environment, including dotenv.
func (o operation) run(ctx context.Context, tenantOverride *bool) (any, error) {
	switch o.command {
	case "capabilities":
		return capabilities{Postgres: schemaCapability{true, true}}, nil
	case "inspect":
		return backup.Inspect(ctx, o.file, o.verify)
	case "verify":
		if o.archiveOnly {
			return backup.Verify(ctx, o.file, o.verify)
		}
	}

	cfg, err := config.Load(o.config)
	if err != nil {
		return nil, &backup.Error{Code: "BACKUP_FAILED", Message: "The application configuration could not be loaded."}
	}
	tenant := cfg.TenantMode
	if tenantOverride != nil {
		tenant = *tenantOverride
	}
	useFilesTarget := tenantOverride == nil && o.filesOnly
	var target backup.Target
	if useFilesTarget {
		target, err = backup.AppFilesTarget(cfg, tenant)
	} else {
		target, err = backup.AppTarget(cfg, tenant)
	}
	if err != nil {
		return nil, err
	}

	switch o.command {
	case "create":
		if o.create.Output == "" {
			return nil, &backup.Error{Code: "BACKUP_OUTPUT_EXISTS", Message: "The requested backup output already exists."}
		}
		return backup.Create(ctx, target, o.create)
	case "verify":
		if o.filesOnly {
			target.Connections = nil
		}
		o.verify.Target = &target
		return backup.Verify(ctx, o.file, o.verify)
	case "restore":
		result, err := backup.Restore(ctx, o.file, target, o.restore)
		var issue *backup.Error
		if useFilesTarget && errors.As(err, &issue) && issue.Code == "RESTORE_CONNECTION_MISSING" {
			// Full archives require database preflight even for a files-only
			// restore. This error occurs before staging or changing any data.
			target, err = backup.AppTarget(cfg, tenant)
			if err != nil {
				return nil, err
			}
			return backup.Restore(ctx, o.file, target, o.restore)
		}
		return result, err
	default:
		return nil, &backup.Error{Code: "INVALID_USAGE", Message: "Unknown backup command."}
	}
}

func backupError(err error) *backup.Error {
	var issue *backup.Error
	if errors.As(err, &issue) {
		return issue
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &backup.Error{Code: "BACKUP_ABORTED", Message: "The backup operation was interrupted."}
	}
	return &backup.Error{Code: "BACKUP_FAILED", Message: "The backup operation could not be completed."}
}
