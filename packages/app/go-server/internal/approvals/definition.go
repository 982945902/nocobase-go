package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/migration"
)

type flowRow struct {
	ID             int64
	Current        sql.NullInt64
	Last, Revision int
	Enabled        bool
}
type version struct {
	ID                       int64
	Key, Hash, Source, State string
	No, Revision             int
	Files                    map[string]string
	Env                      object
	FirstUsed, Created       any
	Author, Message, Origin  sql.NullString
	NeedsPeople              bool
}

type workflow struct {
	Approval, Start, Settings, Permissions object
	Fields                                 []object
	Nodes                                  []*node
	Places                                 map[string]*node
	Files                                  map[string]string
}

type node struct {
	Key, Type, Name, Description, Mode, Outcome string
	Sequential                                  bool
	Assignee, To                                any
	Actions                                     object
	Branches                                    []branch
}

type branch struct {
	Key, Name, When string
	Else            bool
	Nodes           []*node
}

func findFlow(ctx context.Context, db migration.Conn, key string) (flowRow, error) {
	var flow flowRow
	err := db.QueryRowContext(ctx, `SELECT f.id,f.current_version_id,f.last_version_no,f.revision,COALESCE(s.enabled,false) FROM approval_flows f LEFT JOIN approval_flow_settings s ON s.key=f.key WHERE f.key=?`, key).Scan(&flow.ID, &flow.Current, &flow.Last, &flow.Revision, &flow.Enabled)
	if errors.Is(err, sql.ErrNoRows) {
		err = missing("APPROVAL_FLOW_NOT_FOUND", "There is no approval with this key.")
	}
	return flow, err
}

