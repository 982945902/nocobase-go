package approvals

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/migration"
)

func relationSource(field object) object {
	if source := asObject(field["source"]); asString(source["target"]) != "" {
		return source
	}
	return field
}

func (m workflow) relationKeys() object {
	keys := object{}
	for _, field := range m.Fields {
		source := relationSource(field)
		target := asString(source["target"])
		if target == "" || target == "files" {
			continue
		}
		key := asString(source["targetKey"])
		if key == "" || target == "users" {
			key = "id"
		}
		keys[asString(field["name"])] = key
	}
	return keys
}
func (m workflow) relationField(path string) object {
	parts := strings.Split(path, ".")
	field := m.field(parts[0])
	for _, part := range parts[1:] {
		var child object
		for _, entry := range asList(relationSource(field)["fields"]) {
			if item := asObject(entry); item["name"] == part {
				child = item
				break
			}
		}
		if child == nil {
			return nil
		}
		field = child
	}
	return field
}

func (s *service) relationOptions(w http.ResponseWriter, r *http.Request, v viewer, key string) error {
	ctx, db, q := r.Context(), s.db(), r.URL.Query()
	fieldPath := q.Get("field")
	fieldName, _, _ := strings.Cut(fieldPath, ".")
	column := "start"
	var model workflow
	if documentID := q.Get("documentId"); documentID != "" {
		if !validID(documentID) {
			return invalid("INVALID_ARGUMENT", "Invalid document identifier.")
		}
		doc, err := findDocument(ctx, db, documentID)
		if err != nil {
			return err
		}
		if doc.Key != key {
			return notParticipant()
		}
		if doc.Applicant != v.id || doc.Status != "draft" && doc.Status != "returned" {
			column = ""
			if doc.Run.Valid && doc.Status == "running" {
				pending, err := tasks(ctx, db, `WHERE run_id=? AND assignee_id=? AND status='pending' ORDER BY id`, doc.Run.Int64, v.id)
				if err != nil {
					return err
				}
				if len(pending) != 0 {
					column = pending[0].Node
				}
			}
			if column == "" {
				return notParticipant()
			}
		} else if doc.Status == "returned" {
			column = "resubmit"
		}
		def, err := documentVersion(ctx, db, doc)
		if err != nil {
			return err
		}
		model, err = def.model()
		if err != nil {
			return err
		}
	} else {
		var err error
		_, model, err = s.live(ctx, db, key, v)
		if err != nil {
			return err
		}
	}
	access := model.access(nil, column)[fieldName]
	if access != "edit" && access != "req" {
		return denied()
	}
	field := model.relationField(fieldPath)
	if field == nil {
		return fieldError("INVALID_ARGUMENT", fieldPath, "This field is not a relation.")
	}
	bindings := object{}
	if input := q.Get("bindings"); input != "" {
		if len(input) > 8192 || json.Unmarshal([]byte(input), &bindings) != nil {
			return invalid("INVALID_ARGUMENT", "Invalid relation bindings.")
		}
	}
	all := q.Get("all") == "true"
	source := relationSource(field)
	if all && (!relationMany(source) || len(asObject(source["filter"])) == 0) {
		return fieldError("INVALID_ARGUMENT", fieldPath, "Select all requires a filtered to-many relation.")
	}
	data, err := s.relatedRows(ctx, db, v, source, q.Get("targetKey"), strings.TrimSpace(q.Get("q")), bindings, all)
	if err != nil {
		return err
	}
	return respondList(w, data, object{})
}

func (s *service) snapshotValues(ctx context.Context, db migration.Conn, v viewer, model workflow, values, patch, previous object) error {
	for _, field := range model.Fields {
		name := asString(field["name"])
		value, written := patch[name]
		if !written || value == nil {
			continue
		}
		source := relationSource(field)
		target := asString(source["target"])
		if target == "" || target == "files" {
			continue
		}
		key := asString(source["targetKey"])
		if key == "" || target == "users" {
			key = "id"
		}
		many := relationMany(source)
		items, prior := []any{value}, []any{previous[name]}
		if many {
			items, prior = asList(value), asList(previous[name])
		}
		out := make([]any, 0, len(items))
		for _, item := range items {
			selection, ok := item.(object)
			if !ok {
				return fieldError("INVALID_ARGUMENT", name, "Expected a record selection.")
			}
			selected := printable(selection[key])
			if selected == "" && !businessRows(source) {
				return fieldError("INVALID_ARGUMENT", name, "A related record key is required.")
			}
			if selected == "" && asBool(selection["__removed"]) {
				continue
			}
			var record object
			for _, old := range prior {
				if item := asObject(old); selected != "" && printable(item[key]) == selected {
					record = make(object, len(item))
					for key, value := range item {
						record[key] = value
					}
					break
				}
			}
			if selected == "" {
				record = object{}
				if rowID := asString(selection["__rowId"]); rowID != "" {
					record["__rowId"] = rowID
				}
				for _, raw := range asList(source["snapshot"]) {
					column := asObject(raw)
					columnName := asString(column["name"])
					if supplied, ok := selection[columnName]; ok && columnName != key {
						if err := checkField(column, name+"."+columnName, supplied); err != nil {
							return err
						}
						record[columnName] = supplied
					}
				}
			} else if record == nil {
				selected, err := s.relatedRows(ctx, db, v, source, selected, "", relationBindings(values), false)
				if err != nil {
					return err
				}
				if len(selected) != 1 {
					return fieldError("INVALID_ARGUMENT", name, "The related record is unavailable or you cannot read it.")
				}
				record = selected[0]
			}
			delete(record, "__removed")
			if businessRows(source) && asBool(selection["__removed"]) {
				record["__removed"] = true
			}
			for _, raw := range asList(source["fields"]) {
				field := asObject(raw)
				fieldName := asString(field["name"])
				if fieldName == "" || fieldName == key || asBool(field["readOnly"]) {
					continue
				}
				if supplied, ok := selection[fieldName]; ok {
					if err := checkField(field, name+"."+fieldName, supplied); err != nil {
						return err
					}
					record[fieldName] = supplied
				}
			}
			out = append(out, record)
		}
		if many {
			values[name] = out
		} else if len(out) != 0 {
			values[name] = out[0]
		}
	}
	return nil
}

