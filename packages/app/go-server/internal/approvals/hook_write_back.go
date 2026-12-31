package approvals

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/repoinput"
)

func (b *repositoryHookBridge) writeBack(ctx context.Context, field string, options object) (any, error) {
	if err := allowKeys(options, "to", "columns", "key", "parentKey", "parent", "existing"); err != nil {
		return nil, err
	}
	name := asString(options["to"])
	if alias, collection, hasAlias := strings.Cut(name, "."); hasAlias {
		if alias != "main" {
			return nil, fmt.Errorf("writeBack targets the main database only")
		}
		name = collection
	}
	target, err := b.target(ctx, name)
	if err != nil {
		return nil, err
	}
	sourceField := relationSource(b.model.field(field))
	selected := sourceField
	if source := asString(selected["target"]); source != "" && strings.TrimPrefix(source, "main.") != name {
		return nil, fmt.Errorf("the writeBack destination must match the selected record table")
	}
	var existing object
	if source := asString(options["existing"]); source != "" {
		selection := relationSource(b.model.field(source))
		if strings.TrimPrefix(asString(selection["target"]), "main.") != name || relationMany(selection) {
			return nil, fmt.Errorf("writeBack existing must name a snapshot of the target collection")
		}
		existing = asObject(b.document.Values[source])
		if existing == nil {
			return nil, fmt.Errorf("writeBack existing must name a selected record")
		}
		selected = selection
	}
	key := asString(options["key"])
	if selectedKey := asString(selected["targetKey"]); selectedKey != "" {
		key = selectedKey
	}
	if key == "" && len(target.PrimaryKey) == 1 {
		key = target.PrimaryKey[0]
	}
	if key == "" || target.Fields[key].Name == "" {
		return nil, fmt.Errorf("writeBack requires a target key")
	}
	if !slices.Equal(target.PrimaryKey, []string{key}) && !slices.ContainsFunc(target.Unique, func(items []string) bool { return slices.Equal(items, []string{key}) }) {
		return nil, fmt.Errorf("writeBack requires a unique target key")
	}
	var rows []any
	if field == "" {
		rows = []any{b.document.Values}
	} else {
		if b.model.field(field) == nil {
			return nil, fmt.Errorf("writeBack requires a declared document field")
		}
		value := b.document.Values[field]
		if value == nil {
			return []object{}, nil
		}
		if items, ok := value.([]any); ok {
			rows = items
		} else {
			rows = []any{value}
		}
	}
	if len(rows) > maxHookRows {
		return nil, fmt.Errorf("writeBack has more than %d rows", maxHookRows)
	}
	mapping := asObject(options["columns"])
	for from, to := range mapping {
		if !hookDataName.MatchString(from) {
			return nil, fmt.Errorf("invalid writeBack field binding")
		}
		if to != false && target.Fields[asString(to)].Name == "" && target.Relations[asString(to)].Name == "" {
			return nil, fmt.Errorf("a writeBack column is unavailable")
		}
	}
	results := []object{}
	access := []object{}
	writtenFiles := map[string]any{}
	parent := asString(options["parentKey"])
	parentValue := options["parent"]
	if businessRows(sourceField) && (parent == "" || parentValue == nil) {
		bindings := writeBackParentBindings(asObject(sourceField["filter"]))
		if parent == "" {
			for _, relation := range target.Relations {
				if relation.Type == "belongsTo" && bindings[relation.ForeignKey] != "" {
					if parent != "" && parent != relation.ForeignKey {
						return nil, fmt.Errorf("specify the parent foreign key for writeBack")
					}
					parent = relation.ForeignKey
				}
			}
		}
		if parentValue == nil && bindings[parent] != "" {
			parentValue = relationBindings(b.document.Values)[bindings[parent]]
		}
	}
	if (parent == "") != (parentValue == nil) || parent != "" && (target.Fields[parent].Name == "" || printable(parentValue) == "") {
		return nil, fmt.Errorf("writeBack needs a valid parent key and value")
	}
	for index, raw := range rows {
		row, ok := raw.(object)
		if !ok {
			return nil, fmt.Errorf("writeBack needs a document value containing records")
		}
		baseline := existing
		if baseline == nil && asString(selected["target"]) != "" && row[key] != nil {
			baseline = row
		}
		if baseline != nil && baseline[key] == nil || baseline == nil && asString(sourceField["target"]) != "" && !businessRows(sourceField) {
			return nil, fmt.Errorf("the writeBack snapshot has no matching key")
		}
		if asBool(row["__removed"]) {
			if baseline != nil && parent != "" {
				if previous, present := baseline[parent]; !present {
					return nil, fmt.Errorf("snapshot the parent key before removing a row")
				} else if printable(previous) != printable(parentValue) {
					continue
				}
				operation := "update"
				values := object{parent: nil}
				if sourceField["remove"] == "delete" {
					operation, values = "delete", nil
				}
				guard := object{key: baseline[key], parent: baseline[parent]}
				if values == nil {
					for _, raw := range asList(sourceField["fields"]) {
						column := asObject(raw)
						name := asString(column["from"])
						if mapped, ok := mapping[asString(column["name"])]; ok {
							name = asString(mapped)
						}
						if value, present := baseline[name]; present && target.Fields[name].Name != "" {
							guard[name] = value
						}
					}
				}
				if err := b.mutateWriteBack(ctx, target, key, guard, values); err != nil {
					return nil, err
				}
				access = append(access, object{"collection": name, "operation": operation})
			}
			continue
		}
		values, original := object{}, object{}
		path := "values"
		if field != "" {
			path += "." + field
			if _, list := b.document.Values[field].([]any); list {
				path += fmt.Sprintf(".%d", index)
			}
		}
		columns := b.model.Fields
		if field != "" {
			children := asList(sourceField["fields"])
			snapshot := asList(sourceField["snapshot"])
			columns = make([]object, 0, len(children)+len(snapshot))
			if baseline == nil && businessRows(sourceField) {
				for _, column := range snapshot {
					column := asObject(column)
					if columnName := asString(column["name"]); columnName != key && columnName != parent {
						columns = append(columns, column)
					}
				}
			}
			for _, child := range children {
				columns = append(columns, asObject(child))
			}
		}
		for _, source := range columns {
			sourceKey := asString(source["name"])
			value, supplied := row[sourceKey]
			if !supplied || asBool(source["readOnly"]) {
				continue
			}
			dest := sourceKey
			if from := asString(source["from"]); from != "" {
				dest = from
			} else if binding := asObject(source["source"]); strings.TrimPrefix(asString(binding["collection"]), "main.") == name {
				dest = asString(binding["column"])
			} else if baseline != nil {
				dest = ""
			}
			if explicit, exists := mapping[sourceKey]; exists {
				if explicit == false {
					continue
				}
				dest = asString(explicit)
			}
			member := dest
			binding := relationSource(source)
			related := strings.TrimPrefix(asString(binding["target"]), "main.")
			relation := target.Relations[dest]
			if relation.Type == "belongsTo" && relation.Target != nil {
				if relationMany(binding) || related != "files" && related != relation.Target.Name {
					return nil, fmt.Errorf("writeBack requires a matching to-one selection for %q", dest)
				}
				dest = relation.ForeignKey
				if related != "files" && value != nil {
					value = asObject(value)[relation.TargetKey]
					if value == nil {
						return nil, fmt.Errorf("snapshot the related record key before writing back %q", member)
					}
				}
			} else if related != "" || relation.Name != "" {
				if mapping[sourceKey] != nil || relation.Name != "" {
					return nil, fieldError("INVALID_ARGUMENT", sourceKey, "The write-back mapping needs a supported to-one relation.")
				}
				continue
			}
			targetField, exists := target.Fields[dest]
			if !exists || targetField.Managed || sourceKey == "" || dest == key && baseline != nil || dest == parent {
				continue
			}
			if _, repeat := values[dest]; repeat {
				return nil, fmt.Errorf("multiple fields map to one writeBack column")
			}
			if baseline != nil {
				previous, present := baseline[dest]
				if !present && member != dest {
					previous, present = baseline[member]
					if related != "files" && asObject(previous) != nil {
						previous, present = asObject(previous)[relation.TargetKey]
					}
				}
				if !present {
					return nil, fmt.Errorf("snapshot the mapped business column %q before editing it", dest)
				}
				if jsonText(previous) == jsonText(value) {
					continue
				}
				if related == "files" && asObject(previous) != nil {
					id, _, err := b.writeBackFile(ctx, relation, previous, nil)
					if err != nil {
						return nil, err
					}
					previous = id
				}
				original[dest] = previous
			}
			if related == "files" {
				id, created, err := b.writeBackFile(ctx, relation, value, writtenFiles)
				if err != nil {
					return nil, err
				}
				if created {
					access = append(access, object{"collection": relation.Target.Name, "operation": "create"})
				}
				value = id
			}
			values[dest] = value
			if path == "values" {
				path = "values." + sourceKey
			}
		}
		if parent != "" {
			if baseline != nil {
				previous, present := baseline[parent]
				if !present {
					return nil, fmt.Errorf("snapshot the parent key before editing it")
				}
				original[parent] = previous
			}
			values[parent] = parentValue
		}
		if baseline != nil {
			if len(values) == 0 {
				continue
			}
			original[key] = baseline[key]
			if err := b.mutateWriteBack(ctx, target, key, original, values); err != nil {
				return nil, err
			}
			access = append(access, object{"collection": name, "operation": "update"})
			continue
		}
		created, err := b.createWriteBack(ctx, target, key, values)
		if err != nil {
			return nil, err
		}
		results = append(results, object{"path": path, "collection": name, "key": created})
		access = append(access, object{"collection": name, "operation": "create"})
	}
	if b.input.run.ID != 0 {
		if err := addEvent(ctx, b.db, b.input.run.ID, "", nil, b.actor.id, b.input.system, "hook_write", object{"operation": "writeBack", "dataAccess": access}); err != nil {
			return nil, err
		}
	}
	if len(results) == 0 {
		return results, nil
	}
	var current sql.NullString
	if err := b.db.QueryRowContext(ctx, `SELECT CAST(write_back_results AS text) FROM approval_flow_documents WHERE id=?`, b.document.ID).Scan(&current); err != nil {
		return nil, err
	}
	var history []object
	if current.Valid {
		if err := decodeStoredJSON(current.String, &history); err != nil {
			return nil, err
		}
	}
	history = append(history, results...)
	if _, err := b.db.ExecContext(ctx, `UPDATE approval_flow_documents SET write_back_results=?,updated_at=? WHERE id=?`, jsonText(history), now(), b.document.ID); err != nil {
		return nil, err
	}
	return results, nil
}

