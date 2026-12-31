package skills

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
	"nocobase.local/server/internal/apierror"
)

const (
	maxFiles    = 200
	maxFile     = 5 << 20
	maxSkill    = 20 << 20
	maxMarkdown = 200 << 10
	maxUpload   = 25 << 20
)

var (
	skillName   = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	blobHash    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	scopeKey    = regexp.MustCompile(`^[a-z][A-Za-z0-9]{1,31}$`)
	frontMatter = regexp.MustCompile(`^\x{FEFF}?---[ \t]*\r?\n(?:(?s:(.*?))\r?\n)?---[ \t]*(?:\r?\n|$)`)
	frontKey    = regexp.MustCompile(`^(name|description)\s*:`)
)

func problem(status apierror.Status, reason, message string, metadata map[string]any) error {
	return apierror.New(apierror.Options{Status: status, Domain: "agents", Reason: reason, Message: message, Metadata: metadata})
}

func invalid(message string, metadata map[string]any) error {
	return problem(apierror.InvalidArgument, "INVALID_REQUEST", message, metadata)
}

func missing(what string) error {
	return problem(apierror.NotFoundStatus, strings.ReplaceAll(strings.ToUpper(what), " ", "_")+"_NOT_FOUND", what+" not found.", nil)
}

func conflict(revision int) error {
	return problem(apierror.Aborted, "REVISION_CONFLICT", "The skill was changed by someone else since you opened it. Reload it to see what changed, then make your change again.", map[string]any{"revision": revision})
}

func tooManyFiles() error {
	return invalid("A skill holds at most 200 files.", map[string]any{"reason": "SKILL_TOO_MANY_FILES"})
}

func tooLarge(path string) error {
	return invalid(path+" is larger than 5.0 MB.", map[string]any{"path": path, "reason": "tooLarge"})
}

func skillTooLarge() error {
	return invalid("A skill holds at most 20.0 MB in all.", map[string]any{"reason": "SKILL_TOO_LARGE"})
}

