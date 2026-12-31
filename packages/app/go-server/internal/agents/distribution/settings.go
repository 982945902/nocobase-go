package distribution

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const titlePath = "client.app.title"

var cliFields = []string{"enabled", "readOnly", "excludedModules", "bin", "displayName"}
var mcpFields = []string{"enabled", "readOnly", "excludedModules"}
var moduleName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
var cliBin = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
var envPart = regexp.MustCompile(`[^A-Za-z0-9]+`)
var control = regexp.MustCompile(`[\p{Cc}\x{2028}\x{2029}]+`)

type accessSettings struct {
	Enabled, ReadOnly                 bool
	ExcludedModules                   []string
	Bin, DisplayName, title, revision string
}

type branding struct {
	Bin         string   `json:"bin"`
	DisplayName string   `json:"displayName"`
	EnvPrefix   string   `json:"envPrefix"`
	Skills      []string `json:"skills"`
	product     string
}

func loadBrand(h *host.Host) branding {
	var pkg struct {
		DisplayName string `json:"displayName"`
		Nocobase    struct {
			CLI branding `json:"cli"`
		} `json:"nocobase"`
	}
	_ = readJSON(filepath.Join(h.Config.Paths.Code, "package.json"), &pkg)
	brand := pkg.Nocobase.CLI
	brand.product, _ = h.Config.Setting("agents.cli.name").Value.(string)
	if brand.product == "" {
		brand.product = brand.Bin
	}
	if brand.product == "" {
		brand.product = "nocobase-app"
	}
	if !productName.MatchString(brand.product) || brand.product == runnerProduct {
		brand.product = "nocobase-app"
	}
	if !productName.MatchString(brand.Bin) || brand.Bin == runnerProduct {
		brand.Bin = brand.product
	}
	if brand.DisplayName == "" {
		brand.DisplayName = pkg.DisplayName
	}
	if brand.DisplayName == "" {
		brand.DisplayName, _ = h.Config.Setting("agents.app.name").Value.(string)
	}
	if brand.DisplayName == "" {
		brand.DisplayName = brand.Bin
	}
	brand.DisplayName = strings.TrimSpace(control.ReplaceAllString(brand.DisplayName, " "))
	return brand
}

func fields(section string) []string {
	if section == "cli" {
		return cliFields
	}
	return mcpFields
}
func pathFor(section, field string) string { return "agents." + section + "." + field }
func pathsFor(section string) []string {
	paths := make([]string, 0, len(fields(section))+1)
	for _, field := range fields(section) {
		paths = append(paths, pathFor(section, field))
	}
	if section == "cli" {
		paths = append(paths, titlePath)
	}
	return paths
}

func (s server) snapshot(r *http.Request, section string) (config.StoreSnapshot, error) {
	if !s.h.Config.StoreEnabled() {
		return config.StoreSnapshot{Revision: "0"}, nil
	}
	return config.LoadStore(r.Context(), s.h.DB, pathsFor(section))
}
func (s server) readSettings(r *http.Request, section string) (accessSettings, error) {
	snapshot, err := s.snapshot(r, section)
	if err != nil {
		return accessSettings{}, err
	}
	return s.fromSettings(section, snapshot), nil
}
func (s server) fromSettings(section string, snapshot config.StoreSnapshot) accessSettings {
	current := accessSettings{revision: snapshot.Revision, ExcludedModules: []string{}}
	value := func(key string, dest any) {
		setting := s.h.Config.Setting(key)
		decodeValue(setting.Value, dest)
		if entry, ok := snapshot.Entries[key]; ok && !entry.Sealed && !setting.Locked && setting.Source != "env" {
			_ = json.Unmarshal(entry.Value, dest)
		}
	}
	value(pathFor(section, "enabled"), &current.Enabled)
	value(pathFor(section, "readOnly"), &current.ReadOnly)
	value(pathFor(section, "excludedModules"), &current.ExcludedModules)
	current.ExcludedModules = slices.DeleteFunc(current.ExcludedModules, func(module string) bool { return !moduleName.MatchString(module) })
	slices.Sort(current.ExcludedModules)
	current.ExcludedModules = slices.Compact(current.ExcludedModules)
	if current.ExcludedModules == nil {
		current.ExcludedModules = []string{}
	}
	if section == "cli" {
		value(pathFor(section, "bin"), &current.Bin)
		current.Bin = strings.TrimSpace(current.Bin)
		if !cliBin.MatchString(current.Bin) {
			current.Bin = ""
		}
		if current.Bin != "" {
			if c, err := s.catalog(); err == nil && slices.Contains(c.ReservedBins, current.Bin) {
				current.Bin = ""
			}
		}
		value(pathFor(section, "displayName"), &current.DisplayName)
		current.DisplayName = strings.TrimSpace(current.DisplayName)
		if !validDisplay(current.DisplayName) {
			current.DisplayName = ""
		}
		value(titlePath, &current.title)
		current.title = strings.TrimSpace(control.ReplaceAllString(current.title, " "))
	}
	return current
}

