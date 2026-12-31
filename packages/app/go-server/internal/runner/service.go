package runner

import (
	"context"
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

const defaultServiceLabel = "com.nocobase.runner"

var validServiceLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)

type ServicePlan struct {
	Label     string     `json:"label"`
	Platform  string     `json:"platform"`
	File      string     `json:"file"`
	Content   string     `json:"content"`
	Install   [][]string `json:"install"`
	Uninstall [][]string `json:"uninstall"`
	Restart   []string   `json:"restart"`
}

func xmlValue(s string) string {
	var out strings.Builder
	_ = xml.EscapeText(&out, []byte(s))
	return out.String()
}

func systemdEscape(s string) string {
	quoted := strings.NewReplacer("%", "%%", "$", "$$", "\\", `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s)
	return `"` + quoted + `"`
}

// PlanService returns a side-effect-free definition for a per-user service.
func (s Store) PlanService(platform, home, label string, uid int) (ServicePlan, error) {
	if label == "" {
		label = defaultServiceLabel
	}
	if !validServiceLabel.MatchString(label) || !filepath.IsAbs(home) {
		return ServicePlan{}, errors.New("invalid runner service label or user home")
	}
	command := s.CurrentBinary()
	env := map[string]string{"PATH": trustedPath(), "NOCOBASE_RUNNER_HOME": s.Home, "NOCOBASE_RUNNER_WORK_ROOT": s.Work, "NOCOBASE_RUNNER_MANAGED": "1"}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	plan := ServicePlan{Label: label, Platform: platform}
	switch platform {
	case "darwin":
		plan.File = filepath.Join(home, "Library", "LaunchAgents", label+".plist")
		var body strings.Builder
		fmt.Fprintf(&body, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict>\n<key>Label</key><string>%s</string>\n<key>ProgramArguments</key><array><string>%s</string><string>service:run</string></array>\n<key>EnvironmentVariables</key><dict>\n", xmlValue(label), xmlValue(command))
		for _, key := range keys {
			fmt.Fprintf(&body, "<key>%s</key><string>%s</string>\n", key, xmlValue(env[key]))
		}
		fmt.Fprintf(&body, "</dict>\n<key>RunAtLoad</key><true/>\n<key>KeepAlive</key><true/>\n<key>ThrottleInterval</key><integer>60</integer>\n<key>StandardErrorPath</key><string>%s</string>\n</dict></plist>\n", xmlValue(filepath.Join(s.Home, "service.log")))
		plan.Content = body.String()
		domain := "gui/" + strconv.Itoa(uid)
		plan.Install = [][]string{{"launchctl", "bootstrap", domain, plan.File}}
		plan.Uninstall = [][]string{{"launchctl", "bootout", domain + "/" + label}}
		plan.Restart = []string{"launchctl", "kickstart", "-k", domain + "/" + label}
	case "linux":
		unit := label + ".service"
		if label == defaultServiceLabel {
			unit = "nocobase-runner.service"
		}
		plan.File = filepath.Join(home, ".config", "systemd", "user", unit)
		var body strings.Builder
		fmt.Fprintf(&body, "[Unit]\nDescription=NocoBase runner\nAfter=network-online.target\nStartLimitIntervalSec=0\n\n[Service]\nExecStart=%s service:run\n", systemdEscape(command))
		for _, key := range keys {
			fmt.Fprintf(&body, "Environment=%s\n", systemdEscape(key+"="+env[key]))
		}
		body.WriteString("Restart=always\nRestartSec=60\nStandardOutput=null\nStandardError=journal\nKillMode=mixed\n\n[Install]\nWantedBy=default.target\n")
		plan.Content = body.String()
		plan.Install = [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", unit}, {"systemctl", "--user", "restart", unit}}
		plan.Uninstall = [][]string{{"systemctl", "--user", "disable", "--now", unit}, {"systemctl", "--user", "daemon-reload"}}
		plan.Restart = []string{"systemctl", "--user", "restart", unit}
	default:
		return ServicePlan{}, errors.New("runner user services require macOS or Linux")
	}
	return plan, nil
}

func (s Store) ServicePlan(label string) (ServicePlan, error) {
	if label == "" {
		err := readJSON(filepath.Join(s.Home, "service.json"), &label)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return ServicePlan{}, err
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ServicePlan{}, err
	}
	return s.PlanService(runtime.GOOS, home, label, os.Getuid())
}

func (s Store) InstallService(ctx context.Context, plan ServicePlan) error {
	registrations, err := s.Registrations()
	if err != nil {
		return err
	}
	if len(registrations) == 0 {
		return errors.New("register the runner before installing a service")
	}
	settings, err := s.Settings()
	if err != nil {
		return err
	}
	if !settings.Trusted || len(settings.Plugins) == 0 && !settings.AllowBuildJobs {
		return errors.New("configure trusted local execution before installing a service")
	}
	var installed string
	_ = readJSON(filepath.Join(s.Home, "service.json"), &installed)
	if _, err := os.Lstat(plan.File); err == nil {
		if installed != plan.Label {
			return errors.New("runner service definition already exists outside this installation")
		}
		if plan.Platform == "darwin" {
			_ = runService(ctx, plan.Uninstall[0])
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !s.Installed() {
		if _, err := s.Install(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(plan.File), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(plan.File), ".runner-service-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(plan.Content)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), plan.File); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(s.Home, "service.json"), plan.Label); err != nil {
		return err
	}
	for _, command := range plan.Install {
		if err := runService(ctx, command); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) RemoveService(ctx context.Context, plan ServicePlan) error {
	var installed string
	if err := readJSON(filepath.Join(s.Home, "service.json"), &installed); err != nil || installed != plan.Label {
		return errors.New("this runner installation does not own the service")
	}
	if err := runService(ctx, plan.Uninstall[0]); err != nil {
		return err
	}
	if err := os.Remove(plan.File); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(plan.Uninstall) > 1 {
		if err := runService(ctx, plan.Uninstall[1]); err != nil {
			return err
		}
	}
	return os.Remove(filepath.Join(s.Home, "service.json"))
}

func (s Store) RestartService(ctx context.Context, plan ServicePlan) error {
	var installed string
	if err := readJSON(filepath.Join(s.Home, "service.json"), &installed); err != nil || installed != plan.Label {
		return errors.New("this runner installation does not own the service")
	}
	return runService(ctx, plan.Restart)
}

func runService(ctx context.Context, argv []string) error {
	command := exec.CommandContext(ctx, argv[0], argv[1:]...)
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("service command %s failed: %w", argv[0], err)
	}
	return nil
}
