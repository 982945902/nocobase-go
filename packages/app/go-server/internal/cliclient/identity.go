package cliclient

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
)

func (c *client) interactive() bool {
	in, ok := c.In.(*os.File)
	if !ok {
		return false
	}
	err, ok := c.Err.(*os.File)
	return ok && isatty.IsTerminal(in.Fd()) && isatty.IsTerminal(err.Fd())
}

func (c *client) ask(question string) string {
	fmt.Fprint(c.Err, question)
	text, _ := c.input.ReadString('\n')
	return strings.TrimSpace(text)
}

func (c *client) confirm(question string) *failure {
	if c.flags.yes {
		return nil
	}
	if !c.interactive() {
		err := fail("CONFIRMATION_REQUIRED", question+" Nothing was done without a terminal to ask in.", exitValidation)
		err.Suggestions = []suggestion{{Message: "Pass --yes to go ahead without asking."}}
		return err
	}
	if reply := strings.ToLower(c.ask(question + " [y/N] ")); reply != "y" && reply != "yes" {
		return fail("INVALID_USAGE", "Not done.", exitGeneral)
	}
	return nil
}

func (c *client) identityCommand(id string, args []string) int {
	name := commandName(id)
	if c.flags.dry && id != "profile:remove" && id != "logout" {
		return c.showError(name, fail("DRY_RUN_UNSUPPORTED", "This command does not offer a dry run.", exitValidation))
	}
	if id == "login" {
		return c.login(args)
	}
	if len(args) != 0 && (id == "profile:list" || id == "logout") {
		return c.showError(name, usage("Unexpected argument %s.", args[0]))
	}
	if (id == "profile:use" || id == "profile:remove") && len(args) != 1 {
		return c.showError(name, usage("Give one profile name."))
	}
	stored, err := c.profileConfig()
	if err != nil {
		return c.showError(name, err)
	}
	if id == "profile:list" {
		current := c.selectedProfile(stored)
		var names []string
		for name := range stored.Profiles {
			names = append(names, name)
		}
		sort.Slice(names, func(i, j int) bool {
			if names[i] == current || names[j] == current {
				return names[i] == current
			}
			return names[i] < names[j]
		})
		results := make([]map[string]any, 0, len(names))
		var lines []string
		for _, key := range names {
			item := stored.Profiles[key]
			result := map[string]any{"name": key, "server": item.Server, "storage": item.Auth.Storage, "kind": item.Auth.Kind, "current": key == current}
			if item.KeyName != "" {
				result["keyName"] = item.KeyName
			}
			results = append(results, result)
			prefix := " "
			if key == current {
				prefix = "*"
			}
			lines = append(lines, fmt.Sprintf("%s %-12s %s  %s", prefix, key, item.Server, item.Auth.Storage))
		}
		if len(lines) == 0 {
			lines = append(lines, fmt.Sprintf("No profiles. Sign in with `%s login`.", c.Bin))
		}
		return c.showResult(name, map[string]any{"profiles": results}, strings.Join(lines, "\n"), false)
	}
	if id == "logout" {
		return c.logout(stored)
	}
	key := args[0]
	if !profileName.MatchString(key) {
		return c.showError(name, usage("Not a profile name: %s. Use letters, digits, \".\", \"_\" and \"-\".", key))
	}
	item, known := stored.Profiles[key]
	if !known {
		return c.showError(name, fail("INVALID_USAGE", "There is no profile "+key+".", exitNotFound))
	}
	if id == "profile:use" {
		stored.Current = key
		if err := c.saveConfig(stored); err != nil {
			return c.showError(name, err)
		}
		return c.showResult(name, map[string]any{"current": key}, "Using profile "+key+".", false)
	}
	result := map[string]any{"removed": key, "server": item.Server}
	if c.flags.dry {
		result["dryRun"] = true
		return c.showResult(name, result, fmt.Sprintf("Would forget profile %s (%s).", key, item.Server), true)
	}
	if err := c.confirm(fmt.Sprintf("Forget profile %s (%s)?", key, item.Server)); err != nil {
		return c.showError(name, err)
	}
	if err := c.removeProfile(stored, key); err != nil {
		return c.showError(name, err)
	}
	return c.showResult(name, result, "Forgot profile "+key+".", false)
}

func (c *client) saveConfig(stored profileConfig) *failure {
	if c.Home == "" {
		return fail("INVALID_USAGE", "No CLI state directory is available.", exitGeneral)
	}
	if err := writeAtomic(filepath.Join(c.Home, "config.json"), stored); err != nil {
		return fail("UNEXPECTED", "Could not write CLI profiles: "+err.Error(), exitGeneral)
	}
	return nil
}

