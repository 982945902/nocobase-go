package authorization

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const Namespace = "@nocobase/app-plugin-authorization"

var camelCase = regexp.MustCompile(`([a-z0-9])([A-Z])`)
var labelSeparators = strings.NewReplacer("_", " ", "-", " ")

// OptionLabel supplies the default translation namespace and display fallback used by options routes.
func OptionLabel(label Label) Label {
	if label.Namespace == "" {
		label.Namespace = Namespace
	}
	if label.DefaultValue == "" {
		key := label.Key[strings.LastIndex(label.Key, ".")+1:]
		words := strings.Fields(labelSeparators.Replace(camelCase.ReplaceAllString(key, "$1 $2")))
		for i, word := range words {
			words[i] = strings.ToUpper(word[:1]) + word[1:]
		}
		label.DefaultValue = strings.Join(words, " ")
	}
	return label
}

// PageLink is a resource's relationship to a page. LinkPage defaults to true.
type PageLink struct {
	Page     string `json:"page"`
	LinkPage *bool  `json:"linkPage,omitempty"`
}

func (link PageLink) Value() any {
	if link.LinkPage == nil {
		return link.Page
	}
	return link
}

type CatalogHeading struct {
	Name, Parent string
	Title        Label
	Order        float64
	Ordered      bool
	Extend       bool
}

// Catalog headings are shared across providers but never participate in an access decision.
func (s *Service) RegisterCatalogHeadings(sections, groups []CatalogHeading) error {
	if len(sections)+len(groups) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	merge := func(current, additions []CatalogHeading, section bool) ([]CatalogHeading, error) {
		if len(additions) == 0 {
			return current, nil
		}
		result := slices.Clone(current)
		for _, item := range additions {
			if section {
				switch item.Name {
				case "business", "pages", "administration", "authorization", "pages.page", "kb", "settings":
					if item.Extend && item.Parent != "" {
						continue
					}
					return nil, fmt.Errorf("reserved permission section %q", item.Name)
				}
			}
			index := slices.IndexFunc(result, func(x CatalogHeading) bool { return x.Name == item.Name })
			switch {
			case index < 0:
				result = append(result, item)
			case item.Extend || result[index] == item:
			case result[index].Extend && result[index].Parent == item.Parent:
				result[index] = item
			default:
				return nil, fmt.Errorf("conflicting permission heading %q", item.Name)
			}
		}
		return result, nil
	}
	merged, err := merge(s.sections, sections, true)
	if err != nil {
		return err
	}
	groupList, err := merge(s.groups, groups, false)
	if err != nil {
		return err
	}
	s.sections, s.groups = merged, groupList
	return nil
}

func (s *Service) CatalogHeadings() (sections, groups []CatalogHeading) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.sections), slices.Clone(s.groups)
}

// CatalogAction pairs a registered check with its presentation metadata.
type CatalogAction struct {
	Check
	ActionOptions
	order         int
	resourceOrder int
}

type catalogDeclaration struct {
	id, surface, page  string
	title, description Label
	subsection         string
	subsectionTitle    Label
	placementOrder     float64
	extraPages         []string
	actions            []catalogActionDeclaration
}

type catalogActionDeclaration struct {
	name               string
	title, description Label
	risk               string
	defaultFor         []string
	agentDefault       bool
}

