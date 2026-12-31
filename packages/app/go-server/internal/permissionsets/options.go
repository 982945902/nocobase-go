package permissionsets

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/organization"
)

const namespace = "@nocobase/app-plugin-authorization"

type optionAction struct {
	Name         string   `json:"name"`
	Title        any      `json:"title"`
	Requires     []string `json:"requires,omitempty"`
	Risk         string   `json:"risk,omitempty"`
	HumanOnly    any      `json:"humanOnly,omitempty"`
	Description  any      `json:"description,omitempty"`
	DefaultFor   []string `json:"defaultFor,omitempty"`
	AgentDefault bool     `json:"agentDefault,omitempty"`
}

type optionScope struct {
	Key          string   `json:"key"`
	Title        any      `json:"title"`
	Collection   string   `json:"collection"`
	Fields       []string `json:"fields"`
	RecordAccess []string `json:"recordAccess"`
	WideDefault  bool     `json:"wideDefault,omitempty"`
	DefaultValue string   `json:"defaultValue,omitempty"`
}

type optionResource struct {
	authorization.Resource
	Title           any      `json:"title"`
	Description     any      `json:"description,omitempty"`
	Surface         string   `json:"surface,omitempty"`
	PageLinks       []any    `json:"pageLinks,omitempty"`
	UsedOn          []string `json:"usedOn,omitempty"`
	Group           string   `json:"group,omitempty"`
	order           float64
	Actions         []optionAction           `json:"actions"`
	DataScopes      map[string][]optionScope `json:"dataScopes,omitempty"`
	subsection      string
	subsectionTitle authorization.Label
}

type optionCollection struct {
	order        int
	Name         string   `json:"name"`
	Title        any      `json:"title"`
	Fields       []string `json:"fields"`
	RecordAccess []string `json:"recordAccess,omitempty"`
}

type optionRecordAccess struct {
	Key         string   `json:"key"`
	Title       any      `json:"title"`
	Description any      `json:"description,omitempty"`
	Collections []string `json:"collections"`
}

type optionSubsection struct {
	Name       string           `json:"name"`
	Title      any              `json:"title"`
	Resources  []optionResource `json:"resources"`
	RecordType any              `json:"recordType,omitempty"`
}

type optionSection struct {
	Name        string             `json:"name"`
	Title       any                `json:"title"`
	Order       float64            `json:"order"`
	Subsections []optionSubsection `json:"subsections"`
}

func optionText(label authorization.Label, fallback any) any {
	if label.Key != "" {
		return authorization.OptionLabel(label)
	}
	if label.DefaultValue != "" {
		return label.DefaultValue
	}
	return fallback
}

func text(key string) authorization.Label {
	return authorization.OptionLabel(authorization.Label{Key: key, Namespace: namespace})
}

func (h *handler) options(w http.ResponseWriter, r request) error {
	grantable := strings.HasSuffix(r.URL.Path, "/grantableOptions")
	data, err := h.catalogue(r.Context(), r.permissions, grantable, false, !grantable && !r.permissions.IsCredential())
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, data, nil)
}

// Options returns the workspace authorization catalogue for administrative pickers.
func Options(ctx context.Context, db *sql.DB, authz *authorization.Service, permissions *authorization.Permissions, rules bool, organizationEnabled ...bool) (map[string]any, error) {
	return (&handler{db: db, authz: authz, organization: enabled(organizationEnabled)}).catalogue(ctx, permissions, false, rules, false)
}

