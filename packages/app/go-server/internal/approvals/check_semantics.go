package approvals

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const checkExpressionExport = `
export function approvalCheckExpression({ expression, fields, applicant, available }) {
  try {
    const tree = parseExpression(expression);
    if (fields === null) return {};
    const relations = [];
    const own = (map, key) => Object.prototype.hasOwnProperty.call(map, key);
    const issues = checkExpressionTypes(tree, (ref) => {
      if (ref.scope === 'steps') {
        return available.includes(ref.step) && ref.name === 'outcome' ? 'string' : undefined;
      }
      const source = ref.scope === 'values' ? fields : applicant;
      if (source === null) return 'unknown';
      const kind = own(source, ref.name) ? source[ref.name] : undefined;
      if (kind === 'relation') { relations.push(ref.name); return 'unknown'; }
      return kind;
    });
    return { issues, relations };
  } catch (e) {
    if (!(e instanceof ExpressionSyntaxError)) throw e;
    return { syntax: e.message, at: e.at + 1 };
  }
}`

var checkIdentifier = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,62}$`)

func checkValueType(kind string) string {
	switch kind {
	case "smallInt", "integer", "bigInt", "decimal", "float", "double", "int2", "int4", "int8", "numeric", "float4", "float8":
		return "number"
	case "char", "string", "text", "uuid", "enum", "varchar", "bpchar":
		return "string"
	case "boolean", "bool":
		return "boolean"
	case "date", "datetime", "datetimeTz", "timestamp", "timestamptz", "time":
		return "date"
	case "belongsTo", "hasOne", "hasMany", "belongsToMany":
		return "relation"
	}
	return "unknown"
}

func (p *packageProblems) checkModel(value any, permissions object) map[string]string {
	const file = "model.json"
	doc, read := p.docs[file]
	if !read {
		return nil
	}
	add := func(path, message string) { p.add("error", "MODEL_INVALID", file, message, path, 0, nil, false) }
	data := checkObject(value)
	if data == nil {
		add("", "Invalid input: expected object, received "+checkJSONType(value))
		return nil
	}
	if asList(data["fields"]) == nil {
		add("/fields", "Invalid input: expected array, received "+checkMemberType(data, "fields"))
		return nil
	}
	fieldTypes := map[string]string{}
	var visit func([]any, string, string, int)
	visit = func(fields []any, path, parent string, depth int) {
		seen := map[string]bool{}
		for index, raw := range fields {
			at := pointerChild(path, strconv.Itoa(index))
			field := checkObject(raw)
			if field == nil {
				add(at, "Invalid input: expected object, received "+checkJSONType(raw))
				continue
			}
			name, kind := asString(field["name"]), asString(field["type"])
			if _, isString := field["name"].(string); !isString {
				add(at+"/name", "Invalid input: expected string, received "+checkMemberType(field, "name"))
			} else if !checkIdentifier.MatchString(name) {
				add(at+"/name", "Invalid string: must match pattern /^[a-zA-Z][a-zA-Z0-9_]{0,62}$/")
			} else if seen[name] || name == "constructor" || name == "prototype" {
				add(at+"/name", fmt.Sprintf(`Field name %q is duplicated or reserved.`, name))
			}
			seen[name] = true
			kinds := []string{"char", "string", "text", "uuid", "smallInt", "integer", "bigInt", "decimal", "float", "double", "enum", "boolean", "date", "datetime", "datetimeTz", "timestamp", "time", "json", "belongsTo", "hasOne", "hasMany", "belongsToMany"}
			if !slices.Contains(kinds, kind) {
				add(at+"/type", `Invalid option: expected one of "`+strings.Join(kinds, `"|"`)+`"`)
			}
			for _, key := range doc.order[at] {
				if !slices.Contains([]string{"name", "type", "nullable", "defaultValue", "length", "precision", "scale", "values", "target", "targetKey", "interface", "validation", "ui", "snapshot", "filter", "sort", "readOnly", "fields", "from", "source", "remove"}, key) {
					add(pointerChild(at, key), fmt.Sprintf(`Unsupported model property %q.`, key))
				}
			}
			fieldType := checkValueType(kind)
			if fieldType == "relation" {
				if field["target"] == nil && field["fields"] == nil {
					add(at+"/type", "A relation requires a target or form fields.")
				}
				if kind == "belongsTo" && field["target"] == nil {
					add(at+"/type", "A belongsTo field must select an existing record.")
				}
			} else if field["target"] != nil || field["fields"] != nil {
				add(at+"/type", "Only a relation can use target or fields.")
			}
			if depth == 1 && field["nullable"] == false && field["readOnly"] != true && field["defaultValue"] == nil && permissions != nil {
				start := asString(checkObject(checkObject(permissions["fields"])[name])["start"])
				if start != "edit" && start != "req" {
					add(at+"/nullable", fmt.Sprintf(`%q must have a default or let the applicant edit it at start.`, name))
				}
			}
			fieldTypes[parent+name] = fieldType
			if kind == "hasMany" || kind == "belongsToMany" {
				fieldTypes[parent+name] = "list"
			}
			if depth < 3 && fieldTypes[parent+name] != "list" {
				visit(asList(field["fields"]), at+"/fields", parent+name+".", depth+1)
			}
		}
	}
	current := len(p.items)
	visit(asList(data["fields"]), "/fields", "", 1)
	for _, key := range doc.order[""] {
		if key != "fields" {
			add(pointerChild("", key), fmt.Sprintf(`Unsupported model property %q.`, key))
		}
	}
	if len(p.items) != current {
		return nil
	}
	return fieldTypes
}

func checkMemberType(obj object, key string) string {
	value, exists := obj[key]
	if !exists {
		return "undefined"
	}
	return checkJSONType(value)
}

func checkJSONType(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case []any:
		return "array"
	case bool:
		return "boolean"
	case float64:
		return "number"
	default:
		return "object"
	}
}

func (c packageChecker) checkApproval(p *packageProblems, approval object, fields map[string]string) {
	if approval == nil || fields == nil {
		return
	}
	const file = "approval.json"
	localized := checkObject(approval["localizedTitles"])
	templates := []string{"title", "refKey"}
	for _, locale := range p.docs[file].order["/localizedTitles"] {
		templates = append(templates, "localizedTitles/"+locale)
	}
	for _, member := range templates {
		template := asString(approval[member])
		if locale, ok := strings.CutPrefix(member, "localizedTitles/"); ok {
			template = asString(localized[locale])
		}
		for _, match := range templateToken.FindAllStringSubmatch(template, -1) {
			ref := match[1]
			_, known := fields[ref]
			if applicant, ok := strings.CutPrefix(ref, "applicant."); ok && member != "refKey" {
				_, known = c.applicant[applicant]
				known = known || c.applicant == nil
			}
			if !known {
				p.add("error", "FIELD_UNKNOWN", file, fmt.Sprintf(`%s uses %q, which is not a declared field`, member, ref), "/"+member, 0, object{"field": ref}, false)
			}
		}
	}
	summary := stringsOf(approval["summary"])
	if len(summary) > 3 {
		p.add("warning", "SUMMARY_TOO_MANY", file, fmt.Sprintf("The summary lists %d fields; a document card shows at most 3", len(summary)), "/summary", 0, object{"count": len(summary), "max": 3}, false)
	}
	for i, field := range summary {
		if _, exists := fields[field]; !exists {
			p.add("error", "FIELD_UNKNOWN", file, fmt.Sprintf(`The summary lists %q, which is not among the form fields`, field), pointerChild("/summary", strconv.Itoa(i)), 0, object{"field": field}, false)
		}
	}
}

func (c packageChecker) checkFlow(ctx context.Context, p *packageProblems, flow object, nodes []checkNode, fields map[string]string) {
	const file = "flow.json"
	seen := map[string]string{}
	assignee := false
	for _, node := range nodes {
		params := object{"key": node.key}
		if first, found := seen[node.key]; found {
			p.add("error", "NODE_KEY_DUPLICATE", file, fmt.Sprintf(`Node key %q is already used at %s`, node.key, first), node.path+"/key", 1, object{"key": node.key, "first": first}, false)
		} else {
			seen[node.key] = node.path
		}
		if slices.Contains([]string{"start", "resubmit", "end"}, node.key) {
			p.add("error", "NODE_KEY_RESERVED", file, fmt.Sprintf(`Node key %q is reserved`, node.key), node.path+"/key", 2, params, false)
		}
		if node.kind == "approve" || node.kind == "handle" {
			assignee = true
		}
	}
	var branches func([]any, string, map[string]bool)
	branches = func(sequence []any, root string, incoming map[string]bool) {
		available := maps.Clone(incoming)
		for i, value := range sequence {
			n := checkObject(value)
			path := pointerChild(root, strconv.Itoa(i))
			kind, key := asString(n["type"]), asString(n["key"])
			if kind == "branch" {
				c.checkBranch(ctx, p, n, path, fields, available)
				available[key] = true
				for j, arm := range asList(n["branches"]) {
					branches(asList(checkObject(arm)["nodes"]), fmt.Sprintf("%s/branches/%d/nodes", path, j), available)
				}
			} else if kind != "cc" {
				available[key] = true
			}
		}
	}
	branches(asList(flow["nodes"]), "/nodes", map[string]bool{})
	if !assignee {
		p.add("error", "NO_ASSIGNEE_NODE", file, "The flow needs at least one approve, handle or registered plugin node", "/nodes", 6, nil, false)
	}
	checkSelection := func(raw any, path, position string, allUsers bool) {
		selections := asList(raw)
		isList := selections != nil
		if checkObject(raw) != nil {
			selections = []any{raw}
		}
		for i, raw := range selections {
			at := path
			if isList {
				at = pointerChild(path, strconv.Itoa(i))
			}
			selection := checkObject(raw)
			kind := asString(selection["type"])
			params := checkObject(selection["params"])
			if kind == "applicant" && position == "assignee" && isList {
				p.add("error", "SCHEMA", file, "Replace or remove the legacy applicant condition.", at, 0, nil, false)
				continue
			}
			if kind == "applicant" && position == "initiator" {
				p.add("error", "SCHEMA", file, `Invalid initiator type "applicant".`, at+"/type", 0, nil, false)
				continue
			}
			if member, message := checkSelectionParams(kind, selection); message != "" {
				path := append([]string{"params"}, member...)
				p.add("error", "SCHEMA", file, strings.Join(path, ".")+": "+message, at+"/"+strings.Join(path, "/"), 0, nil, false)
				continue
			}
			if kind == "role" && params["scope"] == "app" && !allUsers && c.roles != nil {
				for i, role := range stringsOf(params["roles"]) {
					if !c.roles[role] {
						p.add("warning", "ROLE_UNKNOWN", file, fmt.Sprintf(`The application has no role %q`, role), fmt.Sprintf("%s/params/roles/%d", at, i), 9, object{"role": role}, false)
					}
				}
			}
		}
	}
	start := checkObject(flow["start"])
	checkSelection(start["initiators"], "/start/initiators", "initiator", start["allUsers"] == true)
	for _, node := range nodes {
		if node.kind == "approve" || node.kind == "handle" {
			checkSelection(node.value["assignee"], node.path+"/assignee", "assignee", false)
		}
		if node.kind == "cc" {
			checkSelection(node.value["to"], node.path+"/to", "recipient", false)
		}
	}
	var first func([]any, string) bool
	first = func(sequence []any, root string) bool {
		for i, value := range sequence {
			node := checkObject(value)
			path := pointerChild(root, strconv.Itoa(i))
			switch asString(node["type"]) {
			case "approve", "handle":
				targets := stringsOf(checkObject(node["actions"])["return"])
				if slices.Contains(targets, "previous") || slices.Contains(targets, "visited") {
					key := asString(node["key"])
					p.add("warning", "RETURN_NO_TARGET", file, fmt.Sprintf(`%q can be the first node with assignees: there is no earlier node to return to, so a return goes to the applicant`, key), path+"/actions/return", 10, object{"key": key}, false)
				}
				return false
			case "branch":
				arms := asList(node["branches"])
				passable := len(arms) == 0
				for j, arm := range arms {
					passable = first(asList(checkObject(arm)["nodes"]), fmt.Sprintf("%s/branches/%d/nodes", path, j)) || passable
				}
				if !passable {
					return false
				}
			}
		}
		return true
	}
	first(asList(flow["nodes"]), "/nodes")
}

func checkSelectionParams(kind string, selection object) ([]string, string) {
	params := checkObject(selection["params"])
	switch kind {
	case "env", "applicant":
		if _, present := selection["params"]; present && !(kind == "env" && params != nil && len(params) == 0) {
			return nil, "Invalid input: expected undefined, received " + checkMemberType(selection, "params")
		}
	case "role", "users":
		if params == nil {
			return nil, "Invalid input: expected object, received " + checkMemberType(selection, "params")
		}
		field, maximum := "userIds", 500
		if kind == "role" {
			field, maximum = "roles", 100
			scope, valid := params["scope"].(string)
			if !valid {
				return []string{"scope"}, "Invalid input: expected string, received " + checkMemberType(params, "scope")
			}
			if scope == "" {
				return []string{"scope"}, "Too small: expected string to have >=1 characters"
			}
		}
		values := asList(params[field])
		if values == nil {
			return []string{field}, "Invalid input: expected array, received " + checkMemberType(params, field)
		}
		for i, value := range values {
			at := []string{field, strconv.Itoa(i)}
			key, valid := value.(string)
			if !valid {
				return at, "Invalid input: expected string, received " + checkJSONType(value)
			}
			if key == "" {
				return at, "Too small: expected string to have >=1 characters"
			}
		}
		if len(values) == 0 {
			return []string{field}, "Too small: expected array to have >=1 items"
		}
		if len(values) > maximum {
			return []string{field}, fmt.Sprintf("Too big: expected array to have <=%d items", maximum)
		}
		if kind == "role" {
			if multiple, present := params["multiple"]; present {
				if _, valid := multiple.(bool); !valid {
					return []string{"multiple"}, "Invalid input: expected boolean, received " + checkJSONType(multiple)
				}
				if multiple == false && len(values) != 1 {
					return []string{field}, "Invalid input"
				}
			}
		}
		var extra []string
		for _, key := range slices.Sorted(maps.Keys(params)) {
			if key != field && !(kind == "role" && (key == "scope" || key == "multiple")) {
				extra = append(extra, fmt.Sprintf("%q", key))
			}
		}
		if len(extra) == 1 {
			return nil, "Unrecognized key: " + extra[0]
		}
		if len(extra) > 1 {
			return nil, "Unrecognized keys: " + strings.Join(extra, ", ")
		}
	}
	return nil, ""
}

func (c packageChecker) checkSharedTemplates(p *packageProblems, approval, permissions object, nodes []checkNode, fields map[string]string) {
	columns := []string{"start", "resubmit"}
	for _, n := range nodes {
		if n.kind == "approve" || n.kind == "handle" || n.kind == "cc" {
			columns = append(columns, n.key)
		}
	}
	rows := checkObject(permissions["fields"])
	check := func(member string, template any) {
		for _, match := range templateToken.FindAllStringSubmatch(asString(template), -1) {
			field := match[1]
			if member != "refKey" && field == "applicant.nickname" {
				continue
			}
			applicantName, applicant := strings.CutPrefix(field, "applicant.")
			row := checkObject(rows[field])
			if !applicant && !slices.ContainsFunc(columns, func(column string) bool { return row[column] == nil || row[column] == "hide" }) {
				continue
			}
			_, known := fields[field]
			if applicant {
				_, known = c.applicant[applicantName]
				known = known || c.applicant == nil
			}
			if known {
				message := fmt.Sprintf(`%s uses %q. Only applicant.nickname and fields visible at start, resubmission and every task can be shared in titles. References require shared form fields.`, member, field)
				p.add("error", "SCHEMA", "approval.json", message, "/"+member, 0, object{"field": field}, false)
			}
			break
		}
	}
	check("title", approval["title"])
	check("refKey", approval["refKey"])
	for _, locale := range p.docs["approval.json"].order["/localizedTitles"] {
		check("localizedTitles/"+locale, checkObject(approval["localizedTitles"])[locale])
	}
}

func (c packageChecker) checkBranch(ctx context.Context, p *packageProblems, node object, path string, fields map[string]string, available map[string]bool) {
	const file = "flow.json"
	key := asString(node["key"])
	pathFor := func(i int) string { return fmt.Sprintf("%s/branches/%d", path, i) }
	arms := asList(node["branches"])
	firstElse := -1
	for i, arm := range arms {
		if checkObject(arm)["else"] != true {
			continue
		}
		if firstElse < 0 {
			firstElse = i
			continue
		}
		p.add("error", "BRANCH_ELSE_MULTIPLE", file, fmt.Sprintf(`The branch node %q has more than one else branch`, key), pathFor(i), 3, object{"key": key}, false)
	}
	if firstElse < 0 {
		p.add("error", "BRANCH_ELSE_MISSING", file, fmt.Sprintf(`The branch node %q needs an else branch`, key), path+"/branches", 3, object{"key": key}, false)
	} else if firstElse != len(arms)-1 {
		p.add("error", "BRANCH_ELSE_NOT_LAST", file, fmt.Sprintf(`The else branch of %q must be the last one`, key), pathFor(firstElse), 3, object{"key": key}, false)
	}
	if strings.TrimSpace(asString(node["name"])) == "" {
		p.add("warning", "BRANCH_NAME_MISSING", file, fmt.Sprintf(`The branch node %q has no name; documents show only a generic label for it`, key), path+"/name", 0, object{"key": key}, false)
	}
	for i, arm := range arms {
		arm := checkObject(arm)
		if arm["else"] != true && strings.TrimSpace(asString(arm["name"])) == "" {
			branch := asString(arm["key"])
			p.add("warning", "BRANCH_NAME_MISSING", file, fmt.Sprintf(`The branch %q of %q has no name; documents show only a generic label for it`, branch, key), pathFor(i)+"/name", 0, object{"key": key, "branch": branch}, false)
		}
	}
	seen := map[string]bool{}
	for i, arm := range arms {
		branch := asString(checkObject(arm)["key"])
		if seen[branch] {
			p.add("error", "BRANCH_KEY_DUPLICATE", file, fmt.Sprintf(`Branch key %q is used twice in %q`, branch, key), pathFor(i)+"/key", 3, object{"key": branch, "node": key}, false)
		}
		seen[branch] = true
	}
	for i, arm := range arms {
		expression, exists := checkObject(arm)["when"].(string)
		if !exists {
			continue
		}
		at := pathFor(i) + "/when"
		raw, err := c.expression.Call(ctx, json.RawMessage(jsonText(object{"expression": expression, "fields": fields, "applicant": c.applicant, "available": slices.Sorted(maps.Keys(available))})))
		var response struct {
			Syntax    string
			At        int
			Relations []string
			Issues    []struct {
				Kind, Message string
				At            int
			}
		}
		if err != nil || json.Unmarshal(raw, &response) != nil {
			p.add("error", "WHEN_SYNTAX", file, fmt.Sprintf(`The condition %q could not be checked`, expression), at, 4, nil, false)
			continue
		}
		if response.Syntax != "" {
			p.add("error", "WHEN_SYNTAX", file, fmt.Sprintf(`The condition %q does not parse: %s at character %d`, expression, response.Syntax, response.At), at, 4, object{"at": response.At}, false)
		}
		for _, relation := range response.Relations {
			p.add("error", "WHEN_TYPE", file, fmt.Sprintf(`The condition uses %q, a relation: conditions compare plain fields only`, relation), at, 4, object{"field": relation}, false)
		}
		for _, issue := range response.Issues {
			code := "WHEN_TYPE"
			if issue.Kind == "unknownField" {
				code = "WHEN_FIELD_UNKNOWN"
			}
			p.add("error", code, file, fmt.Sprintf("%s (character %d of the condition)", issue.Message, issue.At+1), at, 4, object{"at": issue.At + 1}, false)
		}
	}
}

func (p *packageProblems) checkPermissions(permissions object, nodes []checkNode, fields map[string]string, hasFlow bool) {
	const file = "permissions.json"
	byKey, columns := map[string]checkNode{}, map[string]bool{}
	for _, node := range nodes {
		byKey[node.key] = node
	}
	doc := p.docs[file]
	rows := checkObject(permissions["fields"])
	for _, key := range doc.order["/fields"] {
		path := pointerChild("/fields", key)
		if _, exists := fields[key]; fields != nil && !exists {
			p.add("error", "FIELD_UNKNOWN", file, fmt.Sprintf(`There is no form field %q`, key), path, 7, object{"field": key}, true)
		}
		if !hasFlow {
			continue
		}
		for _, column := range doc.order[path] {
			columns[column] = true
			if column == "start" || column == "resubmit" {
				continue
			}
			at := pointerChild(path, column)
			switch byKey[column].kind {
			case "approve", "handle":
			case "cc":
				access := asString(checkObject(rows[key])[column])
				if access == "edit" || access == "req" {
					p.add("error", "PERMISSIONS_CC_WRITABLE", file, fmt.Sprintf(`The cc node %q can only hide or read a field`, column), at, 7, object{"column": column, "field": key}, false)
				}
			default:
				p.add("error", "PERMISSIONS_COLUMN_UNKNOWN", file, fmt.Sprintf(`Column %q is not start, resubmit or an approve, handle or cc node`, column), at, 7, object{"column": column}, true)
			}
		}
	}
	if !hasFlow {
		return
	}
	for _, node := range nodes {
		if (node.kind == "approve" || node.kind == "handle") && !columns[node.key] {
			p.add("error", "PERMISSIONS_COLUMN_MISSING", file, fmt.Sprintf(`No field has a column for the %s node %q; write "hide" for a field it should not see`, node.kind, node.key), "/fields", 7, object{"key": node.key}, false)
		}
	}
}

func (c packageChecker) checkLocales(p *packageProblems, names []string, approval object, nodes []checkNode) {
	locale := c.locale
	if locale == "" {
		locale = "en-US"
	}
	messages := map[string]bool{}
	for _, file := range names {
		match := checkLocaleFile.FindStringSubmatch(file)
		if match == nil {
			continue
		}
		value := p.read(file, "", false)
		doc, read := p.docs[file]
		if !read {
			continue
		}
		texts := map[string]bool{}
		var visit func(any, string, string) (string, bool)
		visit = func(value any, path, key string) (string, bool) {
			if _, ok := value.(string); ok && path != "" {
				texts[key] = true
				return "", true
			}
			obj := checkObject(value)
			if obj == nil {
				return path, false
			}
			for _, member := range doc.order[path] {
				name := member
				if key != "" {
					name = key + "." + member
				}
				if bad, valid := visit(obj[member], pointerChild(path, member), name); !valid {
					return bad, false
				}
			}
			return "", true
		}
		if at, valid := visit(value, "", ""); !valid {
			p.add("error", "LOCALE_INVALID", file, file+" must be an object whose values are texts or objects of texts", at, 0, nil, false)
		} else if match[1] == locale {
			messages = texts
		}
	}
	checkName := func(file, path string, value any) {
		name := asString(value)
		if checkLocaleKey.MatchString(name) && !messages[name] {
			p.add("error", "LOCALE_KEY_MISSING", file, fmt.Sprintf(`The locale key %q is not in locales/%s.json`, name, locale), path, 8, object{"key": name, "locale": locale}, false)
		}
	}
	for _, field := range []string{"name", "category"} {
		checkName("approval.json", "/"+field, approval[field])
	}
	for _, node := range nodes {
		checkName("flow.json", node.path+"/name", node.value["name"])
		for i, branch := range asList(node.value["branches"]) {
			checkName("flow.json", fmt.Sprintf("%s/branches/%d/name", node.path, i), checkObject(branch)["name"])
		}
	}
}