// The providers register these resources in application boot order. Entries only enrich checks installed by their
// Go providers. Keeping these declarations separate preserves the ACL and the action aliases used by those providers.
var builtInCatalog = func() map[Check]CatalogAction {
	plugin := func(name string) string { return "@nocobase/app-plugin-" + name }
	label := func(ns, key string) Label { return Label{Key: key, Namespace: ns} }
	action := func(name, ns, key string) catalogActionDeclaration {
		return catalogActionDeclaration{name: name, title: label(ns, key)}
	}
	var definitions []catalogDeclaration
	for i, item := range []struct{ id, module, page string }{
		{"authorization.defaultAccess", "authz-default-access", "settings.defaultAccess"},
		{"authorization.sharingRules", "authz-sharing-rules", "settings.sharingRules"},
		{"authorization.restrictionRules", "authz-restriction-rules", "settings.restrictionRules"},
	} {
		definitions = append(definitions, catalogDeclaration{id: item.id, surface: "settings", page: item.page, title: label(plugin(item.module), "resourceTitle"), subsection: "authorization", placementOrder: float64((i + 1) * 10),
			actions: []catalogActionDeclaration{action("view", Namespace, "options.actions.read"), action("create", Namespace, "options.actions.create"), action("edit", Namespace, "options.actions.update"), action("delete", Namespace, "options.actions.delete")}})
	}
	settings := func(id, page, ns, title string, actions ...catalogActionDeclaration) {
		definitions = append(definitions, catalogDeclaration{id: id, surface: "settings", page: page, title: label(ns, title), actions: actions})
	}
	authAction := func(name string) catalogActionDeclaration { return action(name, Namespace, "options.actions."+name) }
	roleView := action("view", Namespace, "options.roles.view")
	roleView.defaultFor = []string{"settings.roles"}
	settings("authorization.roles", "settings.roles", Namespace, "options.roles.title", roleView, action("create", Namespace, "options.roles.create"), action("edit", Namespace, "options.roles.edit"), action("delete", Namespace, "options.roles.delete"), action("assign", Namespace, "options.roles.assign"))
	definitions[len(definitions)-1].subsection = "authorization"
	ns := plugin("config")
	settings("config.appearance", "settings.appearance", ns, "access.settings.appearance", action("read", ns, "access.actions.read"), action("manage", ns, "access.actions.manage"))
	settings("authentication.settings", "settings.authentication", plugin("authentication"), "settings.title", authAction("read"), authAction("configure"))
	settings("databaseExplorer", "settings.databaseExplorer", plugin("database-explorer"), "authorization.title", authAction("read"))
	ns = plugin("users")
	settings("users", "settings.users", ns, "management.users", action("view", Namespace, "settings.readUsers"), action("invite", ns, "invitations.invite"), action("create", Namespace, "settings.createUsers"), action("edit", Namespace, "settings.updateUsers"), action("delete", ns, "management.delete"), action("disable", ns, "management.disable"), action("enable", ns, "management.enable"), action("assignRole", Namespace, "settings.assignRole"), action("resetPassword", ns, "management.resetPassword"), action("revokeSessions", ns, "management.revokeSessions"))
	for i := range definitions[len(definitions)-1].actions {
		a := &definitions[len(definitions)-1].actions[i]
		if a.name != "delete" && a.name != "assignRole" {
			a.risk = "sensitive"
		}
	}
	ns = plugin("department")
	settings("department", "settings.department", ns, "Departments", action("read", ns, "Read"), action("manage", ns, "Manage"))
	ns = plugin("api-keys")
	keyRead := action("read", ns, "permissions.read")
	keyRead.defaultFor = []string{"settings.apiKeys"}
	settings("apiKeys", "settings.apiKeys", ns, "permissions.apiKeys", keyRead, action("manage", ns, "permissions.manage"))
	settings("personalApiKeys", "settings.apiKeys", ns, "permissions.personalApiKeys", action("create", ns, "permissions.create"))
	ns = plugin("notification")
	settings("notification", "settings.notifications", ns, "authorization.title", action("read", ns, "authorization.read"), action("manage", ns, "authorization.manage"), action("configure", ns, "authorization.configure"))
	for i := 1; i < 3; i++ {
		definitions[len(definitions)-1].actions[i].risk = "sensitive"
	}
	ns = plugin("file")
	settings("fileStorage", "settings.fileStorage", ns, "storage.title", authAction("read"), action("check", ns, "storage.checkAction"))
	ns = plugin("scheduler")
	settings("scheduler.schedules", "settings.schedules", ns, "authorization.title", action("read", ns, "authorization.read"), action("manage", ns, "authorization.manage"))
	definitions[len(definitions)-1].actions[1].risk = "high"
	ns = plugin("agents")
	for _, a := range []struct{ id, page, labels, risk string }{
		{"agents.agents", "settings.agents", "actions", "sensitive"},
		{"agents.services", "settings.models", "actions", "high"},
		{"agents.runners", "settings.runtimes", "actions", "sensitive"},
		{"agents.skills", "settings.skills", "actions", ""},
		{"agents.prices", "settings.usage", "actions", "sensitive"},
		{"agents.mcp", "settings.mcp", "mcpSettings", "high"},
		{"agents.cliAccess", "settings.cli", "cliSettings", "high"},
	} {
		manage := action("manage", ns, "access."+a.labels+".manage")
		manage.risk = a.risk
		settings(a.id, a.page, ns, "access.settings."+a.id, action("read", ns, "access."+a.labels+".read"), manage)
	}
	for _, a := range []struct {
		id, business, page, operation string
		levels                        []string
	}{
		{"agents.workspace", "agents", "settings.skills", "edit", []string{"related", "all"}},
		{"agents.cli", "cli", "", "use", []string{"all"}},
		{"agents.mcpClient", "mcpClient", "", "use", []string{"all"}},
	} {
		prefix := "access.businesses." + a.business + "."
		d := catalogDeclaration{id: a.id, surface: "app", page: a.page, title: label(ns, prefix+"title"), description: label(ns, prefix+"description")}
		for _, level := range a.levels {
			name := a.operation
			if len(a.levels) > 1 {
				name += "." + level
			}
			entry := action(name, ns, prefix+"actions."+a.operation+"."+level)
			entry.description = label(ns, prefix+"actions."+a.operation+".description")
			if a.id == "agents.cli" {
				entry.risk = "sensitive"
			}
			d.actions = append(d.actions, entry)
		}
		definitions = append(definitions, d)
	}
	ns = plugin("foundation")
	settings("foundation.plugins", "settings.plugins", ns, "access.settings.plugins", action("read", ns, "access.actions.read"))

	ns = plugin("approvals")
	for _, item := range []struct {
		name    string
		actions []string
	}{
		{"flows", []string{"view", "manage", "configure", "delete"}},
		{"documents", []string{"view", "manage", "handover"}},
	} {
		prefix := "access.businesses." + item.name + "."
		resource := catalogDeclaration{id: "approvalFlows." + item.name, surface: "settings", page: "settings.approvals", title: label(ns, prefix+"title"), description: label(ns, prefix+"description")}
		for _, name := range item.actions {
			entry := action(name, ns, prefix+"actions."+name+".title")
			switch {
			case item.name == "flows" && name == "view":
				entry.defaultFor = []string{"settings.approvals"}
			case item.name == "flows" && name == "manage":
				entry.description = label(ns, prefix+"actions.manage.description")
				entry.risk = "high"
			case name == "delete":
				entry.risk = "high"
			case name == "configure" || name == "manage":
				entry.risk = "sensitive"
			case name == "handover":
				entry.description = label(ns, "access.retainedAction")
			}
			resource.actions = append(resource.actions, entry)
		}
		definitions = append(definitions, resource)
	}

	ns = plugin("knowledge")
	const knowledge = "access.businesses.knowledge."
	knowledgeResource := catalogDeclaration{id: "kb.knowledge", surface: "app", page: "knowledge", title: label(ns, knowledge+"title"), description: label(ns, knowledge+"description"), subsection: "kb", subsectionTitle: label(ns, "access.businessSection")}
	for _, operation := range []struct{ name, risk string }{{"read", ""}, {"propose", ""}, {"edit", "sensitive"}, {"manage", "high"}} {
		for _, scope := range []string{"related", "all"} {
			name := operation.name + "." + scope
			entry := action(name, ns, knowledge+"actions."+name)
			entry.risk = operation.risk
			entry.agentDefault = name == "read.related"
			knowledgeResource.actions = append(knowledgeResource.actions, entry)
		}
	}
	definitions = append(definitions, knowledgeResource)
	settings("kb.indexing", "", ns, "access.settings.indexing.title",
		action("read", ns, "access.settings.indexing.read"),
		catalogActionDeclaration{name: "manage", title: label(ns, "access.settings.indexing.configure"), risk: "sensitive"},
		action("rebuild", ns, "access.settings.indexing.rebuild"))

	ns = plugin("mail")
	definitions = append(definitions,
		catalogDeclaration{id: "mail.workspace", surface: "app", page: "mail.workspace", title: label(ns, "access.workspace.title"), actions: []catalogActionDeclaration{
			{name: "use", title: label(ns, "access.workspace.actions.use"), agentDefault: true},
			{name: "send", title: label(ns, "access.workspace.actions.send"), risk: "sensitive"},
		}},
		catalogDeclaration{id: "mail.team", surface: "app", page: "mail.team", title: label(ns, "access.team.title"), description: label(ns, "access.team.description"), actions: []catalogActionDeclaration{
			{name: "view", title: label(ns, "access.team.actions.view"), agentDefault: true},
			action("process", ns, "access.team.actions.process"),
		}},
	)
	settings("mail.admin", "settings.mail", ns, "access.settings.title", action("read", ns, "access.settings.actions.read"),
		catalogActionDeclaration{name: "manage", title: label(ns, "access.settings.actions.manage"), risk: "sensitive"})
	settings("mail.settings", "settings.mail", ns, "access.configuration.title",
		catalogActionDeclaration{name: "manage", title: label(ns, "access.configuration.actions.manage"), risk: "high"})

	ns = plugin("organization")
	settings("organization", "settings.organization.departments", ns, "permissions.organization", action("read", ns, "permissions.actions.read"),
		catalogActionDeclaration{name: "manage", title: label(ns, "permissions.actions.manage"), risk: "high"})
	definitions[len(definitions)-1].extraPages = []string{"settings.organization.members"}

	entries := make(map[Check]CatalogAction)
	for resourceOrder, resource := range definitions {
		for order, a := range resource.actions {
			check := ActionAccess(resource.id, a.name)
			entry := CatalogAction{Check: check, order: order, resourceOrder: resourceOrder, ActionOptions: ActionOptions{
				Surface: resource.surface, ResourceTitle: resource.title, ResourceDescription: resource.description,
				Subsection: resource.subsection, SubsectionTitle: resource.subsectionTitle, PlacementOrder: resource.placementOrder, Title: a.title,
				Description: a.description, DefaultFor: a.defaultFor, CatalogRisk: a.risk, AgentDefault: a.agentDefault,
			}}
			if resource.page != "" {
				link := PageLink{Page: resource.page}
				if resource.id == "personalApiKeys" {
					link.LinkPage = new(bool)
				}
				entry.PageLinks = []PageLink{link}
			}
			for _, page := range resource.extraPages {
				entry.PageLinks = append(entry.PageLinks, PageLink{Page: page})
			}
			entries[check] = entry
		}
	}
	check := Check{Resource: Resource{Type: "settings", ID: "authLdap.directory"}, Action: "testConnection"}
	ns = plugin("auth-ldap")
	entries[check] = CatalogAction{Check: check, resourceOrder: len(definitions), ActionOptions: ActionOptions{Section: "administration", Subsection: "authorization", PlacementOrder: 11, ResourceTitle: label(ns, "permissions.directory"), Title: label(ns, "permissions.testConnection"), CatalogRisk: "sensitive"}}
	return entries
}()

