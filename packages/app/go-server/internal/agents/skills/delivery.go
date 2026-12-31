package skills

import (
	"context"
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"

	"nocobase.local/server/internal/agents/host"
)

type Target struct{ Scope, ScopeID string }

type RunSkill struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Hash        string `json:"hash"`
	Description string `json:"description"`
	BundleURL   string `json:"bundleUrl"`
}

// ForRun resolves attached versions at claim time, in ascending target priority.
func ForRun(ctx context.Context, q queryer, targets []Target, runID string) ([]RunSkill, error) {
	skills := []RunSkill{}
	bySlug := map[string]int{}
	byTarget := map[Target][]RunSkill{}
	var pairs []string
	var args []any
	for _, target := range targets {
		if target.Scope == "agent" {
			continue
		}
		if _, seen := byTarget[target]; seen {
			continue
		}
		byTarget[target] = nil
		pairs = append(pairs, `(a."scope"=? AND a."scope_id"=?)`)
		args = append(args, target.Scope, target.ScopeID)
	}
	if len(pairs) == 0 {
		return skills, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT a."scope",a."scope_id",s."slug",s."name",s."description",s."current_version",v."content_hash" FROM "ag_skill_attachments" a JOIN "ag_skills" s ON s."id"=a."skill_id" LEFT JOIN "ag_skill_versions" v ON v."skill_id"=s."id" AND v."version"=s."current_version" WHERE `+strings.Join(pairs, " OR ")+` ORDER BY a."created_at",a."id"`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var target Target
		var skill RunSkill
		var version int
		var hash *string
		if err = rows.Scan(&target.Scope, &target.ScopeID, &skill.Slug, &skill.Name, &skill.Description, &version, &hash); err != nil {
			return nil, err
		}
		if hash == nil {
			return nil, missing("Skill version")
		}
		skill.Hash, skill.Version = *hash, strconv.Itoa(version)
		skill.BundleURL = "/api/agents/runners/runs/" + url.PathEscape(runID) + "/skills/" + url.PathEscape(skill.Slug)
		byTarget[target] = append(byTarget[target], skill)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, target := range targets {
		for _, skill := range byTarget[target] {
			if index, seen := bySlug[skill.Slug]; seen {
				skills[index] = skill
				continue
			}
			bySlug[skill.Slug] = len(skills)
			skills = append(skills, skill)
		}
	}
	return skills, nil
}

type BundleFile struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Encoding   string `json:"encoding,omitempty"`
	Executable bool   `json:"executable,omitempty"`
}

type SkillBundle struct {
	Slug    string       `json:"slug"`
	Version string       `json:"version"`
	Hash    string       `json:"hash"`
	Files   []BundleFile `json:"files"`
}

// Bundle uses the hash supplied in the verified run's attached skill.
func Bundle(ctx context.Context, h *host.Host, skill RunSkill) (SkillBundle, error) {
	row, err := loadHash(ctx, h.DB, skill.Hash)
	if err != nil {
		return SkillBundle{}, err
	}
	result := SkillBundle{Slug: skill.Slug, Version: skill.Version, Hash: skill.Hash, Files: make([]BundleFile, 1, len(row.manifest)+1)}
	result.Files[0] = BundleFile{Path: "SKILL.md", Content: deliveredMarkdown(skill.Slug, row.description, row.content)}
	s := service{h: h}
	for _, entry := range orderedManifest(row.manifest) {
		data, err := s.readBlob(entry.BlobHash, entry.Size)
		if err != nil {
			return SkillBundle{}, err
		}
		file := BundleFile{Path: entry.Path, Executable: entry.Executable}
		if entry.Text {
			file.Content = string(data)
		} else {
			file.Content = base64.StdEncoding.EncodeToString(data)
			file.Encoding = "base64"
		}
		result.Files = append(result.Files, file)
	}
	return result, nil
}

type SnapshotFile struct {
	Path       string  `json:"path"`
	Size       int     `json:"size"`
	Executable bool    `json:"executable"`
	Text       *string `json:"text"`
}

type SkillSnapshot struct {
	Slug     string         `json:"slug"`
	Hash     string         `json:"hash"`
	Markdown string         `json:"markdown"`
	Files    []SnapshotFile `json:"files"`
}

// Snapshot returns the text view of an immutable attached version.
func Snapshot(ctx context.Context, h *host.Host, slug, hash string) (SkillSnapshot, error) {
	row, err := loadHash(ctx, h.DB, hash)
	if err != nil {
		return SkillSnapshot{}, err
	}
	result := SkillSnapshot{Slug: slug, Hash: hash, Markdown: deliveredMarkdown(slug, row.description, row.content), Files: make([]SnapshotFile, 0, len(row.manifest))}
	s := service{h: h}
	for _, entry := range orderedManifest(row.manifest) {
		file := SnapshotFile{Path: entry.Path, Size: entry.Size, Executable: entry.Executable}
		if entry.Text {
			data, err := s.readBlob(entry.BlobHash, entry.Size)
			if err != nil {
				return SkillSnapshot{}, err
			}
			text := string(data)
			file.Text = &text
		}
		result.Files = append(result.Files, file)
	}
	return result, nil
}
