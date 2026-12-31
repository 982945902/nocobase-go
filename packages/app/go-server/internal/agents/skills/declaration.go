package skills

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

// ShippedDeclaration describes the skills bundled with one application release.
// A nil Names selects every immediate child directory with a SKILL.md file.
type ShippedDeclaration struct {
	AppID, AppName, Version, Directory string
	Names, Retired                     []string
	PreviousIDs                        map[string]string
}

type ShippedResult struct {
	Name    string  `json:"name"`
	Outcome string  `json:"outcome"`
	SkillID *string `json:"skillId"`
}

type shippedFolder struct {
	markdown
	plans    []filePlan
	manifest []manifestEntry
	hash     string
}

var releasePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
var digitPattern = regexp.MustCompile(`^[0-9]+$`)

func compareRelease(a, b string) int {
	split := func(value string) ([]string, []string) {
		value, _, _ = strings.Cut(value, "+")
		core, pre, _ := strings.Cut(value, "-")
		if pre == "" {
			return strings.Split(core, "."), nil
		}
		return strings.Split(core, "."), strings.Split(pre, ".")
	}
	numeric := func(x, y string) int {
		x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
		if len(x) < len(y) {
			return -1
		}
		if len(x) > len(y) {
			return 1
		}
		return strings.Compare(x, y)
	}
	coreA, preA := split(a)
	coreB, preB := split(b)
	for i := range min(len(coreA), len(coreB)) {
		if diff := numeric(coreA[i], coreB[i]); diff != 0 {
			return diff
		}
	}
	if len(preA) == 0 && len(preB) > 0 {
		return 1
	}
	if len(preB) == 0 && len(preA) > 0 {
		return -1
	}
	for i := range min(len(preA), len(preB)) {
		nA, nB := digitPattern.MatchString(preA[i]), digitPattern.MatchString(preB[i])
		if nA && nB {
			if diff := numeric(preA[i], preB[i]); diff != 0 {
				return diff
			}
		} else if nA {
			return -1
		} else if nB {
			return 1
		} else if diff := strings.Compare(preA[i], preB[i]); diff != 0 {
			return diff
		}
	}
	if len(preA) < len(preB) {
		return -1
	}
	if len(preA) > len(preB) {
		return 1
	}
	return 0
}

func readShipped(d ShippedDeclaration) ([]shippedFolder, error) {
	root, err := os.OpenRoot(d.Directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	folders := uniqueStrings(d.Names)
	if d.Names == nil {
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			info, err := root.Lstat(path.Join(entry.Name(), "SKILL.md"))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				folders = append(folders, entry.Name())
			}
		}
	}
	slices.Sort(folders)
	var result []shippedFolder
	for _, name := range folders {
		if len(name) > 64 || !skillName.MatchString(name) {
			return nil, invalid("Invalid shipped skill directory name.", nil)
		}
		directory, err := root.Lstat(name)
		if err != nil {
			return nil, err
		}
		if !directory.IsDir() {
			return nil, invalid("A shipped skill must be a directory.", nil)
		}
		entry := path.Join(name, "SKILL.md")
		info, err := root.Lstat(entry)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, invalid("A shipped SKILL.md must be a regular file.", nil)
		}
		data, err := boundedFile(root, entry, maxMarkdown)
		if err != nil {
			return nil, err
		}
		if !isText(data) {
			return nil, invalid("A shipped SKILL.md must be UTF-8 text.", nil)
		}
		checked, err := checkMarkdown(string(data))
		if err != nil {
			return nil, err
		}
		if checked.name != name {
			return nil, nameMismatch(checked.name, name)
		}
		folder := shippedFolder{markdown: checked}
		var paths []string
		total := len(data)
		err = fs.WalkDir(root.FS(), name, func(filename string, file fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if file.IsDir() || filename == entry || file.Name() == ".DS_Store" {
				return nil
			}
			if !file.Type().IsRegular() {
				return nil
			}
			relative := strings.TrimPrefix(filename, name+"/")
			if why := filePathProblem(relative, paths); why != "" {
				return invalid("The file path "+relative+" is "+why+".", map[string]any{"path": relative, "reason": why})
			}
			if len(paths) >= maxFiles {
				return tooManyFiles()
			}
			paths = append(paths, relative)
			data, err := boundedFile(root, filename, maxFile)
			if err != nil {
				return err
			}
			total += len(data)
			if total > maxSkill {
				return skillTooLarge()
			}
			info, err := file.Info()
			if err != nil {
				return err
			}
			folder.plans = append(folder.plans, filePlan{manifestEntry{relative, hashBytes(data), len(data), info.Mode().Perm()&0111 != 0, isText(data)}, data, true})
			return nil
		})
		if err != nil {
			return nil, err
		}
		manifest := make([]manifestEntry, 0, len(folder.plans))
		for _, plan := range folder.plans {
			manifest = append(manifest, plan.manifestEntry)
		}
		folder.manifest = orderedManifest(manifest)
		folder.hash = versionHash(checked.content, folder.manifest)
		result = append(result, folder)
	}
	return result, nil
}

