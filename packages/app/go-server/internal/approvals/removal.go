package approvals

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"nocobase.local/server/internal/authorization"
)

type Removal struct {
	tx      *sql.Tx
	owner   *service
	target  version
	allowed bool
}

func (w *Removal) Close() {
	if w.tx != nil {
		w.tx.Rollback()
		w.tx = nil
	}
}

func (d *Directory) PrepareRemoval(ctx context.Context, key, rawNo string, p *authorization.Permissions, w *Removal) (object, error) {
	if d.service == nil || !keyPattern.MatchString(key) || !p.Can(ctx, authorization.ActionAccess(flowsResource, "view")) || !p.Can(ctx, authorization.ActionAccess(flowsResource, "delete")) {
		return nil, denied()
	}
	tx, err := d.service.host.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	w.tx, w.owner = tx, d.service
	var current sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT current_version_id FROM approval_flows WHERE key=? FOR UPDATE", key).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return object{"key": key}, nil
	}
	if err != nil {
		return nil, err
	}
	w.target.Key = key
	out := object{"key": key, "flow": object{"currentVersionId": optionalID(current)}}
	if rawNo == "" {
		var runs int64
		var submitted bool
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM approval_flow_runs WHERE approval_key=?),EXISTS(SELECT 1 FROM approval_flow_documents WHERE approval_key=? AND version_id>0)`, key, key).Scan(&runs, &submitted); err != nil {
			return nil, err
		}
		out["runs"], out["submitted"] = runs, submitted
		w.allowed = runs == 0 && !submitted
		return out, nil
	}
	no, err := approvalInteger(rawNo)
	if err != nil {
		return nil, err
	}
	w.target.No = no
	err = tx.QueryRowContext(ctx, `SELECT id,revision FROM approval_flow_versions WHERE key=? AND no=? FOR UPDATE`, key, no).Scan(&w.target.ID, &w.target.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		out["versions"] = []object{}
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	var used bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM approval_flow_runs WHERE version_id=?) OR EXISTS(SELECT 1 FROM approval_flow_documents WHERE version_id=?)`, w.target.ID, w.target.ID).Scan(&used); err != nil {
		return nil, err
	}
	out["versions"] = []object{{"id": id(w.target.ID), "no": no}}
	out["used"] = used
	w.allowed = !used && current.Int64 != w.target.ID
	return out, nil
}

func (w *Removal) Commit(ctx context.Context) error {
	if !w.allowed || w.tx == nil {
		return errors.New("unapproved removal")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.target.No == 0 {
		return w.removeFlow(ctx)
	}
	def := w.target
	if _, err := w.tx.ExecContext(ctx, `UPDATE approval_flow_versions SET parent_id=NULL WHERE key=? AND parent_id=?`, def.Key, def.ID); err != nil {
		return err
	}
	var deleted int64
	if err := w.tx.QueryRowContext(ctx, `DELETE FROM approval_flow_versions WHERE key=? AND id=? RETURNING id`, def.Key, def.ID).Scan(&deleted); err != nil {
		return err
	}
	if err := w.tx.Commit(); err != nil {
		return err
	}
	w.tx = nil
	w.owner.versionChanged(context.WithoutCancel(ctx), "deleted", def)
	return nil
}

func (w *Removal) removeFlow(ctx context.Context) error {
	type attachment struct{ disk, key string }
	var files []attachment
	key := w.target.Key
	for {
		rows, err := w.tx.QueryContext(ctx, `WITH drafts AS (SELECT id FROM approval_flow_documents WHERE approval_key=? AND status='draft' ORDER BY id LIMIT 200 FOR UPDATE),
 removed AS (DELETE FROM approval_flow_documents WHERE id IN (SELECT id FROM drafts) AND status='draft' RETURNING id),
 attachments AS (DELETE FROM approval_flow_attachments WHERE document_id IN (SELECT id FROM removed) RETURNING disk,"key",source_collection)
 SELECT (SELECT count(*) FROM removed),disk,"key" FROM (SELECT 1) AS batch LEFT JOIN attachments ON COALESCE(source_collection,'')=''`, key)
		if err != nil {
			return err
		}
		var count int
		for rows.Next() {
			var disk, path sql.NullString
			if err := rows.Scan(&count, &disk, &path); err != nil {
				rows.Close()
				return err
			}
			if disk.Valid && path.Valid {
				files = append(files, attachment{disk.String, path.String})
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if count < 200 {
			break
		}
	}
	var submitted bool
	if err := w.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM approval_flow_documents WHERE approval_key=? AND version_id>0) OR EXISTS(SELECT 1 FROM approval_flow_runs WHERE approval_key=?)`, key, key).Scan(&submitted); err != nil {
		return err
	}
	if submitted {
		return state("HAS_DOCUMENTS", "A draft changed during deletion.")
	}
	for _, table := range []string{"approval_flow_settings", "approval_flow_deliveries", "approval_flow_versions", "approval_flows"} {
		if _, err := w.tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE key=?", key); err != nil {
			return err
		}
	}
	if err := w.tx.Commit(); err != nil {
		return err
	}
	w.tx = nil
	for _, file := range files {
		disk, err := w.owner.drive.Use(file.disk)
		if err == nil {
			err = disk.Delete(file.key)
		}
		if err != nil {
			slog.Warn("Could not delete a draft attachment", "approval", key)
		}
	}
	return nil
}