func (h *handler) catalogue(ctx context.Context, permissions *authorization.Permissions, grantable, rules, roleEditor bool) (map[string]any, error) {
	var held map[authorization.Check]bool
	if grantable && !permissions.IsUnrestricted() {
		snapshot, err := permissions.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		held = make(map[authorization.Check]bool)
		for _, resource := range snapshot.Permissions {
			for _, action := range resource.Actions {
				held[authorization.Check{Resource: resource.Resource, Action: action}] = true
			}
		}
	}
	sections := []optionSection{
		{"pages", text("sections.pages"), 0, []optionSubsection{{Name: "pages.page", Title: text("sections.page"), Resources: []optionResource{}, RecordType: map[string]any{
			"type": "page", "actions": []optionAction{{Name: "access", Title: text("options.actions.access"), HumanOnly: "Page access requires a person"}},
		}}}},
		{"business", text("sections.business"), 100, []optionSubsection{}},
		{"administration", text("sections.administration"), 200, []optionSubsection{}},
	}
	catalogue := h.authz.CatalogActions()
	registered := make(map[authorization.Check]authorization.ActionOptions, len(catalogue))
	checks := make([]authorization.Check, 0, len(catalogue))
	for _, entry := range catalogue {
		registered[entry.Check] = entry.ActionOptions
		checks = append(checks, entry.Check)
	}
	positions := make(map[authorization.Resource]int)
	placements := ResourceSections(registered)
	resources := make([]optionResource, 0)
	collections, selectors, ruleResources, err := h.ruleOptions(ctx, checks, registered)
	if err != nil {
		return nil, err
	}
	if rules {
		sections[0].Subsections = []optionSubsection{}
	}
	headings, groups := h.authz.CatalogHeadings()
	sectionIndex := map[string]int{"pages": 0, "business": 1, "administration": 2}
	subsections := make(map[string]authorization.CatalogHeading)
	rank := make(map[string]int)
	for index, heading := range headings {
		if heading.Parent == "" {
			sectionIndex[heading.Name] = len(sections)
			sections = append(sections, optionSection{heading.Name, optionText(heading.Title, heading.Name), heading.Order, []optionSubsection{}})
		} else {
			subsections[heading.Name] = heading
			rank[heading.Name] = index + 1
		}
	}
	for _, check := range checks {
		if check.Resource.Type == "page" || check.Resource.Type == "database.collection" || placements[check.Resource] == "" || held != nil && !held[check] {
			continue
		}
		entry := registered[check]
		if rules && !ruleResources[check.Resource] {
			continue
		}
		pos, found := positions[check.Resource]
		if !found {
			pos = len(resources)
			positions[check.Resource] = pos
			resource := optionResource{Resource: check.Resource, Title: resourceTitle(check.Resource.ID)}
			if check.Resource.Type == "resource" {
				resource.Surface = "settings"
			}
			resources = append(resources, resource)
		}
		resource := &resources[pos]
		resource.Title = optionText(entry.ResourceTitle, resource.Title)
		resource.Description = optionText(entry.ResourceDescription, resource.Description)
		resource.Group = entry.Group
		if len(entry.PageLinks) != 0 && len(resource.PageLinks) == 0 {
			for _, page := range entry.PageLinks {
				resource.PageLinks = append(resource.PageLinks, page.Value())
				resource.UsedOn = append(resource.UsedOn, page.Page)
			}
		}
		if entry.Surface != "" {
			resource.Surface = entry.Surface
		}
		if entry.Subsection != "" {
			resource.subsection = entry.Subsection
			resource.subsectionTitle = entry.SubsectionTitle
			resource.order = entry.PlacementOrder
		}
		action := optionAction{Name: check.Action, Title: check.Action, Requires: entry.Requires, Risk: entry.DisplayRisk(), DefaultFor: entry.DefaultFor, AgentDefault: entry.AgentDefault}
		action.Title = optionText(entry.Title, action.Title)
		action.Description = optionText(entry.Description, nil)
		if entry.HumanOnly {
			action.HumanOnly = "This action requires a person"
		}
		action.HumanOnly = optionText(entry.HumanOnlyReason, action.HumanOnly)
		resource.Actions = append(resource.Actions, action)
		for _, scope := range entry.RecordScopes() {
			item, exists := collections[scope.Collection]
			if !exists || scope.Operation == "create" {
				continue
			}
			recordAccess := item.RecordAccess
			if scope.RecordAccess != nil {
				recordAccess = slices.DeleteFunc(slices.Clone(recordAccess), func(key string) bool {
					return !slices.Contains(scope.RecordAccess, key)
				})
			}
			wide := false
			if roleEditor {
				wide, err = h.wideDefault(ctx, check, scope)
				if err != nil {
					return nil, err
				}
			}
			if resource.DataScopes == nil {
				resource.DataScopes = make(map[string][]optionScope)
			}
			title := scope.Title.TitleValue(scope.Key)
			if scope.Title.Key != "" {
				title = authorization.OptionLabel(scope.Title)
			}
			resource.DataScopes[check.Action] = append(resource.DataScopes[check.Action], optionScope{Key: scope.Key, Title: title, Collection: scope.Collection, Fields: item.Fields, RecordAccess: recordAccess, WideDefault: wide, DefaultValue: scope.DefaultValue})
		}
	}
	for _, resource := range resources {
		parent := placements[resource.Resource]
		section, known := sectionIndex[parent]
		if !known {
			return nil, fmt.Errorf("unknown permission section %q", parent)
		}
		subsection := parent + ".other"
		if parent == "administration" && strings.HasPrefix(resource.ID, "authorization.") {
			subsection = "authorization"
		}
		if resource.subsection != "" {
			subsection = resource.subsection
		}
		bucket := &sections[section].Subsections
		index := slices.IndexFunc(*bucket, func(item optionSubsection) bool { return item.Name == subsection })
		if index == -1 {
			var title any = text("sections.other")
			switch {
			case subsections[subsection].Name != "":
				title = optionText(subsections[subsection].Title, subsection)
			case resource.subsectionTitle.Key != "" || resource.subsectionTitle.DefaultValue != "":
				title = optionText(resource.subsectionTitle, title)
			case subsection == "authorization" || subsection == "users":
				title = text("options.settingsModules." + subsection)
			case resource.subsection != "":
				title = subsection
			}
			*bucket = append(*bucket, optionSubsection{Name: subsection, Title: title})
			index = len(*bucket) - 1
		}
		(*bucket)[index].Resources = append((*bucket)[index].Resources, resource)
	}
	slices.SortStableFunc(sections, func(a, b optionSection) int { return cmp.Compare(a.Order, b.Order) })
	for i := range sections {
		buckets := sections[i].Subsections
		order := func(name string) float64 {
			const other = 1<<53 - 1 // Number.MAX_SAFE_INTEGER in the UI registry.
			if heading := subsections[name]; heading.Ordered {
				return heading.Order
			}
			if name == "pages.page" {
				return 0
			}
			if name == sections[i].Name+".other" {
				return other
			}
			return other - 1
		}
		slices.SortStableFunc(buckets, func(a, b optionSubsection) int {
			if n := cmp.Compare(order(a.Name), order(b.Name)); n != 0 {
				return n
			}
			return cmp.Compare(rank[a.Name], rank[b.Name])
		})
		for _, bucket := range buckets {
			slices.SortStableFunc(bucket.Resources, func(a, b optionResource) int { return cmp.Compare(a.order, b.order) })
		}
	}
	if held != nil {
		sections = slices.DeleteFunc(sections, func(section optionSection) bool { return len(section.Subsections) == 0 })
	}
	subjectTypes := []map[string]any{}
	if !grantable {
		subjectTypes = append(subjectTypes,
			map[string]any{"type": "authenticated", "title": text("options.subjectTypes.authenticated"), "selection": map[string]string{"type": "fixed", "id": "*"}},
			map[string]any{"type": "user", "title": text("options.subjectTypes.user"), "selection": map[string]string{"type": "collection"}},
		)
		if h.organization && h.authz.HasSubjectSource(organization.DepartmentSubject) {
			subjectTypes = append(subjectTypes, map[string]any{
				"type":      organization.DepartmentSubject,
				"title":     authorization.OptionLabel(authorization.Label{Namespace: organization.PackageName, Key: "recordAccess.department"}),
				"selection": map[string]string{"type": "collection"},
			})
		}
	}
	read := map[string]bool{}
	offered := map[string]bool{}
	groupNames := map[string]bool{}
	for _, resource := range resources {
		if resource.Group != "" {
			groupNames[resource.Group] = true
		}
		for _, scopes := range resource.DataScopes {
			for _, scope := range scopes {
				read[scope.Collection] = true
				for _, key := range scope.RecordAccess {
					offered[key] = true
				}
			}
		}
	}
	collectionList := make([]optionCollection, len(collections))
	for _, item := range collections {
		if !rules {
			item.RecordAccess = nil
		}
		collectionList[item.order] = item
	}
	if held != nil {
		collectionList = slices.DeleteFunc(collectionList, func(item optionCollection) bool { return !read[item.Name] })
	}
	order := []string{"allRecords", "recordsIOwn", "recordsICreated", "customFilter", "users.self", "users.myDepartment", "users.nonProtected"}
	order = append(order, h.authz.RegisteredRecordSelectors()...)
	selectorList := make([]optionRecordAccess, 0, len(selectors))
	for _, key := range order {
		item, exists := selectors[key]
		if !exists || held != nil && !offered[key] {
			continue
		}
		if held != nil {
			item.Collections = slices.DeleteFunc(slices.Clone(item.Collections), func(name string) bool { return !read[name] })
		}
		selectorList = append(selectorList, item)
	}
	result := map[string]any{"sections": sections, "subjectTypes": subjectTypes, "recordAccess": selectorList, "collections": collectionList}
	if len(groupNames) > 0 {
		// Parents are registered before children, even when no resource directly names the parent.
		for i := len(groups) - 1; i >= 0; i-- {
			if group := groups[i]; groupNames[group.Name] && group.Parent != "" {
				groupNames[group.Parent] = true
			}
		}
		visible := make([]map[string]any, 0, len(groupNames))
		for _, group := range groups {
			if !groupNames[group.Name] {
				continue
			}
			item := map[string]any{"name": group.Name, "title": optionText(group.Title, group.Name)}
			if group.Parent != "" {
				item["parent"] = group.Parent
			}
			if group.Ordered {
				item["order"] = group.Order
			}
			visible = append(visible, item)
		}
		result["resourceGroups"] = visible
	}
	return result, nil
}

