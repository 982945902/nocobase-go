package collectioncli

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"nocobase.local/server/internal/sqlmetadata"
)

type naming struct {
	underscored bool
	prefix      string
}

func resolveNaming(value any, base naming) naming {
	properties := record(value)
	if v, ok := properties["underscored"].(bool); ok {
		base.underscored = v
	}
	if v, ok := properties["tablePrefix"].(string); ok {
		base.prefix = v
	}
	return base
}

var (
	camelBoundary  = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	nameSeparators = regexp.MustCompile(`[-\s]+`)
	snakeBoundary  = regexp.MustCompile(`_[a-z]`)
)

func (n naming) field(value string) string {
	if !n.underscored {
		return value
	}
	return strings.ToLower(nameSeparators.ReplaceAllString(camelBoundary.ReplaceAllString(value, "${1}_${2}"), "_"))
}
func (n naming) table(value string) string { return n.prefix + n.field(value) }
func (n naming) reverse(value string) string {
	if !n.underscored {
		return value
	}
	return snakeBoundary.ReplaceAllStringFunc(value, func(s string) string { return strings.ToUpper(s[1:]) })
}

type resolutionError struct{ code, message string }

func (e resolutionError) Error() string { return e.message }
func drift(message string, args ...any) resolutionError {
	return resolutionError{"COLLECTION_SCHEMA_DRIFT", fmt.Sprintf(message, args...)}
}

func (c connection) identity(tableName string) (string, naming, error) {
	var matched []string
	for _, name := range sortedKeys(c.store.docs) {
		n := resolveNaming(c.store.docs[name].values["naming"], c.naming)
		if n.table(name) == tableName {
			matched = append(matched, name)
		}
	}
	if len(matched) > 1 {
		return "", naming{}, resolutionError{"COLLECTION_NAME_CONFLICT", fmt.Sprintf("Physical table %q matches multiple Collection metadata documents: %s.", tableName, quoteNames(matched))}
	}
	if len(matched) == 1 {
		return matched[0], resolveNaming(c.store.docs[matched[0]].values["naming"], c.naming), nil
	}
	if !strings.HasPrefix(tableName, c.naming.prefix) {
		return "", naming{}, resolutionError{"COLLECTION_NAME_CONFLICT", fmt.Sprintf("Physical table %q does not use the configured prefix %q.", tableName, c.naming.prefix)}
	}
	name := c.naming.reverse(strings.TrimPrefix(tableName, c.naming.prefix))
	if name == "" || c.naming.table(name) != tableName {
		return "", naming{}, resolutionError{"COLLECTION_NAME_CONFLICT", fmt.Sprintf("Physical table %q cannot be deterministically mapped to a logical Collection name.", tableName)}
	}
	return name, c.naming, nil
}

type resolvedColumns struct {
	physical map[string]string
	logical  map[string]object
	fields   []object
}

