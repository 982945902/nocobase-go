package runner

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
)

type runMount struct {
	Name   string `json:"name"`
	Hash   string `json:"hash"`
	Target string `json:"target"`
	Note   string `json:"note"`
}

type mountBundle struct {
	Name  string `json:"name"`
	Hash  string `json:"hash"`
	Files []struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"files"`
}

func (w *workspace) installMounts(ctx context.Context, api apiClient, o offer) error {
	if len(o.Mounts) == 0 {
		return nil
	}
	if len(o.Mounts) > 40 {
		return errors.New("too many mounted bundles")
	}
	root, err := os.OpenRoot(w.private)
	if err != nil {
		return err
	}
	defer root.Close()
	temp, err := os.OpenRoot(w.temp)
	if err != nil {
		return err
	}
	defer temp.Close()
	seen := map[string]bool{}
	budget := 32 << 20
	for _, mount := range o.Mounts {
		if !namePattern.MatchString(mount.Name) || len(mount.Name) > 32 || mount.Hash == "" || len(mount.Hash) > 128 || seen[mount.Name] {
			return errors.New("invalid mount identity")
		}
		if err := w.reservePath(mount.Target, false); err != nil {
			return err
		}
		seen[mount.Name] = true
		var bundle mountBundle
		if err := retry(ctx, func(c context.Context) error {
			return api.call(c, http.MethodGet, o.route()+"mounts/"+url.PathEscape(mount.Name), nil, &bundle)
		}); err != nil {
			return err
		}
		if bundle.Name != mount.Name || bundle.Hash != mount.Hash || len(bundle.Files) > 2000 {
			return errors.New("mount bundle does not match the claim")
		}
		stage := "mount-" + mount.Name
		if err := temp.Mkdir(stage, 0700); err != nil {
			return err
		}
		for _, file := range bundle.Files {
			if !validRelative(file.Path) {
				return errors.New("invalid mount file path")
			}
			path := filepath.Join(stage, filepath.FromSlash(file.Path))
			if err := temp.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			if err := writeSkillFile(temp, path, file.Content, "", false, &budget); err != nil {
				return err
			}
		}
		target := filepath.FromSlash(mount.Target)
		if _, err := safeWorkDir(root, filepath.Dir(target)); err != nil {
			return err
		}
		source := filepath.Join(filepath.Base(w.temp), stage)
		backup := source + "-prior"
		old := false
		if info, err := root.Lstat(target); err == nil {
			if !info.IsDir() {
				return errors.New("mount target must be a managed directory")
			}
			if err := root.Rename(target, backup); err != nil {
				return err
			}
			old = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Rename(source, target); err != nil {
			if old {
				return errors.Join(err, root.Rename(backup, target))
			}
			return err
		}
		note := filepath.Join(w.private, mount.Target)
		if mount.Note != "" {
			note += ": " + mount.Note
		}
		w.notes = append(w.notes, note)
	}
	return nil
}
