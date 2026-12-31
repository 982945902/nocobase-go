package skills

import (
	"context"
	"database/sql"
	"errors"

	"nocobase.local/server/internal/database"
)

type shippedApp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type updateRef struct {
	Version string `json:"version"`
	Hash    string `json:"hash"`
}
type shippedSummary struct {
	App      shippedApp `json:"app"`
	Version  *string    `json:"version"`
	Modified bool       `json:"modified"`
	Update   *updateRef `json:"update"`
}

type shippedUpdate struct {
	App         shippedApp `json:"app"`
	Version     string     `json:"version"`
	Hash        string     `json:"hash"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Content     string     `json:"content"`
	Files       []fileView `json:"files"`
}

const shippedFields = `p."id",p."app_id",p."app_name",p."name",p."skill_id",p."applied_hash",p."applied_version",p."latest_version",p."latest_hash",p."dismissed_hash"`

type shippedRow struct {
	id, appID, appName, name, skillID, appliedHash, appliedVersion, latestVersion, latestHash, dismissedHash *string
	content                                                                                                  *string
	manifest                                                                                                 []manifestEntry
}

func (p *shippedRow) fields() []any {
	return []any{&p.id, &p.appID, &p.appName, &p.name, &p.skillID, &p.appliedHash, &p.appliedVersion, &p.latestVersion, &p.latestHash, &p.dismissedHash}
}

func stringOf(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (p shippedRow) summary(currentHash string) *shippedSummary {
	if p.id == nil {
		return nil
	}
	view := &shippedSummary{App: shippedApp{stringOf(p.appID), stringOf(p.appName)}, Version: p.appliedVersion, Modified: currentHash != stringOf(p.appliedHash)}
	if hash := stringOf(p.latestHash); hash != "" && hash != stringOf(p.appliedHash) && hash != stringOf(p.dismissedHash) && hash != currentHash {
		view.Update = &updateRef{stringOf(p.latestVersion), hash}
	}
	return view
}

func loadShipped(ctx context.Context, q queryer, id string) (shippedRow, error) {
	return scanShipped(q.QueryRowContext(ctx, `SELECT `+shippedFields+`,p."latest_content",p."latest_manifest" FROM "ag_shipped_skills" p WHERE p."skill_id"=?`, id))
}

func scanShipped(row scanner) (shippedRow, error) {
	var result shippedRow
	var raw []byte
	err := row.Scan(append(result.fields(), &result.content, &raw)...)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err == nil {
		result.manifest, err = decodeManifest(raw)
	}
	return result, err
}

func offered(ctx context.Context, q queryer, row skillRow, hash string) (shippedRow, error) {
	p, err := loadShipped(ctx, q, row.id)
	if err != nil {
		return p, err
	}
	var currentHash string
	if err = q.QueryRowContext(ctx, `SELECT "content_hash" FROM "ag_skill_versions" WHERE "skill_id"=? AND "version"=?`, row.id, row.version).Scan(&currentHash); err != nil {
		return p, err
	}
	view := p.summary(currentHash)
	if view == nil || view.Update == nil || p.content == nil {
		if hash == "" {
			return p, missing("Skill version")
		}
		return p, conflict(row.version)
	}
	if hash != "" && view.Update.Hash != hash {
		return p, conflict(row.version)
	}
	return p, nil
}

func (s service) readUpdate(ctx context.Context, row skillRow) (shippedUpdate, error) {
	p, err := offered(ctx, s.h.DB, row, "")
	if err != nil {
		return shippedUpdate{}, err
	}
	checked, err := checkMarkdown(*p.content)
	if err != nil {
		return shippedUpdate{}, err
	}
	files, err := s.fileViews(p.manifest)
	if err != nil {
		return shippedUpdate{}, err
	}
	return shippedUpdate{shippedApp{stringOf(p.appID), stringOf(p.appName)}, stringOf(p.latestVersion), stringOf(p.latestHash), checked.name, checked.description, *p.content, files}, nil
}

func (s service) applyUpdate(ctx context.Context, tx *sql.Tx, row skillRow, user *string, hash string, expected int) (detail, error) {
	if row.version != expected {
		return detail{}, conflict(row.version)
	}
	p, err := offered(ctx, tx, row, hash)
	if err != nil {
		return detail{}, err
	}
	checked, err := checkMarkdown(*p.content)
	if err != nil {
		return detail{}, err
	}
	if err = freeName(ctx, tx, checked.name, row.id); err != nil {
		return detail{}, err
	}
	versionID, err := s.nextID()
	if err != nil {
		return detail{}, err
	}
	if _, err = insertVersion(ctx, tx, row.id, versionID, row.version+1, checked, p.manifest, user, nil, &release{stringOf(p.appName), stringOf(p.latestVersion)}); err != nil {
		return detail{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_shipped_skills" SET "applied_hash"="latest_hash","applied_version"="latest_version","updated_at"=? WHERE "id"=?`, database.UTCDateTime(nowString()), p.id); err != nil {
		return detail{}, err
	}
	return s.detailByID(ctx, tx, row.id)
}

func (s service) dismissUpdate(ctx context.Context, tx *sql.Tx, row skillRow, hash string) (detail, error) {
	p, err := offered(ctx, tx, row, hash)
	if err != nil {
		return detail{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_shipped_skills" SET "dismissed_hash"=?,"updated_at"=? WHERE "id"=?`, hash, database.UTCDateTime(nowString()), p.id); err != nil {
		return detail{}, err
	}
	return s.detail(ctx, tx, row)
}