// CatalogActions returns the installed actions in catalogue order.
func (s *Service) CatalogActions() []CatalogAction {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]CatalogAction, 0, len(s.actionOrder))
	for index, check := range s.actionOrder {
		options := cloneOptions(s.actions[check])
		entry, known := builtInCatalog[check]
		if known {
			builtin := entry.ActionOptions
			options.Title, options.Description = builtin.Title, builtin.Description
			options.ResourceTitle, options.ResourceDescription = builtin.ResourceTitle, builtin.ResourceDescription
			options.Surface, options.Subsection, options.SubsectionTitle, options.PlacementOrder = builtin.Surface, builtin.Subsection, builtin.SubsectionTitle, builtin.PlacementOrder
			options.PageLinks, options.DefaultFor = clonePageLinks(builtin.PageLinks), slices.Clone(builtin.DefaultFor)
			options.CatalogRisk = builtin.CatalogRisk
			options.AgentDefault = options.AgentDefault || builtin.AgentDefault
			switch check {
			case ActionAccess("authentication.settings", "configure"):
				options.Requires = nil
			case ActionAccess("apiKeys", "manage"):
				options.Requires = []string{"read"}
			}
		} else {
			entry = CatalogAction{Check: check, order: index, resourceOrder: len(builtInCatalog) + index}
		}
		if check.Resource.Type == "resource" {
			options.Surface = options.resourceSurface()
		}
		entry.ActionOptions = options
		result = append(result, entry)
	}
	slices.SortStableFunc(result, func(a, b CatalogAction) int {
		if a.Resource.Type != b.Resource.Type {
			if a.Resource.Type == "database.collection" {
				return -1
			}
			if b.Resource.Type == "database.collection" {
				return 1
			}
			if a.Resource.Type == "settings" {
				return 1
			}
			if b.Resource.Type == "settings" {
				return -1
			}
		}
		if n := cmp.Compare(a.resourceOrder, b.resourceOrder); n != 0 {
			return n
		}
		return cmp.Compare(a.order, b.order)
	})
	return result
}

func (o ActionOptions) resourceSurface() string {
	if o.Surface != "" {
		return o.Surface
	}
	if o.Section == "settings" || o.Section == "administration" || slices.ContainsFunc(o.Aliases, func(alias Check) bool { return alias.Resource.Type == "settings" }) {
		return "settings"
	}
	return "app"
}

func (o ActionOptions) FollowsCaller(check Check) bool {
	if o.HighRisk || o.CatalogRisk == "high" || o.resourceSurface() == "settings" {
		return false
	}
	entry, known := builtInCatalog[check]
	return !known || entry.Surface != "settings" && entry.CatalogRisk != "high"
}

// DisplayRisk reports the risk described by the native resource declaration.
func (o ActionOptions) DisplayRisk() string {
	if o.CatalogRisk != "" {
		return o.CatalogRisk
	}
	return o.Risk()
}

// TitleValue returns the raw registered text used by credential and agent catalogues.
func (l Label) TitleValue(fallback string) any {
	if l.Key == "" {
		return fallback
	}
	return l
}