func (c connection) resolve(_ context.Context, name string, n naming, table *sqlmetadata.Table, doc object) (object, []object, error) {
	warnings := inspectionWarnings(table.Inspection)
	if table.Inspection.Aspects["columns"] != "complete" {
		return nil, nil, resolutionError{"COLLECTION_SCHEMA_INCOMPLETE", "Physical columns must be completely inspected before resolving a Collection."}
	}
	columns := resolvedColumns{physical: map[string]string{}, logical: map[string]object{}, fields: []object{}}
	for _, column := range table.Columns {
		fieldName := n.reverse(column.ColumnName)
		if fieldName == "" || n.field(fieldName) != column.ColumnName {
			return nil, nil, resolutionError{"COLLECTION_NAME_CONFLICT", fmt.Sprintf("Physical column %q cannot be deterministically mapped to a logical Field name.", column.ColumnName)}
		}
		if columns.logical[fieldName] != nil {
			return nil, nil, resolutionError{"COLLECTION_FIELD_CONFLICT", fmt.Sprintf("Physical column %q maps to duplicate logical Field %q.", column.ColumnName, fieldName)}
		}
		field := resolveColumn(column, fieldName)
		if c.dialect == "postgres" {
			db := record(field["db"])
			db["nativeTypeSchema"] = postgresTypeSchema(column)
			delete(db, "maxByteLength")
			if column.IntegerBits != nil {
				field["unsigned"] = false
			}
		}
		columns.physical[column.ColumnName], columns.logical[fieldName] = fieldName, field
		columns.fields = append(columns.fields, field)
	}
	for _, fieldName := range sortedKeys(record(doc["fields"])) {
		field := columns.logical[fieldName]
		if field == nil {
			return nil, nil, drift("Metadata references Field %q, but no matching physical column exists.", fieldName)
		}
		if err := refineField(field, record(record(doc["fields"])[fieldName])); err != nil {
			return nil, nil, err
		}
	}
	for _, field := range columns.fields {
		value, ok := field["defaultValue"].(string)
		if field["type"] != "json" || !ok {
			continue
		}
		var decoded any
		decoder := json.NewDecoder(strings.NewReader(value))
		decoder.UseNumber()
		if json.Valid([]byte(value)) && decoder.Decode(&decoded) == nil {
			field["defaultValue"] = decoded
			continue
		}
		delete(field, "defaultValue")
		warnings = append(warnings, object{"code": "COLLECTION_JSON_DEFAULT_INVALID", "aspect": "columns", "path": []any{"fields", field["name"], "defaultValue"}, "message": fmt.Sprintf("Default of json Field %q is not valid JSON; see db.defaultExpression for the physical text.", field["name"])})
	}
	constraints, indexes, err := c.resolveStructure(table, columns)
	if err != nil {
		return nil, nil, err
	}
	for _, constraint := range constraints {
		if constraint["type"] != "primary" && constraint["type"] != "unique" {
			continue
		}
		for _, field := range constraint["fields"].([]string) {
			if columns.logical[field]["type"] == "enum" {
				return nil, nil, drift("V1 enum Fields cannot be identity Fields.")
			}
		}
	}
	fields := columns.fields
	relations := record(doc["relations"])
	for _, relationName := range sortedKeys(relations) {
		relation := record(relations[relationName])
		if columns.logical[relationName] != nil {
			return nil, nil, resolutionError{"COLLECTION_FIELD_CONFLICT", fmt.Sprintf("Relation %q conflicts with a physical Field of the same name.", relationName)}
		}
		if key := text(relation["sourceKey"]); key != "" && columns.logical[key] == nil {
			return nil, nil, resolutionError{"COLLECTION_RELATION_INVALID", fmt.Sprintf("Relation sourceKey %q does not reference a local physical Field.", key)}
		}
		if relation["type"] == "belongsTo" {
			key := text(relation["foreignKey"])
			if key == "" {
				return nil, nil, resolutionError{"COLLECTION_RELATION_INVALID", fmt.Sprintf("belongsTo relation %q requires an explicit foreignKey.", relationName)}
			}
			if columns.logical[key] == nil {
				return nil, nil, resolutionError{"COLLECTION_RELATION_INVALID", fmt.Sprintf("belongsTo foreignKey %q does not reference a local physical Field.", key)}
			}
		}
		fields = append(fields, objectWith(relation, object{"name": relationName}))
	}
	db := object{"schema": table.Schema}
	setString(db, "comment", table.Comment)
	setPointer(db, "strict", table.Strict)
	if table.HasInheritedChildren != nil && *table.HasInheritedChildren {
		db["hasInheritedChildren"] = true
	}
	kind := table.Kind
	if kind == "partitionedTable" || kind == "foreignTable" {
		db["physicalKind"], kind = kind, "table"
	}
	out := object{"kind": kind, "name": name, "naming": object{"underscored": n.underscored, "tablePrefix": n.prefix}, "db": db, "fields": fields, "constraints": constraints, "indexes": indexes}
	copyKeys(out, doc, "title", "description")
	if kind == "view" || kind == "materializedView" {
		if table.Inspection.Aspects["viewDefinition"] == "complete" {
			if table.ViewDefinition == "" {
				return nil, nil, resolutionError{"COLLECTION_SCHEMA_INCOMPLETE", "A completely inspected View must include its physical definition."}
			}
			out["view"] = object{"asRaw": object{"sql": table.ViewDefinition}}
		}
	}
	if lock := record(doc["optimisticLock"]); lock != nil {
		code := "COLLECTION_OPTIMISTIC_LOCK_INVALID"
		if kind != "table" {
			return nil, nil, resolutionError{code, "Optimistic locking is only supported for table Collections."}
		}
		key := text(lock["field"])
		field := columns.logical[key]
		if field == nil {
			return nil, nil, resolutionError{code, fmt.Sprintf("Optimistic lock Field %q does not exist as a direct Field.", key)}
		}
		if field["type"] != "integer" && field["type"] != "bigInt" {
			return nil, nil, resolutionError{code, fmt.Sprintf("Optimistic lock Field %q must be integer or bigInt.", key)}
		}
		if field["nullable"] != false {
			return nil, nil, resolutionError{code, fmt.Sprintf("Optimistic lock Field %q must be non-nullable.", key)}
		}
		out["optimisticLock"] = lock
	}
	return out, warnings, nil
}