func validDisplay(value string) bool {
	return len(utf16.Encode([]rune(value))) <= 80 && !strings.ContainsFunc(value, func(c rune) bool { return unicode.IsControl(c) || c == '\u2028' || c == '\u2029' })
}

func (s server) binEditable() bool {
	kind, _ := s.h.Config.Setting("agents.cli.package.kind").Value.(string)
	_, npm := s.assets.npm[s.brand.product]
	return kind != "npm" && !npm
}
func (s server) liveBrand(current accessSettings) branding {
	brand := s.brand
	if current.Bin != "" && s.binEditable() {
		brand.Bin = current.Bin
		brand.EnvPrefix = ""
	}
	if brand.EnvPrefix == "" {
		brand.EnvPrefix = strings.ToUpper(strings.Trim(envPart.ReplaceAllString(brand.Bin, "_"), "_"))
	}
	if current.title != "" {
		brand.DisplayName = current.title
	}
	if current.DisplayName != "" {
		brand.DisplayName = current.DisplayName
	}
	return brand
}
func (s server) cliArtifact() (source, version any) {
	if m := s.assets.product(s.brand.product); m != nil {
		return "tarball", m.current
	}
	if source := s.assets.npm[s.brand.product]; source.valid() {
		return "npm", source.Version
	}
	return nil, nil
}

func (s server) cliInfo(w http.ResponseWriter, r *http.Request) error {
	actor, err := s.distributionActor(r, false)
	if err != nil {
		return err
	}
	current, err := s.readSettings(r, "cli")
	if err != nil {
		return err
	}
	allowed := actor.cliUse
	manageAccess := actor.can("agents.cliAccess", "manage")
	manage := manageAccess || actor.can("agents.agents", "manage") || actor.can("agents.runners", "manage")
	var source, version any
	if allowed || manage {
		source, version = s.cliArtifact()
	}
	brand := s.liveBrand(current)
	w.Header().Set("Cache-Control", "no-store")
	return jsonData(w, http.StatusOK, map[string]any{"enabled": current.Enabled, "readOnly": current.ReadOnly, "allowed": allowed, "available": source != nil, "source": source, "version": version, "bin": brand.Bin, "displayName": brand.DisplayName, "envPrefix": brand.EnvPrefix, "hasSkills": len(brand.Skills) > 0, "canManage": manage, "canManageAccess": manageAccess && s.h.Config.StoreEnabled()})
}
func (s server) mcpInfo(w http.ResponseWriter, r *http.Request) error {
	if id, _, _, err := s.runIdentity(r); err != nil {
		return err
	} else if id != "" {
		return agentError(apierror.PermissionDenied, "SCOPED_KEY_FORBIDDEN", "This endpoint does not accept scoped credentials.")
	}
	p, err := s.h.Person(r)
	if err != nil {
		return err
	}
	current, err := s.readSettings(r, "mcp")
	if err != nil {
		return err
	}
	return jsonData(w, http.StatusOK, map[string]any{"appName": s.brand.DisplayName, "enabled": current.Enabled, "readOnly": current.ReadOnly, "endpoint": s.base() + "/api/mcp", "canUse": can(p, r, "agents.mcpClient", "use"), "canManage": can(p, r, "agents.mcp", "manage") && s.h.Config.StoreEnabled()})
}

func (s server) settingsView(c catalog, section string, current accessSettings, manage bool) map[string]any {
	store := s.h.Config.StoreEnabled()
	modules := c.MCPModules
	view := map[string]any{"enabled": current.Enabled, "readOnly": current.ReadOnly, "excludedModules": current.ExcludedModules, "revision": current.revision, "storeEnabled": store, "canManage": manage && store}
	if section == "mcp" {
		view["endpoint"] = s.base() + "/api/mcp"
	} else {
		modules = c.CLIModules
		source, version := s.cliArtifact()
		live := s.liveBrand(current)
		defaultDisplay := s.brand.DisplayName
		if current.title != "" {
			defaultDisplay = current.title
		}
		configuredBin := current.Bin
		if !s.binEditable() {
			configuredBin = ""
		}
		for k, v := range map[string]any{"available": source != nil, "source": source, "version": version, "bin": live.Bin, "displayName": live.DisplayName, "envPrefix": live.EnvPrefix, "hasSkills": len(live.Skills) > 0, "defaultBin": s.brand.Bin, "product": s.brand.product, "configuredBin": configuredBin, "defaultDisplayName": defaultDisplay, "configuredDisplayName": current.DisplayName, "binEditable": s.binEditable(), "installScriptPath": s.base() + distPath + "/installScript"} {
			view[k] = v
		}
	}
	moduleViews := make([]map[string]any, 0, len(modules))
	for _, module := range modules {
		entry := map[string]any{"module": module.ID, "name": module.Name, "description": module.Description, "category": module.Category, "open": !slices.Contains(current.ExcludedModules, module.ID)}
		if section == "cli" {
			entry["commands"] = module.Commands
		} else {
			entry["actions"] = module.Actions
		}
		moduleViews = append(moduleViews, entry)
	}
	view["modules"] = moduleViews
	return view
}

