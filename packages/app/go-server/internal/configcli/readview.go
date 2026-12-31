package configcli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2/unstable"
	"go.yaml.in/yaml/v3"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/secrets"
)

// The deployment manifest sorts sections and fields for stable build output.
// Inspection presents stock defaults in provider registration order instead.
var inspectionDefaultsOrder = []struct{ section, fields string }{
	{"backup", "fileReferences"},
	{"config", "store locked notifier sync"},
	{"agents", "app cli runs conversations runners mcp"},
	{"auth", "authenticators session account"},
	{"authorization", ""},
	{"notification", "channels"},
	{"push", "contact"},
	{"secrets", ""},
	{"session", "enabled default cookie lifetime previousSecrets gcLottery stores"},
	{"server", "host port startLog"},
	{"spa", "indexPath"},
	{"logging", "level file loggers console"},
	{"drive", "default disks"},
	{"concurrency", "default backends"},
	{"queue", "backends"},
	{"messageBroker", "default backends"},
	{"jobs", "backends"},
	{"scheduler", "retentionDays maxOccurrencesPerSchedule autoPrune"},
	{"caching", "default providers"},
	{"i18n", "defaultLocale"},
	{"client", "personalSettings"},
	{"app", "name publicBasePath internalBasePath publicApiUrl"},
	{"audit", "retentionDays enabled autoDetect"},
	{"database", "default connections drivers"},
	{"snowflake", "workerId epoch"},
	{"users", "initialAdmin"},
	{"mail", "oauthCallbackUrl oauthReturnUrl automaticSyncIntervalMs syncBatchSize pushEnabled logRetentionDays providers"},
	{"apiKeys", "keyAdministrationRoutes systemApiKeyRoutes inboxChannel allowSameAsMe personalMaxDays personalDefaultDays idleDisableDays"},
}

// These declarations are optional even though their paths are not writable.
// The remaining optional rows come from the manifest's literal writable paths.
var inspectionOptionalOrder = []struct{ section, fields string }{
	{"apiKeys", "maxScopedKeyDays"}, {"mailers", ""}, {"auth", ""},
	{"notification", ""}, {"push", ""}, {"queue", "default"}, {"jobs", "default"},
	{"scheduler", "jobs"}, {"client", ""}, {"api", ""},
	{"audit", "captureBody redact transports"}, {"users", ""},
	{"mail", "imapSmtp.allowPlaintext imapSmtp.allowedPrivateHosts gmailPushAudience gmailPushServiceAccount jobs"},
}

type inspectionView struct {
	defaults, effective, base, deployment map[string]any
	paths                                  []string
	present, drivers                       map[string]bool
	variants                               map[string][]string
	concealed                              map[string]string
}

