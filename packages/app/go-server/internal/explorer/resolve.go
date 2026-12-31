package explorer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

const invalidReference = "COLLECTION_PHYSICAL_REFERENCE_INVALID"

func resolveCollection(index *namingIndex, entry *identity, schema *physicalSchema) (object, []object, error) {
	var issues resolutionIssues
	warnings := resolutionWarnings(schema)
	if schema.Inspection.Aspects["columns"] != "complete" {
		issues.add("COLLECTION_SCHEMA_INCOMPLETE")
	}
	if entry.naming.table(entry.name) != schema.Table || entry.raw == nil && entry.naming.logical(strings.TrimPrefix(schema.Table, entry.naming.Prefix)) == "" {
		issues.add(nameConflict)
	}

	fields := make([]object, 0, len(schema.Columns))
	byName := make(map[string]object, len(schema.Columns))
	byColumn := make(map[string]string, len(schema.Columns))
	for _, column := range schema.Columns {
		name := entry.naming.logical(column.Name)
		if name == "" {
			issues.add(nameConflict)
			continue
		}
		if byName[name] != nil {
			issues.add("COLLECTION_FIELD_CONFLICT")
			continue
		}
		field := logicalField(name, column)
		if meta, ok := entry.doc.Fields[name]; ok {
			applyFieldMetadata(field, column, meta, &issues)
		}
		if field["type"] == "json" {
			if text, ok := field["defaultValue"].(string); ok {
				var value json.RawMessage
				if json.Unmarshal([]byte(text), &value) == nil {
					field["defaultValue"] = value
				} else {
					delete(field, "defaultValue")
					warnings = append(warnings, object{"code": "COLLECTION_JSON_DEFAULT_INVALID", "aspect": "columns", "path": []string{"fields", name, "defaultValue"}, "message": fmt.Sprintf("Default of json Field %q is not valid JSON; see db.defaultExpression for the physical text.", name)})
				}
			}
		}
		fields = append(fields, field)
		byName[name], byColumn[column.Name] = field, name
	}
	for name := range entry.doc.Fields {
		if byName[name] == nil {
			issues.add(schemaDrift)
		}
	}

	constraints := resolveConstraints(index, schema, byColumn, &issues)
	indexes := make([]object, 0, len(schema.Indexes))
	for _, index := range schema.Indexes {
		if index.BacksConstraint != nil || index.Metadata != nil && index.Metadata.Valid != nil && !*index.Metadata.Valid {
			continue
		}
		item := logicalIndex(index, byColumn, &issues)
		indexes = append(indexes, item)
		fields, _ := item["fields"].([]string)
		if !index.Unique || index.Partial || len(fields) == 0 || len(fields) != len(index.Keys) || slices.ContainsFunc(constraints, func(c object) bool {
			other, _ := c["fields"].([]string)
			return c["type"] == "unique" && sameColumns(fields, other)
		}) {
			continue
		}
		constraint := object{"type": "unique", "fields": fields, "name": index.Name, "mode": "index"}
		if !columnEquality(index) {
			constraint["db"] = object{"columnEquality": false}
		}
		constraints = append(constraints, constraint)
	}
	for _, constraint := range constraints {
		if constraint["type"] != "unique" && constraint["type"] != "primary" {
			continue
		}
		for _, name := range constraint["fields"].([]string) {
			if byName[name]["type"] == "enum" {
				issues.add(schemaDrift)
			}
		}
	}

	relations, err := resolveRelations(entry.doc.Relations, byName, &issues)
	if err != nil {
		return nil, nil, err
	}
	db := object{"schema": schema.Schema}
	if schema.Strict != nil {
		db["strict"] = *schema.Strict
	}
	if schema.Comment != "" {
		db["comment"] = schema.Comment
	}
	if schema.HasInheritedChildren != nil && *schema.HasInheritedChildren {
		db["hasInheritedChildren"] = true
	}
	kind := collectionKind(schema.Kind)
	if kind != schema.Kind {
		db["physicalKind"] = schema.Kind
	}
	result := object{"kind": kind, "name": entry.name, "naming": entry.naming, "db": db, "fields": append(fields, relations...), "constraints": constraints, "indexes": indexes}
	copyText(result, "title", entry.doc.Title)
	copyText(result, "description", entry.doc.Description)
	if kind == "view" || kind == "materializedView" {
		if schema.ViewDefinition == "" {
			issues.add("COLLECTION_SCHEMA_INCOMPLETE")
		} else {
			result["view"] = object{"asRaw": object{"sql": schema.ViewDefinition}}
		}
	}
	if lock := entry.doc.OptimisticLock; lock.Field != "" || lock.Strategy != "" {
		field := byName[lock.Field]
		if kind != "table" || field == nil || (field["type"] != "integer" && field["type"] != "bigInt") || field["nullable"] != false || lock.Strategy != "increment" {
			issues.add("COLLECTION_OPTIMISTIC_LOCK_INVALID")
		}
		result["optimisticLock"] = object{"field": lock.Field, "strategy": lock.Strategy}
	}
	if len(issues) > 0 {
		return nil, nil, issues
	}
	return result, warnings, nil
}