func (s server) settings(section string) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		resource := "agents.mcp"
		if section == "cli" {
			resource = "agents.cliAccess"
		}
		// The settings routes accept scoped credentials only through their ACL.
		actor, err := s.settingsActor(r, resource)
		if err != nil {
			return err
		}
		c, err := s.catalog()
		if err != nil {
			return err
		}
		snapshot, err := s.snapshot(r, section)
		if err != nil {
			return err
		}
		if r.Method != http.MethodPatch {
			return jsonData(w, http.StatusOK, s.settingsView(c, section, s.fromSettings(section, snapshot), actor.manage))
		}
		revision, patch, err := s.settingsPatch(w, r, section, c)
		if err != nil {
			return err
		}
		result := map[string]any{"takesEffect": "now"}
		if len(patch) == 0 {
			result["hint"] = "Nothing changed."
		} else {
			if !s.h.Config.StoreEnabled() {
				return configError(apierror.FailedPrecondition, "CONFIG_STORE_DISABLED", "The application has no writable configuration store.", nil)
			}
			if revision == nil {
				revision = &snapshot.Revision
			}
			snapshot, err = config.UpdateStore(r.Context(), s.h.DB, pathsFor(section), *revision, actor.id, func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
				var locked []string
				for key := range patch {
					setting := s.h.Config.Setting(key)
					if setting.Locked {
						locked = append(locked, key)
					}
					if setting.Source == "env" {
						result["takesEffect"] = "shadowed"
					}
				}
				if len(locked) > 0 {
					slices.Sort(locked)
					return nil, configError(apierror.InvalidArgument, "CONFIG_PATH_NOT_WRITABLE", "One or more configuration paths are read-only.", map[string]any{"paths": locked})
				}
				return patch, nil
			})
			if err != nil {
				return err
			}
		}
		result["settings"] = s.settingsView(c, section, s.fromSettings(section, snapshot), true)
		return jsonData(w, http.StatusOK, result)
	}
}

type settingsActor struct {
	id     string
	manage bool
}

func (s server) settingsPatch(w http.ResponseWriter, r *http.Request, section string, c catalog) (*string, map[string]json.RawMessage, error) {
	input := map[string]json.RawMessage{}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := decoder.Decode(&input); err != nil || input == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, nil, fieldError("", "Expected a JSON object.")
	}
	var revision *string
	patch := make(map[string]json.RawMessage, len(input))
	for key, raw := range input {
		if bytes.Equal(raw, []byte("null")) {
			return nil, nil, fieldError(key, "Null is not a valid setting.")
		}
		if key == "revision" {
			if json.Unmarshal(raw, &revision) != nil {
				return nil, nil, fieldError(key, "Expected a string.")
			}
			continue
		}
		if !slices.Contains(fields(section), key) {
			return nil, nil, fieldError(key, "Unknown setting.")
		}
		var normalized any
		switch key {
		case "enabled", "readOnly":
			var flag bool
			if json.Unmarshal(raw, &flag) != nil {
				return nil, nil, fieldError(key, "Expected true or false.")
			}
			normalized = flag
		case "bin":
			var bin string
			if json.Unmarshal(raw, &bin) != nil {
				return nil, nil, fieldError(key, "Expected a command name.")
			}
			bin = strings.TrimSpace(bin)
			if bin != "" && (!cliBin.MatchString(bin) || slices.Contains(c.ReservedBins, bin)) {
				return nil, nil, fieldError(key, "Expected an available command name with 2 to 32 lowercase letters, digits or hyphens.")
			}
			if !s.binEditable() && bin != "" && bin != s.brand.Bin {
				return nil, nil, agentError(apierror.InvalidArgument, "CLI_BIN_NOT_EDITABLE", "The CLI command name cannot be customized for an npm-distributed CLI package.")
			}
			normalized = bin
		case "displayName":
			var name string
			if json.Unmarshal(raw, &name) != nil || !validDisplay(name) {
				return nil, nil, fieldError(key, "Expected a single line of at most 80 characters without control characters.")
			}
			normalized = strings.TrimSpace(name)
		case "excludedModules":
			var modules []string
			if json.Unmarshal(raw, &modules) != nil || len(modules) > 500 || slices.ContainsFunc(modules, func(m string) bool { return !moduleName.MatchString(m) }) {
				return nil, nil, fieldError(key, "Expected at most 500 module IDs such as support-tickets.")
			}
			slices.Sort(modules)
			normalized = slices.Compact(modules)
		}
		patch[pathFor(section, key)], _ = json.Marshal(normalized)
	}
	return revision, patch, nil
}
func configError(status apierror.Status, reason, message string, metadata map[string]any) error {
	return apierror.New(apierror.Options{Status: status, Domain: "config", Reason: reason, Message: message, Metadata: metadata})
}
