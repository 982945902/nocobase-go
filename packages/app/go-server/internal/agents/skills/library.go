package skills

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"nocobase.local/server/internal/database"
)

type fileView struct {
	Path       string  `json:"path"`
	Hash       string  `json:"hash"`
	Size       int     `json:"size"`
	Executable bool    `json:"executable"`
	Content    *string `json:"content"`
}

type attachment struct {
	Scope   string  `json:"scope"`
	ScopeID string  `json:"scopeId"`
	Name    *string `json:"name"`
	Href    string  `json:"href,omitempty"`
}

// Skill describes the current library entry for application policy hooks.
type Skill struct {
	ID            string            `json:"id"`
	Slug          string            `json:"slug"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	Compatibility *string           `json:"compatibility"`
	Metadata      map[string]string `json:"metadata"`
	Version       int               `json:"version"`
	FileCount     int               `json:"fileCount"`
	Size          int               `json:"size"`
	ScriptCount   int               `json:"scriptCount"`
	Scripts       []string          `json:"scripts"`
	CreatedByID   *string           `json:"createdById"`
	UpdatedByID   *string           `json:"updatedById"`
	CreatedAt     timestamp         `json:"createdAt"`
	UpdatedAt     timestamp         `json:"updatedAt"`
	Shipped       *shippedSummary   `json:"shipped"`
}

type detail struct {
	Skill
	Content     string       `json:"content"`
	Files       []fileView   `json:"files"`
	Attachments []attachment `json:"attachments"`
}

type view struct {
	detail
	CanEdit   bool `json:"canEdit"`
	CanDelete bool `json:"canDelete"`
}

type versionView struct {
	Version       int       `json:"version"`
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	Note          *string   `json:"note"`
	App           *release  `json:"app"`
	CreatedByID   *string   `json:"createdById"`
	CreatedByName *string   `json:"createdByName"`
	CreatedAt     timestamp `json:"createdAt"`
}

type versionDetail struct {
	versionView
	Content string     `json:"content"`
	Files   []fileView `json:"files"`
}

func (v versionRow) view() versionView {
	var app *release
	if v.appName != nil && v.appVersion != nil {
		app = &release{*v.appName, *v.appVersion}
	}
	return versionView{v.number, v.name, v.description, v.note, app, v.creator, v.author, v.created}
}

func (s service) fileViews(manifest []manifestEntry) ([]fileView, error) {
	result := make([]fileView, 0, len(manifest))
	for _, entry := range manifest {
		file := fileView{Path: entry.Path, Hash: entry.BlobHash, Size: entry.Size, Executable: entry.Executable}
		if entry.Text {
			data, err := s.readBlob(entry.BlobHash, entry.Size)
			if err != nil {
				return nil, err
			}
			text := string(data)
			file.Content = &text
		}
		result = append(result, file)
	}
	return result, nil
}

func summarize(row skillRow, v versionRow, shipped *shippedSummary) Skill {
	parsed, _ := parseMarkdown(v.content)
	value := Skill{ID: row.id, Slug: row.slug, Name: row.name, Description: row.description, Compatibility: parsed.compatibility, Metadata: parsed.metadata, Version: row.version, FileCount: len(v.manifest), Size: len(v.content), Scripts: []string{}, CreatedByID: row.creator, UpdatedByID: v.creator, CreatedAt: row.created, UpdatedAt: row.updated, Shipped: shipped}
	for _, file := range orderedManifest(v.manifest) {
		value.Size += file.Size
		if file.Executable || strings.HasPrefix(file.Path, "scripts/") {
			value.Scripts = append(value.Scripts, file.Path)
		}
	}
	value.ScriptCount = len(value.Scripts)
	return value
}

func list(ctx context.Context, q queryer, ids []string) ([]Skill, error) {
	query := `SELECT ` + skillColumns + `,v."content",v."manifest",v."content_hash",v."created_by_id",` + shippedFields + ` FROM "ag_skills" s LEFT JOIN "ag_skill_versions" v ON v."skill_id"=s."id" AND v."version"=s."current_version" LEFT JOIN "ag_shipped_skills" p ON p."skill_id"=s."id"`
	var args []any
	if ids != nil {
		if len(ids) == 0 {
			return []Skill{}, nil
		}
		query += ` WHERE s."id" IN (` + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + `)`
		args = make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY s."name",s."id"`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Skill{}
	for rows.Next() {
		var row skillRow
		var shipped shippedRow
		var v versionRow
		var content, hash *string
		var raw []byte
		fields := append(row.fields(), &content, &raw, &hash, &v.creator)
		if err = rows.Scan(append(fields, shipped.fields()...)...); err != nil {
			return nil, err
		}
		v.manifest, err = decodeManifest(raw)
		if err != nil {
			return nil, err
		}
		if content != nil {
			v.content = *content
		}
		if hash != nil {
			v.hash = *hash
		}
		result = append(result, summarize(row, v, shipped.summary(v.hash)))
	}
	return result, rows.Err()
}

