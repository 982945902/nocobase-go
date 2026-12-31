package cliclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const studioSkill = "nb-studio-cli"

var skillSlug = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
var skillTools = []string{"claude", "codex"}

type skillTarget struct {
	Skill string `json:"skill"`
	Tool  string `json:"tool"`
	Path  string `json:"path"`
}
type skillRecord struct {
	skillTarget
	Version string `json:"cliVersion"`
	Hash    string `json:"hash"`
}
type skillRegistry struct {
	Version int           `json:"version"`
	Targets []skillRecord `json:"targets"`
}
type skillSource struct{ name, path, hash string }

func safeLocalType(name string, directory bool) error {
	parent := filepath.Dir(name)
	if parent != name {
		if err := safeLocalType(parent, true); err != nil {
			return err
		}
	}
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if (directory && !info.IsDir()) || (!directory && !info.Mode().IsRegular()) {
		return fmt.Errorf("refusing a symbolic link or unexpected file type: %s", name)
	}
	return nil
}

func skillSnapshot(root, dest string, transform func([]byte) []byte) (string, error) {
	if err := safeLocalType(root, true); err != nil {
		return "", err
	}
	entries := make([][2]string, 0)
	err := filepath.WalkDir(root, func(file string, info os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if file == root {
			return nil
		}
		relative, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		entry := [2]string{filepath.ToSlash(relative), "directory"}
		target := filepath.Join(dest, relative)
		if info.IsDir() {
			if dest != "" {
				if err := os.Mkdir(target, 0755); err != nil {
					return err
				}
			}
		} else if info.Type().IsRegular() {
			source, err := openRegular(file)
			if err != nil {
				return err
			}
			defer source.Close()
			var content io.Reader = source
			if transform != nil && filepath.Ext(file) == ".md" {
				raw, err := io.ReadAll(source)
				if err != nil {
					return err
				}
				content = bytes.NewReader(transform(raw))
			}
			sha := sha256.New()
			if dest != "" {
				output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
				if err != nil {
					return err
				}
				_, copyErr := io.Copy(io.MultiWriter(sha, output), content)
				if err := errors.Join(copyErr, output.Close()); err != nil {
					return err
				}
			} else if _, err := io.Copy(sha, content); err != nil {
				return err
			}
			entry[1] = fmt.Sprintf("%x", sha.Sum(nil))
		} else {
			return fmt.Errorf("refusing a symbolic link or special file inside the Skill: %s", file)
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return "", err
	}
	h := sha256.New()
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(entries); err != nil {
		return "", err
	}
	h.Write(bytes.TrimSuffix(encoded.Bytes(), []byte("\n")))
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func (c *client) skillTransform(name string) func([]byte) []byte {
	source := c.SourceBin
	if source == "" || source == c.Bin || name != c.Bin+"-cli" {
		return nil
	}
	match := regexp.MustCompile(regexp.QuoteMeta(source+"-cli") + "|" + regexp.QuoteMeta(source) + "|" + regexp.QuoteMeta(strings.ToUpper(strings.ReplaceAll(source, "-", "_"))+"_"))
	return func(data []byte) []byte {
		isIdent := func(b byte) bool {
			return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_'
		}
		var result bytes.Buffer
		end := 0
		for _, pair := range match.FindAllIndex(data, -1) {
			start, next := pair[0], pair[1]
			word := string(data[start:next])
			env := strings.HasSuffix(word, "_")
			if (start > 0 && isIdent(data[start-1])) || (!env && next < len(data) && isIdent(data[next])) {
				continue
			}
			result.Write(data[end:start])
			end = next
			switch word {
			case source:
				result.WriteString(c.Bin)
			case source + "-cli":
				result.WriteString(c.Bin + "-cli")
			default:
				result.WriteString(c.EnvPrefix + "_")
			}
		}
		result.Write(data[end:])
		return result.Bytes()
	}
}

func (c *client) skillSources(root string) ([]skillSource, error) {
	root = filepath.Join(root, "skills")
	if err := safeLocalType(root, true); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var sources []skillSource
	for _, file := range files {
		name := file.Name()
		if !file.IsDir() || !skillSlug.MatchString(name) {
			continue
		}
		dir := filepath.Join(root, name)
		if info, err := os.Lstat(filepath.Join(dir, "SKILL.md")); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if c.SourceBin != "" && name == c.SourceBin+"-cli" {
			name = c.Bin + "-cli"
		}
		hash, err := skillSnapshot(dir, "", c.skillTransform(name))
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(sources, func(s skillSource) bool { return s.name == name }) {
			return nil, fmt.Errorf("duplicate packaged Skill %s", name)
		}
		sources = append(sources, skillSource{name, dir, hash})
	}
	slices.SortFunc(sources, func(a, b skillSource) int { return strings.Compare(a.name, b.name) })
	if len(sources) == 0 {
		return nil, errors.New("this CLI package ships no Skills")
	}
	return sources, nil
}

func (c *client) skillsRegistry() (skillRegistry, error) {
	record := skillRegistry{Version: 2, Targets: []skillRecord{}}
	file := filepath.Join(c.Home, "skills.json")
	if err := safeLocalType(file, false); err != nil {
		return record, err
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return record, nil
	}
	if err != nil {
		return record, err
	}
	var parsed struct {
		skillRegistry
		Skill string `json:"skill"`
	}
	invalid := fmt.Errorf("invalid Skill installation record: %s", file)
	if json.Unmarshal(data, &parsed) != nil {
		return record, invalid
	}
	if parsed.Version > 2 {
		return skillRegistry{Version: parsed.Version}, nil
	}
	if parsed.Targets == nil || (parsed.Version != 2 && !(parsed.Version == 0 && parsed.Skill == studioSkill)) {
		return record, invalid
	}
	for _, target := range parsed.Targets {
		if parsed.Version == 0 {
			target.Skill = parsed.Skill
		}
		if !skillSlug.MatchString(target.Skill) || !slices.Contains(skillTools, target.Tool) || !filepath.IsAbs(target.Path) || filepath.Clean(target.Path) != target.Path || filepath.Base(target.Path) != target.Skill || filepath.Base(filepath.Dir(target.Path)) != "skills" || target.Hash == "" {
			return record, invalid
		}
		record.Targets = append(record.Targets, target)
	}
	return record, nil
}

func (c *client) skillRoots() (map[string]string, map[string]string) {
	claude, _ := c.LookupEnv("CLAUDE_CONFIG_DIR")
	if claude == "" {
		claude = filepath.Join(c.userHome(), ".claude")
	}
	codex, _ := c.LookupEnv("CODEX_HOME")
	if codex == "" {
		codex = filepath.Join(c.userHome(), ".codex")
	}
	return map[string]string{"claude": filepath.Join(c.localPath(claude), "skills"), "codex": filepath.Join(c.userHome(), ".agents", "skills")}, map[string]string{"claude": c.localPath(claude), "codex": c.localPath(codex)}
}

func overlapPaths(a, b string) bool {
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

func (c *client) skillsCommand(id string, args []string) int {
	flags, words, err := parseLocal(args, "tool", "")
	if err == nil && len(words) != 0 {
		err = usage("Unexpected argument %s.", words[0])
	}
	if err != nil {
		return c.showError(commandName(id), err)
	}
	install := id == "skills:install"
	if install {
		if file, _ := c.runCredentials(); file != "" {
			return c.showError(commandName(id), fail("SKILLS_RUN_FORBIDDEN", "The runner already supplies these Skills. Install them outside an agent run.", exitAuth))
		}
	}
	result, text, f := c.manageSkills(install, c.flags.dry, flags["tool"])
	if f != nil {
		return c.showError(commandName(id), f)
	}
	return c.localResult(id, result, text)
}

func (c *client) manageSkills(install, dry bool, selected []string) (map[string]any, string, *failure) {
	failAt := func(code string, err error) (map[string]any, string, *failure) {
		return nil, "", fail(code, err.Error(), exitValidation)
	}
	for _, tool := range selected {
		if tool != "all" && !slices.Contains(skillTools, tool) {
			return failAt("SKILLS_INVALID_TOOL", errors.New("choose --tool claude, codex, or all"))
		}
	}
	roots, configs := c.skillRoots()
	if install && len(selected) == 0 {
		for _, tool := range skillTools {
			override, _ := c.LookupEnv(map[string]string{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME"}[tool])
			info, _ := os.Stat(configs[tool])
			_, binary := exec.LookPath(tool)
			if override != "" || (info != nil && info.IsDir()) || binary == nil {
				selected = append(selected, tool)
			}
		}
		if len(selected) == 0 {
			return failAt("SKILLS_NO_TOOL", errors.New("no Claude Code or Codex installation was detected; choose a tool explicitly"))
		}
	}
	sources, err := c.skillSources(c.packageRoot())
	if err != nil {
		return failAt("SKILLS_INVALID_PACKAGE", err)
	}
	if install && !dry {
		release, err := takeLocalLock(filepath.Join(c.Home, ".skills.lock"))
		if err != nil {
			return failAt("SKILLS_BUSY", err)
		}
		defer release()
	}
	registry, err := c.skillsRegistry()
	if err != nil {
		return failAt("SKILLS_INVALID_REGISTRY", err)
	}
	if install && registry.Version > 2 {
		return failAt("SKILLS_NEWER_REGISTRY", errors.New("update the CLI before installing Skills"))
	}
	var targets []skillTarget
	hashes := map[string]skillSource{}
	summary := []map[string]string{}
	primary := sources[0]
	chosen := func(tool string) bool {
		return len(selected) == 0 || slices.Contains(selected, "all") || slices.Contains(selected, tool)
	}
	for _, source := range sources {
		if source.name == studioSkill {
			primary = source
		}
		hashes[source.name] = source
		summary = append(summary, map[string]string{"skill": source.name, "hash": source.hash})
		for _, tool := range skillTools {
			if chosen(tool) {
				targets = append(targets, skillTarget{source.name, tool, filepath.Join(roots[tool], source.name)})
			}
		}
		if !install && source.name == studioSkill && chosen("codex") {
			targets = append(targets, skillTarget{studioSkill, "codex", filepath.Join(configs["codex"], "skills", studioSkill)})
		}
	}
	if !install {
		for _, rec := range registry.Targets {
			if chosen(rec.Tool) && !slices.Contains(targets, rec.skillTarget) {
				targets = append(targets, rec.skillTarget)
			}
		}
	}
	out := []map[string]any{}
	var lines []string
	for _, target := range targets {
		if install {
			if overlapPaths(target.Path, c.packageRoot()) || overlapPaths(target.Path, c.Home) {
				return failAt("SKILLS_UNSAFE_PATH", fmt.Errorf("Skill destination overlaps its package or CLI state: %s", target.Path))
			}
			for _, other := range targets {
				if target != other && overlapPaths(target.Path, other.Path) {
					return failAt("SKILLS_UNSAFE_PATH", fmt.Errorf("conflicting Skill destination: %s", target.Path))
				}
			}
			for _, other := range registry.Targets {
				if target != other.skillTarget && overlapPaths(target.Path, other.Path) {
					return failAt("SKILLS_UNSAFE_PATH", fmt.Errorf("conflicting Skill destination: %s", target.Path))
				}
			}
		}
		index := slices.IndexFunc(registry.Targets, func(record skillRecord) bool { return record.skillTarget == target })
		source := hashes[target.Skill]
		actual, actualErr := skillSnapshot(target.Path, "", nil)
		present := actualErr == nil
		current := present && source.hash == actual
		legacy := target.Path != filepath.Join(roots[target.Tool], target.Skill)
		item := map[string]any{"skill": target.Skill, "tool": target.Tool, "path": target.Path, "legacy": legacy, "present": present, "upToDate": current, "registered": index >= 0}
		status := "not installed"
		if index >= 0 {
			item["installedCliVersion"] = registry.Targets[index].Version
		}
		if source.name == "" {
			item["dropped"] = true
			status = "no longer shipped"
		} else if current {
			status = "up to date"
		} else if present {
			status = "outdated"
		}
		if actualErr != nil && !errors.Is(actualErr, os.ErrNotExist) {
			item["error"] = actualErr.Error()
			status = actualErr.Error()
			if install {
				return failAt("SKILLS_UNSAFE_PATH", actualErr)
			}
		}
		label := target.Skill + " " + target.Tool + " " + target.Path
		if install {
			action := "install"
			if current {
				action = "unchanged"
			} else if present {
				action = "update"
			}
			item["action"] = action
			if dry {
				label = "Would " + action + ": " + label
			} else {
				label = action + ": " + label
				rec := skillRecord{target, c.Version, source.hash}
				if index < 0 {
					registry.Targets = append(registry.Targets, rec)
				} else {
					registry.Targets[index] = rec
				}
				save := func() error { return writeAtomic(filepath.Join(c.Home, "skills.json"), registry) }
				if !current {
					err = c.replaceSkill(target, source, present, save)
				} else {
					err = save()
				}
				if err != nil {
					return failAt("SKILLS_INSTALL_FAILED", err)
				}
				item["present"] = true
				item["upToDate"] = true
				item["registered"] = true
				item["installedCliVersion"] = c.Version
			}
		} else {
			label += ": " + status
			if legacy {
				label += " (legacy)"
			}
			if index >= 0 {
				label += " (registered)"
			}
		}
		out = append(out, item)
		lines = append(lines, label)
	}
	result := map[string]any{"skill": primary.name, "hash": primary.hash, "skills": summary, "cliVersion": c.Version, "targets": out}
	if install {
		result["dryRun"] = dry
	}
	return result, strings.Join(lines, "\n"), nil
}

func (c *client) replaceSkill(target skillTarget, source skillSource, present bool, save func() error) error {
	parent := filepath.Dir(target.Path)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(parent, ".nocobase-skill-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	staged, old := filepath.Join(temp, "new"), filepath.Join(temp, "old")
	if err := os.Mkdir(staged, 0755); err != nil {
		return err
	}
	hash, err := skillSnapshot(source.path, staged, c.skillTransform(source.name))
	if err != nil {
		return err
	}
	if hash != source.hash {
		return errors.New("packaged Skill changed during installation")
	}
	if present {
		if err := os.Rename(target.Path, old); err != nil {
			return err
		}
	}
	if err := os.Rename(staged, target.Path); err != nil {
		if present {
			return errors.Join(err, os.Rename(old, target.Path))
		}
		return err
	}
	if err := save(); err != nil {
		moveErr := os.Rename(target.Path, staged)
		if present && moveErr == nil {
			moveErr = os.Rename(old, target.Path)
		}
		if moveErr != nil {
			return fmt.Errorf("%w; could not restore Skill: %w", err, moveErr)
		}
		return err
	}
	return nil
}
