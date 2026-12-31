package knowledge

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/scheduler"
)

func (s *service) registerWorker() error {
	if s.h.Scheduler == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.registerIndexJobs(ctx); err != nil {
		return err
	}
	if s.h.Drive != nil {
		if err := s.h.Scheduler.RegisterJob(ctx, scheduler.Job{
			Scope: knowledgeJobScope, Name: "resume-ingestion", Every: time.Minute, Internal: true,
			Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
				count, err := s.resumeIngestion(ctx, 50)
				return record{"processed": count}, err
			},
		}); err != nil {
			return err
		}
	}
	if s.ingest != nil {
		return nil
	}
	cleanupSetting := s.h.Config.Setting("knowledge.cleanup").Value
	if cleanupSetting == false {
		return nil
	}
	tuning, _ := cleanupSetting.(map[string]any)
	interval := integer(tuning["intervalMinutes"])
	if interval == 0 {
		interval = 60
	}
	grace := 24
	if value, ok := tuning["graceHours"]; ok {
		grace = integer(value)
	}
	return s.h.Scheduler.RegisterJob(ctx, scheduler.Job{
		Scope: knowledgeJobScope, Name: "cleanup-uploads", Every: time.Duration(max(1, interval)) * time.Minute, Internal: true,
		Execute: func(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
			return s.cleanupUploads(ctx, time.Duration(max(0, grace))*time.Hour)
		},
	})
}

func (s *service) cleanupUploads(ctx context.Context, grace time.Duration) (record, error) {
	result, err := s.h.DB.ExecContext(ctx, `DELETE FROM "kb_upload_tickets" WHERE "expires_at"<=?`, database.UTCDateTime(now()))
	if err != nil {
		return nil, err
	}
	tickets, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	report := record{"tickets": tickets, "files": 0}
	if s.h.Drive == nil {
		return report, nil
	}
	removed, err := s.removeUnusedFiles(ctx, `f."created_at"<?`, database.UTCDateTime(iso(time.Now().Add(-grace))))
	if err != nil {
		return nil, err
	}
	report["files"] = removed
	return report, nil
}

func (s *service) discardProposalFile(ctx context.Context, id string) {
	if s.h.Drive == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	_, _ = s.removeUnusedFiles(ctx, `f."id"=?`, id)
}

func (s *service) removeUnusedFiles(ctx context.Context, condition string, value any) (int, error) {
	r := &request{ctx: ctx, db: s.h.DB, s: s}
	removed := 0
	err := r.transact(func() error {
		fileID := `f."id"`
		if database.IsPostgres(s.h.DB) {
			fileID = `CAST(f."id" AS text)`
		}
		rows, err := read(r.ctx, r.db, "kb_files", ` f WHERE `+condition+` AND NOT EXISTS (SELECT 1 FROM "kb_doc_versions" v WHERE v."file_id"=`+fileID+`) AND NOT EXISTS (SELECT 1 FROM "kb_proposals" p WHERE p."file_id"=`+fileID+` AND p."status" IN ('pending','accepted')) ORDER BY f."created_at",f."id"`+limitRows(r.db, "200"), value)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := r.removeStored(r.ctx, row); err != nil {
				if errors.Is(err, drive.ErrDiskNotFound) || errors.Is(err, drive.ErrDiskUnavailable) {
					continue
				}
				return err
			}
			if _, err := r.db.ExecContext(r.ctx, `UPDATE "kb_proposals" SET "file_id"=NULL WHERE "file_id"=? AND "status" IN ('rejected','withdrawn')`, row["id"]); err != nil {
				return err
			}
			if _, err := r.db.ExecContext(r.ctx, `DELETE FROM "kb_files" WHERE "id"=?`, row["id"]); err != nil {
				return err
			}
			removed++
		}
		return nil
	})
	return removed, err
}

func indexFailure(err error) (reason string, retryable bool) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "INDEXING_TIMEOUT", true
	}
	var endUser *apierror.Error
	if errors.As(err, &endUser) {
		return endUser.Payload("").Reason, false
	}
	var model *models.ModelError
	var pg *pgconn.PgError
	var sqliteError *sqlite.Error
	var code string
	switch {
	case errors.As(err, &model):
		code = model.Code
	case errors.As(err, &pg):
		code = pg.Code
	case errors.As(err, &sqliteError):
		code = strconv.Itoa(sqliteError.Code() & 255)
	}
	switch code {
	case "auth":
		return "INDEXING_MODEL_AUTH_FAILED", false
	case "quota":
		return "INDEXING_MODEL_QUOTA_EXCEEDED", false
	case "rateLimit":
		return "INDEXING_MODEL_RATE_LIMITED", true
	case "network":
		return "INDEXING_MODEL_UNAVAILABLE", true
	case "config":
		return "INDEXING_MODEL_CONFIG_INVALID", false
	case "contextOverflow":
		return "INDEXING_MODEL_INPUT_TOO_LONG", false
	case "filtered":
		return "INDEXING_MODEL_INPUT_REJECTED", false
	case "badResponse":
		return "INDEXING_MODEL_RESPONSE_INVALID", false
	case "28P01", "28000":
		return "INDEXING_STORAGE_AUTH_FAILED", false
	case "42501", "25006":
		return "INDEXING_STORAGE_PERMISSION_DENIED", false
	case "3D000", "3F000", "42P01":
		return "INDEXING_STORAGE_SCHEMA_UNAVAILABLE", false
	case "5", "6", "40001", "40P01":
		return "INDEXING_STORAGE_BUSY", true
	case "57P01", "08006":
		return "INDEXING_STORAGE_UNAVAILABLE", true
	default:
		return "INDEXING_UNAVAILABLE", false
	}
}