func (b *repositoryHookBridge) createWriteBack(ctx context.Context, target *collection.Collection, key string, values object) (any, error) {
	policy, fields, err := b.authorized(ctx, target, "create")
	if err != nil {
		return nil, err
	}
	values, err = hookMutationValues(values, fields, target, false)
	if err != nil {
		return nil, err
	}
	scope, err := hookScope(target, policy)
	if err != nil {
		return nil, err
	}
	result, err := b.execute(ctx, target, repoinput.CreateOne, object{"values": values, "select": hookSelect([]string{key}, target.Name)}, scope)
	if err != nil {
		return nil, err
	}
	id := asObject(result)[key]
	if id == nil {
		return nil, fmt.Errorf("writeBack did not return its record key")
	}
	return id, nil
}

func (b *repositoryHookBridge) writeBackFile(ctx context.Context, relation collection.Relation, value any, written map[string]any) (any, bool, error) {
	if value == nil {
		return nil, false, nil
	}
	fileID := asString(asObject(value)["fileId"])
	if _, err := uuid.Parse(fileID); err != nil {
		return nil, false, fmt.Errorf("the writeBack attachment is unavailable")
	}
	resource := relation.Target.Name + ":" + fileID
	if id, ok := written[resource]; ok {
		return id, false, nil
	}
	var disk, key, filename, ext, mimeType string
	var size int64
	var sourceCollection, sourceID sql.NullString
	err := b.db.QueryRowContext(ctx, `SELECT disk,key,filename,ext,mime_type,size,source_collection,source_id FROM approval_flow_attachments WHERE id=? AND document_id=?`, fileID, b.document.ID).Scan(&disk, &key, &filename, &ext, &mimeType, &size, &sourceCollection, &sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("the writeBack attachment is unavailable")
	}
	if err != nil {
		return nil, false, err
	}
	if sourceCollection.String == relation.Target.Name && sourceID.String != "" {
		return sourceID.String, false, nil
	}
	if written == nil {
		return nil, false, fmt.Errorf("the writeBack attachment snapshot does not identify an original file in this table")
	}
	at := timestamp(now())
	values := object{"id": uuid.NewString(), "disk": disk, "key": key, "filename": filename, "ext": ext, "mimeType": mimeType, "size": size, "createdAt": at, "updatedAt": at}
	id, err := b.createWriteBack(ctx, relation.Target, relation.TargetKey, values)
	if err != nil {
		return nil, false, err
	}
	written[resource] = id
	return id, true, nil
}