func logicalField(name string, column physicalColumn) object {
	db := object{"physicalDataType": column.Type, "nativeType": column.Native}
	field := object{"name": name, "type": column.Type, "nullable": column.Nullable, "autoIncrement": column.AutoIncrement, "db": db}
	if column.Metadata != nil {
		nativeField(db, field, column.Metadata)
	} else {
		db["affinity"] = column.Affinity
	}
	if column.Default != nil {
		db["defaultExpression"] = column.Default["expression"]
		if value, ok := column.Default["value"]; ok {
			field["defaultValue"] = value
		}
	}
	if column.Generated != nil {
		db["generated"] = column.Generated
	}
	if column.Length != nil {
		field["length"] = *column.Length
	}
	if column.Precision != nil {
		field["precision"] = *column.Precision
	}
	if column.Scale != nil {
		field["scale"] = *column.Scale
	}
	if column.FractionalSeconds != nil {
		field["fractionalSecondsPrecision"] = *column.FractionalSeconds
	}
	return field
}

var (
	datetimeDeclaration    = regexp.MustCompile(`(?i)^datetime(?:\(\d+\))?$`)
	numberDeclaration      = regexp.MustCompile(`(?i)^number(?:\(|$)`)
	unsupportedEnumStorage = regexp.MustCompile(`(?i)^(?:n?clob|long|n?varchar2?\(\d+ byte\))`)
)

func applyFieldMetadata(field object, column physicalColumn, meta fieldMetadata, issues *resolutionIssues) {
	copyText(field, "title", meta.Title)
	copyText(field, "description", meta.Description)
	if meta.Type == "" {
		return
	}
	physical, logical := column.Type, meta.Type
	if logical == "enum" {
		if (physical != "string" && physical != "text") || unsupportedEnumStorage.MatchString(column.Native) || !validEnum(meta.Values, column.Length) {
			issues.add(schemaDrift)
			return
		}
		if value, ok := field["defaultValue"].(string); ok && !slices.Contains(meta.Values, value) {
			issues.add(schemaDrift)
		}
		field["type"], field["values"] = logical, meta.Values
		return
	}
	integralDecimal := physical == "decimal" && column.Scale != nil && *column.Scale == 0
	compatible := logical == physical || logical == "native" || strings.EqualFold(logical, column.Native) ||
		(logical == "bigInt" && physical == "integer" && column.AutoIncrement && column.Affinity == "integer") ||
		(logical == "string" && physical == "char") ||
		((logical == "integer" || logical == "bigInt") && integralDecimal && numberDeclaration.MatchString(column.Native)) ||
		((logical == "decimal" || logical == "double") && physical == "float") || (logical == "float" && physical == "double") ||
		(logical == "uuid" && (physical == "string" || physical == "char" || physical == "blob")) ||
		(slices.Contains([]string{"date", "time", "datetime", "datetimeTz"}, logical) && physical == "text") ||
		(logical == "datetimeTz" && physical == "datetime" && datetimeDeclaration.MatchString(column.Native)) ||
		(logical == "time" && physical == "string" && column.Length != nil && *column.Length >= 8) ||
		(logical == "date" && physical == "datetime" && strings.EqualFold(column.Native, "date")) ||
		(logical == "boolean" && (physical == "integer" || integralDecimal)) ||
		(logical == "json" && (physical == "text" || physical == "string"))
	if !compatible {
		issues.add(schemaDrift)
		return
	}
	field["type"] = logical
}