func (s service) detail(ctx context.Context, q queryer, row skillRow) (detail, error) {
	v, err := loadVersion(ctx, q, row.id, row.version)
	if err != nil {
		return detail{}, err
	}
	shipped, err := loadShipped(ctx, q, row.id)
	if err != nil {
		return detail{}, err
	}
	files, err := s.fileViews(v.manifest)
	if err != nil {
		return detail{}, err
	}
	rows, err := q.QueryContext(ctx, `SELECT "scope","scope_id" FROM "ag_skill_attachments" WHERE "skill_id"=? AND "scope"<>'agent' ORDER BY "scope","created_at","id"`, row.id)
	if err != nil {
		return detail{}, err
	}
	defer rows.Close()
	attachments := []attachment{}
	for rows.Next() {
		var item attachment
		if err = rows.Scan(&item.Scope, &item.ScopeID); err != nil {
			return detail{}, err
		}
		attachments = append(attachments, item)
	}
	if err = rows.Err(); err != nil {
		return detail{}, err
	}
	return detail{summarize(row, v, shipped.summary(v.hash)), deliveredMarkdown(row.slug, v.description, v.content), files, attachments}, nil
}

func (s service) detailByID(ctx context.Context, q queryer, id string) (detail, error) {
	row, err := loadSkill(ctx, q, id)
	if err != nil {
		return detail{}, err
	}
	return s.detail(ctx, q, row)
}

func (s service) versions(ctx context.Context, id string) ([]versionView, error) {
	rows, err := s.h.DB.QueryContext(ctx, `SELECT `+versionColumns+` FROM "ag_skill_versions" v WHERE v."skill_id"=? ORDER BY v."version" DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []versionView{}
	for rows.Next() {
		var v versionRow
		if err = rows.Scan(v.fields()...); err != nil {
			return nil, err
		}
		result = append(result, v.view())
	}
	return result, rows.Err()
}

func attached(ctx context.Context, q queryer, target Target) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT "skill_id" FROM "ag_skill_attachments" WHERE "scope"=? AND "scope_id"=? ORDER BY "created_at","id"`, target.Scope, target.ScopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			unique = append(unique, value)
			seen[value] = true
		}
	}
	return unique
}

func (s service) replaceAttachments(ctx context.Context, tx *sql.Tx, target Target, ids []string) ([]string, error) {
	unique := uniqueStrings(ids)
	if len(unique) > 0 {
		args := make([]any, len(unique))
		for i, id := range unique {
			args[i] = id
		}
		rows, err := tx.QueryContext(ctx, `SELECT "id" FROM "ag_skills" WHERE "id" IN (`+strings.TrimSuffix(strings.Repeat("?,", len(unique)), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		found := map[string]bool{}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			found[id] = true
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		var unknown []string
		for _, id := range unique {
			if !found[id] {
				unknown = append(unknown, id)
			}
		}
		if len(unknown) > 0 {
			return nil, invalid("Some of the skills do not exist.", map[string]any{"skillIds": unknown})
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_skill_attachments" WHERE "scope"=? AND "scope_id"=?`, target.Scope, target.ScopeID); err != nil {
		return nil, err
	}
	if len(unique) == 0 {
		return unique, nil
	}
	now := time.Now().UTC()
	insert := `INSERT INTO "ag_skill_attachments"("id","skill_id","scope","scope_id","created_at") VALUES `
	oracle := database.IsOracle(s.h.DB)
	values := make([]any, 0, 5*len(unique))
	for index, id := range unique {
		attachmentID, err := s.nextID()
		if err != nil {
			return nil, err
		}
		stamp := database.UTCDateTime(now.Add(time.Duration(index) * time.Millisecond).Format(timeLayout))
		if oracle {
			if _, err := tx.ExecContext(ctx, insert+`(?,?,?,?,?)`, attachmentID, id, target.Scope, target.ScopeID, stamp); err != nil {
				return nil, err
			}
		} else {
			values = append(values, attachmentID, id, target.Scope, target.ScopeID, stamp)
		}
	}
	if oracle {
		return unique, nil
	}
	_, err := tx.ExecContext(ctx, insert+strings.TrimSuffix(strings.Repeat("(?,?,?,?,?),", len(unique)), ","), values...)
	return unique, err
}

func (s service) save(ctx context.Context, tx *sql.Tx, id string, user, note *string, version int, checked markdown, plans []filePlan) (detail, error) {
	creating := id == ""
	if creating {
		var err error
		id, err = s.nextID()
		if err != nil {
			return detail{}, err
		}
	}
	versionID, err := s.nextID()
	if err != nil {
		return detail{}, err
	}
	manifest, err := s.storePlans(ctx, tx, plans)
	if err != nil {
		return detail{}, err
	}
	if creating {
		_, err = insertSkill(ctx, tx, id, versionID, checked, manifest, user, note, nil)
	} else {
		_, err = insertVersion(ctx, tx, id, versionID, version, checked, manifest, user, note, nil)
	}
	if err != nil {
		return detail{}, err
	}
	return s.detailByID(ctx, tx, id)
}
