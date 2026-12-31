package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type runSkill struct {
	Slug    string `json:"slug"`
	Version string `json:"version"`
	Hash    string `json:"hash"`
}

type skillBundle struct {
	runSkill
	Files []struct {
		Path       string `json:"path"`
		Content    string `json:"content"`
		Encoding   string `json:"encoding"`
		Executable bool   `json:"executable"`
	} `json:"files"`
}

func (w *workspace) installSkills(ctx context.Context, api apiClient, o offer) error {
	if len(o.Skills) == 0 {
		return nil
	}
	if len(o.Skills) > 100 {
		return errors.New("too many skill bundles")
	}
	root, err := os.OpenRoot(w.temp)
	if err != nil {
		return err
	}
	defer root.Close()
	w.skills = filepath.Join(w.temp, "skills")
	seen := map[string]bool{}
	budget := 32 << 20
	for _, skill := range o.Skills {
		if !namePattern.MatchString(skill.Slug) || skill.Version == "" || skill.Hash == "" || seen[skill.Slug] {
			return errors.New("invalid skill identity")
		}
		seen[skill.Slug] = true
		var bundle skillBundle
		// Construct the leased endpoint locally. A payload cannot choose where a runner key is sent.
		if err := retry(ctx, func(c context.Context) error {
			return api.call(c, http.MethodGet, o.route()+"skills/"+url.PathEscape(skill.Slug), nil, &bundle)
		}); err != nil {
			return err
		}
		if bundle.runSkill != skill || len(bundle.Files) == 0 || len(bundle.Files) > 2000 {
			return errors.New("invalid skill bundle identity or file count")
		}
		hasDocument := false
		for _, f := range bundle.Files {
			if !fs.ValidPath(f.Path) || f.Path == "." || strings.ContainsAny(f.Path, `\:`) || len(f.Path) > 1024 {
				return errors.New("invalid skill bundle file path")
			}
			hasDocument = hasDocument || f.Path == "SKILL.md"
			target := filepath.Join("skills", skill.Slug, filepath.FromSlash(f.Path))
			if err := root.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return err
			}
			if err := writeSkillFile(root, target, f.Content, f.Encoding, f.Executable, &budget); err != nil {
				return err
			}
		}
		if !hasDocument {
			return errors.New("skill bundle has no SKILL.md")
		}
	}
	return nil
}

func writeSkillFile(root *os.Root, path, content, encoding string, executable bool, budget *int) error {
	var binary []byte
	size := len(content)
	switch encoding {
	case "":
	case "base64":
		var err error
		binary, err = base64.StdEncoding.DecodeString(content)
		if err != nil {
			return err
		}
		size = len(binary)
	default:
		return errors.New("unknown skill bundle encoding")
	}
	if size > *budget {
		return errors.New("skill bundle data exceeds limit")
	}
	*budget -= size
	mode := os.FileMode(0600)
	if executable {
		mode = 0700
	}
	file, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if encoding == "base64" {
		_, err = file.Write(binary)
	} else {
		_, err = file.WriteString(content)
	}
	return errors.Join(err, file.Close())
}
