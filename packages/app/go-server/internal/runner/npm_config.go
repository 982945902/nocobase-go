package runner

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	npmDirEnv     = "NOCOBASE_RUNNER_NPM_DIR"
	npmHandledEnv = "NOCOBASE_RUNNER_NPM_HANDLED"
	npmTailSize   = 256 << 10
)

func npmRepository(ctx context.Context, cwd, registry string) (string, npmProject) {
	var project npmProject
	git, err := localGit(Settings{})
	if err != nil {
		return cwd, project
	}
	list := func(dir string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, git.bin, append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		cmd.Env = git.env
		cmd.Dir = dir
		buf, err := cmd.Output()
		return string(buf), err
	}
	top, err := list(cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return cwd, project
	}
	top = strings.TrimSpace(top)
	files, err := list(top, "ls-files", "-z", "--", ":(glob)**/.npmrc", ":(glob)**/package.json")
	if err != nil {
		return top, project
	}
	root, err := os.OpenRoot(top)
	if err != nil {
		return top, project
	}
	defer root.Close()
	packages := map[string]bool{".": true}
	var configs []string
	for file := range strings.SplitSeq(files, "\x00") {
		switch filepath.Base(file) {
		case "package.json":
			packages[filepath.Dir(file)] = true
		case ".npmrc":
			configs = append(configs, file)
		}
	}
	for _, name := range configs {
		if !packages[filepath.Dir(name)] {
			continue
		}
		if info, err := root.Lstat(name); err == nil && info.Mode().IsRegular() {
			if data, err := root.ReadFile(name); err == nil {
				project.filter(string(data), registry)
			}
		}
	}
	return top, project
}

func npmEnv(env []string, key, fallback string) string {
	for _, v := range env {
		k, val, _ := strings.Cut(v, "=")
		if strings.EqualFold(k, key) {
			return val
		}
	}
	return fallback
}

func npmConfig(dir, bin, binary, registry, token string, scope bool) ([]string, error) {
	env := os.Environ()
	user := npmEnv(env, "npm_config_userconfig", filepath.Join(os.Getenv("HOME"), ".npmrc"))
	prefix := npmEnv(env, "npm_config_prefix", filepath.Dir(filepath.Dir(binary)))
	global := npmEnv(env, "npm_config_globalconfig", filepath.Join(prefix, "etc", "npmrc"))
	read := func(path string) (string, bool, error) {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return "", false, err
		}
		var p npmProject
		clean, masked := p.filter(string(data), registry)
		return clean, masked, nil
	}
	content, _, err := read(user)
	if err != nil {
		return nil, err
	}
	if scope {
		content += "\n@nocobase:registry=" + registry
	}
	if token != "" {
		content += "\n" + npmPrefix(registry) + ":_authToken=" + token
	}
	userFile := filepath.Join(dir, "npmrc")
	if err = os.WriteFile(userFile, []byte(content+"\n"), 0600); err != nil {
		return nil, err
	}
	env = slices.DeleteFunc(env, func(v string) bool {
		key, _, _ := strings.Cut(v, "=")
		switch strings.ToLower(key) {
		case "npm_config_userconfig", "pnpm_config_userconfig", "pnpm_config_npmrc_auth_file", "npm_config_logs_dir", "npm_config_logs_max":
			return true
		}
		return false
	})
	env = append(env, "NPM_CONFIG_USERCONFIG="+userFile, "pnpm_config_npmrc_auth_file="+userFile)
	if bin != "pnpm" {
		clean, masked, err := read(global)
		if err != nil {
			return nil, err
		}
		if masked {
			path := filepath.Join(dir, "globalnpmrc")
			if err = os.WriteFile(path, []byte(clean+"\n"), 0600); err != nil {
				return nil, err
			}
			env = slices.DeleteFunc(env, func(v string) bool {
				k, _, _ := strings.Cut(v, "=")
				return strings.EqualFold(k, "npm_config_globalconfig")
			})
			env = append(env, "NPM_CONFIG_GLOBALCONFIG="+path)
		}
		logs := filepath.Join(dir, "logs")
		if err = os.Mkdir(logs, 0700); err != nil {
			return nil, err
		}
		return append(env, "NPM_CONFIG_LOGS_DIR="+logs, "NPM_CONFIG_LOGS_MAX=10"), nil
	}
	home := os.Getenv("XDG_CONFIG_HOME")
	if home == "" {
		home = filepath.Join(os.Getenv("HOME"), ".config")
		if runtime.GOOS == "darwin" {
			home = filepath.Join(os.Getenv("HOME"), "Library", "Preferences")
		}
	}
	source := filepath.Join(home, "pnpm")
	clean := map[string]string{}
	masked := false
	for _, file := range []string{"auth.ini", "rc"} {
		value, changed, err := read(filepath.Join(source, file))
		if err != nil {
			return nil, err
		}
		clean[file] = value + "\n"
		masked = masked || changed
	}
	if !masked {
		return env, nil
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return nil, err
	}
	dest := filepath.Join(dir, "xdg", "pnpm")
	if err = os.MkdirAll(dest, 0700); err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		text, ok := clean[name]
		data := []byte(text)
		if !ok {
			data, err = os.ReadFile(filepath.Join(source, name))
			if err != nil {
				return nil, err
			}
		}
		if err = os.WriteFile(filepath.Join(dest, name), data, 0600); err != nil {
			return nil, err
		}
	}
	env = slices.DeleteFunc(env, func(pair string) bool { return strings.HasPrefix(pair, "XDG_CONFIG_HOME=") })
	return append(env, "XDG_CONFIG_HOME="+filepath.Dir(dest)), nil
}

func npmLogRefused(dir, registry string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	files, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	n := 0
	for _, entry := range slices.Backward(files) {
		if !strings.HasSuffix(entry.Name(), "-debug-0.log") {
			continue
		}
		n++
		if n > 10 {
			break
		}
		before, err := root.Lstat(entry.Name())
		if err != nil || !before.Mode().IsRegular() {
			continue
		}
		file, err := root.Open(entry.Name())
		if err != nil {
			continue
		}
		actual, err := file.Stat()
		if err != nil || !os.SameFile(before, actual) {
			file.Close()
			continue
		}
		tail, err := io.ReadAll(io.NewSectionReader(file, max(0, actual.Size()-npmTailSize), npmTailSize))
		file.Close()
		if err == nil && npmDenied(string(tail), registry, npmDebug) {
			return true
		}
	}
	return false
}