func postgresTypeSchema(column sqlmetadata.Column) string {
	if column.NativeTypeSchema != "" {
		return column.NativeTypeSchema
	}
	return "pg_catalog"
}

func resolveColumn(column sqlmetadata.Column, name string) object {
	db := object{"physicalDataType": column.DataType, "nativeType": column.NativeType}
	for key, value := range map[string]string{"lengthUnit": column.LengthUnit, "characterSet": column.CharacterSet, "collation": column.Collation, "collationSchema": column.CollationSchema, "affinity": column.Affinity, "nativeTypeSchema": column.NativeTypeSchema, "comment": column.Comment} {
		setString(db, key, value)
	}
	for key, value := range map[string]*int{"maxByteLength": column.MaxByteLength, "integerBits": column.IntegerBits, "binaryPrecision": column.BinaryPrecision} {
		setPointer(db, key, value)
	}
	field := object{"name": name, "type": column.DataType, "nullable": column.Nullable, "autoIncrement": column.AutoIncrement, "db": db}
	for key, value := range map[string]*int{"length": column.Length, "precision": column.Precision, "scale": column.Scale, "fractionalSecondsPrecision": column.FractionalSecondsPrecision} {
		setPointer(field, key, value)
	}
	if column.Unsigned {
		field["unsigned"] = true
	}
	if column.Default != nil {
		db["defaultExpression"] = column.Default.Expression
		if column.Default.Value != nil || strings.EqualFold(column.Default.Expression, "null") {
			field["defaultValue"] = column.Default.Value
		}
	}
	if column.Generated != nil {
		db["generated"] = column.Generated
	}
	return field
}

func refineField(field, metadata object) error {
	copyKeys(field, metadata, "title", "description")
	desired := text(metadata["type"])
	if desired == "" {
		return nil
	}
	physical := text(field["type"])
	db := record(field["db"])
	native := text(db["nativeType"])
	scale, hasScale := field["scale"].(int)
	size, hasLength := field["length"].(int)
	compatible := desired == physical || desired == "native" || strings.EqualFold(desired, native) ||
		desired == "bigInt" && physical == "integer" && field["autoIncrement"] == true && db["affinity"] == "integer" ||
		desired == "string" && physical == "char" || slices.Contains([]string{"integer", "bigInt"}, desired) && physical == "decimal" && hasScale && scale == 0 && strings.HasPrefix(strings.ToLower(native), "number") ||
		(desired == "decimal" || desired == "double") && physical == "float" || desired == "float" && physical == "double" ||
		desired == "uuid" && slices.Contains([]string{"string", "char", "blob"}, physical) ||
		slices.Contains([]string{"date", "time", "datetime", "datetimeTz"}, desired) && physical == "text" ||
		desired == "datetimeTz" && physical == "datetime" && strings.HasPrefix(strings.ToLower(native), "datetime") ||
		desired == "time" && physical == "string" && size >= 8 || desired == "date" && physical == "datetime" && strings.EqualFold(native, "date") ||
		desired == "boolean" && (physical == "integer" || physical == "decimal" && hasScale && scale == 0) ||
		desired == "json" && (physical == "text" || physical == "string")
	if desired == "enum" {
		if physical != "text" && physical != "string" {
			return drift("Logical enum requires supported string storage; native enums and other physical types are not adopted.")
		}
		values, ok := metadata["values"].([]any)
		if !ok || len(values) == 0 {
			return drift("Invalid enum domain.")
		}
		seen := map[string]bool{}
		compatible = true
		for _, value := range values {
			member, ok := value.(string)
			if !ok || member == "" || strings.TrimSpace(member) != member || seen[member] {
				return drift("Invalid enum domain.")
			}
			seen[member] = true
			if hasLength && len(utf16.Encode([]rune(member))) > size {
				compatible = false
			}
		}
		if value, ok := field["defaultValue"].(string); ok && !seen[value] && compatible {
			return drift("The physical default is not an allowed enum member.")
		}
		field["values"] = values
	}
	if !compatible {
		return drift("Logical type %q is incompatible with physical type %q for Field %q.", desired, physical, field["name"])
	}
	field["type"] = desired
	return nil
}