func validEnum(values []string, length *int) bool {
	if len(values) == 0 || len(values) > 256 {
		return false
	}
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		units := 0
		for _, char := range value {
			units += utf16.RuneLen(char)
		}
		if units == 0 || units > 255 || length != nil && units > *length || strings.ContainsRune(value, 0) || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

func resolveConstraints(index *namingIndex, schema *physicalSchema, names map[string]string, issues *resolutionIssues) []object {
	constraints := make([]object, 0)
	addKey := func(kind, backing string, key physicalKey) {
		fields := resolveLocalColumns(key.Columns, names, issues)
		if fields == nil {
			return
		}
		constraint := object{"type": kind, "fields": fields}
		namedConstraint(constraint, key.Name, key.Deferrable, key.InitiallyDeferred)
		for _, index := range schema.Indexes {
			if index.BacksConstraint["kind"] != backing || (key.Name != "" && index.BacksConstraint["name"] != key.Name) || columnEquality(index) || len(index.Keys) != len(key.Columns) {
				continue
			}
			if !slices.ContainsFunc(key.Columns, func(column string) bool {
				return !slices.ContainsFunc(index.Keys, func(k indexKey) bool { return k.Column == column })
			}) {
				constraint["db"] = object{"columnEquality": false}
				break
			}
		}
		constraints = append(constraints, constraint)
	}
	if schema.PrimaryKey != nil {
		addKey("primary", "primaryKey", *schema.PrimaryKey)
	}
	for _, key := range schema.Unique {
		addKey("unique", "unique", key)
	}
	for _, key := range schema.ForeignKeys {
		fields := resolveLocalColumns(key.Columns, names, issues)
		if (index.dialect == "mysql" || index.dialect == "mariadb") && key.ReferencedCollection.Schema != schema.Schema {
			issues.add(invalidReference)
			continue
		}
		target, err := index.fromTable(key.ReferencedCollection.Table)
		if err != nil {
			issues.add(nameConflict)
			continue
		}
		if target == nil || fields == nil || len(fields) != len(key.ReferencedColumns) {
			issues.add(invalidReference)
			continue
		}
		referenced := make([]string, 0, len(key.ReferencedColumns))
		for _, column := range key.ReferencedColumns {
			if column == nil || target.naming.logical(*column) == "" {
				issues.add(invalidReference)
				continue
			}
			referenced = append(referenced, target.naming.logical(*column))
		}
		constraint := object{"type": "foreignKey", "fields": fields, "references": object{"collection": target.name, "fields": referenced}}
		namedConstraint(constraint, key.Name, key.Deferrable, key.InitiallyDeferred)
		if key.OnDelete != "" {
			constraint["onDelete"] = logicalAction(key.OnDelete)
		}
		if key.OnUpdate != "" {
			constraint["onUpdate"] = logicalAction(key.OnUpdate)
		}
		constraints = append(constraints, constraint)
	}
	for _, check := range schema.Checks {
		constraint := object{"type": "check", "expression": check.Expression}
		if check.Name != "" {
			constraint["name"] = check.Name
		}
		constraints = append(constraints, constraint)
	}
	return constraints
}

func resolveLocalColumns(columns []string, names map[string]string, issues *resolutionIssues) []string {
	fields := make([]string, 0, len(columns))
	for _, column := range columns {
		name := names[column]
		if name == "" {
			issues.add(invalidReference)
			return nil
		}
		fields = append(fields, name)
	}
	return fields
}

func sameColumns(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(name string) bool { return !slices.Contains(b, name) })
}