func findVersion(ctx context.Context, db migration.Conn, where string, args ...any) (version, error) {
	var out version
	var files, env string
	err := db.QueryRowContext(ctx, `SELECT id,key,no,hash,files,CAST(env AS text),source,state,revision,first_used_at,created_at,author_id,message,CAST(origin AS text),needs_people FROM approval_flow_versions WHERE `+where, args...).Scan(&out.ID, &out.Key, &out.No, &out.Hash, &files, &env, &out.Source, &out.State, &out.Revision, &out.FirstUsed, &out.Created, &out.Author, &out.Message, &out.Origin, &out.NeedsPeople)
	if errors.Is(err, sql.ErrNoRows) {
		return out, missing("VERSION_NOT_FOUND", "The approval version no longer exists.")
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal([]byte(files), &out.Files); err != nil {
		return out, err
	}
	return out, decodeStoredJSON(env, &out.Env)
}

func (v version) model() (workflow, error) {
	out := workflow{Files: v.Files, Places: make(map[string]*node)}
	var flow struct {
		Start, Settings object
		Nodes           []*node
	}
	var model struct {
		Fields     []object
		Properties map[string]object
	}
	for _, item := range []struct {
		name     string
		dest     any
		required bool
	}{
		{"approval.json", &out.Approval, true}, {"flow.json", &flow, true}, {"model.json", &model, false}, {"permissions.json", &out.Permissions, false},
	} {
		source, exists := v.Files[item.name]
		if !exists && !item.required {
			continue
		}
		if err := json.Unmarshal([]byte(source), item.dest); err != nil {
			return out, invalid("DEFINITION_INVALID", "Invalid approval file: "+item.name)
		}
	}
	out.Start, out.Settings, out.Nodes, out.Fields = flow.Start, flow.Settings, flow.Nodes, model.Fields
	if len(model.Properties) != 0 && len(out.Fields) == 0 {
		names := make([]string, 0, len(model.Properties))
		for name := range model.Properties {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			field := model.Properties[name]
			field["name"] = name
			out.Fields = append(out.Fields, field)
		}
	}
	var collect func([]*node) error
	collect = func(nodes []*node) error {
		for _, step := range nodes {
			if step == nil || step.Key == "" || len(step.Key) > 64 || out.Places[step.Key] != nil {
				return invalid("DEFINITION_INVALID", "The flow has a missing or duplicate node key.")
			}
			out.Places[step.Key] = step
			for _, route := range step.Branches {
				if err := collect(route.Nodes); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return out, collect(out.Nodes)
}

func (m workflow) texts(locale string) map[string]string {
	out := make(map[string]string)
	for _, lang := range []string{"en-US", locale} {
		var translations object
		_ = json.Unmarshal([]byte(m.Files["locales/"+lang+".json"]), &translations)
		var flatten func(string, object)
		flatten = func(prefix string, items object) {
			for key, value := range items {
				switch x := value.(type) {
				case string:
					out[prefix+key] = x
				case object:
					flatten(prefix+key+".", x)
				}
			}
		}
		flatten("", translations)
	}
	return out
}

func (m workflow) readableStepName(step *node, locale string) string {
	files := []string{"locales/" + locale + ".json", "locales/en-US.json"}
	for name := range m.Files {
		if strings.HasPrefix(name, "locales/") && strings.HasSuffix(name, ".json") && name != files[0] && name != files[1] {
			files = append(files, name)
		}
	}
	slices.Sort(files[2:])
	isKey := step.Name == "node."+step.Key || strings.TrimSpace(step.Name) == ""
	for _, file := range files {
		var messages object
		if json.Unmarshal([]byte(m.Files[file]), &messages) != nil {
			continue
		}
		if value, ok := messages[step.Name]; ok {
			if text := asString(value); strings.TrimSpace(text) != "" {
				return text
			}
			isKey = true
		}
	}
	if isKey {
		return step.Key
	}
	return step.Name
}
func (m workflow) text(key, locale string) string {
	if value := m.texts(locale)[key]; value != "" {
		return value
	}
	return key
}

func (m workflow) card(key, locale string) object {
	name := asString(m.Approval["name"])
	if name == "" {
		name = key
	}
	icon := asString(m.Approval["icon"])
	if icon == "" {
		icon = "file-check"
	}
	data := object{"key": key, "name": m.text(name, locale), "icon": icon, "category": m.text(asString(m.Approval["category"]), locale)}
	if desc := asString(m.Approval["description"]); desc != "" {
		data["description"] = m.text(desc, locale)
	}
	return data
}

func (s *service) startable(ctx context.Context, db migration.Conn, v viewer, model workflow, def version) (bool, error) {
	if !v.personal {
		return false, nil
	}
	if asBool(model.Start["allUsers"]) {
		return true, nil
	}
	people, err := resolvePeople(ctx, db, def.Env, "start", model.Start["initiators"], v.id)
	return slices.Contains(people, v.id), err
}

func resolvePeople(ctx context.Context, db migration.Conn, env object, nodeKey string, conditions any, applicant string) ([]string, error) {
	list := asList(conditions)
	if _, ok := conditions.(object); ok {
		list = []any{conditions}
	}
	result := []string{}
	seen := make(map[string]bool)
	appendUser := func(key string) error {
		if key == "" || seen[key] {
			return nil
		}
		seen[key] = true
		var existing string
		err := db.QueryRowContext(ctx, `SELECT id FROM "user" WHERE id=? AND kind='person' AND disabled_at IS NULL AND deleted_at IS NULL`, key).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil {
			result = append(result, existing)
		}
		return err
	}
	for _, entry := range list {
		selection := asObject(entry)
		params := asObject(selection["params"])
		switch asString(selection["type"]) {
		case "applicant":
			if err := appendUser(applicant); err != nil {
				return nil, err
			}
		case "env", "users", "user":
			ids := stringsOf(params["userIds"])
			if asString(selection["type"]) == "env" {
				owner := asObject(asObject(env["nodes"])[nodeKey])
				if nodeKey == "start" {
					owner = asObject(env["start"])
				}
				ids = stringsOf(owner["users"])
			}
			for _, key := range ids {
				if err := appendUser(key); err != nil {
					return nil, err
				}
			}
		case "role":
			for _, role := range stringsOf(params["roles"]) {
				if role == "member" {
					rows, err := stringRows(ctx, db, `SELECT id FROM "user" WHERE kind='person' AND disabled_at IS NULL AND deleted_at IS NULL ORDER BY id`)
					if err != nil {
						return nil, err
					}
					for _, key := range rows {
						if !seen[key] {
							seen[key] = true
							result = append(result, key)
						}
					}
					continue
				}
				rows, err := stringRows(ctx, db, `SELECT u.id FROM authorization_permission_set_assignments a JOIN "user" u ON u.id=a.subject_id WHERE a.subject_type='user' AND a.permission_set_key=? AND u.kind='person' AND u.disabled_at IS NULL AND u.deleted_at IS NULL ORDER BY u.id`, role)
				if err != nil {
					return nil, err
				}
				for _, key := range rows {
					if !seen[key] {
						seen[key] = true
						result = append(result, key)
					}
				}
			}
		}
	}
	return result, nil
}

func stringRows(ctx context.Context, db migration.Conn, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var item string
		if err := rows.Scan(&item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *service) importStartup(ctx context.Context) error {
	if s.host.Config.Setting("approvals.import.enabled").Value == false {
		return nil
	}
	root := s.approvalDir()
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	directories := []string{}
	if _, err := os.Stat(filepath.Join(root, "flow.json")); err == nil {
		directories = append(directories, root)
	} else {
		for _, entry := range entries {
			if entry.IsDir() && keyPattern.MatchString(entry.Name()) {
				directories = append(directories, filepath.Join(root, entry.Name()))
			}
		}
	}
	for _, dir := range directories {
		if _, err := os.Stat(filepath.Join(dir, "flow.json")); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := s.importDirectory(ctx, dir); err != nil {
			slog.Warn("Approval package could not be imported", "approval", filepath.Base(dir), "error", err)
		}
	}
	return nil
}

func (s *service) importDirectory(ctx context.Context, dir string) error {
	key := filepath.Base(dir)
	if !keyPattern.MatchString(key) {
		return invalid("INVALID_PACKAGE", "Invalid approval package key.")
	}
	def := version{Key: key, Files: make(map[string]string), Env: object{}}
	var sourceEnv object
	err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if file != dir && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "node_modules") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !slices.Contains([]string{".json", ".ts", ".tsx", ".css", ".md"}, filepath.Ext(file)) {
			return nil
		}
		name, err := filepath.Rel(dir, file)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		raw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if name == "env.json" {
			return json.Unmarshal(raw, &sourceEnv)
		}
		if strings.HasPrefix(name, "env.") && !strings.Contains(name, "/") {
			return nil
		}
		def.Files[name] = string(raw)
		return nil
	})
	if err != nil {
		return err
	}
	model, err := def.model()
	if err != nil {
		return err
	}
	definition := make(map[string]string, len(def.Files))
	for name, content := range def.Files {
		if !strings.HasPrefix(name, "tests/") {
			definition[name] = content
		}
	}
	def.Hash = packageHash(definition)
	if problems := s.functionProblems(ctx, def); len(problems) != 0 {
		return definitionIssues(problems)
	}
	return s.mutate(ctx, func(tx migration.Conn) error {
		at := now()
		insert, err := tx.ExecContext(ctx, `INSERT INTO approval_flows (key,created_at,updated_at) VALUES (?,?,?) ON CONFLICT (key) DO NOTHING`, key, at, at)
		if err != nil {
			return err
		}
		created, err := insert.RowsAffected()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE approval_flows SET updated_at=updated_at WHERE key=?`, key); err != nil {
			return err
		}
		flow, err := findFlow(ctx, tx, key)
		if err != nil {
			return err
		}
		def.Env, err = resolveEnv(ctx, tx, sourceEnv)
		if err != nil {
			return err
		}
		importHash := sha(def.Hash + sha(jsonText(def.Env)))
		var latest sql.NullString
		var last int
		if err := tx.QueryRowContext(ctx, `SELECT import_hash,COALESCE((SELECT max(no) FROM approval_flow_versions WHERE key=?),0) FROM approval_flows WHERE key=?`, key, key).Scan(&latest, &last); err != nil {
			return err
		}
		var current version
		if flow.Current.Valid {
			current, err = findVersion(ctx, tx, "key=? AND id=?", key, flow.Current.Int64)
			if err != nil {
				return err
			}
			if previous, e := current.model(); e == nil {
				current.Env = importAssignments(previous, current.Env, nil)
			} else {
				current.Env = object{}
			}
		}
		def.Env = importAssignments(model, def.Env, current.Env)
		env := jsonText(def.Env)
		envHash := sha(env)
		repeated := latest.String == importHash
		same := current.Hash == def.Hash && jsonText(current.Env) == env
		if same || repeated {
			outcome := "sameAsCurrent"
			if !same {
				outcome = "unchangedDelivery"
			}
			if repeated {
				var channel, prior string
				var number sql.NullInt64
				err := tx.QueryRowContext(ctx, `SELECT channel,outcome,version_no FROM approval_flow_deliveries WHERE key=? ORDER BY id DESC LIMIT 1`, key).Scan(&channel, &prior, &number)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if channel == "startup" && prior == outcome && !number.Valid {
					return nil
				}
			} else if _, err := tx.ExecContext(ctx, `UPDATE approval_flows SET import_hash=?,updated_at=? WHERE id=?`, importHash, at, flow.ID); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO approval_flow_deliveries (key,channel,outcome,created_at) VALUES (?,'startup',?,?)`, key, outcome, at)
			return err
		}
		var candidate int
		err = tx.QueryRowContext(ctx, `SELECT no FROM approval_flow_versions WHERE key=? AND hash=? AND env_hash=? AND state='pendingActivation' AND source IN ('import','package') ORDER BY no LIMIT 1`, key, def.Hash, envHash).Scan(&candidate)
		if err == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE approval_flows SET import_hash=?,updated_at=? WHERE id=?`, importHash, at, flow.ID); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO approval_flow_deliveries (key,channel,outcome,version_no,created_at) VALUES (?,'startup','matchingCandidate',?,?)`, key, candidate, at)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		no := max(last, flow.Last) + 1
		var versionID int64
		if inserted, err := insertApprovalID(ctx, tx, `INSERT INTO approval_flow_versions (key,no,hash,files,source,env,env_hash,state,needs_people,created_at,updated_at,parent_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, key, no, def.Hash, jsonText(def.Files), "import", env, envHash, "pendingActivation", missingPeople(model, def.Env), at, at, flow.Current); err != nil {
			return err
		} else {
			versionID = inserted
		}
		if _, err := tx.ExecContext(ctx, `UPDATE approval_flows SET revision=revision+?,import_hash=?,last_version_no=?,current_version_id=COALESCE(current_version_id,?),updated_at=? WHERE id=?`, 1-created, importHash, no, versionID, at, flow.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO approval_flow_settings (key,updated_at) VALUES (?,?) ON CONFLICT (key) DO NOTHING`, key, at); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO approval_flow_deliveries (key,channel,outcome,version_no,created_at,hash,env_hash,applied) VALUES (?,?,?,?,?,?,?,?)`, key, "startup", "created", no, at, def.Hash, envHash, !flow.Current.Valid)
		return err
	})
}

func resolveEnv(ctx context.Context, db migration.Conn, input object) (object, error) {
	out := object{}
	convert := func(value any) (object, error) {
		fields := object{}
		for key, list := range asObject(value) {
			if key == "$schema" {
				continue
			}
			ids := []string{}
			for _, username := range stringsOf(list) {
				var id string
				err := db.QueryRowContext(ctx, `SELECT id FROM "user" WHERE username=? AND kind='person' AND disabled_at IS NULL AND deleted_at IS NULL`, username).Scan(&id)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return nil, err
				}
				ids = append(ids, id)
			}
			fields[key] = ids
		}
		return fields, nil
	}
	if input["start"] != nil {
		value, err := convert(input["start"])
		if err != nil {
			return nil, err
		}
		out["start"] = value
	}
	if input["nodes"] != nil {
		nodes := object{}
		for key, item := range asObject(input["nodes"]) {
			value, err := convert(item)
			if err != nil {
				return nil, err
			}
			nodes[key] = value
		}
		out["nodes"] = nodes
	}
	// Normalize through JSON so stored and newly loaded environments share the same representation.
	return out, json.Unmarshal([]byte(jsonText(out)), &out)
}

func importAssignments(model workflow, file, current object) object {
	result := object{}
	selectUsers := func(from, online any) object {
		users := asObject(online)["users"]
		if len(asList(users)) == 0 {
			users = asObject(from)["users"]
		}
		if len(asList(users)) == 0 {
			return nil
		}
		return object{"users": users}
	}
	if usesEnv(model.Start["initiators"]) {
		if start := selectUsers(file["start"], current["start"]); start != nil {
			result["start"] = start
		}
	}
	nodes := object{}
	incoming, active := asObject(file["nodes"]), asObject(current["nodes"])
	for key, step := range model.Places {
		if step.usesPeople() {
			if users := selectUsers(incoming[key], active[key]); users != nil {
				nodes[key] = users
			}
		}
	}
	if len(nodes) > 0 {
		result["nodes"] = nodes
	}
	return result
}
func (step *node) usesPeople() bool {
	return (step.Type == "approve" || step.Type == "handle") && usesEnv(step.Assignee) || step.Type == "cc" && usesEnv(step.To)
}

func usesEnv(value any) bool {
	if item, ok := value.(object); ok {
		return asString(item["type"]) == "env"
	}
	for _, item := range asList(value) {
		if usesEnv(item) {
			return true
		}
	}
	return false
}

func missingPeople(model workflow, env object) bool {
	if model.Start["allUsers"] != true && usesEnv(model.Start["initiators"]) && len(stringsOf(asObject(env["start"])["users"])) == 0 {
		return true
	}
	for _, step := range model.Places {
		if step.usesPeople() && len(stringsOf(asObject(asObject(env["nodes"])[step.Key])["users"])) == 0 {
			return true
		}
	}
	return false
}

func (s *service) live(ctx context.Context, db migration.Conn, key string, v viewer) (version, workflow, error) {
	flow, err := findFlow(ctx, db, key)
	if err != nil {
		return version{}, workflow{}, err
	}
	if !flow.Enabled || !flow.Current.Valid {
		return version{}, workflow{}, state("APPROVAL_DISABLED", "This approval is not accepting submissions.")
	}
	def, err := findVersion(ctx, db, "id=?", flow.Current.Int64)
	if err != nil {
		return def, workflow{}, err
	}
	model, err := def.model()
	if err != nil {
		return def, model, err
	}
	canStart, err := s.startable(ctx, db, v, model, def)
	if err == nil && !canStart {
		err = approvalError(apierror.PermissionDenied, "NOT_INITIATOR", "You may not start this approval.")
	}
	return def, model, err
}

func (v viewer) flowAccess(ctx context.Context, action string) error {
	return v.permissions.Require(ctx, authorization.ActionAccess(flowsResource, action))
}

func (m workflow) fieldViews(permissions map[string]string, locale string) []object {
	out := []object{}
	for _, field := range m.Fields {
		name := asString(field["name"])
		access := permissions[name]
		if access == "" {
			continue
		}
		title := asString(field["title"])
		if title == "" {
			title = name
		}
		kind := asString(field["type"])
		if kind == "" {
			kind = "string"
		}
		data := object{"name": name, "title": m.text(title, locale), "interface": kind, "permission": access}
		for _, key := range []string{"widget", "columns", "relation", "decimals", "currency", "help", "grouping", "unit", "placeholder", "trueLabel", "falseLabel"} {
			if field[key] != nil {
				data[key] = field[key]
			}
		}
		if value, ok := field["defaultValue"]; ok {
			data["defaultValue"] = value
		} else if value, ok := field["default"]; ok {
			data["defaultValue"] = value
		}
		if widget := asObject(field["ui"])["widget"]; widget != nil {
			data["widget"] = widget
		}
		if target := asString(asObject(field["source"])["target"]); target != "" && target != "files" {
			data["relation"] = relationFieldInfo(field, asObject(field["source"]))
		} else if target := asString(field["target"]); target != "" && target != "files" {
			data["relation"] = relationFieldInfo(field, field)
		}
		if field["options"] != nil {
			data["options"] = field["options"]
		}
		out = append(out, data)
	}
	return out
}

func (m workflow) access(read []string, write string) map[string]string {
	out := make(map[string]string)
	permissionFields := asObject(m.Permissions["fields"])
	for _, field := range m.Fields {
		name := asString(field["name"])
		matrix := asObject(permissionFields[name])
		for _, col := range read {
			if level := asString(matrix[col]); level != "" && level != "hide" {
				out[name] = "read"
				break
			}
		}
		if level := asString(matrix[write]); write != "" && level != "" && level != "hide" {
			if asBool(field["readOnly"]) {
				level = "read"
			}
			out[name] = level
		}
	}
	return out
}

func fieldError(reason, key, message string) error {
	return apierror.New(apierror.Options{
		Status: apierror.InvalidArgument, Reason: reason, Domain: "approvalFlows", Message: message,
		FieldViolations: []apierror.FieldViolation{{Field: "values." + key, Description: message, Reason: reason}},
	})
}

func relationFieldInfo(field, source object) object {
	kind, targetKey := "business", asString(source["targetKey"])
	if source["target"] == "users" {
		kind, targetKey = "person", "id"
	}
	if targetKey == "" {
		targetKey = "id"
	}
	fieldType := asString(field["type"])
	result := object{"kind": kind, "targetKey": targetKey, "multiple": fieldType == "array" || fieldType == "hasMany" || fieldType == "belongsToMany"}
	if label := asString(asObject(source["ui"])["labelField"]); label != "" {
		result["labelField"] = label
	}
	return result
}