func (c connection) resolveStructure(table *sqlmetadata.Table, columns resolvedColumns) ([]object, []object, error) {
	constraints, indexes := []object{}, []object{}
	addKey := func(kind, physicalKind string, key sqlmetadata.KeyConstraint) error {
		fields, err := columns.mapped(key.Columns)
		if err != nil {
			return err
		}
		out := object{"type": kind, "fields": fields}
		setString(out, "name", key.Name)
		setDeferrable(out, key.Deferrable, key.InitiallyDeferred)
		details := object{}
		if isFalse(key.Valid) {
			details["valid"] = false
		}
		for _, index := range table.Indexes {
			if !backs(index, physicalKind, key) {
				continue
			}
			if isFalse(index.Valid) {
				details["valid"] = false
			}
			if !columnEquality(index) {
				details["columnEquality"] = false
			}
		}
		if len(details) != 0 {
			out["db"] = details
		}
		constraints = append(constraints, out)
		return nil
	}
	if table.PrimaryKey != nil {
		if err := addKey("primary", "primaryKey", *table.PrimaryKey); err != nil {
			return nil, nil, err
		}
	}
	for _, key := range table.UniqueConstraints {
		if err := addKey("unique", "unique", key); err != nil {
			return nil, nil, err
		}
	}
	for _, key := range table.ForeignKeys {
		fields, err := columns.mapped(key.Columns)
		if err != nil {
			return nil, nil, err
		}
		ref := key.ReferencedCollection
		name, n, err := c.identity(ref.TableName)
		if err != nil {
			return nil, nil, resolutionError{"COLLECTION_PHYSICAL_REFERENCE_INVALID", fmt.Sprintf("Referenced physical Collection %q has no logical identity.", ref.Schema+"."+ref.TableName)}
		}
		if len(key.Columns) != len(key.ReferencedColumns) {
			return nil, nil, resolutionError{"COLLECTION_PHYSICAL_REFERENCE_INVALID", fmt.Sprintf("Foreign key has %d local columns but %d referenced columns.", len(key.Columns), len(key.ReferencedColumns))}
		}
		targetFields := make([]string, len(key.ReferencedColumns))
		for i, column := range key.ReferencedColumns {
			field := n.reverse(column)
			if field == "" || n.field(field) != column {
				return nil, nil, resolutionError{"COLLECTION_PHYSICAL_REFERENCE_INVALID", fmt.Sprintf("Referenced physical column %q cannot be mapped with target Collection %q naming.", column, name)}
			}
			targetFields[i] = field
		}
		constraint := object{"type": "foreignKey", "fields": fields, "references": object{"collection": name, "fields": targetFields}}
		setString(constraint, "name", key.Name)
		setString(constraint, "onDelete", referentialAction(key.OnDelete))
		setString(constraint, "onUpdate", referentialAction(key.OnUpdate))
		setDeferrable(constraint, key.Deferrable, key.InitiallyDeferred)
		constraints = append(constraints, constraint)
	}
	for _, key := range table.CheckConstraints {
		constraint := object{"type": "check", "expression": key.Expression}
		setString(constraint, "name", key.Name)
		constraints = append(constraints, constraint)
	}
	for _, index := range table.Indexes {
		if index.BacksConstraint != nil || len(index.BacksConstraints) != 0 {
			continue
		}
		fields, expressions, keys, order := []string{}, []string{}, []object{}, object{}
		for _, key := range index.Keys {
			resolved := object{}
			if key.ColumnName != "" {
				field := columns.physical[key.ColumnName]
				if field == "" {
					return nil, nil, resolutionError{"COLLECTION_PHYSICAL_REFERENCE_INVALID", fmt.Sprintf("Index references unknown physical column %q.", key.ColumnName)}
				}
				fields = append(fields, field)
				resolved["field"] = field
				setString(order, field, key.Order)
			} else if key.Expression != "" {
				expressions = append(expressions, key.Expression)
				resolved["expression"] = key.Expression
			}
			setString(resolved, "order", key.Order)
			setString(resolved, "nulls", key.Nulls)
			keys = append(keys, resolved)
		}
		included, err := columns.mapped(index.IncludeColumns)
		if err != nil {
			return nil, nil, err
		}
		db := object{"keys": keys, "unique": index.Unique}
		if index.Partial && c.dialect != "postgres" {
			db["partial"] = true
		}
		if !columnEquality(index) {
			db["columnEquality"] = false
		}
		setString(db, "predicate", index.Predicate)
		setPointer(db, "valid", index.Valid)
		setPointer(db, "predicateSatisfiedByNonNullKeys", index.PredicateSatisfiedByNonNullKeys)
		if len(included) != 0 {
			db["includeFields"] = included
		}
		out := object{"name": index.Name, "db": db}
		setString(out, "type", index.Method)
		if len(fields) != 0 {
			out["fields"] = fields
		}
		if len(expressions) != 0 {
			out["expressions"] = expressions
		}
		if len(order) != 0 {
			out["order"] = order
		}
		indexes = append(indexes, out)
		if index.Unique && !isFalse(index.Valid) && len(fields) > 0 && len(expressions) == 0 && (!index.Partial && index.Predicate == "" || index.PredicateSatisfiedByNonNullKeys != nil && *index.PredicateSatisfiedByNonNullKeys) {
			duplicate := false
			for _, constraint := range constraints {
				if constraint["type"] == "unique" && sameFields(constraint["fields"].([]string), fields) {
					duplicate = true
					break
				}
			}
			if !duplicate {
				constraint := object{"type": "unique", "fields": fields, "name": index.Name, "mode": "index"}
				if !columnEquality(index) {
					constraint["db"] = object{"columnEquality": false}
				}
				constraints = append(constraints, constraint)
			}
		}
	}
	return constraints, indexes, nil
}

