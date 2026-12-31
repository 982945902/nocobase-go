package runner

import (
	"context"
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

type policyPatterns []string

func (p *policyPatterns) UnmarshalJSON(data []byte) error {
	var patterns []string
	if err := json.Unmarshal(data, &patterns); err != nil || patterns == nil || len(patterns) > 200 {
		return errors.New("invalid runner policy list")
	}
	for _, pattern := range patterns {
		if pattern == "" || len(pattern) > 500 {
			return errors.New("invalid runner policy pattern")
		}
	}
	*p = patterns
	return nil
}

type policyRule struct {
	Directories *directoryGrant `json:"directories"`
	Agents      policyPatterns  `json:"agents"`
	Subjects    policyPatterns  `json:"subjects"`
	Repos       policyPatterns  `json:"repos"`
	Build       *bool           `json:"build"`
	Isolation   json.RawMessage `json:"isolation"`
}

type policyFile struct {
	policyRule
	Apps map[string]policyRule `json:"apps"`
}

func (s Store) policy(key string) (policyRule, error) {
	f, err := os.Open(filepath.Join(s.Home, "policy.json"))
	if errors.Is(err, os.ErrNotExist) {
		return policyRule{}, nil
	}
	if err != nil {
		return policyRule{}, err
	}
	defer f.Close()
	var p *policyFile
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || p == nil || dec.Decode(new(any)) != io.EOF {
		return policyRule{}, errors.New("invalid runner policy file")
	}
	rule := p.policyRule
	if rule.Directories != nil {
		return policyRule{}, errors.New("directory grants must be application-specific")
	}
	app := p.Apps[key]
	rule.Directories = app.Directories
	if app.Agents != nil {
		rule.Agents = app.Agents
	}
	if app.Subjects != nil {
		rule.Subjects = app.Subjects
	}
	if app.Repos != nil {
		rule.Repos = app.Repos
	}
	if app.Build != nil {
		rule.Build = app.Build
	}
	if len(app.Isolation) != 0 {
		rule.Isolation = app.Isolation
	}
	return rule, nil
}

func (p policyRule) buildAllowed() bool {
	if p.Build != nil && !*p.Build {
		return false
	}
	if len(p.Isolation) == 0 {
		return true
	}
	var isolation struct {
		Mode string `json:"mode"`
	}
	return json.Unmarshal(p.Isolation, &isolation) == nil && isolation.Mode == "none"
}

func (p policyRule) report() fields {
	result := fields{}
	for key, list := range map[string]policyPatterns{"agents": p.Agents, "subjects": p.Subjects, "repos": p.Repos} {
		if list != nil {
			result[key] = list
		}
	}
	return result
}

func matches(patterns policyPatterns, values ...string) bool {
	if patterns == nil {
		return true
	}
	for _, pattern := range patterns {
		re := regexp.MustCompile("(?s)^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$")
		for _, value := range values {
			if value != "" && re.MatchString(value) {
				return true
			}
		}
	}
	return false
}

func workspaceName(label, key string) string {
	sum := sha256.Sum256([]byte(key))
	label = safeName(label)
	return fmt.Sprintf("%s-%x", label[:min(len(label), 36)], sum[:16])
}

type workspaceRequest struct {
	Key          string          `json:"key"`
	SessionScope string          `json:"sessionScope"`
	Clean        bool            `json:"clean"`
	ReadOnly     bool            `json:"readOnly"`
	Dirs         []workspaceDir  `json:"dirs"`
	Git          json.RawMessage `json:"git"`
	Env          []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"env"`
	Passthrough []string `json:"passthrough"`
}

type workspace struct {
	primary    string
	localDirs  map[string]string
	store      Store
	path       string
	temp       string
	skills     string
	credential string
	git        gitClient
	repos      []checkedRepo
	notes      []string
	pending    []preparation
	lock       *os.File
	setup      *os.File
	private    string
	reserved   []string
	env        []string
	secrets    []string
	redact     *strings.Replacer
	cleanup    []func() error
}

func (w *workspace) close() error {
	var err error
	for i := len(w.cleanup) - 1; i >= 0; i-- {
		err = errors.Join(err, w.cleanup[i]())
	}
	w.cleanup = nil
	w.finishSetup()
	if w.lock != nil {
		err = errors.Join(err, w.lock.Close())
		w.lock = nil
	}
	return err
}

func reservedEnv(name string) bool {
	n := strings.ToUpper(name)
	if slices.Contains([]string{"PATH", "HOME", "TMPDIR", "TMP", "TEMP", "PWD", "SHELL", "ENV", "BASH_ENV", "SSH_AUTH_SOCK", "SSH_AGENT_PID", "SSH_ASKPASS", "AGENT_RUN_CREDENTIALS", "NODE_OPTIONS", "PYTHONPATH", "RUBYOPT", "PERL5OPT", "GCONV_PATH"}, n) {
		return true
	}
	for _, prefix := range []string{"LD_", "DYLD_", "GIT_", "NOCOBASE_RUNNER_", "NOCOBASE_RUN_TOKEN", "NOCOBASE_RUNNER_KEY"} {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

func (s Store) ensureWork() error {
	if err := privateDir(s.Home); err != nil {
		return err
	}
	home, err := filepath.EvalSymlinks(s.Home)
	if err != nil {
		return err
	}
	// Resolve the existing ancestor before creating or chmod'ing any work path.
	ancestor := s.Work
	var suffix []string
	for {
		actual, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			work := filepath.Join(append([]string{actual}, suffix...)...)
			if within(home, work) || within(work, home) {
				return errors.New("runner state and work directories must be separate")
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return err
		}
		suffix = append([]string{filepath.Base(ancestor)}, suffix...)
		ancestor = parent
	}
	return privateDir(s.Work)
}

func (s Store) executablePath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("executable path must be absolute")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	for _, managed := range []string{s.Home, s.Work} {
		base, err := filepath.EvalSymlinks(managed)
		if err != nil {
			return "", err
		}
		if within(base, resolved) {
			return "", errors.New("executable path is inside runner state or workspaces")
		}
	}
	return resolved, nil
}

func (s Store) prepare(ctx context.Context, app Registration, p Plugin, o offer) (_ *workspace, retErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := o.Workspace.Key
	if key == "" {
		key = o.Subject.Key
	}
	if key == "" {
		return nil, errors.New("workspace key is missing")
	}
	w := &workspace{store: s}
	if err := w.authorizeDirectories(app, o.Workspace.Dirs); err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			_ = w.close()
		}
	}()
	root, err := os.OpenRoot(s.Work)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	appDir := workspaceName(app.Key, app.Server)
	if err := root.MkdirAll(appDir, 0700); err != nil {
		return nil, err
	}
	if info, err := root.Lstat(appDir); err != nil || !info.IsDir() {
		return nil, errors.New("invalid application workspace directory")
	}
	rel := filepath.Join(appDir, workspaceName(key, key)+".task")
	if err := w.acquireWorkspace(ctx, root, rel, o); err != nil {
		return nil, err
	}
	if err := root.MkdirAll(rel, 0700); err != nil {
		return nil, err
	}
	if info, err := root.Lstat(rel); err != nil || !info.IsDir() {
		return nil, errors.New("invalid managed workspace directory")
	}
	w.path = filepath.Join(s.Work, rel)
	if err := s.recordWorkspace(app, key, rel, o); err != nil {
		return nil, err
	}
	if len(o.Workspace.Dirs) == 0 {
		w.finishSetup()
	}
	base := filepath.Join(s.Home, "runs", "private")
	if err := privateDir(base); err != nil {
		return nil, err
	}
	rec := workRecord{Key: app.Key, Runner: app.RunnerID, ID: o.Run.ID, Attempt: o.Run.Attempt}
	w.private = s.privateWork(rec.name())
	if err = os.Mkdir(w.private, 0700); err != nil {
		return nil, err
	}
	w.cleanup = append(w.cleanup, func() error { return os.RemoveAll(w.private) })
	w.temp = filepath.Join(w.private, ".runner-tmp")
	if err := os.Mkdir(w.temp, 0700); err != nil {
		return nil, err
	}
	home := filepath.Join(w.private, ".runner-home")
	if err := os.Mkdir(home, 0700); err != nil {
		return nil, err
	}
	env := map[string]string{"PATH": trustedPath(), "TMPDIR": w.temp, "TEMP": w.temp, "TMP": w.temp, "HOME": home}
	if os.PathSeparator == '\\' {
		env["SystemRoot"] = os.Getenv("SystemRoot")
	}
	for _, name := range p.PassEnv {
		if reservedEnv(name) {
			continue
		}
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
			w.secrets = append(w.secrets, value)
		}
	}
	for _, v := range o.Workspace.Env {
		if !envPattern.MatchString(v.Name) || reservedEnv(v.Name) || strings.ContainsRune(v.Value, 0) {
			return nil, errors.New("invalid or reserved application environment variable")
		}
		env[v.Name] = v.Value
		w.secrets = append(w.secrets, v.Value)
	}
	for _, name := range o.Workspace.Passthrough {
		value, ok := app.Variables[name]
		if !ok {
			value, ok = env[name]
		}
		if !ok || !envPattern.MatchString(name) || reservedEnv(name) || strings.ContainsRune(value, 0) {
			return nil, errors.New("required local environment variable is unavailable")
		}
		env[name] = value
		w.secrets = append(w.secrets, value)
	}
	if o.CLI.Name != "" {
		if err := s.prepareCLI(w, app, o, env); err != nil {
			return nil, err
		}
	}
	for name, value := range env {
		w.env = append(w.env, name+"="+value)
	}
	return w, nil
}

func (s Store) prepareCLI(w *workspace, app Registration, o offer, env map[string]string) error {
	name := o.CLI.Name
	file := o.CLI.Credential.File
	if !namePattern.MatchString(name) || file != "."+name+"/run.json" {
		return errors.New("invalid application CLI identity or credential path")
	}
	binary := app.CLI[name]
	if binary == "" {
		if o.CLI.Package.Kind != "preinstalled" {
			return errCLIUnavailable
		}
		var err error
		binary, err = exec.LookPath(name)
		if err != nil {
			return errCLIUnavailable
		}
	}
	binary, err := s.executablePath(binary)
	if err != nil {
		return errCLIUnavailable
	}
	content := o.CLI.Credential.Content
	token, ok := content["token"].(string)
	if !ok || token == "" || content["runId"] != o.Run.ID {
		return errors.New("invalid run-scoped CLI credential")
	}
	content["server"] = app.Server
	content["manifestUrl"] = app.Server + "/api/cli/manifest"
	w.secrets = append(w.secrets, token)
	w.credential = filepath.Join(w.private, filepath.FromSlash(file))
	if err := os.Mkdir(filepath.Dir(w.credential), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(w.credential, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err = errors.Join(json.NewEncoder(f).Encode(content), f.Close()); err != nil {
		return err
	}
	bin := filepath.Join(w.temp, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		return err
	}
	launcher := filepath.Join(bin, name)
	if os.PathSeparator == '/' {
		script := "#!/bin/sh\nexport AGENT_RUN_CREDENTIALS=" + gitQuote(w.credential) + "\nexec " + gitQuote(binary) + " \"$@\"\n"
		if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
			return err
		}
	} else if err := os.Symlink(binary, launcher); err != nil {
		return err
	}
	env["PATH"] = bin + string(os.PathListSeparator) + env["PATH"]
	return nil
}