func columnEquality(index physicalIndex) bool {
	return !slices.ContainsFunc(index.Keys, func(key indexKey) bool { return key.ColumnEquality != nil && !*key.ColumnEquality })
}

func logicalIndex(index physicalIndex, names map[string]string, issues *resolutionIssues) object {
	keys := make([]object, 0, len(index.Keys))
	fields, expressions := []string{}, []string{}
	order := object{}
	for _, key := range index.Keys {
		item := object{}
		if key.Nulls != "" {
			item["nulls"] = key.Nulls
		}
		if key.Order != "" {
			item["order"] = key.Order
		}
		if key.Column != "" {
			name := names[key.Column]
			if name == "" {
				issues.add(invalidReference)
				continue
			}
			fields = append(fields, name)
			item["field"] = name
			if key.Order != "" {
				order[name] = key.Order
			}
		} else {
			expressions = append(expressions, key.Expression)
			item["expression"] = key.Expression
		}
		keys = append(keys, item)
	}
	db := object{"keys": keys, "unique": index.Unique}
	if !columnEquality(index) {
		db["columnEquality"] = false
	}
	if index.Partial {
		db["partial"] = true
	}
	if index.Predicate != "" {
		db["predicate"] = index.Predicate
	}
	item := object{"name": index.Name, "db": db}
	if native := index.Metadata; native != nil {
		if native.Method != "" {
			item["type"] = native.Method
		}
		if native.Valid != nil {
			db["valid"] = *native.Valid
		}
		if len(native.IncludeColumns) > 0 {
			db["includeFields"] = resolveLocalColumns(native.IncludeColumns, names, issues)
		}
	}
	if len(fields) > 0 {
		item["fields"] = fields
	}
	if len(expressions) > 0 {
		item["expressions"] = expressions
	}
	if len(order) > 0 {
		item["order"] = order
	}
	return item
}

func logicalAction(action string) string {
	switch action {
	case "noAction":
		return "no action"
	case "setNull":
		return "set null"
	case "setDefault":
		return "set default"
	default:
		return action
	}
}

func resolveRelations(raw json.RawMessage, fields map[string]object, issues *resolutionIssues) ([]object, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var relations []object
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, resolutionIssues{schemaDrift}
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, resolutionIssues{schemaDrift}
		}
		name := token.(string)
		var relation object
		if err := decoder.Decode(&relation); err != nil || relation == nil {
			return nil, resolutionIssues{schemaDrift}
		}
		if fields[name] != nil {
			issues.add("COLLECTION_FIELD_CONFLICT")
			continue
		}
		if source, _ := relation["sourceKey"].(string); source != "" && fields[source] == nil {
			issues.add("COLLECTION_RELATION_INVALID")
		}
		if foreign, _ := relation["foreignKey"].(string); relation["type"] == "belongsTo" && fields[foreign] == nil {
			issues.add("COLLECTION_RELATION_INVALID")
		}
		field := object{"name": name}
		for _, key := range []string{"type", "target", "sourceKey", "targetKey", "foreignKey", "otherKey", "through", "title", "description"} {
			if value, ok := relation[key].(string); ok {
				field[key] = value
			}
		}
		relations = append(relations, field)
	}
	return relations, nil
}

func resolutionWarnings(schema *physicalSchema) []object {
	warnings := make([]object, 0)
	for _, aspect := range aspectOrder {
		status := schema.Inspection.Aspects[aspect]
		if status == "complete" {
			continue
		}
		code := "COLLECTION_INSPECTION_UNSUPPORTED"
		if status == "partial" {
			code = "COLLECTION_INSPECTION_PARTIAL"
		}
		warnings = append(warnings, object{"code": code, "aspect": aspect, "path": []string{"inspection", "aspects", aspect}, "message": fmt.Sprintf("Physical Schema aspect %q is %s.", aspect, status)})
	}
	for _, warning := range schema.Inspection.Warnings {
		warnings = append(warnings, object{"code": "COLLECTION_INSPECTION_WARNING", "sourceCode": warning.Code, "aspect": warning.Aspect, "message": warning.Message})
	}
	return warnings
}