func (c *client) removeProfile(stored profileConfig, key string) *failure {
	item := stored.Profiles[key]
	delete(stored.Profiles, key)
	if stored.Current == key {
		stored.Current = ""
		for name := range stored.Profiles {
			if stored.Current == "" || name < stored.Current {
				stored.Current = name
			}
		}
	}
	if err := c.saveConfig(stored); err != nil {
		return err
	}
	if item.Auth.Storage != "file" {
		c.secret(item.Auth.Storage, key, "", true)
	}
	return nil
}

func (c *client) login(args []string) int {
	const name = "login"
	var address string
	var token *string
	stdin, noBrowser, skip := false, false, false
	for i := 0; i < len(args); i++ {
		flag, value, inline := strings.Cut(args[i], "=")
		switch flag {
		case "--server", "--token":
			if !inline {
				if i+1 == len(args) || strings.HasPrefix(args[i+1], "--") {
					return c.showError(name, usage("%s needs a value.", flag))
				}
				i++
				value = args[i]
			}
			if flag == "--server" {
				address = value
			} else {
				token = &value
			}
		case "--api-key-stdin", "--no-browser", "--browser", "--skip-verify":
			if inline {
				return c.showError(name, usage("%s takes no value.", flag))
			}
			switch flag {
			case "--api-key-stdin":
				stdin = true
			case "--no-browser":
				noBrowser = true
			case "--browser":
				noBrowser = false
			case "--skip-verify":
				skip = true
			}
		default:
			return c.showError(name, usage("Unexpected argument %s.", flag))
		}
	}
	if stdin && token != nil {
		return c.showError(name, usage("Give --api-key-stdin or --token."))
	}
	stored, err := c.profileConfig()
	if err != nil {
		return c.showError(name, err)
	}
	profile := c.selectedProfile(stored)
	if !profileName.MatchString(profile) {
		return c.showError(name, usage("Invalid profile name: %s.", profile))
	}
	if address == "" {
		address = c.env("SERVER")
	}
	if address == "" {
		address = stored.Profiles[profile].Server
	}
	if address == "" && c.interactive() {
		address = c.ask(c.DisplayName + " server URL: ")
	}
	if address == "" {
		return c.showError(name, fail("MISSING_ARGUMENT", "Which "+c.DisplayName+" server? Pass --server.", exitValidation))
	}
	server, err := normalizeServer(address)
	if err != nil {
		return c.showError(name, err)
	}
	kind, method := "apiKey", "api-key"
	var key string
	switch {
	case stdin:
		data, err := io.ReadAll(c.input)
		if err != nil {
			return c.showError(name, usage("Could not read an API key from standard input."))
		}
		key = strings.TrimSpace(string(data))
	case token != nil:
		key = *token
	default:
		kind, method = "session", "browser"
		var err *failure
		key, err = c.deviceLogin(server, noBrowser)
		if err != nil {
			return c.showError(name, err)
		}
	}
	if key == "" {
		return c.showError(name, usage("Pass the API key on standard input with --api-key-stdin."))
	}
	s := &session{server: server, kind: kind, key: key, profile: profile, source: "profile", manifestPath: serverPath(server, c.ManifestPath), cacheKey: "user:" + profile}
	var who *identity
	if kind == "session" || !skip {
		m, err := c.loadManifest(s, false)
		if err != nil {
			if err.httpStatus == 0 || err.httpStatus == 401 || err.httpStatus == 403 {
				return c.showError(name, err)
			}
			c.warn("Could not confirm the credential (" + err.Code + "); stored it anyway.")
		} else {
			who = &m.Identity
		}
	}
	storage := c.storeKind()
	if storage == "" || c.secret(storage, profile, key, false) != key {
		storage = "file"
	}
	auth := authRecord{Kind: kind, Storage: storage}
	if storage == "file" {
		auth.Key = key
		c.warn("Stored the credential in " + filepath.Join(c.Home, "config.json") + " with mode 0600.")
	}
	previousStorage := stored.Profiles[profile].Auth.Storage
	stored.Profiles[profile] = profileRecord{Server: server.String(), Auth: auth}
	stored.Current = profile
	if err := c.saveConfig(stored); err != nil {
		return c.showError(name, err)
	}
	if storage == "file" && previousStorage != "file" {
		c.secret(previousStorage, profile, "", true)
	}
	defer c.startCLIUpdateHint(s)()
	result := map[string]any{"server": server.String(), "profile": profile, "storage": storage, "method": method}
	text := "Signed in to " + server.String()
	if who != nil {
		result["userId"], result["displayName"] = who.UserID, who.DisplayName
		text += " as " + who.DisplayName
	}
	return c.showResult(name, result, fmt.Sprintf("%s (profile %s).", text, profile), false)
}