func readInspectionView(o options, cfg config.Config, i *config.Inspection, rules rules, file []byte) inspectionView {
	view := inspectionView{
		defaults: map[string]any{}, effective: map[string]any{}, base: map[string]any{}, deployment: map[string]any{},
		present: map[string]bool{}, drivers: map[string]bool{}, variants: map[string][]string{}, concealed: map[string]string{},
	}
	doc, _ := o.document("config-manifest.json")
	o.relocateStorageDefaults(doc)
	sections, _ := doc["sections"].(object)
	manifest, _ := os.ReadFile(filepath.Join(deploymentDir(o.root), "config-manifest.json"))
	manifestSections := inspectionYAMLChild(yamlDocument(manifest), "sections")
	declared := map[string][]string{}
	for _, name := range sortedKeys(sections) {
		sectionNode := inspectionYAMLChild(manifestSections, name)
		if groups := inspectionYAMLChild(sectionNode, "namedEntries"); groups != nil {
			for _, group := range groups.Content {
				path := inspectionYAMLChild(group, "path")
				if path != nil {
					view.variants[path.Value] = yamlKeys(inspectionYAMLChild(group, "variants"))
				}
			}
		}
		sec, _ := sections[name].(object)
		fields, _ := sec["knownPaths"].([]any)
		fieldNodes := inspectionYAMLChild(sectionNode, "knownPaths")
		for index, raw := range fields {
			field, _ := raw.(object)
			relative, _ := field["path"].(string)
			path := name + "." + relative
			value, exists := field["default"]
			if !exists || !validPath(path) || name == "backup" && relative != "fileReferences" {
				continue
			}
			var node *yaml.Node
			if fieldNodes != nil && index < len(fieldNodes.Content) {
				node = inspectionYAMLChild(fieldNodes.Content[index], "default")
			}
			addManifestDefault(&view, declared, i, name, path, value, node)
		}
	}
	walkLeaves("", i.Defaults, func(path string, value any) {
		if view.publicLeaf(i, path) {
			view.defaults[path] = i.Mask(path, value)
		} else if concealedInspectionLeaf(path) && i.PublicPath(path) == path {
			view.concealed[path] = "defaults"
		}
	})
	if len(sections) != 0 {
		if sections["authorization"] != nil {
			view.concealed["authorization.plugins"] = "defaults"
		}
		for _, path := range []string{"authorization", "secrets", "session.cookie", "session.previousSecrets", "app.publicBasePath", "config.store.type"} {
			section, _, _ := strings.Cut(path, ".")
			if sections[section] != nil {
				view.defaults[path] = config.Redacted
			}
		}
	}
	for _, entry := range inspectionDefaultsOrder {
		for _, field := range strings.Fields(entry.fields) {
			root := entry.section + "." + field
			if field == "drivers" && rules[entry.section].NamedEntries != nil {
				dialect := cfg.Database.Dialect
				if i.Store == "database" && slices.Contains(view.variants["database.connections"], dialect) {
					path := root + "." + dialect
					view.drivers[path] = true
					view.add(path, nil)
				}
				continue
			}
			view.addDefaults(root, declared[entry.section])
		}
		view.addDefaults(entry.section, nilIfTail(entry.section, declared[entry.section]))
	}
	for _, path := range []string{"auth.emailAndPassword.enabled", "auth.emailAndPassword.autoSignIn"} {
		if value, exists := view.defaults[path]; exists {
			view.add(path, value)
		}
	}
	for _, path := range sortedKeys(view.defaults) {
		view.add(path, view.defaults[path])
	}
	for _, layer := range []struct {
		values object
		target object
		source string
	}{
		{i.Effective, view.effective, "defaults"}, {i.Deployment, view.deployment, "deployment"},
	} {
		walkLeaves("", layer.values, func(path string, value any) {
			if !view.publicLeaf(i, path) {
				if concealedInspectionLeaf(path) && i.PublicPath(path) == path {
					view.concealed[path] = layer.source
				}
				return
			}
			if !publicAPIKeyField(path, value) && !(path == "apiKeys.systemApiKeyRoutes" && valueKind(value) == "boolean") {
				value = i.Mask(path, value)
			}
			layer.target[path] = value
		})
	}
	// These mappings are concealed as a unit, including in provenance layers.
	for _, path := range []string{"authorization", "secrets", "session.cookie"} {
		if _, exists := view.defaults[path]; !exists {
			continue
		}
		if _, exists := valueAt(i.Deployment, path); exists {
			view.deployment[path] = config.Redacted
		}
	}
	for path, value := range view.defaults {
		view.base[path] = value
		if _, exists := view.deployment[path]; !exists && variableFor(i, path) == "" {
			view.effective[path] = value
		}
	}
	for path, value := range view.deployment {
		view.base[path] = value
		if _, exists := view.effective[path]; !exists {
			view.effective[path] = value
		}
	}
	for _, path := range deploymentLeafOrder(file, cfg.ConfigFile) {
		if value, exists := view.effective[path]; exists {
			view.add(path, value)
		}
	}
	for _, path := range sortedKeys(view.effective) {
		view.add(path, view.effective[path])
	}
	if view.effective["notification.channels.inbox.type"] == "in-app" {
		view.add("notification.channels.inbox.provider", "in-app")
	}
	return view
}

