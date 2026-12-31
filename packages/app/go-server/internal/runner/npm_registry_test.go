package runner

import (
	"bytes"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNPMRegistryRules(t *testing.T) {
	t.Setenv("TEST_PRIVATE_HOST", "PKG-V3.NOCOBASE.COM")
	var p npmProject
	clean, masked := p.filter("registry=https://mirror.example.test/\r\n\"@nocobase:registry\"=https://${TEST_PRIVATE_HOST}/ ; note\r'//pkg-v3.nocobase.com/:_authToken'=old\n@nocobase:registry=https://corp.example.test/\rcafile=corp.pem", npmRegistry)
	if !masked || !p.declared || !p.elsewhere || clean != "registry=https://mirror.example.test/\n@nocobase:registry=https://corp.example.test/\ncafile=corp.pem" {
		t.Fatal("private registry settings not isolated")
	}
	for output, want := range map[string]string{
		"ERR_PNPM_FETCH_404 GET https://mirror.example.test/@nocobase%2Fapp: Not Found":                          "@nocobase/app",
		"404 Not Found - GET https://mirror.example.test/@nocobase/plugin/-/plugin-1.tgz":                        "@nocobase/plugin",
		"No matching version found for @nocobase/demo@1.0.0-beta.32.":                                            "@nocobase/demo@1.0.0-beta.32",
		"No matching version found for @nocobase/demo@1.0.0 while fetching it from https://pkg-v3.nocobase.com/": "",
		"404 Not Found - GET https://pkg-v3.nocobase.com/@nocobase/demo":                                         "",
		"404 Not Found - GET https://mirror.example.test/@other/missing":                                         "",
	} {
		if npmMissing(output, npmRegistry) != want {
			t.Errorf("wrong recovery for %q", output)
		}
	}
	for _, value := range []string{"https://pkg-v3.nocobase.com.evil.test/x", "https://example.test/?from=https://pkg-v3.nocobase.com/", "https://pkg-v3.nocobase.com@elsewhere.test/x", "https://pkg-v3.nocobase.com:8443/x"} {
		if npmDenied("403 Forbidden - GET "+value, npmRegistry, npmRefused) {
			t.Fatal("other registry triggered token request")
		}
	}
	if npmDenied("E403\nGET "+npmRegistry, npmRegistry, npmRefused) || !npmDenied("[ERR_PNPM_FETCH_401] GET "+npmRegistry+"@nocobase/x", npmRegistry, npmRefused) {
		t.Fatal("status and request must occur together")
	}
	if registryCommand("npm", []string{"test"}) || !registryCommand("npx", nil) || !registryCommand("pnpm", []string{"--filter", "demo", "install"}) {
		t.Fatal("wrong registry commands")
	}
}

func TestNPMConfigIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	dir := filepath.Join(home, "pnpm")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	token := rand.Text()
	stale := rand.Text()
	src := "registry=https://mirror.example.test/\r//pkg-v3.nocobase.com/:_authToken=" + stale
	user := filepath.Join(home, ".npmrc")
	t.Setenv("npm_config_userconfig", user)
	t.Setenv("npm_config_globalconfig", user)
	for _, name := range []string{user, filepath.Join(dir, "auth.ini"), filepath.Join(dir, "rc")} {
		if err := os.WriteFile(name, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, bin := range []string{"npm", "pnpm"} {
		env, err := npmConfig(t.TempDir(), bin, "/bin/manager", npmRegistry, token, true)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.Join(env, "\n"), token) {
			t.Fatal("token in child environment")
		}
		path := npmEnv(env, "npm_config_userconfig", "")
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("npmrc not private")
		}
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(data, []byte(":_authToken="+token)) || bytes.Contains(data, []byte(stale)) || !bytes.Contains(data, []byte("@nocobase:registry="+npmRegistry)) {
			t.Fatal("wrong user config")
		}
		extra := npmEnv(env, "NPM_CONFIG_GLOBALCONFIG", "")
		if bin == "pnpm" {
			extra = filepath.Join(npmEnv(env, "XDG_CONFIG_HOME", ""), "pnpm", "auth.ini")
		}
		data, err = os.ReadFile(extra)
		if err != nil || strings.TrimSpace(string(data)) != "registry=https://mirror.example.test/" {
			t.Fatal("ambient registry settings not masked")
		}
	}
	if data, err := os.ReadFile(user); err != nil || string(data) != src {
		t.Fatal("source changed")
	}
	log := filepath.Join(home, "0-debug-0.log")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("12 http fetch GET 401 "+npmRegistry+"@nocobase/demo"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, log); err != nil {
		t.Fatal(err)
	}
	if npmLogRefused(home, npmRegistry) {
		t.Fatal("followed symlink")
	}
	if err := os.Rename(outside, filepath.Join(home, "1-debug-0.log")); err != nil {
		t.Fatal(err)
	}
	if !npmLogRefused(home, npmRegistry) {
		t.Fatal("missed private registry debug record")
	}
}

