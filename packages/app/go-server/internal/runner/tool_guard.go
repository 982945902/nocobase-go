package runner

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var gitUserURL = regexp.MustCompile(`(?i)^(?:-[^=]*=)?(?:https?://[^/\s@]+@|[a-z][a-z0-9+.-]*://[^/\s@:]*:[^/\s@]*@)`)

func credentialKey(key string) bool {
	key = strings.ToLower(key)
	return key == "credential" || strings.HasPrefix(key, "credential.") || strings.HasPrefix(key, "credential=")
}

func allowGitCommand(args []string) bool {
	if slices.ContainsFunc(args, gitUserURL.MatchString) {
		return false
	}
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		key, value, inline := strings.Cut(args[0], "=")
		args = args[1:]
		switch key {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--config-env", "--exec-path":
			if !inline && len(args) > 0 {
				value, args = args[0], args[1:]
			}
			if (key == "-c" || key == "--config-env") && credentialKey(value) {
				return false
			}
		}
	}
	if len(args) < 2 {
		return true
	}
	if args[0] == "credential" {
		return args[1] != "approve" && args[1] != "store"
	}
	if args[0] != "config" {
		return true
	}
	outside, edit, unset, credential, header := false, false, false, false, false
	first := true
	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "--get", "--get-all", "--get-regexp", "--get-urlmatch", "-l", "--list", "--get-color", "--get-colorbool":
			return true
		case "--global", "--system":
			outside = true
		case "--file", "-f":
			outside = true
			i++
		case "--edit", "-e":
			edit = true
		case "--unset", "--unset-all":
			unset = true
		default:
			if strings.HasPrefix(arg, "--file=") {
				outside = true
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
			if first {
				switch arg {
				case "get", "list":
					return true
				case "edit":
					edit = true
				case "unset":
					unset = true
				}
				first = false
			}
			credential = credential || credentialKey(arg)
			key := strings.ToLower(arg)
			header = header || strings.HasPrefix(key, "http.") && strings.HasSuffix(key, "extraheader")
		}
	}
	return !(outside && (credential || edit) || header && !unset)
}

func sameInstance(base, raw string) bool {
	b, err := url.Parse(base)
	if err != nil || b.Host == "" || b.User != nil || b.Scheme != "https" && b.Scheme != "http" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || !strings.EqualFold(u.Host, b.Host) || u.Scheme != b.Scheme || strings.Contains(u.Path, "\\") {
		return false
	}
	return strings.HasPrefix(u.JoinPath().Path, strings.TrimSuffix(b.Path, "/")+"/")
}

func allowHostCommand(bin string, args []string, base string) bool {
	if bin == "git" {
		return allowGitCommand(args)
	}
	if bin != "gt" && bin != "gh" && bin != "glab" && bin != "gitee" {
		return true
	}
	command, sub := "", ""
	positional := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !positional && strings.HasPrefix(arg, "-") {
			if arg == "--" {
				positional = true
				continue
			}
			key, value, inline := strings.Cut(arg, "=")
			if command == "auth" && (sub == "status" || sub == "") && (key == "-t" || key == "--show-token") {
				return false
			}
			if bin == "gt" && slices.Contains([]string{"--host", "--user", "--sudo", "--config"}, key) {
				return false
			}
			if bin == "gitee" && len(key) > 2 && key[1] != '-' {
				rest := strings.TrimLeft(key[1:], "qjVh")
				if rest == "m" || rest == "R" {
					key = "-" + rest
				}
			}
			if strings.HasPrefix(key, "-R") && len(key) > 2 {
				key, value, inline = "-R", key[2:], true
			}
			switch key {
			case "--hostname", "--method", "--title", "-t", "--body", "-b", "--body-file", "-F", "--repo", "-R", "--head", "--base", "--sha", "--field", "-f", "--header", "-H", "--state", "-s", "--assignee", "-a", "--reviewer", "-r", "--label", "-l", "--limit", "-L", "--page", "--per-page", "--search", "--jq", "-m", "-B", "-X", "--milestone", "--ref", "--output", "--remote", "--cwd":
			case "--json", "-q":
				if bin != "gt" {
					continue
				}
			default:
				continue
			}
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			if key == "--hostname" && bin == "gitee" && value != "gitee.com" {
				return false
			}
			if bin == "gt" && (key == "-R" || key == "--repo") && (strings.Contains(value, ":") || strings.HasPrefix(value, "//") || strings.Contains(value, "\\")) && !sameInstance(base, value) {
				return false
			}
			continue
		}
		if command == "" {
			command = arg
			if bin == "gt" && !slices.Contains([]string{"pr", "issue", "repo", "run", "workflow", "api", "help", "version", "completion"}, command) {
				return false
			}
			continue
		}
		if sub == "" {
			sub = arg
			if command == "auth" && (sub == "login" || sub == "logout" || sub == "token" || bin == "gh" && (sub == "refresh" || sub == "setup-git" || sub == "switch")) {
				return false
			}
			if bin == "gitee" && (command == "config" && sub == "set" || command == "alias" && (sub == "set" || sub == "delete" || sub == "rm")) {
				return false
			}
			if bin == "gt" && command == "repo" && sub == "set-default" {
				return false
			}
		}
		if bin == "gt" {
			if command == "api" && (strings.Contains(arg, "://") || strings.HasPrefix(arg, "//") || strings.Contains(arg, "..") || strings.Contains(arg, "\\")) {
				return false
			}
			if command == "repo" && sub == "clone" && strings.Contains(arg, ":") && !sameInstance(base, arg) {
				return false
			}
		}
		if bin == "gitee" && (strings.Contains(arg, "://") || strings.HasPrefix(arg, "//")) {
			if command == "api" && !strings.HasPrefix(arg, "https://gitee.com/") || command == "pipeline" && sub == "request" && !strings.HasPrefix(arg, "https://go-api.gitee.com/") {
				return false
			}
		}
	}
	return true
}