func (c *client) logout(stored profileConfig) int {
	const name = "logout"
	if c.env("API_KEY") != "" {
		return c.showError(name, usage("%s_API_KEY is set. Unset it to sign out of a profile.", c.EnvPrefix))
	}
	key := c.selectedProfile(stored)
	s, err := c.userSession(key, false)
	if err != nil {
		return c.showError(name, err)
	}
	if s == nil {
		return c.showError(name, usage("Not signed in; nothing to sign out of."))
	}
	result := map[string]any{"profile": key, "server": s.server.String(), "revoked": false}
	if c.flags.dry {
		result["dryRun"] = true
		return c.showResult(name, result, fmt.Sprintf("Would forget profile %s (%s).", key, s.server), true)
	}
	if s.kind == "session" {
		_, err := c.sessionRequest(s, "POST", serverPath(s.server, c.AuthBasePath+"/sign-out"), map[string]any{}, false)
		if err == nil {
			result["revoked"] = true
		} else if err.httpStatus != 401 && err.httpStatus != 403 {
			c.warn("Could not sign the session out on " + s.server.String() + " (" + err.Code + "), removed the local profile.")
		}
	} else {
		c.warn("The API key stays valid on " + s.server.String() + ": revoke it where it was created.")
	}
	if err := c.removeProfile(stored, key); err != nil {
		return c.showError(name, err)
	}
	return c.showResult(name, result, fmt.Sprintf("Signed out of %s (profile %s).", s.server, key), false)
}

func (c *client) deviceLogin(server *url.URL, noBrowser bool) (string, *failure) {
	post := func(suffix string, body map[string]string) (any, *failure) {
		target, err := requestURL(server, serverPath(server, strings.TrimRight(c.AuthBasePath, "/")+suffix), false)
		if err != nil {
			return nil, err
		}
		return c.jsonRequest("POST", target, nil, body, false)
	}
	body, err := post("/device/code", map[string]string{"client_id": c.ClientID})
	if err != nil {
		return "", err
	}
	code := textOf(valueAt(body, "device_code"))
	userCode := textOf(valueAt(body, "user_code"))
	uri := textOf(valueAt(body, "verification_uri_complete"))
	if uri == "" {
		uri = textOf(valueAt(body, "verification_uri"))
	}
	expires := deviceDuration(valueAt(body, "expires_in"), 0)
	interval := deviceDuration(valueAt(body, "interval"), 5*time.Second)
	if code == "" || userCode == "" || uri == "" || expires <= 0 {
		return "", fail("UNEXPECTED_RESPONSE", "The server answered in an unexpected device authorization shape.", exitGeneral)
	}
	origin := *server
	origin.Path, origin.RawPath = "", ""
	page, err := requestURL(&origin, uri, true)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(c.Err, "Open %s and approve code %s.\n", page, userCode)
	if !noBrowser {
		c.openBrowser(page.String())
	}
	deadline := time.Now().Add(expires)
	for {
		wait := min(interval, time.Until(deadline))
		timer := time.NewTimer(wait)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return "", fail("NETWORK", "Sign-in canceled.", exitNetwork)
		case <-timer.C:
		}
		if !time.Now().Before(deadline) {
			return "", fail("EXPIRED_TOKEN", "The code expired before it was approved. Sign in again.", exitAuth)
		}
		body, err := post("/device/token", map[string]string{"client_id": c.ClientID, "device_code": code, "grant_type": "urn:ietf:params:oauth:grant-type:device_code"})
		if err == nil {
			if token := textOf(valueAt(body, "access_token")); token != "" {
				return token, nil
			}
			return "", fail("UNEXPECTED_RESPONSE", "The server supplied no session token.", exitGeneral)
		}
		switch err.Code {
		case "SLOW_DOWN":
			interval += 5 * time.Second
		case "AUTHORIZATION_PENDING", "NETWORK", "HTTP_408", "HTTP_429":
		default:
			if err.httpStatus >= 500 {
				continue
			}
			err.exit = exitAuth
			return "", err
		}
	}
}