func builtinSelectors() map[string]optionRecordAccess {
	selectors := make(map[string]optionRecordAccess, 4)
	for _, key := range []string{"allRecords", "recordsIOwn", "recordsICreated", "customFilter"} {
		selectors[key] = optionRecordAccess{Key: key, Title: text("options.recordAccessPolicies." + key), Collections: []string{"*"}}
	}
	custom := selectors["customFilter"]
	custom.Description = text("options.recordAccessPolicies.customFilterHint")
	selectors[custom.Key] = custom
	return selectors
}

func selectorTitle(key string) any {
	if short, user := strings.CutPrefix(key, "users."); user {
		return authorization.OptionLabel(authorization.Label{Key: "recordAccess." + short, Namespace: "@nocobase/app-plugin-users"})
	}
	for _, prefix := range []string{"department.", "organization."} {
		if short, found := strings.CutPrefix(key, prefix); found {
			return authorization.OptionLabel(authorization.Label{Key: "recordAccess." + short, Namespace: "@nocobase/app-plugin-" + strings.TrimSuffix(prefix, ".")})
		}
	}
	return text("options.recordAccess." + key)
}

func (h *handler) ruleOptions(ctx context.Context, checks []authorization.Check, entries map[authorization.Check]authorization.ActionOptions) (map[string]optionCollection, map[string]optionRecordAccess, map[authorization.Resource]bool, error) {
	catalog, err := h.authz.RecordCollections(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	resources := make(map[authorization.Resource]bool)
	collections := make(map[string]optionCollection)
	selectors := builtinSelectors()
	available := make(map[string]bool)
	if user, ok := catalog.Lookup("user"); ok && h.authz.IsRuleCollection(user.Name) {
		const people = `SELECT DISTINCT 1 FROM "user" WHERE "kind" = 'person' AND "deleted_at" IS NULL AND `
		protected := `"is_protected" = true`
		if database.IsOracle(h.db) {
			protected = `"is_protected" = 1`
		}
		for _, selector := range []struct {
			key, filter string
			fields      []string
		}{
			{"users.myDepartment", `"department_id" LIKE '_%'`, []string{"departmentId"}},
			{"users.nonProtected", `(` + protected + ` OR "level" = 'executive')`, []string{"isProtected", "level"}},
		} {
			ready := !slices.ContainsFunc(selector.fields, func(name string) bool { _, ok := user.Fields[name]; return !ok })
			var count int
			if ready {
				if err := h.db.QueryRowContext(ctx, `SELECT count(*) FROM (`+people+selector.filter+`) people`).Scan(&count); err != nil {
					return nil, nil, nil, err
				}
			}
			available[selector.key] = count != 0
		}
	}
	registeredSelectors := append([]string{"users.self", "users.myDepartment", "users.nonProtected"}, h.authz.RegisteredRecordSelectors()...)
	for _, key := range registeredSelectors {
		if strings.HasPrefix(key, "organization.") {
			selectors[key] = optionRecordAccess{Key: key, Title: selectorTitle(key), Description: selectorTitle(key + "Hint"), Collections: []string{"*"}}
		}
	}
	for _, check := range checks {
		entry := entries[check]
		if check.Resource.Type != "resource" && check.Resource.Type != "composite" {
			continue
		}
		for _, scope := range entry.RecordScopes() {
			name := scope.Collection
			target, found := catalog.Lookup(name)
			if !found {
				continue
			}
			if scope.Operation != "create" {
				resources[check.Resource] = true
			}
			if _, exists := collections[name]; exists {
				continue
			}
			fields := target.DeclaredFields
			if fields == nil {
				fields = []string{}
			}
			var title any = name
			if declaration := entries[authorization.Check{Resource: authorization.Resource{Type: "database.collection", ID: name}, Action: "read"}]; declaration.ResourceTitle.Key != "" {
				title = authorization.OptionLabel(declaration.ResourceTitle)
			} else if name == "user" {
				title = resourceTitle("users")
			}
			keys := []string{"allRecords"}
			for _, candidate := range []struct{ key, field string }{{"recordsIOwn", "ownerId"}, {"recordsICreated", "createdById"}} {
				if _, found := target.Fields[candidate.field]; found {
					keys = append(keys, candidate.key)
				}
			}
			keys = append(keys, "customFilter")
			for _, key := range registeredSelectors {
				if availability, checked := available[key]; checked && !availability {
					continue
				}
				if h.authz.ValidateRecordAccess(target, key, nil) != nil {
					continue
				}
				keys = append(keys, key)
				selector, known := selectors[key]
				if !known {
					selector = optionRecordAccess{Key: key, Title: selectorTitle(key)}
					if label := h.authz.RecordSelectorTitle(key); label.Key != "" {
						selector.Title = authorization.OptionLabel(label)
					}
				}
				if strings.HasPrefix(key, "department.") || strings.HasPrefix(key, "organization.") {
					selector.Collections = []string{"*"}
					selector.Description = selectorTitle(key + "Hint")
				}
				if !slices.Contains(selector.Collections, "*") && !slices.Contains(selector.Collections, name) {
					selector.Collections = append(selector.Collections, name)
				}
				selectors[key] = selector
			}
			collections[name] = optionCollection{order: len(collections), Name: name, Title: title, Fields: fields, RecordAccess: keys}
		}
	}
	return collections, selectors, resources, nil
}

// ResourceSections returns the catalogue section used for each placed resource.
func ResourceSections(actions map[authorization.Check]authorization.ActionOptions) map[authorization.Resource]string {
	sections := make(map[authorization.Resource]string)
	for check, action := range actions {
		section := action.Section
		if section == "" && action.Surface == "app" {
			section = "business"
		}
		switch section {
		case "kb":
			section = "business"
		case "settings":
			section = "administration"
		}
		if section == "business" || section == "administration" || section == "pages" || section != "" && action.Subsection != "" {
			if current := sections[check.Resource]; current == "" || section < current {
				sections[check.Resource] = section
			}
		}
	}
	for check := range actions {
		if sections[check.Resource] != "" {
			continue
		}
		switch check.Resource.Type {
		case "resource", "settings", "database.collection":
			sections[check.Resource] = "administration"
		case "composite":
			sections[check.Resource] = "business"
		case "page":
			sections[check.Resource] = "pages"
		}
	}
	return sections
}

func resourceTitle(id string) any {
	switch id {
	case "authorization.roles":
		return text("settings.roles.title")
	case "authorization.defaultAccess", "authorization.sharingRules", "authorization.restrictionRules":
		return text("options.settingsModules." + strings.TrimPrefix(id, "authorization."))
	case "users":
		return authorization.OptionLabel(authorization.Label{Key: "management.users", Namespace: "@nocobase/app-plugin-users"})
	case "organization":
		return map[string]string{"key": "permissions.organization", "ns": organization.PackageName}
	default:
		return id
	}
}

func metadataFieldNames(raw []byte) ([]string, error) {
	var metadata struct {
		Fields json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return nil, err
	}
	fields := []string{}
	if metadata.Fields == nil {
		return fields, nil
	}
	dec := json.NewDecoder(bytes.NewReader(metadata.Fields))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("collection fields must be an object")
	}
	var value json.RawMessage
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		fields = append(fields, key.(string))
	}
	return fields, nil
}