type fieldProblem struct {
	Field   string `json:"field"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Max     int    `json:"max,omitempty"`
}

func frontError(errors ...fieldProblem) error {
	first := errors[0]
	return invalid("SKILL.md: "+first.Message, map[string]any{"field": first.Field, "reason": first.Reason, "problems": errors})
}

func nameTaken(name string) error {
	return frontError(fieldProblem{"name", "taken", fmt.Sprintf("Another skill is named %s; choose another `name`.", name), 0})
}

func nameMismatch(name, folder string) error {
	return frontError(fieldProblem{"name", "mismatch", fmt.Sprintf("The front matter's name %s is not the name of the folder holding it, %s.", name, folder), 0})
}

type markdown struct {
	name, description, content string
	compatibility              *string
	metadata                   map[string]string
}

// JS string length counts UTF-16 code units.
func textLength(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xffff {
			n++
		}
	}
	return n
}

func parseMarkdown(content string) (markdown, []fieldProblem) {
	result := markdown{content: content, metadata: map[string]string{}}
	match := frontMatter.FindStringSubmatch(content)
	if match == nil {
		return result, []fieldProblem{{"frontMatter", "missing", "SKILL.md starts with YAML front matter between `---` lines, holding at least `name` and `description`.", 0}}
	}
	var doc yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(match[1]))
	if err := decoder.Decode(&doc); err != nil && err != io.EOF {
		return result, []fieldProblem{{"frontMatter", "yaml", "The front matter is not valid YAML.", 0}}
	}
	var next yaml.Node
	if decoder.Decode(&next) != io.EOF {
		return result, []fieldProblem{{"frontMatter", "yaml", "The front matter must be one YAML document.", 0}}
	}
	fields := map[string]*yaml.Node{}
	if len(doc.Content) > 0 && doc.Content[0].Tag != "!!null" {
		root := doc.Content[0]
		if root.Kind != yaml.MappingNode {
			return result, []fieldProblem{{"frontMatter", "notMapping", "The front matter is a mapping of keys, such as `name: my-skill`.", 0}}
		}
		for i := 0; i < len(root.Content); i += 2 {
			key := root.Content[i].Value
			if _, ok := fields[key]; ok {
				return result, []fieldProblem{{"frontMatter", "yaml", "The front matter contains a duplicate key.", 0}}
			}
			fields[key] = root.Content[i+1]
		}
	}
	var problems []fieldProblem
	text := func(field string, required, trim bool, max int) *string {
		node := yamlTarget(fields[field])
		p := fieldProblem{Field: field}
		switch {
		case node == nil || node.Tag == "!!null" || (required && node.Tag == "!!str" && (node.Value == "" || (trim && strings.TrimSpace(node.Value) == ""))):
			if !required {
				return nil
			}
			p.Reason, p.Message = "required", "Give the skill a `"+field+"`."
			if field == "description" {
				p.Message = "Give the skill a `description`: what it does and when to use it."
			}
		case node.Kind != yaml.ScalarNode || (node.Tag != "!!str" && node.Tag != "!!timestamp"):
			p.Reason, p.Message = "type", "`"+field+"` must be a string."
		case trim && strings.TrimSpace(node.Value) == "":
			p.Reason, p.Message = "empty", "`"+field+"` must not be empty."
		case max > 0 && textLength(node.Value) > max:
			p.Reason, p.Message, p.Max = "tooLong", fmt.Sprintf("`%s` is at most %d characters.", field, max), max
		case field == "name" && !skillName.MatchString(node.Value):
			p.Reason, p.Message = "pattern", "`name` uses lower-case letters, digits and single hyphens, and does not start or end with a hyphen."
		case field == "name" && !safePath(node.Value):
			p.Reason, p.Message = "pattern", "`name` must be usable as a skill directory."
		case strings.ContainsRune(node.Value, 0):
			p.Reason, p.Message = "type", "`"+field+"` must be text without NUL bytes."
		default:
			return &node.Value
		}
		problems = append(problems, p)
		return nil
	}
	if name := text("name", true, false, 64); name != nil {
		result.name = *name
	}
	if description := text("description", true, true, 1024); description != nil {
		result.description = strings.TrimSpace(*description)
	}
	text("license", false, true, 0)
	if compatibility := text("compatibility", false, true, 500); compatibility != nil {
		trimmed := strings.TrimSpace(*compatibility)
		result.compatibility = &trimmed
	}
	text("allowed-tools", false, true, 0)
	if node := yamlTarget(fields["metadata"]); node != nil && node.Tag != "!!null" {
		metadata := map[string]string{}
		if node.Kind == yaml.MappingNode {
			for i := 0; i < len(node.Content); i += 2 {
				key, val := node.Content[i].Value, yamlTarget(node.Content[i+1])
				if val == nil || val.Kind != yaml.ScalarNode || (val.Tag != "!!str" && val.Tag != "!!timestamp") {
					metadata = nil
					break
				}
				if _, ok := metadata[key]; ok {
					metadata = nil
					break
				}
				metadata[key] = val.Value
			}
		} else {
			metadata = nil
		}
		if metadata == nil {
			problems = append(problems, fieldProblem{"metadata", "type", "`metadata` must be a mapping of strings.", 0})
		} else {
			result.metadata = metadata
		}
	}
	return result, problems
}

func yamlTarget(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

func checkMarkdown(content string) (markdown, error) {
	if len(content) > maxMarkdown {
		return markdown{}, invalid("SKILL.md is larger than 200.0 KB.", map[string]any{"field": "content", "reason": "tooLarge"})
	}
	if !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
		return markdown{}, invalid("SKILL.md must be UTF-8 text.", map[string]any{"field": "content"})
	}
	result, problems := parseMarkdown(content)
	if len(problems) > 0 {
		return result, frontError(problems...)
	}
	return result, nil
}

func deliveredMarkdown(slug, description, content string) string {
	parsed, errors := parseMarkdown(content)
	if len(errors) == 0 && parsed.name == slug {
		return content
	}
	body := content
	var kept []string
	if match := frontMatter.FindStringSubmatch(content); match != nil {
		body = content[len(match[0]):]
		dropping := false
		for _, line := range strings.Split(strings.ReplaceAll(match[1], "\r\n", "\n"), "\n") {
			if frontKey.MatchString(line) {
				dropping = true
				continue
			}
			if dropping && strings.TrimLeft(line, " \t") != line && strings.TrimSpace(line) != "" {
				continue
			}
			dropping = false
			if strings.TrimSpace(line) != "" {
				kept = append(kept, line)
			}
		}
	}
	header := []string{"---", "name: " + slug, "description: " + string(jsonBytes(strings.Join(strings.Fields(description), " ")))}
	header = append(header, kept...)
	return strings.Join(header, "\n") + "\n---\n\n" + strings.TrimLeftFunc(body, func(r rune) bool { return strings.TrimSpace(string(r)) == "" })
}

func jsonBytes(value any) []byte {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	// All hash inputs consist of strings, booleans, and arrays.
	_ = encoder.Encode(value)
	return bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'})
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type manifestEntry struct {
	Path       string `json:"path"`
	BlobHash   string `json:"blobHash"`
	Size       int    `json:"size"`
	Executable bool   `json:"executable"`
	Text       bool   `json:"text"`
}

func orderedManifest(entries []manifestEntry) []manifestEntry {
	sorted := slices.Clone(entries)
	order := collate.New(language.English)
	slices.SortStableFunc(sorted, func(a, b manifestEntry) int { return order.CompareString(a.Path, b.Path) })
	return sorted
}

func versionHash(content string, entries []manifestEntry) string {
	files := make([][3]any, 0, len(entries))
	for _, entry := range orderedManifest(entries) {
		files = append(files, [3]any{entry.Path, entry.BlobHash, entry.Executable})
	}
	// JSON.stringify preserves Unicode line separators as UTF-8. Go's JSON
	// encoder escapes them even with EscapeHTML disabled.
	encoded := jsonBytes([2]any{content, files})
	position := bytes.Index(encoded, []byte(`\u202`))
	if position < 0 {
		return hashBytes(encoded)
	}
	for position > 0 && encoded[position-1] == '\\' {
		position--
	}
	for i := position; i < len(encoded); i++ {
		if encoded[i] == '\\' && i+1 < len(encoded) {
			if rest := encoded[i+1:]; bytes.HasPrefix(rest, []byte("u2028")) || bytes.HasPrefix(rest, []byte("u2029")) {
				encoded[position], encoded[position+1], encoded[position+2] = 0xe2, 0x80, 0xa8+(rest[4]-'8')
				position += 3
				i += 5
				continue
			}
			encoded[position] = encoded[i]
			position++
			i++
		}
		encoded[position] = encoded[i]
		position++
	}
	return hashBytes(encoded[:position])
}

func isText(data []byte) bool { return utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 }

func safePath(path string) bool {
	if !utf8.ValidString(path) || textLength(path) > 255 || strings.ContainsAny(path, "\\:<>\"|?*") {
		return false
	}
	for _, r := range path {
		if r < 32 || r == 127 {
			return false
		}
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || strings.HasSuffix(part, ".") || part != strings.TrimSpace(part) {
			return false
		}
		base, _, _ := strings.Cut(strings.ToUpper(part), ".")
		switch strings.TrimSpace(base) {
		case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³":
			return false
		}
	}
	return true
}

func filePathProblem(path string, others []string) string {
	if path == "" {
		return "required"
	}
	if !safePath(path) || strings.EqualFold(path, "SKILL.md") || strings.HasPrefix(strings.ToLower(path), "skill.md/") {
		return "invalid"
	}
	a := strings.ToLower(norm.NFC.String(path))
	for _, other := range others {
		b := strings.ToLower(norm.NFC.String(other))
		if a == b {
			return "duplicate"
		}
		if strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
			return "conflict"
		}
	}
	return ""
}
