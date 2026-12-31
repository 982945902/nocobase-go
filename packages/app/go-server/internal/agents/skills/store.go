package skills

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/variables"
	"nocobase.local/server/internal/database"
)

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type scanner interface{ Scan(...any) error }

type service struct {
	h       *host.Host
	options Options
}

func (s service) nextID() (string, error) {
	if s.h.GenerateID != nil {
		return s.h.GenerateID()
	}
	value, err := uuid.NewRandom()
	return value.String(), err
}

const timeLayout = "2006-01-02T15:04:05.000Z"

type timestamp string

func (t *timestamp) Scan(value any) error {
	switch v := value.(type) {
	case string:
		*t = timestamp(v)
	case []byte:
		*t = timestamp(v)
	case time.Time:
		*t = timestamp(v.UTC().Format(timeLayout))
	default:
		return fmt.Errorf("invalid skill timestamp %T", value)
	}
	return nil
}

func nowString() string { return time.Now().UTC().Format(timeLayout) }

// The collector and all skill mutations use the same database write lock.
// This covers deciding whether a blob can be removed and creating its references.
func mutate[T any](ctx context.Context, s service, fn func(*sql.Tx) (T, error)) (T, error) {
	if database.IsMySQL(s.h.DB) {
		return variables.MySQLLockedMutation(ctx, s.h.DB, "agent-skills", fn)
	}
	var result T
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	switch {
	case database.IsPostgres(s.h.DB):
		_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(184601329, 1)`)
	case database.IsOracle(s.h.DB):
		_, err = tx.ExecContext(ctx, `LOCK TABLE "ag_skill_blobs" IN SHARE ROW EXCLUSIVE MODE`)
	default:
		_, err = tx.ExecContext(ctx, `UPDATE "ag_skill_blobs" SET "last_used_at"="last_used_at" WHERE 1=0`)
	}
	if err != nil {
		return result, err
	}
	result, err = fn(tx)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

type skillRow struct {
	id, slug, name, description string
	version                     int
	creator                     *string
	created, updated            timestamp
}

const skillColumns = `s."id",s."slug",s."name",s."description",s."current_version",s."created_by_id",s."created_at",s."updated_at"`

func (s *skillRow) fields() []any {
	return []any{&s.id, &s.slug, &s.name, &s.description, &s.version, &s.creator, &s.created, &s.updated}
}

func loadSkill(ctx context.Context, q queryer, id string) (skillRow, error) {
	var row skillRow
	err := q.QueryRowContext(ctx, `SELECT `+skillColumns+` FROM "ag_skills" s WHERE s."id"=?`, id).Scan(row.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		err = missing("Skill")
	}
	return row, err
}

type versionRow struct {
	number                                     int
	name, description, content, hash           string
	manifest                                   []manifestEntry
	note, creator, author, appName, appVersion *string
	created                                    timestamp
}

const versionColumns = `v."version",v."name",v."description",v."note",v."created_by_id",v."created_at",v."app_name",v."app_version",(SELECT "name" FROM "user" WHERE "id"=v."created_by_id" AND "deleted_at" IS NULL)`

func (v *versionRow) fields() []any {
	return []any{&v.number, &v.name, &v.description, &v.note, &v.creator, &v.created, &v.appName, &v.appVersion, &v.author}
}

func decodeManifest(raw []byte) ([]manifestEntry, error) {
	result := []manifestEntry{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
	}
	paths := make([]string, 0, len(result))
	total := 0
	for _, entry := range result {
		if filePathProblem(entry.Path, paths) != "" || !blobHash.MatchString(entry.BlobHash) || entry.Size < 0 || entry.Size > maxFile {
			return nil, errors.New("invalid stored skill file manifest")
		}
		paths = append(paths, entry.Path)
		total += entry.Size
	}
	if len(result) > maxFiles || total > maxSkill {
		return nil, errors.New("oversize stored skill file manifest")
	}
	return result, nil
}

func scanVersion(sc scanner) (versionRow, error) {
	var version versionRow
	var raw []byte
	err := sc.Scan(append(version.fields(), &version.content, &raw, &version.hash)...)
	if errors.Is(err, sql.ErrNoRows) {
		err = missing("Skill version")
	}
	if err == nil {
		version.manifest, err = decodeManifest(raw)
	}
	return version, err
}

func loadVersion(ctx context.Context, q queryer, id string, number int) (versionRow, error) {
	return scanVersion(q.QueryRowContext(ctx, `SELECT `+versionColumns+`,v."content",v."manifest",v."content_hash" FROM "ag_skill_versions" v WHERE v."skill_id"=? AND v."version"=?`, id, number))
}

func loadHash(ctx context.Context, q queryer, hash string) (versionRow, error) {
	return scanVersion(q.QueryRowContext(ctx, `SELECT `+versionColumns+`,v."content",v."manifest",v."content_hash" FROM "ag_skill_versions" v WHERE v."content_hash"=? ORDER BY v."id"`, hash))
}

type fileInput struct {
	Path       string  `json:"path"`
	Content    *string `json:"content"`
	Hash       *string `json:"hash"`
	Executable bool    `json:"executable"`
}

type filePlan struct {
	manifestEntry
	bytes []byte
	store bool
}

type uploadInfo struct {
	ID   string `json:"id"`
	Size int    `json:"size"`
	Text bool   `json:"text"`
}

func (s service) blobDirectory() string {
	return filepath.Join(s.h.Config.Paths.Storage, "agents", "skills", "blobs")
}

func (s service) readBlob(hash string, limit int) ([]byte, error) {
	if !blobHash.MatchString(hash) {
		return nil, errors.New("invalid stored skill blob hash")
	}
	root, err := os.OpenRoot(s.blobDirectory())
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(hash)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit || hashBytes(data) != hash {
		return nil, errors.New("stored skill blob is damaged")
	}
	return data, nil
}

func (s service) writeBlob(ctx context.Context, tx *sql.Tx, data []byte) (uploadInfo, error) {
	info := uploadInfo{hashBytes(data), len(data), isText(data)}
	if err := os.MkdirAll(s.blobDirectory(), 0700); err != nil {
		return info, err
	}
	root, err := os.OpenRoot(s.blobDirectory())
	if err != nil {
		return info, err
	}
	defer root.Close()
	if _, err = root.Lstat(info.ID); errors.Is(err, os.ErrNotExist) {
		temporary := uuid.NewString() + ".tmp"
		file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return info, err
		}
		defer root.Remove(temporary)
		_, err = file.Write(data)
		if err = errors.Join(err, file.Close()); err != nil {
			return info, err
		}
		if err = root.Rename(temporary, info.ID); err != nil {
			return info, err
		}
	} else if err != nil {
		return info, err
	}
	now := database.UTCDateTime(nowString())
	insert := `INSERT INTO "ag_skill_blobs"("hash","size","text","created_at","last_used_at") VALUES(?,?,?,?,?)`
	switch {
	case database.IsMySQL(s.h.DB):
		insert += ` ON DUPLICATE KEY UPDATE "last_used_at"=VALUES("last_used_at")`
	case database.IsOracle(s.h.DB):
		insert = `MERGE INTO "ag_skill_blobs" b USING (SELECT ? AS "hash", ? AS "size", ? AS "text", ? AS "created_at", ? AS "last_used_at" FROM dual) v ON (b."hash"=v."hash")
			WHEN MATCHED THEN UPDATE SET b."last_used_at"=v."last_used_at"
			WHEN NOT MATCHED THEN INSERT ("hash","size","text","created_at","last_used_at") VALUES (v."hash",v."size",v."text",v."created_at",v."last_used_at")`
	default:
		insert += ` ON CONFLICT("hash") DO UPDATE SET "last_used_at"=excluded."last_used_at"`
	}
	_, err = tx.ExecContext(ctx, insert, info.ID, info.Size, info.Text, now, now)
	return info, err
}

func (s service) inputPlans(ctx context.Context, q queryer, inputs []fileInput, content string) ([]filePlan, error) {
	if len(inputs) > maxFiles {
		return nil, tooManyFiles()
	}
	plans := make([]filePlan, 0, len(inputs))
	paths := make([]string, 0, len(inputs))
	total := len(content)
	for _, input := range inputs {
		path := strings.TrimSpace(input.Path)
		if why := filePathProblem(path, paths); why != "" {
			return nil, invalid("The file path "+path+" is "+why+".", map[string]any{"path": path, "reason": why})
		}
		paths = append(paths, path)
		entry := filePlan{manifestEntry: manifestEntry{Path: path, Executable: input.Executable}}
		switch {
		case (input.Content == nil) == (input.Hash == nil):
			return nil, invalid("Give a file its content or the hash of stored content, not both.", nil)
		case input.Content != nil:
			entry.Size = len(*input.Content)
			entry.store = true
		default:
			entry.BlobHash = *input.Hash
			if !blobHash.MatchString(entry.BlobHash) {
				return nil, invalid("Invalid file hash.", nil)
			}
			err := q.QueryRowContext(ctx, `SELECT "size","text" FROM "ag_skill_blobs" WHERE "hash"=?`, entry.BlobHash).Scan(&entry.Size, &entry.Text)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, invalid("The content of "+path+" is not stored; upload it first.", map[string]any{"path": path, "reason": "unknownContent"})
			}
			if err != nil {
				return nil, err
			}
		}
		if entry.Size > maxFile {
			return nil, tooLarge(path)
		}
		total += entry.Size
		if total > maxSkill {
			return nil, skillTooLarge()
		}
		if entry.store {
			entry.bytes = []byte(*input.Content)
		}
		plans = append(plans, entry)
	}
	return plans, nil
}

func (s service) storePlans(ctx context.Context, tx *sql.Tx, plans []filePlan) ([]manifestEntry, error) {
	manifest := make([]manifestEntry, 0, len(plans))
	for _, plan := range plans {
		if plan.store {
			info, err := s.writeBlob(ctx, tx, plan.bytes)
			if err != nil {
				return nil, err
			}
			plan.BlobHash, plan.Text = info.ID, info.Text
		}
		manifest = append(manifest, plan.manifestEntry)
	}
	return manifest, nil
}

func freeName(ctx context.Context, q queryer, name, own string) error {
	var found string
	err := q.QueryRowContext(ctx, `SELECT "id" FROM "ag_skills" WHERE "slug"=?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if found != own {
		return nameTaken(name)
	}
	return nil
}

type release struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func insertVersion(ctx context.Context, tx *sql.Tx, id, versionID string, number int, value markdown, manifest []manifestEntry, user, note *string, app *release) (string, error) {
	now := nowString()
	var appName, appVersion *string
	if app != nil {
		appName, appVersion = &app.Name, &app.Version
	}
	hash := versionHash(value.content, manifest)
	_, err := tx.ExecContext(ctx, `INSERT INTO "ag_skill_versions"("id","skill_id","version","name","description","content","manifest","note","content_hash","created_by_id","created_at","app_name","app_version") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, versionID, id, number, value.name, value.description, value.content, string(jsonBytes(manifest)), note, hash, user, database.UTCDateTime(now), appName, appVersion)
	if err != nil {
		return "", err
	}
	if number > 1 {
		_, err = tx.ExecContext(ctx, `UPDATE "ag_skills" SET "slug"=?,"name"=?,"description"=?,"current_version"=?,"updated_at"=? WHERE "id"=?`, value.name, value.name, value.description, number, database.UTCDateTime(now), id)
		if err != nil {
			return "", err
		}
	}
	seen := map[string]bool{}
	for _, file := range manifest {
		if seen[file.BlobHash] {
			continue
		}
		seen[file.BlobHash] = true
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_skill_blobs" SET "last_used_at"=? WHERE "hash"=?`, database.UTCDateTime(now), file.BlobHash); err != nil {
			return "", err
		}
	}
	return hash, nil
}

func insertSkill(ctx context.Context, tx *sql.Tx, id, versionID string, value markdown, manifest []manifestEntry, user, note *string, app *release) (string, error) {
	now := nowString()
	_, err := tx.ExecContext(ctx, `INSERT INTO "ag_skills"("id","slug","name","description","current_version","created_by_id","created_at","updated_at") VALUES(?,?,?,?,1,?,?,?)`, id, value.name, value.name, value.description, user, database.UTCDateTime(now), database.UTCDateTime(now))
	if err != nil {
		return "", err
	}
	_, err = insertVersion(ctx, tx, id, versionID, 1, value, manifest, user, note, app)
	return id, err
}

func removeSkill(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_skill_attachments" WHERE "skill_id"=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_skill_versions" WHERE "skill_id"=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_skills" WHERE "id"=?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE "ag_shipped_skills" SET "latest_content"=NULL,"latest_manifest"=NULL WHERE "skill_id"=?`, id)
	return err
}