func (h *handler) collectionFields(ctx context.Context, q catalogueQuery, collection string) ([]string, error) {
	if database.IsOracle(h.db) {
		rows, err := q.QueryContext(ctx, `SELECT "document" FROM "__nocobase_collection_metadata" WHERE "name" = ?`, collection)
		if err != nil {
			return nil, fmt.Errorf("read authorization fields for %q: %w", collection, err)
		}
		defer rows.Close()
		if !rows.Next() {
			return []string{}, rows.Err()
		}
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		return metadataFieldNames(raw)
	}
	stmt := `SELECT field.key FROM "__nocobase_collection_metadata" m, json_each(m."document", '$.fields') field WHERE m."name" = ?`
	if database.IsMySQL(h.db) {
		stmt = `SELECT field.name FROM "__nocobase_collection_metadata" m,
			JSON_TABLE(JSON_KEYS(m."document", '$.fields'), '$[*]' COLUMNS (name VARCHAR(255) PATH '$')) AS field WHERE m."name" = ?`
	} else if database.IsPostgres(h.db) {
		stmt = `SELECT field.key FROM "__nocobase_collection_metadata" m, json_each(CAST(m."document" AS json)->'fields') field WHERE m."name" = ?`
	}
	rows, err := q.QueryContext(ctx, stmt, collection)
	if err != nil {
		return nil, fmt.Errorf("read authorization fields for %q: %w", collection, err)
	}
	defer rows.Close()
	fields := []string{}
	for rows.Next() {
		var field string
		if err := rows.Scan(&field); err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}
	return fields, rows.Err()
}

