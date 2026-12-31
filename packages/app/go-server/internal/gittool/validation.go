package gittool

import (
	"regexp"
	"unicode/utf8"
)

var gitBin = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
var gitEnv = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
var reservedGitEnv = regexp.MustCompile(`^(PATH|HOME|USER|SHELL|TMPDIR|TMP|TEMP|IFS|ENV|BASH_ENV|LD_.*|DYLD_.*|NODE_OPTIONS|GIT_.*|NOCOBASE_RUNNER_.*|AGENT_RUN_.*)$`)

func Valid(bin string, env map[string]any) bool {
	if !gitBin.MatchString(bin) || env == nil || len(env) > 16 {
		return false
	}
	for k, v := range env {
		if !gitEnv.MatchString(k) || reservedGitEnv.MatchString(k) {
			return false
		}
		switch val := v.(type) {
		case string:
			if utf8.RuneCountInString(val) > 1000 {
				return false
			}
		case map[string]any:
			if len(val) != 1 || val["credential"] != "username" && val["credential"] != "password" {
				return false
			}
		default:
			return false
		}
	}
	return true
}
