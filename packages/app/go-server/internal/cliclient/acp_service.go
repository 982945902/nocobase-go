package cliclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

type bridgeService struct {
	platform, label, domain, file, log, content string
	load, unload                                [][]string
	status                                      []string
}

var serviceEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c *client) bridgeStateFile(s *session) string {
	digest := sha256.Sum256([]byte(s.cacheKey + s.server.String()))
	return filepath.Join(c.Home, "acp", fmt.Sprintf("%x.json", digest[:8]))
}

func (c *client) bridgeServicePlan(flags localFlags, hidden bool) (bridgeService, error) {
	home := c.userHome()
	if home == "" {
		return bridgeService{}, errors.New("Cannot determine your home directory.")
	}
	executable, err := c.executable()
	if err != nil {
		return bridgeService{}, err
	}
	if install, err := installationAt(c.packageRoot()); err == nil && install.mode == "cli" {
		name := c.Bin
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		executable = filepath.Join(install.prefix, "current", "bin", name)
	}
	args := []string{executable, "acp", "start", "--service"}
	name := c.Bin + "-acp"
	if profile := c.flags.profile; profile != "" {
		if !profileName.MatchString(profile) {
			return bridgeService{}, errors.New("Invalid profile name.")
		}
		name += "-" + profile
		args = append(args, "--profile", profile)
	}
	if label := flags.get("name"); label != "" {
		args = append(args, "--name", label)
	}
	for _, root := range flags["root"] {
		args = append(args, "--root", c.expandedPath(root))
	}
	env := map[string]string{"PATH": "/usr/local/bin:/usr/bin:/bin"}
	names := []string{"PATH", c.HomeEnv, c.KeychainEnv, c.EnvPrefix + "_SERVER", c.EnvPrefix + "_API_KEY", c.EnvPrefix + "_PROFILE", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS"}
	names = append(names, flags["pass-env"]...)
	for _, key := range names {
		if !serviceEnvName.MatchString(key) {
			return bridgeService{}, fmt.Errorf("Invalid environment variable name %q.", key)
		}
		if value, ok := c.LookupEnv(key); ok && value != "" {
			if strings.ContainsRune(value, 0) {
				return bridgeService{}, fmt.Errorf("Cannot write %s into a service: it holds NUL.", key)
			}
			env[key] = value
		}
	}
	if c.Options.Home != "" && env[c.HomeEnv] == "" {
		env[c.HomeEnv] = c.Home
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
		if hidden {
			env[key] = "<hidden>"
		}
	}
	slices.Sort(keys)
	plan := bridgeService{log: filepath.Join(c.Home, "acp", "service.log")}
	switch runtime.GOOS {
	case "darwin":
		plan.platform, plan.label, plan.domain = "launchd", "com.nocobase."+name, "gui/"+strconv.Itoa(os.Getuid())
		plan.file = filepath.Join(home, "Library", "LaunchAgents", plan.label+".plist")
		target := plan.domain + "/" + plan.label
		plan.load = [][]string{{"launchctl", "bootout", target}, {"launchctl", "bootstrap", plan.domain, plan.file}}
		plan.unload = [][]string{{"launchctl", "bootout", target}}
		plan.status = []string{"launchctl", "print", target}
		var out strings.Builder
		out.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict>\n")
		fmt.Fprintf(&out, "<key>Label</key><string>%s</string>\n<key>ProgramArguments</key><array>\n", serviceXML(plan.label))
		for _, arg := range args {
			fmt.Fprintf(&out, "<string>%s</string>\n", serviceXML(arg))
		}
		out.WriteString("</array>\n<key>EnvironmentVariables</key><dict>\n")
		for _, key := range keys {
			fmt.Fprintf(&out, "<key>%s</key><string>%s</string>\n", serviceXML(key), serviceXML(env[key]))
		}
		out.WriteString("</dict>\n<key>RunAtLoad</key><true/>\n<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>\n<key>ThrottleInterval</key><integer>10</integer>\n")
		fmt.Fprintf(&out, "<key>StandardOutPath</key><string>%s</string>\n<key>StandardErrorPath</key><string>%s</string>\n</dict></plist>\n", serviceXML(plan.log), serviceXML(plan.log))
		plan.content = out.String()
	case "linux":
		plan.platform, plan.label = "systemd", name+".service"
		plan.file = filepath.Join(home, ".config", "systemd", "user", plan.label)
		plan.load = [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", plan.label}, {"systemctl", "--user", "restart", plan.label}}
		plan.unload = [][]string{{"systemctl", "--user", "disable", "--now", plan.label}, {"systemctl", "--user", "daemon-reload"}}
		plan.status = []string{"systemctl", "--user", "is-active", "--quiet", plan.label}
		var out strings.Builder
		fmt.Fprintf(&out, "[Unit]\nDescription=%s agent sessions on this computer\nAfter=network-online.target\n\n[Service]\nExecStart=:", c.Bin)
		for i, arg := range args {
			if i > 0 {
				out.WriteByte(' ')
			}
			out.WriteString(serviceSystemdQuote(arg))
		}
		out.WriteByte('\n')
		for _, key := range keys {
			fmt.Fprintf(&out, "Environment=%s\n", serviceSystemdQuote(key+"="+env[key]))
		}
		out.WriteString("Restart=on-failure\nRestartSec=10\nKillMode=mixed\n\n[Install]\nWantedBy=default.target\n")
		plan.content = out.String()
	case "windows":
		appData, _ := c.LookupEnv("APPDATA")
		if appData == "" {
			appData = filepath.Join(home, "AppData", "Roaming")
		}
		plan.platform, plan.label = "startup", name
		plan.file = filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs", "Startup", name+".vbs")
		plan.load = [][]string{{"wscript.exe", "//B", "//Nologo", plan.file}}
		var out strings.Builder
		out.WriteString("Set shell = CreateObject(\"WScript.Shell\")\r\nSet files = CreateObject(\"Scripting.FileSystemObject\")\r\nSet env = shell.Environment(\"Process\")\r\n")
		for _, key := range keys {
			fmt.Fprintf(&out, "env(%s) = %s\r\n", serviceVBS(key), serviceVBS(env[key]))
		}
		for i, arg := range args {
			args[i] = serviceWindowsQuote(arg)
		}
		fmt.Fprintf(&out, "Do\r\n  code = shell.Run(%s, 0, True)\r\n  If code = 0 Or Not files.FileExists(WScript.ScriptFullName) Then Exit Do\r\n  WScript.Sleep 10000\r\nLoop\r\n", serviceVBS(strings.Join(args, " ")))
		plan.content = out.String()
	default:
		return bridgeService{}, fmt.Errorf("Running as a service is not supported on %s.", runtime.GOOS)
	}
	return plan, nil
}

func serviceXML(value string) string {
	var out bytes.Buffer
	_ = xml.EscapeText(&out, []byte(value))
	return out.String()
}
func serviceSystemdQuote(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, r := range value {
		switch r {
		case '%':
			out.WriteString("%%")
		case '\\', '"':
			out.WriteByte('\\')
			out.WriteRune(r)
		default:
			if r < 32 || r == 127 {
				fmt.Fprintf(&out, "\\x%02x", r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
	return out.String()
}
func serviceVBS(value string) string {
	return `"` + strings.NewReplacer(`"`, `""`, "\r", `" & Chr(13) & "`, "\n", `" & Chr(10) & "`).Replace(value) + `"`
}
func serviceWindowsQuote(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	slashes := 0
	for _, r := range value {
		if r == '\\' {
			slashes++
			continue
		}
		if r == '"' {
			slashes = slashes*2 + 1
		}
		out.WriteString(strings.Repeat("\\", slashes))
		slashes = 0
		out.WriteRune(r)
	}
	out.WriteString(strings.Repeat("\\", slashes*2))
	out.WriteByte('"')
	return out.String()
}

func (c *client) serviceRun(args []string) error {
	if len(args) == 0 {
		return nil
	}
	command := exec.CommandContext(c.ctx, args[0], args[1:]...)
	output, err := command.CombinedOutput()
	if err != nil {
		if reason := strings.TrimSpace(string(output)); reason != "" {
			return fmt.Errorf("%s: %s", args[0], reason)
		}
		return err
	}
	return nil
}

func (c *client) bridgeHolder(s *session) int {
	if s == nil || s.profile == "" {
		return 0
	}
	file, err := openRegular(c.bridgeStateFile(s) + ".lock")
	if err != nil {
		return 0
	}
	defer file.Close()
	var pid int
	if _, err := fmt.Fscan(file, &pid); err == nil && pid > 0 && processAlive(pid) {
		return pid
	}
	return 0
}

func (c *client) acpService(id string, flags localFlags) int {
	name := commandName(id)
	bad := func(err error) int { return c.showError(name, fail("ACP_SERVICE_FAILED", err.Error(), exitGeneral)) }
	install := id == "acp:service:install"
	if !install && (len(flags) > 0 || c.flags.dry) {
		return c.showError(name, usage("These options apply only to ACP service install."))
	}
	if flags.get("service") != "" {
		return c.showError(name, usage("--service applies only to ACP start."))
	}
	plan, err := c.bridgeServicePlan(flags, c.flags.dry)
	if err != nil {
		return bad(err)
	}
	if id == "acp:service:restart" {
		return c.restartServices(id, plan)
	}
	if id == "acp:service:status" {
		s, _ := c.currentSession()
		pid := c.bridgeHolder(s)
		_, err := os.Stat(plan.file)
		installed := err == nil
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return bad(err)
		}
		status := "Not installed."
		if installed {
			status = "Installed: " + plan.file
			if len(plan.status) > 0 && c.serviceRun(plan.status) != nil {
				status += " (not loaded)"
			}
		}
		connection := "Not connected now."
		if pid > 0 {
			connection = fmt.Sprintf("Connected now (process %d).", pid)
		}
		log := plan.log
		if plan.platform == "systemd" {
			log = "journalctl --user -u " + plan.label
		}
		return c.showResult(name, map[string]any{"installed": installed, "running": pid > 0, "file": plan.file, "log": plan.log}, status+"\n"+connection+"\nIts output: "+log, false)
	}
	if install {
		s, f := c.acpProfile()
		if f != nil {
			return c.showError(name, f)
		}
		if c.flags.dry {
			return c.showResult(name, map[string]any{"file": plan.file, "installed": false}, "# "+plan.file+"\n"+plan.content, false)
		}
		if pid := c.bridgeHolder(s); pid > 0 && (len(plan.status) == 0 || c.serviceRun(plan.status) != nil) {
			return bad(fmt.Errorf("This computer is already connected (process %d). Stop it first, then install the service.", pid))
		}
		if err := os.MkdirAll(filepath.Dir(plan.log), 0700); err != nil {
			return bad(err)
		}
		if err := writeServiceFile(plan.file, plan.content); err != nil {
			return bad(err)
		}
		for i, args := range plan.load {
			if err := c.serviceRun(args); err != nil && !(i == 0 && plan.platform == "launchd") {
				return bad(err)
			}
		}
		return c.showResult(name, map[string]any{"file": plan.file, "installed": true}, "Installed "+plan.file+": this computer stays connected from every login.", false)
	}
	if id != "acp:service:uninstall" {
		return c.showError(name, usage("Unknown ACP service command."))
	}
	_, err = os.Lstat(plan.file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return bad(err)
	}
	if err == nil {
		if len(plan.unload) > 0 && c.serviceRun(plan.status) == nil {
			if err := c.serviceRun(plan.unload[0]); err != nil {
				return bad(err)
			}
		}
		if err := os.Remove(plan.file); err != nil {
			return bad(err)
		}
		if plan.platform == "systemd" {
			if err := c.serviceRun(plan.unload[1]); err != nil {
				return bad(err)
			}
		}
		if plan.platform == "startup" {
			s, _ := c.currentSession()
			if pid := c.bridgeHolder(s); pid > 0 {
				if err := c.serviceRun([]string{"taskkill", "/pid", strconv.Itoa(pid), "/t", "/f"}); err != nil {
					return bad(err)
				}
			}
		}
	}
	return c.showResult(name, map[string]any{"file": plan.file}, "Removed "+plan.file+".", false)
}

func writeServiceFile(file, content string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".acp-service-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(content)
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), file)
}

func (c *client) restartServices(id string, plan bridgeService) int {
	name := commandName(id)
	restarted, err := c.restartServicePlan(plan)
	if err != nil {
		return c.showError(name, fail("ACP_SERVICE_FAILED", err.Error(), exitGeneral))
	}
	var lines []string
	for _, label := range restarted {
		lines = append(lines, "Restarted "+label+".")
	}
	if plan.platform == "startup" {
		lines = append(lines, "Automatic service restart is available on macOS and Linux.")
	}
	return c.showResult(name, map[string]any{"restarted": restarted}, strings.Join(lines, "\n"), false)
}

func (c *client) restartACPInstalledServices() []string {
	plan, err := c.bridgeServicePlan(nil, false)
	var restarted []string
	if err == nil {
		restarted, err = c.restartServicePlan(plan)
	}
	if err != nil {
		c.warn("Could not restart ACP services: " + err.Error())
	}
	return restarted
}

func (c *client) restartServicePlan(plan bridgeService) ([]string, error) {
	restarted := []string{}
	if plan.platform == "startup" {
		return restarted, nil
	}
	entries, err := os.ReadDir(filepath.Dir(plan.file))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	prefix, suffix := c.Bin+"-acp", ".service"
	if plan.platform == "launchd" {
		prefix, suffix = "com.nocobase."+prefix, ".plist"
	}
	for _, entry := range entries {
		label, ok := strings.CutSuffix(entry.Name(), suffix)
		if !ok || entry.IsDir() || (label != prefix && !strings.HasPrefix(label, prefix+"-")) {
			continue
		}
		target := label + suffix
		status := []string{"systemctl", "--user", "is-active", "--quiet", target}
		restart := []string{"systemctl", "--user", "restart", target}
		result := target
		if plan.platform == "launchd" {
			target = plan.domain + "/" + label
			status = []string{"launchctl", "print", target}
			restart = []string{"launchctl", "kickstart", "-k", target}
			result = label
		}
		if c.serviceRun(status) != nil {
			continue
		}
		if err := c.serviceRun(restart); err != nil {
			c.warn("Could not restart " + result + ": " + err.Error())
			continue
		}
		restarted = append(restarted, result)
	}
	return restarted, nil
}
