package knowledge

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

type Chunking struct {
	HeadingDepth int `json:"headingDepth"`
	Target       int `json:"target"`
	Max          int `json:"max"`
}

var defaultChunking = Chunking{3, 1200, 2000}
var fencePattern = regexp.MustCompile("^[ \\t]{0,3}(`{3,}|~{3,})")
var headingPattern = regexp.MustCompile(`^[ \t]{0,3}(#{1,6})\s+(.*?)\s*#*\s*$`)
var spacesPattern = regexp.MustCompile(`-+`)

func chars(text string) int {
	n := 0
	for _, ch := range text {
		n++
		if ch > 0xffff {
			n++
		}
	}
	return n
}
func anchorOf(text string) string {
	value := strings.Map(func(ch rune) rune {
		if unicode.IsSpace(ch) {
			return '-'
		}
		if unicode.IsLetter(ch) || unicode.IsNumber(ch) || ch == '-' {
			return unicode.ToLower(ch)
		}
		return -1
	}, strings.TrimSpace(text))
	value = strings.Trim(spacesPattern.ReplaceAllString(value, "-"), "-")
	if value == "" {
		return "section"
	}
	return value
}

type block struct {
	start, end int
	text       string
}
type chunk struct {
	block
	path   []string
	anchor string
}

func chunkMarkdown(content string, c Chunking) []chunk {
	lines := strings.Split(content, "\n")
	type section struct {
		start  int
		path   []string
		anchor string
	}
	type heading struct {
		level int
		text  string
	}
	headings := []heading{}
	sections := []section{{1, []string{}, ""}}
	seen := map[string]int{}
	var fence string
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		lines[i] = line
		opened := fencePattern.FindStringSubmatch(line)
		if len(opened) > 0 {
			mark := opened[1]
			if fence == "" {
				fence = mark
			} else if mark[0] == fence[0] && len(mark) >= len(fence) {
				fence = ""
			}
			continue
		}
		if fence != "" {
			continue
		}
		match := headingPattern.FindStringSubmatch(line)
		if len(match) == 0 {
			continue
		}
		text := strings.TrimSpace(match[2])
		if text == "" {
			continue
		}
		base := anchorOf(text)
		seen[base]++
		anchor := base
		if seen[base] > 1 {
			anchor += "-" + strconv.Itoa(seen[base])
		}
		level := len(match[1])
		if level > c.HeadingDepth {
			continue
		}
		for len(headings) > 0 && headings[len(headings)-1].level >= level {
			headings = headings[:len(headings)-1]
		}
		headings = append(headings, heading{level, text})
		path := make([]string, len(headings))
		for j, heading := range headings {
			path[j] = heading.text
		}
		sections = append(sections, section{i + 1, path, anchor})
	}
	result := []chunk{}
	for i, section := range sections {
		end := len(lines)
		if i+1 < len(sections) {
			end = sections[i+1].start - 1
		}
		start := section.start
		lineSet := lines[start-1 : end]
		text := strings.TrimSpace(strings.Join(lineSet, "\n"))
		if text == "" {
			continue
		}
		parts := []block{{start, end, text}}
		if chars(text) > c.Max {
			parts = pack(blocks(lineSet, start), c)
		}
		for _, b := range parts {
			for b.end > b.start && strings.TrimSpace(lines[b.end-1]) == "" {
				b.end--
			}
			b.text = strings.TrimSpace(b.text)
			if b.text != "" {
				result = append(result, chunk{b, section.path, section.anchor})
			}
		}
	}
	return result
}

func blocks(lines []string, first int) []block {
	var result []block
	start := -1
	fence := ""
	close := func(end int) {
		if start < 0 {
			return
		}
		result = append(result, block{first + start, first + end, strings.Join(lines[start:end+1], "\n")})
		start = -1
	}
	for i, line := range lines {
		opening := fencePattern.FindStringSubmatch(line)
		if fence != "" {
			if len(opening) > 0 && opening[1][0] == fence[0] && len(opening[1]) >= len(fence) {
				fence = ""
				close(i)
			}
			continue
		}
		if len(opening) > 0 {
			close(i - 1)
			start = i
			fence = opening[1]
			continue
		}
		line = strings.TrimSpace(line)
		if line == "" {
			close(i - 1)
			continue
		}
		if start >= 0 && strings.HasPrefix(line, "|") && !strings.HasPrefix(strings.TrimSpace(lines[i-1]), "|") {
			close(i - 1)
		}
		if start < 0 {
			start = i
		}
	}
	close(len(lines) - 1)
	return result
}

func pack(blocks []block, c Chunking) []block {
	packed := []block{}
	for _, b := range blocks {
		if len(packed) > 0 {
			prior := &packed[len(packed)-1]
			count := chars(prior.text)
			if count < c.Target && count+2+chars(b.text) <= c.Max {
				prior.text += "\n\n" + b.text
				prior.end = b.end
				continue
			}
		}
		packed = append(packed, b)
	}
	return packed
}

func chunkingOf(raw any) (Chunking, bool) {
	data, ok := raw.(map[string]any)
	if !ok || len(data) != 3 {
		return Chunking{}, false
	}
	depth, e1 := numberField(data, "headingDepth", 1)
	target, e2 := numberField(data, "target", 200)
	maximum, e3 := numberField(data, "max", target)
	return Chunking{depth, target, maximum}, e1 == nil && e2 == nil && e3 == nil && depth <= 3 && maximum <= 8000
}

func (r *request) chunkDefaults() Chunking {
	if defaults, ok := chunkingOf(r.s.h.Config.Setting("knowledge.chunking").Value); ok {
		return defaults
	}
	return defaultChunking
}
func (r *request) replaceChunks(doc, space record, version int, text string) error {
	settings, _ := space["settings"].(map[string]any)
	options, ok := chunkingOf(settings["chunking"])
	if !ok {
		options = r.chunkDefaults()
	}
	if _, err := r.db.ExecContext(r.ctx, `DELETE FROM "kb_chunks" WHERE "doc_id"=?`, doc["id"]); err != nil {
		return err
	}
	for i, c := range chunkMarkdown(text, options) {
		id, err := r.persistentID()
		if err != nil {
			return err
		}
		row := record{"id": id, "docId": doc["id"], "spaceId": space["id"], "version": version, "ordinal": i, "headingPath": c.path, "anchor": nilIfEmpty(truncate(c.anchor, 200)), "lineStart": c.start, "lineEnd": c.end, "text": c.text, "charCount": chars(c.text), "hash": checksum(c.text), "aclKey": doc["aclKey"]}
		if _, err := set(r.ctx, r.db, "kb_chunks", "", row); err != nil {
			return err
		}
	}
	return r.indexChange(str(doc["id"]), str(space["id"]), doc["archivedAt"] != nil, false)
}
