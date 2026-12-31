package appearance

import (
	"net/url"
	"regexp"
	"slices"

	"nocobase.local/server/internal/config"
)

type view struct {
	Revision       string         `json:"revision"`
	StoreEnabled   bool           `json:"storeEnabled"`
	CanManage      bool           `json:"canManage"`
	UploadsEnabled bool           `json:"uploadsEnabled"`
	Items          []item         `json:"items"`
	Locales        []localeOption `json:"locales"`
}

type origin struct {
	Source     string `json:"source"`
	SourceName string `json:"sourceName,omitempty"`
}

type item struct {
	Path  string `json:"path"`
	Type  string `json:"type"`
	Value any    `json:"value"`
	origin
	Variable       string   `json:"variable,omitempty"`
	StoreValue     any      `json:"storeValue,omitempty"`
	ShadowedBy     string   `json:"shadowedBy,omitempty"`
	BaseValue      any      `json:"baseValue,omitempty"`
	BaseSource     *origin  `json:"baseSource,omitempty"`
	Editable       bool     `json:"editable"`
	ReadonlyReason string   `json:"readonlyReason,omitempty"`
	Apply          string   `json:"apply"`
	Secret         bool     `json:"secret"`
	Enum           []string `json:"enum,omitempty"`
	Status         string   `json:"status"`
	Actions        []string `json:"actions"`
}

func (s service) view(snapshot config.StoreSnapshot, canManage bool) view {
	result := view{Revision: snapshot.Revision, StoreEnabled: s.cfg.StoreEnabled(), CanManage: canManage, UploadsEnabled: s.disk != "", Items: make([]item, 0, len(fields)), Locales: s.localeOptions(snapshot)}
	parents := make(map[string]bool, 2)
	for _, f := range fields {
		if !f.offered(s.cfg) {
			continue
		}
		if parent := scalarParent(s.cfg, f); parent != "" {
			if !parents[parent] {
				parents[parent] = true
				result.Items = append(result.Items, s.settingItem(field{path: parent}, snapshot, false, "notWritable"))
			}
			continue
		}
		result.Items = append(result.Items, s.settingItem(f, snapshot, canManage, readonly(s.cfg, f, s.cfg.Setting(f.path))))
	}
	orderAppearanceItems(result.Items, s.cfg.AppearanceDeploymentPaths())
	return result
}

// The configuration inspector walks the merged tree before adding missing
// manifest fields. Each layer appends new keys to their parent without moving
// a key already introduced by a lower layer.
func orderAppearanceItems(items []item, deployedPaths []string) {
	var root settingOrder
	root.add(localePath)
	root.add("client.personalSettings.openMode")
	for _, path := range deployedPaths {
		root.add(path)
	}
	for _, entry := range items {
		if entry.Value != nil {
			root.add(entry.Path)
		}
	}
	ranks := make(map[string]int, len(items))
	root.rank(ranks)
	slices.SortStableFunc(items, func(a, b item) int {
		aRank, aPresent := ranks[a.Path]
		if !aPresent {
			aRank = len(ranks)
		}
		bRank, bPresent := ranks[b.Path]
		if !bPresent {
			bRank = len(ranks)
		}
		return aRank - bRank
	})
}

type settingOrder struct {
	path     string
	children []settingOrder
}

func (o *settingOrder) add(path string) {
	parent := o
	for i := 1; i <= len(path); i++ {
		if i != len(path) && path[i] != '.' {
			continue
		}
		prefix := path[:i]
		index := slices.IndexFunc(parent.children, func(child settingOrder) bool { return child.path == prefix })
		if index < 0 {
			index = len(parent.children)
			parent.children = append(parent.children, settingOrder{path: prefix})
		}
		parent = &parent.children[index]
	}
}

func (o settingOrder) rank(ranks map[string]int) {
	for _, child := range o.children {
		ranks[child.path] = len(ranks)
		child.rank(ranks)
	}
}

func (s service) settingItem(f field, snapshot config.StoreSnapshot, canManage bool, refusal string) item {
	source := s.cfg.Setting(f.path)
	value := defaultValue(s.cfg, f, source)
	entry, exists := snapshot.Entries[f.path]
	stored := storedValue(f, entry)
	result := item{Path: f.path, Type: "string", origin: origin{Source: source.Source}, Variable: source.Variable, Editable: refusal == "" && source.Variable == "", ReadonlyReason: refusal, Apply: "live", Enum: f.choices, Status: "default", Actions: []string{}}
	if source.Source == "deployment" {
		result.SourceName = source.SourceName
	}
	if refusal == "" && source.Variable == "" && stored != nil {
		value = stored
		result.origin = origin{Source: "store"}
	}
	switch {
	case refusal != "":
		result.Status = "readonly"
	case source.Variable != "":
		result.Status = "lockedByEnv"
		result.ReadonlyReason = "shadowedByEnv"
	case stored != nil:
		result.Status = "customized"
	}
	if source.Variable != "" && stored != nil {
		result.StoreValue = publicValue(stored)
		result.ShadowedBy = source.Variable
	}
	base := source.BaseValue
	if base == nil && source.Variable == "" {
		base = defaultValue(s.cfg, f, source)
	}
	if base != nil {
		baseSource, baseName := s.cfg.BaseSource(f.path)
		result.BaseValue, result.BaseSource = publicValue(base), &origin{baseSource, baseName}
	}
	switch value.(type) {
	case bool:
		result.Type = "boolean"
	case int, int64, float64:
		result.Type = "number"
	case map[string]any:
		result.Type = "object"
	case []any:
		result.Type = "array"
	}
	result.Value = publicValue(value)
	if canManage && refusal == "" {
		result.Actions = append(result.Actions, "set")
		if exists {
			result.Actions = append(result.Actions, "reset")
		}
	}
	return result
}

func (s service) localeOptions(snapshot config.StoreSnapshot) []localeOption {
	f := field{name: "defaultLocale", path: localePath}
	source := s.cfg.Setting(localePath)
	if readonly(s.cfg, f, source) == "" && source.Variable == "" {
		if value := storedValue(f, snapshot.Entries[localePath]); value != nil {
			return locales(value)
		}
	}
	return locales(defaultValue(s.cfg, f, source))
}

var credentialAssignment = regexp.MustCompile(`(?i)\b[\w.-]*(?:secret|password|passwd|pass|token|api_?key|credential|auth)\s*=`)
var credentialAuthority = regexp.MustCompile(`(?i)^\s*(?:jdbc:)?[a-z][a-z0-9+.-]*://[^:/?#]*:[^/?#]+@`)

func publicValue(value any) any {
	switch value := value.(type) {
	case map[string]any, []any:
		return "[redacted]"
	case string:
		if credentialAssignment.MatchString(value) || credentialAuthority.MatchString(value) {
			return "[redacted]"
		}
		if parsed, err := url.Parse(value); err == nil && parsed.User != nil {
			if _, hasPassword := parsed.User.Password(); hasPassword {
				return "[redacted]"
			}
		}
	}
	return value
}