func (columns resolvedColumns) mapped(names []string) ([]string, error) {
	result := make([]string, len(names))
	for i, name := range names {
		result[i] = columns.physical[name]
		if result[i] == "" {
			return nil, resolutionError{"COLLECTION_PHYSICAL_REFERENCE_INVALID", fmt.Sprintf("Physical object references unknown local column %q.", name)}
		}
	}
	return result, nil
}

func backs(index sqlmetadata.Index, kind string, constraint sqlmetadata.KeyConstraint) bool {
	references := index.BacksConstraints
	if len(references) == 0 && index.BacksConstraint != nil {
		references = []sqlmetadata.ConstraintRef{*index.BacksConstraint}
	}
	for _, ref := range references {
		if ref.Kind != kind {
			continue
		}
		if ref.Name != "" && constraint.Name != "" {
			if ref.Name == constraint.Name {
				return true
			}
			continue
		}
		if len(index.Keys) != len(constraint.Columns) {
			continue
		}
		if !slices.ContainsFunc(constraint.Columns, func(column string) bool {
			return !slices.ContainsFunc(index.Keys, func(key sqlmetadata.IndexKey) bool { return key.ColumnName == column })
		}) {
			return true
		}
	}
	return false
}
func sameFields(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(s string) bool { return !slices.Contains(b, s) })
}
func columnEquality(index sqlmetadata.Index) bool {
	return !slices.ContainsFunc(index.Keys, func(key sqlmetadata.IndexKey) bool { return isFalse(key.ColumnEquality) })
}
func isFalse(value *bool) bool { return value != nil && !*value }
func setDeferrable(out object, deferrable, initiallyDeferred *bool) {
	if deferrable == nil {
		return
	}
	if !*deferrable {
		out["deferrable"] = false
		return
	}
	mode := "immediate"
	if initiallyDeferred != nil && *initiallyDeferred {
		mode = "deferred"
	}
	out["deferrable"] = mode
}
func referentialAction(value string) string {
	switch value {
	case "setNull":
		return "set null"
	case "setDefault":
		return "set default"
	case "noAction":
		return "no action"
	default:
		return value
	}
}
func inspectionWarnings(inspection sqlmetadata.Inspection) []object {
	warnings := []object{}
	for _, aspect := range []string{"columns", "primaryKey", "uniqueConstraints", "indexes", "foreignKeys", "checkConstraints", "viewDefinition"} {
		status := inspection.Aspects[aspect]
		if status == "complete" || status == "" {
			continue
		}
		code := "COLLECTION_INSPECTION_UNSUPPORTED"
		if status == "partial" {
			code = "COLLECTION_INSPECTION_PARTIAL"
		}
		warnings = append(warnings, object{"code": code, "aspect": aspect, "path": []string{"inspection", "aspects", aspect}, "message": fmt.Sprintf("Physical Schema aspect %q is %s.", aspect, status)})
	}
	for _, warning := range inspection.Warnings {
		warnings = append(warnings, object{"code": "COLLECTION_INSPECTION_WARNING", "sourceCode": warning.Code, "aspect": warning.Aspect, "message": warning.Message})
	}
	return warnings
}
func setString(m object, key, value string) {
	if value != "" {
		m[key] = value
	}
}
func setPointer[T any](m object, key string, value *T) {
	if value != nil {
		m[key] = *value
	}
}
func copyKeys(dest, src object, keys ...string) {
	for _, key := range keys {
		if value, ok := src[key]; ok {
			dest[key] = value
		}
	}
}
func objectWith(base, extra object) object {
	out := make(object, len(base)+len(extra))
	for key, value := range base {
		out[key] = value
	}
	for key, value := range extra {
		out[key] = value
	}
	return out
}