func deviceDuration(value any, fallback time.Duration) time.Duration {
	seconds, ok := value.(interface{ Int64() (int64, error) })
	if !ok {
		return fallback
	}
	amount, err := seconds.Int64()
	if err != nil || amount < 0 || amount > 86400 {
		return fallback
	}
	return time.Duration(amount) * time.Second
}

func (c *client) openBrowser(address string) {
	ssh, _ := c.LookupEnv("SSH_CONNECTION")
	if ssh != "" {
		return
	}
	var command string
	args := []string{address}
	switch runtime.GOOS {
	case "darwin":
		command = "open"
	case "windows":
		command, args = "rundll32.exe", []string{"url.dll,FileProtocolHandler", address}
	default:
		display, _ := c.LookupEnv("DISPLAY")
		wayland, _ := c.LookupEnv("WAYLAND_DISPLAY")
		if display == "" && wayland == "" {
			return
		}
		command = "xdg-open"
	}
	cmd := exec.CommandContext(c.ctx, command, args...)
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

func (c *client) whoami(args []string, s *session, m *manifest) int {
	const name = "whoami"
	if c.flags.dry {
		return c.showError(name, fail("DRY_RUN_UNSUPPORTED", "This command does not offer a dry run.", exitValidation))
	}
	showMissing := len(args) == 1 && args[0] == "--missing"
	if len(args) > 0 && !showMissing {
		return c.showError(name, usage("Unexpected argument %s.", args[0]))
	}
	who := m.Identity
	actions := []string{}
	if who.Actions != nil {
		actions = *who.Actions
	}
	missing := make([]map[string]string, 0)
	for _, item := range m.Withheld {
		if item.Reason == "action" && item.Action != "" {
			missing = append(missing, map[string]string{"command": commandName(item.ID), "action": item.Action})
		}
	}
	result := map[string]any{"server": s.server.String(), "kind": who.Kind, "userId": who.UserID, "displayName": who.DisplayName, "source": s.source, "actions": actions, "commands": len(m.Commands), "missing": missing}
	text := fmt.Sprintf("%s (%s) on %s", who.DisplayName, who.UserID, s.server)
	if who.Kind == "run" {
		result["runId"] = who.RunID
		text = "Run " + who.RunID + " acting for " + text
	}
	if s.source == "env" {
		text += "\nKey      from " + c.EnvPrefix + "_API_KEY"
	}
	if s.profile != "" {
		result["profile"], result["credential"] = s.profile, s.kind
		text += "\nProfile  " + s.profile
		if s.kind == "session" {
			text += ", signed in through the browser"
			if body, err := c.sessionRequest(s, "GET", serverPath(s.server, c.AuthBasePath+"/get-session"), nil, false); err == nil {
				if at, err := time.Parse(time.RFC3339Nano, textOf(valueAt(body, "session.expiresAt"))); err == nil {
					expires := at.UTC().Format("2006-01-02T15:04:05.000Z")
					result["expiresAt"], text = expires, text+", session expires "+expires
				}
			}
		} else {
			text += ", API key"
		}
	}
	if s.keyID != "" || s.keyName != "" {
		key := make(map[string]string)
		if s.keyID != "" {
			key["id"] = s.keyID
		}
		if s.keyName != "" {
			key["name"] = s.keyName
			text += " \"" + s.keyName + "\""
		}
		result["key"] = key
	}
	text += "\nActions  " + listOrNone(actions)
	if who.Settings != nil {
		result["settings"] = *who.Settings
		text += "\nSettings " + listOrNone(*who.Settings)
	} else {
		text += "\nSettings (not provided)"
	}
	text += fmt.Sprintf("\nCommands %d offered", len(m.Commands))
	if len(missing) != 0 {
		text += fmt.Sprintf("; %d need an action you do not hold", len(missing))
		if showMissing {
			groups := make(map[string][]string)
			var keys []string
			for _, item := range missing {
				action := item["action"]
				if groups[action] == nil {
					keys = append(keys, action)
				}
				groups[action] = append(groups[action], item["command"])
			}
			sort.Strings(keys)
			for _, action := range keys {
				text += "\n  " + action + ": " + strings.Join(groups[action], ", ")
			}
		} else {
			text += fmt.Sprintf(" (`%s whoami --missing` lists them)", c.Bin)
		}
	}
	return c.showResult(name, result, text, false)
}

func listOrNone(items []string) string {
	if len(items) == 0 {
		return "(none)"
	}
	return strings.Join(items, ", ")
}
