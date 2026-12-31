package skills

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"strings"
	"time"
)

func invalidArchive() error {
	return invalid("The zip archive is damaged or contains unsupported entries.", map[string]any{"reason": "SKILL_ARCHIVE_INVALID"})
}

// Read bounded records in memory. Imported contents never touch filesystem paths
// from the archive, and non-regular files can never be delivered to a runner.
func readArchive(data []byte) (markdown, []filePlan, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return markdown{}, nil, invalidArchive()
	}
	var entries []*zip.File
	var unpacked uint64
	paths := map[string]bool{}
	for _, entry := range zr.File {
		name := strings.TrimSuffix(entry.Name, "/")
		if !safePath(name) || entry.Flags&1 != 0 {
			return markdown{}, nil, invalidArchive()
		}
		if entry.Mode().IsDir() && strings.HasSuffix(entry.Name, "/") {
			continue
		}
		if !entry.Mode().IsRegular() || (entry.Method != zip.Store && entry.Method != zip.Deflate) {
			return markdown{}, nil, invalidArchive()
		}
		if entry.UncompressedSize64 > maxSkill+maxMarkdown-unpacked {
			return markdown{}, nil, skillTooLarge()
		}
		unpacked += entry.UncompressedSize64
		if strings.HasPrefix(name, "__MACOSX/") || strings.Contains("/"+name+"/", "/.DS_Store/") {
			continue
		}
		if paths[name] {
			return markdown{}, nil, invalidArchive()
		}
		paths[name] = true
		entries = append(entries, entry)
		if len(entries) > maxFiles+1 {
			return markdown{}, nil, tooManyFiles()
		}
	}
	var folder string
	if !paths["SKILL.md"] && len(entries) > 0 {
		folder, _, _ = strings.Cut(entries[0].Name, "/")
		for name := range paths {
			if !strings.HasPrefix(name, folder+"/") {
				folder = ""
				break
			}
		}
	}
	mdName := "SKILL.md"
	if folder != "" {
		mdName = folder + "/" + mdName
	}
	if !paths[mdName] {
		return markdown{}, nil, invalid("The archive has no SKILL.md at its root or in its single top folder.", map[string]any{"reason": "SKILL_FILE_MISSING"})
	}
	var content string
	var manifest []manifestEntry
	dataByPath := map[string][]byte{}
	var relative []string
	total := 0
	for _, entry := range entries {
		path := entry.Name
		limit := maxMarkdown
		if path != mdName {
			if folder != "" {
				path = strings.TrimPrefix(path, folder+"/")
			}
			if why := filePathProblem(path, relative); why != "" {
				return markdown{}, nil, invalid("The file path "+path+" is "+why+".", map[string]any{"path": path, "reason": why})
			}
			relative = append(relative, path)
			limit = maxFile
		}
		if entry.UncompressedSize64 > uint64(limit) {
			if entry.Name == mdName {
				return markdown{}, nil, invalid("SKILL.md is larger than 200.0 KB.", map[string]any{"field": "content", "reason": "tooLarge"})
			}
			return markdown{}, nil, tooLarge(path)
		}
		total += int(entry.UncompressedSize64)
		if total > maxSkill {
			return markdown{}, nil, skillTooLarge()
		}
		f, err := entry.Open()
		if err != nil {
			return markdown{}, nil, invalidArchive()
		}
		data, err := io.ReadAll(io.LimitReader(f, int64(entry.UncompressedSize64)+1))
		closeErr := f.Close()
		if err != nil || closeErr != nil || len(data) != int(entry.UncompressedSize64) {
			return markdown{}, nil, invalidArchive()
		}
		if entry.Name == mdName {
			if !isText(data) {
				return markdown{}, nil, invalidArchive()
			}
			content = string(data)
		} else {
			manifest = append(manifest, manifestEntry{Path: path, Size: len(data), Executable: entry.Mode().Perm()&0111 != 0})
			dataByPath[path] = data
		}
	}
	checked, err := checkMarkdown(content)
	if err != nil {
		return markdown{}, nil, err
	}
	if folder != "" && checked.name != folder {
		return markdown{}, nil, nameMismatch(checked.name, folder)
	}
	plans := make([]filePlan, 0, len(manifest))
	for _, entry := range orderedManifest(manifest) {
		plans = append(plans, filePlan{entry, dataByPath[entry.Path], true})
	}
	return checked, plans, nil
}

func (s service) archive(skill skillRow, v versionRow) (string, []byte, error) {
	if !skillName.MatchString(skill.slug) || !safePath(skill.slug) {
		return "", nil, invalidArchive()
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	add := func(path string, data []byte, executable bool) error {
		header := &zip.FileHeader{Name: skill.slug + "/" + path, Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
		header.SetMode(0644)
		if executable {
			header.SetMode(0755)
		}
		file, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = file.Write(data)
		return err
	}
	if err := add("SKILL.md", []byte(deliveredMarkdown(skill.slug, v.description, v.content)), false); err != nil {
		return "", nil, err
	}
	for _, entry := range orderedManifest(v.manifest) {
		data, err := s.readBlob(entry.BlobHash, entry.Size)
		if err != nil {
			return "", nil, err
		}
		if err = add(entry.Path, data, entry.Executable); err != nil {
			return "", nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("%s-v%d.zip", skill.slug, v.number), out.Bytes(), nil
}
