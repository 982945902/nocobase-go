package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/script"
)

var (
	checkEnvFile    = regexp.MustCompile(`^env(?:\.[a-z0-9][a-z0-9_-]{0,63})?\.json$`)
	checkCoreFile   = regexp.MustCompile(`^(?:(?:approval|model|permissions|flow|env|hooks\.config|[a-z]+\.schema)\.json|(?:locales|hooks|tests|lib|assets)/.+|[^/]+\.(?:md|ts|css))$`)
	checkLocaleFile = regexp.MustCompile(`^locales/([^/]+)\.json$`)
	checkLocaleKey  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)+$`)
)

type packageChecker struct {
	locale, env string
	roles       map[string]bool
	applicant   map[string]string
	expression  script.Program
}

type packageProblems struct {
	files map[string]string
	docs  map[string]checkDocument
	items []object
}

type checkNode struct {
	value           object
	key, kind, path string
}

func approvalDirectory(cfg config.Config) string {
	dir := strings.TrimSpace(asString(cfg.Setting("approvals.dir").Value))
	if dir == "" {
		return filepath.Join(filepath.Dir(cfg.Paths.Database), "approvals")
	}
	if filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(cfg.Paths.Root, dir)
}

func readApprovalCheckFiles(dir string) (map[string]string, error) {
	files := map[string]string{}
	// ReadDir also follows a symlink supplied as the package directory itself.
	var collect func(string, string) error
	collect = func(directory, relative string) error {
		entries, err := os.ReadDir(directory)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" {
				continue
			}
			full := filepath.Join(directory, name)
			key := filepath.ToSlash(filepath.Join(relative, name))
			if entry.IsDir() {
				if err := collect(full, key); err != nil {
					return err
				}
			} else if entry.Type().IsRegular() && slices.Contains([]string{".json", ".ts", ".tsx", ".css", ".md"}, filepath.Ext(name)) {
				data, err := os.ReadFile(full)
				if err != nil {
					return err
				}
				files[key] = strings.ToValidUTF8(string(data), "\uFFFD")
			}
		}
		return nil
	}
	return files, collect(dir, "")
}

func (c *packageChecker) loadApplication(ctx context.Context, db migration.Conn) error {
	var table sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('authorization_permission_sets')::text`).Scan(&table); err != nil {
		return err
	}
	if table.Valid {
		roles, err := stringRows(ctx, db, `SELECT key FROM authorization_permission_sets`)
		if err != nil {
			return err
		}
		c.roles = map[string]bool{}
		for _, role := range roles {
			c.roles[role] = true
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT attname, typname FROM pg_attribute JOIN pg_type ON atttypid=pg_type.oid WHERE attrelid=to_regclass('"user"') AND attnum>0 AND NOT attisdropped`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return err
		}
		if c.applicant == nil {
			c.applicant = map[string]string{"nickname": "string"}
		}
		parts := strings.Split(name, "_")
		for i := 1; i < len(parts); i++ {
			if len(parts[i]) > 0 {
				parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
			}
		}
		c.applicant[strings.Join(parts, "")] = checkValueType(kind)
	}
	return rows.Err()
}

func (p *packageProblems) add(level, code, file, message, path string, check int, params object, atKey bool) {
	item := object{"level": level, "code": code, "file": file, "message": message}
	if check != 0 {
		item["check"] = check
	}
	if path != "" || p.docs[file].locations != nil {
		item["path"] = path
	}
	if params != nil {
		item["params"] = params
	}
	if doc, exists := p.docs[file]; exists {
		item["line"], item["column"] = doc.position(path, atKey)
	}
	p.items = append(p.items, item)
}

func (p *packageProblems) read(file, schema string, required bool) any {
	source, found := p.files[file]
	if !found {
		if required {
			p.add("error", "FILE_MISSING", file, file+" is missing", "", 0, nil, false)
		}
		return nil
	}
	doc, value, offset, parseError := checkJSON(source)
	if parseError != "" {
		line, column := checkPosition(source, offset)
		p.items = append(p.items, object{"level": "error", "code": "JSON_SYNTAX", "file": file, "line": line, "column": column, "message": file + " is not valid JSON: " + parseError})
		return nil
	}
	p.docs[file] = doc
	if file == "flow.json" {
		p.stripInlinePeople(checkObject(value))
	}
	violations := schemaViolations(doc, schema, value)
	seen := map[[2]string]bool{}
	for _, problem := range violations {
		key := [2]string{problem.path, problem.message}
		if seen[key] {
			continue
		}
		seen[key] = true
		code, check := "SCHEMA", 0
		if schema == "env.json" {
			code, check = "ENV_SCHEMA", 22
		}
		if problem.feature != "" {
			code = "FEATURE_UNAVAILABLE"
		}
		p.add("error", code, file, problem.message, problem.path, check, nil, problem.atKey)
	}
	if len(violations) > 0 {
		return nil
	}
	return value
}

func (c packageChecker) check(ctx context.Context, svc *service, key string, files map[string]string) []object {
	p := packageProblems{files: files, docs: map[string]checkDocument{}, items: []object{}}
	if !keyPattern.MatchString(key) {
		p.add("error", "KEY_INVALID", ".", fmt.Sprintf(`%q is not a valid approval key: use lowercase letters, digits, "-" and "_", starting with a letter`, key), "", 0, object{"key": key}, false)
	} else if slices.Contains([]string{"tasks", "import", "handover", "people", "delegations", "options"}, key) {
		p.add("error", "KEY_INVALID", ".", fmt.Sprintf(`%q is reserved for an approval route.`, key), "", 0, object{"key": key}, false)
	}
	names := slices.Sorted(maps.Keys(files))
	for _, file := range names {
		if !checkCoreFile.MatchString(file) && !(strings.HasPrefix(file, "docs/") && strings.HasSuffix(strings.ToLower(file), ".md")) {
			p.items = append(p.items, object{"level": "error", "code": "FEATURE_UNAVAILABLE", "file": file, "line": 1, "column": 1, "path": "", "message": checkUnavailable(file)})
		}
	}
	approval := checkObject(p.read("approval.json", "approval.json", true))
	flow := checkObject(p.read("flow.json", "flow.json", true))
	permissions := checkObject(p.read("permissions.json", "permissions.json", true))
	fields := p.checkModel(p.read("model.json", "", true), permissions)
	nodes := checkNodes(asList(flow["nodes"]), "/nodes")
	c.checkApproval(&p, approval, fields)
	if flow != nil {
		c.checkFlow(ctx, &p, flow, nodes, fields)
	}
	if permissions != nil {
		p.checkPermissions(permissions, nodes, fields, flow != nil)
		if flow != nil && approval != nil && fields != nil {
			c.checkSharedTemplates(&p, approval, permissions, nodes, fields)
		}
	}
	c.checkLocales(&p, names, approval, nodes)
	c.checkEnvironments(&p, names, flow, nodes)
	if _, found := files["rules.ts"]; found {
		p.add("error", "RULES_REMOVED", "rules.ts", "rules.ts is no longer supported: approvals do not run it. Remove it; its checks and computations move to hooks/<moment>.ts", "", 0, nil, false)
	}
	p.checkHooks(svc, files, flow, names)
	return p.items
}

func (p *packageProblems) stripInlinePeople(flow object) {
	strip := func(owner object, path, target string) {
		if _, exists := owner["users"]; !exists {
			return
		}
		delete(owner, "users")
		p.add("error", "ENV_IN_FLOW", "flow.json", `"users" is an environment value: move it to env.json `+target, path+"/users", 21, object{"target": target}, true)
	}
	start := checkObject(flow["start"])
	strip(start, "/start", "start.users")
	for index, selection := range asList(start["initiators"]) {
		strip(checkObject(selection), fmt.Sprintf("/start/initiators/%d", index), "start.users")
	}
	for _, node := range checkNodes(asList(flow["nodes"]), "/nodes") {
		key := node.key
		if _, isString := node.value["key"].(string); !isString {
			key = "<key>"
		}
		target := "nodes." + key + ".users"
		if slices.Contains([]string{"approve", "handle", "cc"}, node.kind) {
			strip(node.value, node.path, target)
		}
		strip(checkObject(node.value["assignee"]), node.path+"/assignee", target)
		for index, selection := range asList(node.value["to"]) {
			strip(checkObject(selection), fmt.Sprintf("%s/to/%d", node.path, index), target)
		}
	}
}

func checkNodes(nodes []any, root string) []checkNode {
	var located []checkNode
	for i, raw := range nodes {
		n := checkObject(raw)
		path := pointerChild(root, strconv.Itoa(i))
		located = append(located, checkNode{n, asString(n["key"]), asString(n["type"]), path})
		for j, arm := range asList(n["branches"]) {
			located = append(located, checkNodes(asList(checkObject(arm)["nodes"]), fmt.Sprintf("%s/branches/%d/nodes", path, j))...)
		}
	}
	return located
}

func checkUsesUsers(n checkNode) bool {
	switch n.kind {
	case "approve", "handle":
		return usesEnv(n.value["assignee"])
	case "cc":
		return usesEnv(n.value["to"])
	}
	return false
}

func (c packageChecker) checkEnvironments(p *packageProblems, names []string, flow object, nodes []checkNode) {
	byKey := map[string]checkNode{}
	for _, node := range nodes {
		byKey[node.key] = node
	}
	envs := map[string]object{}
	var envFiles []string
	for _, file := range names {
		if !checkEnvFile.MatchString(file) {
			continue
		}
		if doc := checkObject(p.read(file, "env.json", false)); doc != nil {
			envs[file] = doc
			envFiles = append(envFiles, file)
		}
	}
	if flow == nil {
		return
	}
	start := checkObject(flow["start"])
	for _, file := range envFiles {
		env := envs[file]
		if len(asList(checkObject(env["start"])["users"])) > 0 && !usesEnv(start["initiators"]) {
			p.add("warning", "ENV_UNUSED", file, `Remove unused start.users or clear it with "start": { "users": [] }.`, "/start/users", 24, object{"node": "start", "field": "users"}, true)
		}
		for _, key := range p.docs[file].order["/nodes"] {
			values := checkObject(checkObject(env["nodes"])[key])
			path := pointerChild("/nodes", key)
			node, exists := byKey[key]
			if !exists {
				p.add("warning", "ENV_UNUSED", file, fmt.Sprintf(`There is no node %q. Remove nodes.%s from the environment file.`, key, key), path, 24, object{"node": key}, true)
				continue
			}
			if _, hasUsers := values["users"]; !hasUsers {
				continue
			}
			if node.kind == "branch" {
				p.add("error", "ENV_FIELD_UNDECLARED", file, `A branch node has no environment value "users"`, path+"/users", 22, object{"node": key, "field": "users"}, true)
			} else if len(asList(values["users"])) > 0 && !checkUsesUsers(node) {
				p.add("warning", "ENV_UNUSED", file, fmt.Sprintf(`Remove unused nodes.%s.users or clear it with "nodes": { %q: { "users": [] } }.`, key, key), path+"/users", 24, object{"node": key, "field": "users"}, true)
			}
		}
	}
	env := envs[c.env]
	if _, exists := p.files[c.env]; exists && env == nil {
		return
	}
	for _, missing := range missingCheckPeople(flow, nodes, env) {
		path := ""
		if env != nil {
			path = "/start"
			if missing != "start" {
				path = "/nodes"
				if checkObject(env["nodes"])[missing] != nil {
					path = pointerChild(path, missing)
				}
			}
		}
		message := fmt.Sprintf("nodes.%s.users is empty: the node is assigned to specific people", missing)
		if missing == "start" {
			message = "start.users is empty: start.initiators includes users"
		}
		p.add("warning", "ENV_MISSING", c.env, message, path, 23, object{"node": missing, "field": "users"}, false)
	}
}

func missingCheckPeople(flow object, nodes []checkNode, env object) []string {
	var missing []string
	start := checkObject(flow["start"])
	if start["allUsers"] != true && usesEnv(start["initiators"]) && len(asList(checkObject(env["start"])["users"])) == 0 {
		missing = append(missing, "start")
	}
	for _, node := range nodes {
		if checkUsesUsers(node) && len(asList(checkObject(checkObject(env["nodes"])[node.key])["users"])) == 0 {
			missing = append(missing, node.key)
		}
	}
	return missing
}

func (c packageChecker) applyStoredPeople(ctx context.Context, db migration.Conn, files map[string]string, problems []object, stored object) ([]object, error) {
	for _, problem := range problems {
		if problem["level"] == "error" && problem["file"] == "flow.json" {
			return problems, nil
		}
	}
	var flow, input object
	if json.Unmarshal([]byte(files["flow.json"]), &flow) != nil {
		return problems, nil
	}
	if source := files[c.env]; source != "" {
		valid := !slices.ContainsFunc(problems, func(p object) bool { return p["level"] == "error" && p["file"] == c.env })
		if valid {
			_ = json.Unmarshal([]byte(source), &input)
		}
	}
	nodes := checkNodes(asList(flow["nodes"]), "/nodes")
	// Versions own their configured values. Directory lists fill only absent values.
	if len(input) > 0 {
		source := object{"nodes": object{}}
		if checkObject(stored["start"])["users"] == nil && usesEnv(checkObject(flow["start"])["initiators"]) {
			source["start"] = input["start"]
		}
		for _, node := range nodes {
			if checkUsesUsers(node) && checkObject(checkObject(stored["nodes"])[node.key])["users"] == nil {
				checkObject(source["nodes"])[node.key] = checkObject(input["nodes"])[node.key]
			}
		}
		resolved, err := resolveEnv(ctx, db, source)
		if err != nil {
			return nil, err
		}
		if checkObject(stored["start"])["users"] == nil && resolved["start"] != nil {
			stored["start"] = resolved["start"]
		}
		if stored["nodes"] == nil {
			stored["nodes"] = object{}
		}
		for key, values := range checkObject(resolved["nodes"]) {
			checkObject(stored["nodes"])[key] = values
		}
	}
	problems = slices.DeleteFunc(problems, func(p object) bool { return p["code"] == "ENV_MISSING" && p["check"] == 23 })
	for _, node := range missingCheckPeople(flow, nodes, stored) {
		message := fmt.Sprintf("Nobody is set as nodes.%s.users: the node is assigned to specific people.", node)
		if node == "start" {
			message = "Nobody is set as start.users: start.initiators names specific people."
		}
		problems = append(problems, object{"level": "error", "code": "ENV_MISSING", "file": "env.json", "message": message, "params": object{"node": node, "field": "users"}})
	}
	return problems, nil
}

func (p *packageProblems) checkHooks(svc *service, files map[string]string, flow object, names []string) {
	model := workflow{Places: map[string]*node{}}
	for _, n := range checkNodes(asList(flow["nodes"]), "/nodes") {
		model.Places[n.key] = &node{Key: n.key, Type: n.kind}
	}
	def := version{Files: files, Hash: packageHash(files)}
	for _, file := range names {
		if file == "hooks.ts" {
			p.add("error", "HOOKS_SHAPE", file, "Place each hook in hooks/<moment>.ts.", "", 0, nil, false)
			continue
		}
		if !strings.HasPrefix(file, "hooks/") || !strings.HasSuffix(file, ".ts") || strings.Count(file, "/") != 1 {
			continue
		}
		event := strings.TrimSuffix(strings.TrimPrefix(file, "hooks/"), ".ts")
		if !validHookMoment(model, event) {
			p.add("error", "HOOKS_UNKNOWN_NODE", file, "The hook references an unavailable workflow moment.", "", 0, nil, false)
			continue
		}
		if _, err := svc.hookFor(def, file); err != nil {
			p.add("error", "HOOKS_COMPILE", file, err.Error(), "", 0, nil, false)
		}
	}
}