func TestNPMRepositoryScope(t *testing.T) {
	origin, _ := localRepository(t)
	git, err := localGit(Settings{})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"docs", "pkg"} {
		if err = os.Mkdir(filepath.Join(origin, d), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(origin, d, ".npmrc"), []byte("@nocobase:registry="+npmRegistry), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = git.run(t.Context(), origin, nil, "add", "docs/.npmrc"); err != nil {
		t.Fatal(err)
	}
	if _, p := npmRepository(t.Context(), origin, npmRegistry); p.declared {
		t.Fatal("untracked or non-package npmrc used")
	}
	if err = os.WriteFile(filepath.Join(origin, "pkg", "package.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = git.run(t.Context(), origin, nil, "add", "pkg"); err != nil {
		t.Fatal(err)
	}
	if _, p := npmRepository(t.Context(), filepath.Join(origin, "pkg"), npmRegistry); !p.declared {
		t.Fatal("missed tracked package registry")
	}
}

func TestNPMRetryScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("npm_config_globalconfig", filepath.Join(home, "empty"))
	t.Setenv(npmDirEnv, t.TempDir())
	t.Chdir(home)
	secret := rand.Text()
	ctx := t.Context()
	var o offer
	o.Run.ID, o.Run.Attempt = "retry", 1
	b, err := newGitBroker(apiClient{}, o, checkoutGit{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.npm.once.Do(func() { b.npm.token = secret })
	w := workspace{git: gitClient{broker: b}}
	if _, err := w.serveGit(ctx, "unused"); err != nil {
		t.Fatal(err)
	}
	defer w.close()
	for _, pair := range w.env {
		k, v, _ := strings.Cut(pair, "=")
		t.Setenv(k, v)
	}
	for _, tc := range []struct {
		name, action string
		attempts     int
	}{
		{"private log", `echo '3 http fetch GET 403 https://pkg-v3.nocobase.com/demo' > "$NPM_CONFIG_LOGS_DIR/1-debug-0.log";echo E403 >&2`, 2},
		{"other", `echo 'E401 GET https://other.example.test/demo' >&2`, 1},
		{"nested", `touch "$NOCOBASE_RUNNER_NPM_HANDLED";echo 'E403 GET https://pkg-v3.nocobase.com/demo' >&2`, 1},
		{"second refusal", `echo 'E401 GET https://pkg-v3.nocobase.com/demo' >&2`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			t.Chdir(cwd)
			file := filepath.Join(cwd, "package")
			script := "#!/bin/sh\nprintf x >> calls\n" + tc.action + "\nexit 7\n"
			if err := os.WriteFile(file, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if err := PackageCommand(ctx, "npm", file, []string{"pack"}, nil, io.Discard, io.Discard); err == nil {
				t.Fatal("lost final failure")
			}
			if data, err := os.ReadFile("calls"); err != nil || len(data) != tc.attempts {
				t.Errorf("attempts %d wanted %d", len(data), tc.attempts)
			}
		})
	}
}
