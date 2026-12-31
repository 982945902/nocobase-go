package online

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/skills"
)

const maxSkillBytes = 5 << 20

var skillSlug = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type sandbox struct {
	files  *virtualFS
	skills map[string]mountedSkill
	queue  chan struct{}
}

type mountedSkill struct {
	description string
	markdown    []byte
	paths       []string
}

type ToolResult struct {
	OK       bool   `json:"ok"`
	Output   string `json:"output"`
	ExitCode int    `json:"exitCode,omitempty"`
}

func (e *Execution) loadSandbox() (*sandbox, error) {
	resources := &sandbox{files: newVirtualFS(), skills: make(map[string]mountedSkill), queue: make(chan struct{}, 1)}
	selected, err := e.selectedSkills()
	if err != nil {
		return nil, err
	}
	remaining := maxSkillBytes
	for _, skill := range selected {
		if _, duplicate := resources.skills[skill.Slug]; duplicate || !skillSlug.MatchString(skill.Slug) {
			return nil, fs.ErrInvalid
		}
		snapshot, err := skills.Snapshot(e.ctx, e.service.host, skill.Slug, skill.Hash)
		if err != nil {
			return nil, err
		}
		root := "/skills/" + skill.Slug
		if remaining < len(snapshot.Markdown) {
			return nil, errors.New("selected skills exceed the online sandbox budget")
		}
		remaining -= len(snapshot.Markdown)
		resources.files.add(root, true, nil)
		markdown := []byte(snapshot.Markdown)
		resources.files.add(root+"/SKILL.md", false, markdown)
		mounted := mountedSkill{description: skill.Description, markdown: markdown}
		for _, file := range snapshot.Files {
			if !fs.ValidPath(file.Path) || file.Path == "." || strings.ContainsAny(file.Path, "\\\x00") || file.Path == "SKILL.md" {
				return nil, fs.ErrInvalid
			}
			if file.Text == nil {
				mounted.paths = append(mounted.paths, file.Path+" [unreadable: Binary skill file is not readable.]")
				continue
			}
			if remaining < len(*file.Text) {
				mounted.paths = append(mounted.paths, file.Path+" [unreadable: Skill file exceeds mount budget.]")
				continue
			}
			mounted.paths = append(mounted.paths, file.Path)
			remaining -= len(*file.Text)
			name := root + "/" + file.Path
			for parent := path.Dir(name); resources.files.entries[parent] == nil; parent = path.Dir(parent) {
				resources.files.add(parent, true, nil)
			}
			resources.files.add(name, false, []byte(*file.Text))
		}
		resources.skills[skill.Slug] = mounted
	}
	return resources, nil
}

// DefaultSkillIDs snapshots team membership for a newly configured chat.
// A selected skill's current version is loaded when its turn starts.
func (s *Service) DefaultSkillIDs(ctx context.Context) ([]string, error) {
	rows, err := s.host.DB.QueryContext(ctx, `SELECT "skill_id" FROM "ag_skill_attachments" WHERE "scope"='global' AND "scope_id"='default' ORDER BY "created_at","id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (e *Execution) selectedSkills() ([]skills.RunSkill, error) {
	if e.start.SkillIDs == nil {
		return skills.ForRun(e.ctx, e.service.host.DB, []skills.Target{{Scope: "global", ScopeID: "default"}}, e.start.ExecutionID)
	}
	found := make([]skills.RunSkill, 0, len(e.start.SkillIDs))
	seen := make(map[string]bool, len(e.start.SkillIDs))
	for _, id := range e.start.SkillIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		var skill skills.RunSkill
		err := e.service.host.DB.QueryRowContext(e.ctx, `SELECT s."slug",s."description",v."content_hash" FROM "ag_skills" s JOIN "ag_skill_versions" v ON v."skill_id"=s."id" AND v."version"=s."current_version" WHERE s."id"=?`, id).Scan(&skill.Slug, &skill.Description, &skill.Hash)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fs.ErrNotExist
		}
		if err != nil {
			return nil, err
		}
		found = append(found, skill)
	}
	return found, nil
}

func (e *Execution) SkillTool() Tool {
	return Tool{Name: "skill", Validate: singleString("name"), Execute: func(ctx context.Context, args map[string]any) (any, error) {
		resources, err := e.prepare()
		if err != nil {
			return nil, err
		}
		skill, ok := resources.skills[args["name"].(string)]
		if !ok {
			return ToolResult{Output: "This skill is unavailable."}, nil
		}
		output := string(skill.markdown)
		if len(skill.paths) > 0 {
			output += "\n\nFiles:\n" + strings.Join(skill.paths, "\n")
		}
		return ToolResult{OK: true, Output: clipOutput(output)}, nil
	}}
}

func singleString(key string) func(map[string]any) error {
	return func(args map[string]any) error {
		value, ok := args[key].(string)
		if !ok || value == "" || len(args) != 1 {
			return fs.ErrInvalid
		}
		return nil
	}
}

// Instructions describes the selected immutable skills without issuing a credential.
func (e *Execution) Instructions(ctx context.Context) (string, error) {
	_, leave, err := e.enter(ctx)
	if err != nil {
		return "", err
	}
	defer leave()
	resources, err := e.prepare()
	if err != nil {
		return "", err
	}
	text := "The sandbox only sees its read-only /skills and writable /tmp. It cannot access the network, host files or system commands."
	if e.service.handler != nil {
		text += " Use " + e.service.commandName + " --help to discover the application's available commands."
	}
	names := make([]string, 0, len(resources.skills))
	for name := range resources.skills {
		names = append(names, name)
	}
	slices.Sort(names)
	if len(names) != 0 {
		text += "\n\nSelected skills:"
	}
	for _, name := range names {
		text += "\n- " + name + ": " + resources.skills[name].description
	}
	return clipOutput(text), nil
}