func writeBackParentBindings(filter object) map[string]string {
	bindings := map[string]string{}
	var visit func(object)
	visit = func(node object) {
		for column, raw := range node {
			if column == "$and" {
				for _, child := range asList(raw) {
					visit(asObject(child))
				}
				continue
			}
			value := asString(asObject(raw)["$eq"])
			if match := templateToken.FindStringSubmatch(value); len(match) > 0 && match[0] == value {
				if prior, exists := bindings[column]; !exists || prior == match[1] {
					bindings[column] = match[1]
				} else {
					bindings[column] = ""
				}
			}
		}
	}
	visit(filter)
	return bindings
}

func (b *repositoryHookBridge) mutateWriteBack(ctx context.Context, target *collection.Collection, key string, original, values object) error {
	operation, action := "update", repoinput.UpdateOne
	if values == nil {
		operation, action = "delete", repoinput.DeleteOne
	}
	policy, fields, err := b.authorized(ctx, target, operation)
	if err != nil {
		return err
	}
	if values != nil {
		values, err = hookMutationValues(values, fields, target, true)
		if err != nil {
			return err
		}
	}
	scope, err := hookScope(target, policy)
	if err != nil {
		return err
	}
	items := make([]any, 0, len(original))
	for _, name := range slices.Sorted(maps.Keys(original)) {
		value := original[name]
		condition := object{"kind": "condition", "path": []string{name}, "operator": "$eq", "value": value}
		switch target.Fields[name].Type {
		case "json":
			condition["operator"] = "$jsonEq"
			if value == nil {
				condition["operator"] = "$jsonAnyNull"
				delete(condition, "value")
			}
		case "boolean":
			if value == nil {
				condition["operator"] = "$empty"
			} else if asBool(value) {
				condition["operator"] = "$isTruly"
			} else {
				condition["operator"] = "$isFalsy"
			}
			delete(condition, "value")
		}
		items = append(items, condition)
	}
	filter := object{"kind": "filter", "version": 1, "root": object{"kind": "group", "logic": "and", "items": items}}
	options := object{"filter": filter}
	if values != nil {
		options["values"] = values
	}
	if database.IsPostgres(b.service.host.DB) || approvalOracle(b.db) {
		// Acquire the row lock before the repository evaluates frozen values.
		var locked int
		query := `SELECT 1 FROM ` + relationIdentifier(target.Table) + ` WHERE CAST(` + relationIdentifier(target.Fields[key].Column) + ` AS text)=? FOR UPDATE`
		if err := b.db.QueryRowContext(ctx, query, printable(original[key])).Scan(&locked); err != nil {
			return writeBackConflict(err)
		}
	}
	if target.OptimisticLock != "" {
		current, err := b.execute(ctx, target, repoinput.FindOne, object{"filter": filter, "select": hookSelect([]string{target.OptimisticLock}, target.Name)}, scope)
		if err != nil {
			return writeBackConflict(err)
		}
		if current == nil {
			return writeBackConflict(sql.ErrNoRows)
		}
		options["ifVersion"] = asObject(current)[target.OptimisticLock]
	}
	_, err = b.execute(ctx, target, action, options, scope)
	return writeBackConflict(err)
}

func writeBackConflict(err error) error {
	var problem *repoinput.RepositoryError
	if errors.Is(err, sql.ErrNoRows) || errors.As(err, &problem) && (problem.Code == "RECORD_NOT_FOUND" || problem.Code == "VERSION_CONFLICT") {
		return conflict("DOCUMENT_CHANGED", "The mapped business value changed. Review the document before retrying.")
	}
	return err
}