func relationBindings(values object) object {
	result := object{}
	var collect func(string, object)
	collect = func(prefix string, values object) {
		for key, value := range values {
			path := prefix + key
			if nested, ok := value.(object); ok {
				collect(path+".", nested)
			} else {
				result[path] = value
			}
		}
	}
	collect("values.", values)
	return result
}

func relationIdentifier(column string) string {
	return `"` + strings.ReplaceAll(column, `"`, `""`) + `"`
}

func (s *service) relatedRows(ctx context.Context, db migration.Conn, v viewer, source object, selected, term string, bindings object, all bool) ([]object, error) {
	target := asString(source["target"])
	fields := map[string]string{}
	columns := []string{}
	names := []string{}
	var table, key, primary, fixed string
	var authorizationScope authorization.RecordPolicy
	var fieldTypes map[string]string
	if target == "users" {
		table, key, primary = "user", "id", "id"
		fields = map[string]string{"id": "id", "name": "name", "nickname": "name", "username": "username", "level": "level"}
		names, columns = []string{"id", "nickname"}, []string{`"id"`, `"name"`}
		fixed = ` AND kind='person' AND disabled_at IS NULL AND deleted_at IS NULL`
		authorizationScope.All = true
	} else {
		if target == "" || target == "files" {
			return nil, invalid("INVALID_ARGUMENT", "This field is not a selectable relation.")
		}
		if named, collection, ok := strings.Cut(target, "."); ok {
			if named != "main" {
				return nil, invalid("INVALID_ARGUMENT", "The target connection is unavailable.")
			}
			target = collection
		}
		catalog := v.catalog
		if catalog == nil {
			if openingTransaction := approvalTx(db); openingTransaction != nil {
				return nil, conflict("DOCUMENT_CHANGED", "Related data changed. Refresh the approval before retrying.")
			}
			var err error
			catalog, err = s.approvalCatalog(ctx)
			if err != nil {
				return nil, err
			}
		}
		collection, found := catalog.Lookup(target)
		if !found || len(collection.PrimaryKey) != 1 {
			return nil, invalid("INVALID_ARGUMENT", "The target collection is unavailable.")
		}
		table, primary = collection.Table, collection.PrimaryKey[0]
		fieldTypes = make(map[string]string, len(collection.Fields))
		for name, field := range collection.Fields {
			fields[name] = field.Column
			fieldTypes[name] = field.Type
		}
		key = asString(source["targetKey"])
		if key == "" {
			key = primary
		}
		if fields[key] == "" {
			return nil, invalid("INVALID_ARGUMENT", "The target field is unavailable.")
		}
		if v.permissions.IsUnrestricted() {
			authorizationScope.All = true
		} else {
			check := authorization.ActionAccess(target, "read")
			var ok bool
			authorizationScope, ok = v.scopes[check]
			if !ok {
				if openingTransaction := approvalTx(db); openingTransaction != nil {
					return nil, denied()
				}
				var err error
				authorizationScope, err = v.permissions.Policy(ctx, check)
				if err != nil {
					return nil, err
				}
			}
			if len(asList(source["snapshot"])) != 0 || len(asObject(source["filter"])) != 0 {
				return nil, denied()
			}
		}
		names, columns = []string{key}, []string{relationIdentifier(fields[key])}
		for _, raw := range asList(source["snapshot"]) {
			name := asString(asObject(raw)["name"])
			if slices.Contains(names, name) {
				continue
			}
			if fields[name] == "" {
				return nil, invalid("INVALID_ARGUMENT", "A required snapshot field is unavailable.")
			}
			names = append(names, name)
			columns = append(columns, relationIdentifier(fields[name]))
		}
	}
	query := `SELECT CAST(` + relationIdentifier(fields[primary]) + ` AS text),` + strings.Join(columns, ",") + ` FROM ` + relationIdentifier(table) + ` WHERE 1=1` + fixed
	args := []any{}
	if selected != "" {
		query += ` AND CAST(` + relationIdentifier(fields[key]) + ` AS text)=?`
		args = append(args, selected)
	}
	if term != "" {
		needle := "%" + strings.ToLower(term) + "%"
		if target == "users" {
			query += ` AND (lower(name) LIKE ? OR lower(COALESCE(username,'')) LIKE ?)`
			args = append(args, needle, needle)
		} else {
			query += ` AND lower(CAST(` + relationIdentifier(fields[key]) + ` AS text)) LIKE ?`
			args = append(args, needle)
		}
	}
	if filter := asObject(source["filter"]); len(filter) > 0 {
		condition, complete, err := relationFilterSQL(filter, fields, bindings, &args)
		if err != nil {
			return nil, err
		}
		if !complete {
			return []object{}, nil
		}
		query += ` AND (` + condition + `)`
	}
	query += ` ORDER BY ` + relationIdentifier(table) + `.` + relationIdentifier(fields[key])
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := []object{}
	items := make([]any, len(names))
	dest := make([]any, len(names)+1)
	var rowID string
	dest[0] = &rowID
	for i := range items {
		dest[i+1] = &items[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if !authorizationScope.Allows(rowID) {
			continue
		}
		record := object{}
		for i, name := range names {
			value := items[i]
			if bytes, ok := value.([]byte); ok {
				value = string(bytes)
			}
			switch fieldTypes[name] {
			case "bigInt":
				if value != nil {
					value = printable(value)
				}
			case "boolean":
				if integer, ok := value.(int64); ok {
					value = integer != 0
				}
			case "json":
				if encoded, ok := value.(string); ok {
					if err := decodeStoredJSON(encoded, &value); err != nil {
						return nil, err
					}
				}
			}
			record[name] = value
		}
		data = append(data, record)
		if !all && len(data) == 50 {
			break
		}
	}
	return data, rows.Err()
}

func relationFilterSQL(filter object, fields map[string]string, bindings object, args *[]any) (string, bool, error) {
	parts := []string{}
	for label, value := range filter {
		if label == "$and" || label == "$or" {
			items := []string{}
			for _, group := range asList(value) {
				item, complete, err := relationFilterSQL(asObject(group), fields, bindings, args)
				if err != nil || !complete {
					return "", complete, err
				}
				items = append(items, "("+item+")")
			}
			if len(items) == 0 {
				return "", false, invalid("INVALID_ARGUMENT", "An approval relation filter group is empty.")
			}
			operation := " AND "
			if label == "$or" {
				operation = " OR "
			}
			parts = append(parts, "("+strings.Join(items, operation)+")")
			continue
		}
		name := fields[label]
		if name == "" {
			return "", false, invalid("INVALID_ARGUMENT", "The approval relation filter names an unavailable column.")
		}
		field := relationIdentifier(name)
		for op, operand := range asObject(value) {
			if text, ok := operand.(string); ok && templateToken.MatchString(text) {
				match := templateToken.FindStringSubmatch(text)
				if match[0] == text {
					operand = bindings[match[1]]
					if operand == nil {
						return "", false, nil
					}
				}
			}
			symbol := map[string]string{"$eq": "=", "$ne": "<>", "$gt": ">", "$gte": ">=", "$lt": "<", "$lte": "<="}[op]
			if op == "$empty" || op == "$notEmpty" || operand == nil && (op == "$eq" || op == "$ne") {
				empty := op == "$empty" || op == "$eq"
				comparison := " IS NULL"
				if !empty {
					comparison = " IS NOT NULL"
				}
				parts = append(parts, field+comparison)
				continue
			}
			if symbol == "" {
				return "", false, invalid("INVALID_ARGUMENT", "The approval relation filter operation is unavailable: "+op)
			}
			if n, ok := operand.(json.Number); ok {
				if intValue, err := n.Int64(); err == nil {
					operand = intValue
				} else {
					operand, _ = n.Float64()
				}
			}
			switch operand.(type) {
			case bool, int64, float64, string:
			default:
				return "", false, invalid("INVALID_ARGUMENT", fmt.Sprintf("An approval relation predicate for %q needs a scalar value.", label))
			}
			parts = append(parts, field+symbol+"?")
			*args = append(*args, operand)
		}
	}
	if len(parts) == 0 {
		return "", false, invalid("INVALID_ARGUMENT", "An approval relation filter is empty.")
	}
	return strings.Join(parts, " AND "), true, nil
}

func (s *service) applyForm(ctx context.Context, db migration.Conn, v viewer, model workflow, values, patch object, column string, required bool) error {
	var previous object
	for name := range patch {
		target := asString(relationSource(model.field(name))["target"])
		if target != "" && target != "files" {
			previous = maps.Clone(values)
			break
		}
	}
	if err := model.apply(values, patch, column, required); err != nil {
		return err
	}
	if previous != nil {
		return s.snapshotValues(ctx, db, v, model, values, patch, previous)
	}
	return nil
}