func (v *inspectionView) applyStoredVariants(r rules, i *config.Inspection, stored object) {
	var replacements map[string]string
	for path, value := range stored {
		n, ok := r.named(path)
		if !ok || n.field != n.group.Discriminator {
			continue
		}
		selected, _ := value.(string)
		if variableFor(i, path) != "" {
			selected, _ = v.effective[path].(string)
		}
		if _, known := n.group.Variants[selected]; !known {
			continue
		}
		if replacements == nil {
			replacements = make(map[string]string)
		}
		replacements[n.root] = selected
	}
	var inferred []string
	v.paths = slices.DeleteFunc(v.paths, func(path string) bool {
		if strings.HasPrefix(path, "notification.channels.") && (strings.HasSuffix(path, ".provider") || strings.HasSuffix(path, ".type")) {
			_, base := v.base[path]
			_, override := stored[path]
			if !base && !override && variableFor(i, path) == "" {
				inferred = append(inferred, path)
				delete(v.present, path)
				return true
			}
		}
		if len(replacements) == 0 {
			return false
		}
		n, ok := r.named(path)
		selected, replaced := replacements[n.root]
		if !ok || !replaced || n.field == n.group.Discriminator {
			return false
		}
		if _, present := stored[path]; present && variableFor(i, path) == "" {
			return false
		}
		selector := n.root + "." + n.group.Discriminator
		remove := v.base[selector] != stored[selector] && variableFor(i, path) == ""
		if remove || r.selectedPolicy(path, i, selected).reason == "unknownPath" {
			delete(v.present, path)
			delete(v.effective, path)
			return true
		}
		return false
	})
	for _, path := range inferred {
		if _, replaced := replacements[path[:strings.LastIndexByte(path, '.')]]; !replaced {
			v.add(path, v.effective[path])
		}
	}
	for root, selected := range replacements {
		if strings.HasPrefix(root, "notification.channels.") {
			v.add(root+".provider", selected)
		}
	}
}

// Configuration merges retain a key's first position in each mapping. Add
// deployment and store paths after the code paths, then restore nesting order.
func (v *inspectionView) orderEffective() {
	rank := make(map[string]int, len(v.paths))
	for _, entry := range inspectionDefaultsOrder {
		rank[entry.section] = len(rank)
	}
	parts := func(path string) []string {
		if strings.HasPrefix(path, "auth.emailAndPassword.") {
			// The users provider adds built-in account settings after plugin defaults.
			return strings.Split("~users."+path, ".")
		}
		return strings.Split(path, ".")
	}
	ranks := make(map[string][]int, len(v.paths))
	for _, path := range v.paths {
		var prefix string
		for _, part := range parts(path) {
			if prefix == "" {
				prefix = part
			} else {
				prefix += "." + part
			}
			index, exists := rank[prefix]
			if !exists {
				index = len(rank)
				rank[prefix] = index
			}
			ranks[path] = append(ranks[path], index)
		}
	}
	slices.SortStableFunc(v.paths, func(a, b string) int { return slices.Compare(ranks[a], ranks[b]) })
}

func nilIfTail(section string, declared []string) []string {
	// The users provider adds these auth defaults after the other plugins.
	if section == "auth" {
		return nil
	}
	return declared
}

func addManifestDefault(view *inspectionView, declared map[string][]string, i *config.Inspection, section, path string, value any, node *yaml.Node) {
	if children, ok := value.(object); ok {
		keys := yamlKeys(node)
		if len(keys) == 0 {
			keys = sortedKeys(children)
		}
		for _, key := range keys {
			if child, exists := children[key]; exists {
				addManifestDefault(view, declared, i, section, path+"."+key, child, inspectionYAMLChild(node, key))
			}
		}
		return
	}
	if !validPath(path) || !view.publicLeaf(i, path) {
		return
	}
	if !slices.Contains(declared[section], path) {
		declared[section] = append(declared[section], path)
	}
	// The auth provider's fixed API-key discriminator and boolean are public.
	// Only the published defaults may expand the otherwise concealed mapping.
	if publicAPIKeyField(path, value) || path == "apiKeys.systemApiKeyRoutes" && valueKind(value) == "boolean" {
		view.defaults[path] = value
	} else {
		view.defaults[path] = i.Mask(path, value)
	}
}