func (h *handler) wideDefault(ctx context.Context, check authorization.Check, entry authorization.DataScope) (bool, error) {
	var wide bool
	stmt := `SELECT EXISTS (SELECT 1 FROM "authorization_default_access_rules" r,
		json_each(CASE WHEN json_type(r."actions") = 'text' THEN json_extract(r."actions", '$') ELSE r."actions" END) a
		WHERE (r."resource_type" = ? AND r."resource_id" = ? AND json_extract(a.value, '$.action') = ? AND json_extract(a.value, '$.scopeKey') = ?
		OR r."resource_type" = 'database.collection' AND r."resource_id" = ? AND json_extract(a.value, '$.action') = ? AND json_extract(a.value, '$.scopeKey') IS NULL)
		AND (json_extract(a.value, '$.selection.type') = 'all' OR (json_extract(a.value, '$.selection.type') = 'recordAccess' AND json_extract(a.value, '$.selection.key') = 'allRecords')))`
	if database.IsMySQL(h.db) {
		stmt = `SELECT EXISTS (SELECT 1 FROM "authorization_default_access_rules" r,
			JSON_TABLE(CASE WHEN JSON_TYPE(r."actions") = 'STRING' THEN JSON_UNQUOTE(r."actions") ELSE r."actions" END, '$[*]' COLUMNS (
				action_name VARCHAR(255) PATH '$.action', scope_key VARCHAR(255) PATH '$.scopeKey',
				selection_type VARCHAR(255) PATH '$.selection.type', selection_key VARCHAR(255) PATH '$.selection.key'
			)) AS a
			WHERE (r."resource_type" = ? AND r."resource_id" = ? AND a.action_name = ? AND a.scope_key = ?
			OR r."resource_type" = 'database.collection' AND r."resource_id" = ? AND a.action_name = ? AND a.scope_key IS NULL)
			AND (a.selection_type = 'all' OR (a.selection_type = 'recordAccess' AND a.selection_key = 'allRecords')))`
	} else if database.IsPostgres(h.db) {
		stmt = `SELECT EXISTS (SELECT 1 FROM "authorization_default_access_rules" r,
			json_array_elements(CASE WHEN json_typeof(r."actions") = 'string' THEN CAST(r."actions" #>> '{}' AS json) ELSE r."actions" END) a
			WHERE (r."resource_type" = ? AND r."resource_id" = ? AND a.value->>'action' = ? AND a.value->>'scopeKey' = ?
			OR r."resource_type" = 'database.collection' AND r."resource_id" = ? AND a.value->>'action' = ? AND a.value->>'scopeKey' IS NULL)
			AND (a.value->'selection'->>'type' = 'all' OR (a.value->'selection'->>'type' = 'recordAccess' AND a.value->'selection'->>'key' = 'allRecords')))`
	} else if database.IsOracle(h.db) {
		stmt = `SELECT count(*) FROM "authorization_default_access_rules" r,
			JSON_TABLE(r."actions", '$[*]' COLUMNS (
				action_name VARCHAR2(255) PATH '$.action', scope_key VARCHAR2(255) PATH '$.scopeKey',
				selection_type VARCHAR2(255) PATH '$.selection.type', selection_key VARCHAR2(255) PATH '$.selection.key'
			)) a
			WHERE (r."resource_type" = ? AND r."resource_id" = ? AND a.action_name = ? AND a.scope_key = ?
			OR r."resource_type" = 'database.collection' AND r."resource_id" = ? AND a.action_name = ? AND a.scope_key IS NULL)
			AND (a.selection_type = 'all' OR (a.selection_type = 'recordAccess' AND a.selection_key = 'allRecords'))`
		var count int
		err := h.db.QueryRowContext(ctx, stmt,
			check.Resource.Type, check.Resource.ID, check.Action, entry.Key, entry.Collection, entry.Operation).Scan(&count)
		return count != 0, err
	}
	err := h.db.QueryRowContext(ctx, stmt,
		check.Resource.Type, check.Resource.ID, check.Action, entry.Key, entry.Collection, entry.Operation).Scan(&wide)
	return wide, err
}
