package explorer

import "nocobase.local/server/internal/sqlmetadata"

func collectionKind(physicalKind string) string {
	switch physicalKind {
	case "partitionedTable", "foreignTable":
		return "table"
	default:
		return physicalKind
	}
}

func logicalNativeSchema(native *sqlmetadata.Table) *physicalSchema {
	result := &physicalSchema{
		Schema: native.Schema, Table: native.TableName, Kind: native.Kind, ViewDefinition: native.ViewDefinition,
		Comment: native.Comment, HasInheritedChildren: native.HasInheritedChildren,
		Columns: make([]physicalColumn, 0, len(native.Columns)), Unique: make([]physicalKey, 0, len(native.UniqueConstraints)),
		Indexes: make([]physicalIndex, 0, len(native.Indexes)), ForeignKeys: make([]physicalForeignKey, 0, len(native.ForeignKeys)),
		Checks: make([]physicalCheck, 0, len(native.CheckConstraints)), Inspection: inspection{Aspects: native.Inspection.Aspects},
	}
	for i := range native.Columns {
		col := &native.Columns[i]
		result.Columns = append(result.Columns, physicalColumn{
			Name: col.ColumnName, Position: col.OrdinalPosition, Type: col.DataType, Native: col.NativeType,
			Nullable: col.Nullable, AutoIncrement: col.AutoIncrement, Length: col.Length, Precision: col.Precision,
			Scale: col.Scale, FractionalSeconds: col.FractionalSecondsPrecision, Metadata: col,
		})
	}
	if native.PrimaryKey != nil {
		key := nativeKey(*native.PrimaryKey)
		result.PrimaryKey = &key
	}
	for _, key := range native.UniqueConstraints {
		result.Unique = append(result.Unique, nativeKey(key))
	}
	for i := range native.Indexes {
		idx := &native.Indexes[i]
		item := physicalIndex{
			Name: idx.Name, Unique: idx.Unique, Partial: idx.Partial, Predicate: idx.Predicate,
			Keys: make([]indexKey, 0, len(idx.Keys)), Metadata: idx,
		}
		if backing := idx.BacksConstraint; backing != nil {
			item.BacksConstraint = map[string]string{"kind": backing.Kind, "name": backing.Name}
		}
		for _, key := range idx.Keys {
			item.Keys = append(item.Keys, indexKey{Column: key.ColumnName, Expression: key.Expression, Order: key.Order, ColumnEquality: key.ColumnEquality, Nulls: key.Nulls})
		}
		result.Indexes = append(result.Indexes, item)
	}
	for _, key := range native.ForeignKeys {
		columns := make([]*string, 0, len(key.ReferencedColumns))
		for i := range key.ReferencedColumns {
			columns = append(columns, &key.ReferencedColumns[i])
		}
		result.ForeignKeys = append(result.ForeignKeys, physicalForeignKey{
			Name: key.Name, Columns: key.Columns, ReferencedCollection: physicalReference{Schema: key.ReferencedCollection.Schema, Table: key.ReferencedCollection.TableName},
			ReferencedColumns: columns, OnDelete: key.OnDelete, OnUpdate: key.OnUpdate, Deferrable: key.Deferrable, InitiallyDeferred: key.InitiallyDeferred,
		})
	}
	for _, check := range native.CheckConstraints {
		result.Checks = append(result.Checks, physicalCheck{Name: check.Name, Expression: check.Expression})
	}
	for _, warning := range native.Inspection.Warnings {
		result.Inspection.Warnings = append(result.Inspection.Warnings, inspectionWarning(warning))
	}
	return result
}

func nativeKey(key sqlmetadata.KeyConstraint) physicalKey {
	return physicalKey{Columns: key.Columns, Name: key.Name, Deferrable: key.Deferrable, InitiallyDeferred: key.InitiallyDeferred}
}

func nativeField(db, field object, column *sqlmetadata.Column) {
	if column.Unsigned {
		db["unsigned"] = true
	}
	for key, value := range map[string]string{
		"nativeTypeSchema": column.NativeTypeSchema, "lengthUnit": column.LengthUnit, "characterSet": column.CharacterSet,
		"collation": column.Collation, "collationSchema": column.CollationSchema, "comment": column.Comment,
	} {
		if value != "" {
			db[key] = value
		}
	}
	for key, value := range map[string]*int{"integerBits": column.IntegerBits, "binaryPrecision": column.BinaryPrecision, "maxByteLength": column.MaxByteLength} {
		if value != nil {
			db[key] = *value
		}
	}
	if column.Default != nil {
		db["defaultExpression"] = column.Default.Expression
		if column.Default.Value != nil {
			field["defaultValue"] = column.Default.Value
		}
	}
	if column.Generated != nil {
		db["generated"] = column.Generated
	}
}

func namedConstraint(constraint object, name string, deferrable, initiallyDeferred *bool) {
	if name != "" {
		constraint["name"] = name
	}
	if deferrable == nil {
		return
	}
	switch {
	case !*deferrable:
		constraint["deferrable"] = false
	case initiallyDeferred != nil && *initiallyDeferred:
		constraint["deferrable"] = "deferred"
	default:
		constraint["deferrable"] = "immediate"
	}
}
