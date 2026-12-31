package runner

import (
	"testing"
)

func TestHostCommands(t *testing.T) {
	const base = "https://gitea.example.test/code"
	for _, tc := range []struct {
		bin             string
		allowed, denied [][]string
	}{
		{"git", [][]string{{"config", "--global", "--get", "credential.helper"}, {"config", "get", "--global", "credential.helper"}, {"config", "--file", "credential.cfg", "user.name", "A"}, {"config", "--local", "credential.helper", "cache"}, {"config", "--unset", "http.extraheader"}, {"credential", "fill"}, {"commit", "-m", "see https://x@y.example.test/z"}, {"clone", "ssh://git@host/x.git"}}, [][]string{{"credential", "approve"}, {"-C", "repo", "-c", "Credential.https://h.helper=store", "fetch"}, {"--config-env=credential.helper=HELPER", "push"}, {"config", "-f", "cfg", "--add", "credential.helper", "store"}, {"config", "--global", "--edit"}, {"config", "set", "--local", "http.extraHeader", "x"}, {"config", "--add", "http.https://h/.extraheader", "x"}, {"push", "https://user@example.test/project"}}},
		{"gh", [][]string{{"auth", "status"}, {"pr", "create", "--title", "auth", "--body", "login"}}, [][]string{{"auth", "token"}, {"auth", "setup-git"}, {"auth", "status", "--show-token"}, {"auth", "--show-token", "status"}}},
		{"glab", [][]string{{"mr", "list"}}, [][]string{{"auth", "login"}, {"auth", "logout"}}},
		{"gitee", [][]string{{"pr", "create", "--title", "--hostname=other.test", "--body", "login"}, {"api", "/user", "--body=https://ci.example.test/build"}, {"pr", "merge", "42", "--method=rebase"}, {"--no-tui", "pr", "--hostname", "gitee.com", "review", "42", "--force"}}, [][]string{{"--json", "auth", "login"}, {"auth", "--no-tui", "token"}, {"config", "--no-tui", "set", "tui", "false"}, {"auth", "status", "-t"}, {"api", "https://gitee.com@elsewhere.test/user"}, {"api", "https://gitee.com:8443/user"}, {"pipeline", "request", "https://elsewhere.test/log"}}},
		{"gt", [][]string{{"pr", "list", "--repo", base + "/org/app"}, {"api", "/user"}, {"pr", "create", "--title", "auth", "--body", "login"}}, [][]string{{"alias", "set", "x", "auth token"}, {"--host", base, "pr", "list"}, {"pr", "list", "--repo", base + "/../other/org/app"}, {"pr", "list", "-Rhttps://other.test/org/app"}, {"pr", "list", "--repo", "//other.test/org/app"}, {"api", "/../other/api/v1/user"}, {"api", "//other.test/user"}, {"repo", "set-default", "other/app"}}},
	} {
		t.Run(tc.bin, func(t *testing.T) {
			for want, rows := range map[bool][][]string{true: tc.allowed, false: tc.denied} {
				for _, args := range rows {
					if allowHostCommand(tc.bin, args, base) != want {
						t.Errorf("%s %q: expected allowed=%t", tc.bin, args, want)
					}
				}
			}
		})
	}
}

func TestHostToolBinding(t *testing.T) {
	const raw = "https://example.test/team/repo.git"
	b := gitBroker{entries: map[string]*gitEntry{raw: {url: raw}}}
	good := hostTool{Bin: "gh", URL: raw, Env: fields{"GH_TOKEN": fields{"credential": "password"}}}
	for _, tools := range [][]hostTool{{good, good}, {{Bin: "git", URL: raw, Env: fields{}}}, {{Bin: "../cli", URL: raw, Env: fields{}}}, {{Bin: "gh", URL: raw + "-other", Env: fields{}}}, {{Bin: "gh", URL: raw, Env: fields{"PATH": "other"}}}, {{Bin: "gh", URL: raw, Env: fields{"GH_TOKEN": fields{"credential": "other"}}}}} {
		if b.bindTools(tools) == nil {
			t.Fatal("accepted unsafe tool binding")
		}
	}
	if err := b.bindTools([]hostTool{good}); err != nil {
		t.Fatal(err)
	}
}