func publicAPIKeyField(path string, value any) bool {
	return path == "auth.authenticators.api-key.type" && value == "api-key" ||
		path == "auth.authenticators.api-key.enabled" && valueKind(value) == "boolean"
}

func concealedInspectionLeaf(path string) bool {
	return strings.HasPrefix(path, "authorization.") || strings.HasPrefix(path, "secrets.") || strings.HasPrefix(path, "session.cookie.")
}

func (v *inspectionView) publicLeaf(i *config.Inspection, path string) bool {
	if concealedInspectionLeaf(path) || path == "auth.authenticators.api-key" {
		return false
	}
	return i.PublicPath(path) == path || path == "auth.authenticators.api-key.type" || path == "auth.authenticators.api-key.enabled"
}

func (v *inspectionView) add(path string, value any) {
	if !v.present[path] {
		v.present[path] = true
		v.paths = append(v.paths, path)
		v.effective[path] = value
	}
}

func (v *inspectionView) addDefaults(prefix string, declared []string) {
	if value, exists := v.defaults[prefix]; exists {
		v.add(prefix, value)
		return
	}
	for _, path := range declared {
		if strings.HasPrefix(path, prefix+".") {
			v.add(path, v.defaults[path])
		}
	}
	for _, path := range sortedKeys(v.defaults) {
		if strings.HasPrefix(path, prefix+".") && (prefix != "auth" || !strings.HasPrefix(path, "auth.emailAndPassword.")) {
			v.add(path, v.defaults[path])
		}
	}
}

func (v *inspectionView) addOptional(r rules, i *config.Inspection) {
	add := func(section string, paths []string) {
		for _, relative := range paths {
			path := section + "." + relative
			publicPasswordReset := path == "auth.passwordReset.enabled" || path == "auth.passwordReset.mailer"
			if !validPath(path) || !v.publicLeaf(i, path) && !publicPasswordReset || v.present[path] {
				continue
			}
			blocked := false
			for parent := path; strings.Contains(parent, "."); {
				parent = parent[:strings.LastIndexByte(parent, '.')]
				if v.present[parent] {
					blocked = true
					break
				}
			}
			if !blocked {
				v.add(path, nil)
			}
		}
	}
	for _, entry := range inspectionOptionalOrder {
		if _, exists := r[entry.section]; exists {
			add(entry.section, r[entry.section].Writable)
			add(entry.section, strings.Fields(entry.fields))
		}
	}
	for _, section := range sortedKeys(r) {
		add(section, r[section].Writable)
	}
}

func (v *inspectionView) selectPaths(paths []string, effectiveCount int) []string {
	if len(paths) == 0 {
		return v.paths
	}
	selected := make([]string, 0)
	seen := map[string]bool{}
	for _, prefix := range paths {
		if v.concealed[prefix] != "" && !seen[prefix] {
			seen[prefix] = true
			selected = append(selected, prefix)
		}
		for index, path := range v.paths {
			if !seen[path] && (path == prefix || index < effectiveCount && strings.HasPrefix(path, prefix+".")) {
				seen[path] = true
				selected = append(selected, path)
			}
		}
	}
	for _, path := range v.paths[effectiveCount:] {
		if !seen[path] && matches(path, paths) {
			selected = append(selected, path)
		}
	}
	return selected
}

func yamlDocument(data []byte) *yaml.Node {
	var root yaml.Node
	if yaml.Unmarshal(data, &root) != nil || len(root.Content) == 0 {
		return nil
	}
	return root.Content[0]
}

func inspectionYAMLChild(node *yaml.Node, key string) *yaml.Node {
	child, _ := yamlChild(node, key)
	return child
}

func yamlKeys(node *yaml.Node) []string {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	keys := make([]string, 0, len(node.Content)/2)
	for index := 0; index < len(node.Content); index += 2 {
		keys = append(keys, node.Content[index].Value)
	}
	return keys
}

func deploymentLeafOrder(data []byte, file string) []string {
	if strings.EqualFold(filepath.Ext(file), ".toml") {
		return tomlLeafOrder(data)
	}
	return mappingLeafOrder(yamlDocument(data))
}