func boundedFile(root *os.Root, name string, limit int) ([]byte, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("shipped skill file is not regular: %s", name)
	}
	if info.Size() > int64(limit) {
		return nil, invalid("A shipped skill file is too large.", map[string]any{"path": name, "reason": "tooLarge"})
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, invalid("A shipped skill file is too large.", map[string]any{"path": name, "reason": "tooLarge"})
	}
	return data, nil
}

// DeclareShipped is a startup hook for application-owned skill directories.
func DeclareShipped(ctx context.Context, h *host.Host, d ShippedDeclaration) ([]ShippedResult, error) {
	if strings.TrimSpace(d.AppID) == "" || textLength(d.AppID) > 64 || strings.TrimSpace(d.AppName) == "" || textLength(d.AppName) > 200 || len(d.Version) > 64 || !releasePattern.MatchString(d.Version) {
		return nil, invalid("Invalid shipped skill application or release.", nil)
	}
	for _, id := range d.PreviousIDs {
		if strings.TrimSpace(id) == "" || textLength(id) > 64 {
			return nil, invalid("Invalid previous skill identifier.", nil)
		}
	}
	retired := uniqueStrings(d.Retired)
	for _, name := range retired {
		if len(name) > 64 || !skillName.MatchString(name) {
			return nil, invalid("Invalid retired skill name.", nil)
		}
	}
	folders, err := readShipped(d)
	if err != nil {
		return nil, err
	}
	for _, folder := range folders {
		if slices.Contains(retired, folder.name) {
			return nil, invalid("A skill cannot be both shipped and retired.", nil)
		}
	}
	s := service{h: h}
	return mutate(ctx, s, func(tx *sql.Tx) ([]ShippedResult, error) {
		rows, err := tx.QueryContext(ctx, `SELECT p."name",p."latest_version",s."id" FROM "ag_shipped_skills" p LEFT JOIN "ag_skills" s ON s."id"=p."skill_id" WHERE p."app_id"=?`, d.AppID)
		if err != nil {
			return nil, err
		}
		linked := map[string]*string{}
		skip := false
		for rows.Next() {
			var name, version string
			var id *string
			if err = rows.Scan(&name, &version, &id); err != nil {
				rows.Close()
				return nil, err
			}
			linked[name] = id
			skip = skip || compareRelease(d.Version, version) < 0
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		result := make([]ShippedResult, 0, len(retired)+len(folders))
		var pendingBlobs [][]filePlan
		for _, name := range retired {
			if skip {
				result = append(result, ShippedResult{name, "skipped", linked[name]})
				continue
			}
			v, err := s.declareSkill(ctx, tx, d, name, nil, &pendingBlobs)
			if err != nil {
				return nil, err
			}
			result = append(result, v)
		}
		for i := range folders {
			folder := &folders[i]
			if skip {
				result = append(result, ShippedResult{folder.name, "skipped", linked[folder.name]})
				continue
			}
			v, err := s.declareSkill(ctx, tx, d, folder.name, folder, &pendingBlobs)
			if err != nil {
				return nil, err
			}
			result = append(result, v)
		}
		// Allocate every record ID before writing files outside the transaction.
		for _, plans := range pendingBlobs {
			for _, plan := range plans {
				if _, err := s.writeBlob(ctx, tx, plan.bytes); err != nil {
					return nil, err
				}
			}
		}
		return result, nil
	})
}

func (s service) declareSkill(ctx context.Context, tx *sql.Tx, d ShippedDeclaration, name string, folder *shippedFolder, pendingBlobs *[][]filePlan) (ShippedResult, error) {
	result := ShippedResult{Name: name}
	p, err := scanShipped(tx.QueryRowContext(ctx, `SELECT `+shippedFields+`,p."latest_content",p."latest_manifest" FROM "ag_shipped_skills" p WHERE p."app_id"=? AND p."name"=?`, d.AppID, name))
	if err != nil {
		return result, err
	}
	skillID := p.skillID
	if p.id == nil && d.PreviousIDs[name] != "" {
		id := d.PreviousIDs[name]
		var exists, shipped bool
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_skills" WHERE "id"=?`, id).Scan(&exists); err != nil {
			return result, err
		}
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_shipped_skills" WHERE "skill_id"=?`, id).Scan(&shipped); err != nil {
			return result, err
		}
		if !shipped && exists {
			err = tx.QueryRowContext(ctx, `SELECT "content_hash" FROM "ag_skill_versions" WHERE "skill_id"=? AND "created_by_id" IS NULL ORDER BY "version" DESC`, id).Scan(&p.appliedHash)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return result, err
			}
		}
		if !shipped && (!exists || p.appliedHash != nil) {
			skillID = &id
		} else if folder != nil {
			result.Outcome = "nameTaken"
			return result, nil
		}
	}
	var currentHash string
	var currentVersion int
	if skillID != nil {
		err = tx.QueryRowContext(ctx, `SELECT s."current_version",v."content_hash" FROM "ag_skills" s JOIN "ag_skill_versions" v ON v."skill_id"=s."id" AND v."version"=s."current_version" WHERE s."id"=?`, skillID).Scan(&currentVersion, &currentHash)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return result, err
		}
	}
	if folder == nil {
		result.Outcome = "retired"
		if skillID == nil {
			return result, nil
		}
		if currentVersion == 0 {
			result.Outcome = "deleted"
		} else if currentHash == stringOf(p.appliedHash) {
			if err = removeSkill(ctx, tx, *skillID); err != nil {
				return result, err
			}
		} else {
			result.Outcome, result.SkillID = "kept", skillID
		}
		return result, s.recordDeclaration(ctx, tx, d, name, p.id, nil, nil, nil, nil, nil, nil, nil)
	}
	if skillID == nil {
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_skills" WHERE "slug"=?`, name).Scan(&exists); err != nil {
			return result, err
		}
		if exists {
			result.Outcome = "nameTaken"
			return result, nil
		}
	}
	var latestContent, latestManifest *string
	switch {
	case skillID != nil && currentVersion == 0:
		result.Outcome = "deleted"
	case currentHash == folder.hash:
		result.Outcome = "unchanged"
	case skillID == nil:
		result.Outcome = "installed"
	case currentHash == stringOf(p.appliedHash):
		result.Outcome = "updated"
	default:
		result.Outcome = "kept"
	}
	if result.Outcome != "deleted" {
		result.SkillID = skillID
	}
	if p.id != nil && result.Outcome != "installed" && result.Outcome != "updated" && stringOf(p.appName) == d.AppName && compareRelease(d.Version, stringOf(p.latestVersion)) == 0 && stringOf(p.latestHash) == folder.hash && (result.Outcome != "unchanged" || stringOf(p.appliedHash) == folder.hash) {
		return result, nil
	}
	if result.Outcome != "deleted" {
		if len(folder.plans) > 0 {
			*pendingBlobs = append(*pendingBlobs, folder.plans)
		}
		contents := string(jsonBytes(folder.manifest))
		latestManifest, latestContent = &contents, &folder.content
		app := &release{d.AppName, d.Version}
		switch result.Outcome {
		case "installed":
			id, err := s.nextID()
			if err != nil {
				return result, err
			}
			versionID, err := s.nextID()
			if err != nil {
				return result, err
			}
			if _, err = insertSkill(ctx, tx, id, versionID, folder.markdown, folder.manifest, nil, nil, app); err != nil {
				return result, err
			}
			skillID, result.SkillID = &id, &id
		case "updated":
			if err = freeName(ctx, tx, name, *skillID); err != nil {
				return result, err
			}
			versionID, err := s.nextID()
			if err != nil {
				return result, err
			}
			if _, err = insertVersion(ctx, tx, *skillID, versionID, currentVersion+1, folder.markdown, folder.manifest, nil, nil, app); err != nil {
				return result, err
			}
		}
		if result.Outcome != "kept" && (stringOf(p.appliedHash) != folder.hash || p.appliedVersion == nil) {
			p.appliedHash, p.appliedVersion = &folder.hash, &d.Version
		}
	}
	return result, s.recordDeclaration(ctx, tx, d, name, p.id, skillID, p.appliedHash, p.appliedVersion, &folder.hash, latestContent, latestManifest, p.dismissedHash)
}

func (s service) recordDeclaration(ctx context.Context, tx *sql.Tx, d ShippedDeclaration, name string, existingID, skillID, appliedHash, appliedVersion, latestHash, content, manifest, dismissedHash *string) error {
	now := database.UTCDateTime(nowString())
	if existingID != nil {
		_, err := tx.ExecContext(ctx, `UPDATE "ag_shipped_skills" SET "app_name"=?,"skill_id"=?,"applied_hash"=?,"applied_version"=?,"latest_version"=?,"latest_hash"=?,"latest_content"=?,"latest_manifest"=?,"dismissed_hash"=?,"updated_at"=? WHERE "id"=?`, d.AppName, skillID, appliedHash, appliedVersion, d.Version, latestHash, content, manifest, dismissedHash, now, *existingID)
		return err
	}
	id, err := s.nextID()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "ag_shipped_skills" ("id","app_id","app_name","name","skill_id","applied_hash","applied_version","latest_version","latest_hash","latest_content","latest_manifest","dismissed_hash","created_at","updated_at") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, d.AppID, d.AppName, name, skillID, appliedHash, appliedVersion, d.Version, latestHash, content, manifest, dismissedHash, now, now)
	return err
}