func mappingLeafOrder(root *yaml.Node) []string {
	var order []string
	var walk func(string, *yaml.Node)
	walk = func(path string, node *yaml.Node) {
		if node.Kind == yaml.AliasNode {
			node = node.Alias
		}
		if node.Kind != yaml.MappingNode {
			order = append(order, path)
			return
		}
		for index := 0; index < len(node.Content); index += 2 {
			key := node.Content[index].Value
			if path != "" {
				key = path + "." + key
			}
			walk(key, node.Content[index+1])
		}
	}
	if root != nil {
		walk("", root)
	}
	return order
}

func tomlLeafOrder(data []byte) []string {
	var order, table []string
	var parser unstable.Parser
	parser.Reset(data)
	for parser.NextExpression() {
		expr := parser.Expression()
		var parts []string
		keys := expr.Key()
		for keys.Next() {
			parts = append(parts, string(keys.Node().Data))
		}
		switch expr.Kind {
		case unstable.Table, unstable.ArrayTable:
			table = parts
		case unstable.KeyValue:
			order = append(order, strings.Join(append(slices.Clone(table), parts...), "."))
		}
	}
	return order
}

// The reference reads store entries in the backend's scan order. The store
// snapshot supplies all values and their revision, while this query supplies
// presentation order only. Newly changed paths can still be ordered by name.
func inspectionStoreOrder(ctx context.Context, db *sql.DB, dialect string, snapshot config.StoreSnapshot) []string {
	if len(snapshot.Entries) < 2 {
		return sortedKeys(snapshot.Entries)
	}
	column, table, order := "path", "config_entries", ""
	switch dialect {
	case "oracle":
		column, table = `"path"`, `"config_entries"`
	case "sqlite":
		order = " ORDER BY rowid"
	}
	paths := make([]string, 0, len(snapshot.Entries))
	seen := make(map[string]bool, len(snapshot.Entries))
	rows, err := db.QueryContext(ctx, "SELECT "+column+" FROM "+table+order)
	if err == nil {
		defer rows.Close()
		for rows.Next() && len(paths) < len(snapshot.Entries) {
			var path string
			if rows.Scan(&path) == nil && !seen[path] {
				if _, exists := snapshot.Entries[path]; exists {
					paths = append(paths, path)
					seen[path] = true
				}
			}
		}
	}
	if len(paths) < len(snapshot.Entries) {
		for _, path := range sortedKeys(snapshot.Entries) {
			if !seen[path] {
				paths = append(paths, path)
			}
		}
	}
	return paths
}

func inspectionStoreValues(cfg config.Config, snapshot config.StoreSnapshot, i *config.Inspection) (object, map[string]string, bool) {
	values := object{}
	unavailable := map[string]string{}
	if len(snapshot.Entries) == 0 {
		return values, unavailable, false
	}
	keys, _ := secrets.New(cfg.SecretKeys, config.EntrySealingPurpose)
	const corrupted = "Could not decrypt the stored value (damaged sealed data)"
	rejected := false
	for path, entry := range snapshot.Entries {
		raw := entry.Value
		if entry.Sealed {
			if !keys.Ready() {
				rejected = true
				continue
			}
			clear, err := keys.Open(entry.Envelope, path)
			if err != nil {
				unavailable[path] = corrupted
				if errors.Is(err, secrets.ErrKeyUnknown) || errors.Is(err, secrets.ErrNotConfigured) {
					unavailable[path] = "Could not decrypt the stored value (sealed with another secrets key)"
				}
				continue
			}
			raw = []byte(clear)
		}
		var value any
		if json.Unmarshal(raw, &value) != nil {
			unavailable[path] = corrupted
			continue
		}
		if entry.Sealed || i.IsSensitive(path) && !publicAPIKeyField(path, value) {
			i.Conceal(value)
			if !entry.Sealed {
				unavailable[path] = "Ignored a stored value kept unencrypted for a setting that must be encrypted"
				continue
			}
			value = config.Redacted
		}
		values[path] = value
	}
	return values, unavailable, rejected
}
