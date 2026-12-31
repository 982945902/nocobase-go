WITH column_definitions AS (
    SELECT c.object_id, c.column_id,
           CONVERT(nvarchar(max), QUOTENAME(c.name)) + N' ' + ty.name +
           CASE
             WHEN ty.name IN ('char', 'varchar', 'binary', 'varbinary', 'nchar', 'nvarchar') THEN
               N'(' + CASE WHEN c.max_length = -1 THEN N'max'
                           ELSE CONVERT(nvarchar(10), c.max_length / CASE WHEN ty.name IN ('nchar', 'nvarchar') THEN 2 ELSE 1 END)
                      END + N')'
             WHEN ty.name IN ('decimal', 'numeric') THEN
               CONCAT(N'(', c.precision, N',', c.scale, N')')
             WHEN ty.name IN ('time', 'datetime2', 'datetimeoffset') THEN CONCAT(N'(', c.scale, N')')
             WHEN ty.name = 'float' THEN CONCAT(N'(', c.precision, N')')
             ELSE N''
           END +
           CASE WHEN c.collation_name <> CONVERT(sysname, DATABASEPROPERTYEX(DB_NAME(), 'Collation'))
                THEN N' COLLATE ' + c.collation_name ELSE N'' END +
           CASE WHEN identity_column.object_id IS NOT NULL THEN
                  CONCAT(N' IDENTITY(', CONVERT(nvarchar(100), identity_column.seed_value), N',',
                         CONVERT(nvarchar(100), identity_column.increment_value), N')',
                         CASE WHEN identity_column.is_not_for_replication = 1 THEN N' NOT FOR REPLICATION' ELSE N'' END)
                ELSE N'' END +
           CASE WHEN c.is_rowguidcol = 1 THEN N' ROWGUIDCOL' ELSE N'' END +
           CASE WHEN c.is_nullable = 1 THEN N' NULL' ELSE N' NOT NULL' END +
           CASE WHEN df.object_id IS NULL THEN N'' ELSE
                  CASE WHEN df.is_system_named = 1 THEN N'' ELSE N' CONSTRAINT ' + QUOTENAME(df.name) END +
                  N' DEFAULT ' + df.definition
           END AS definition
    FROM sys.columns c
    JOIN sys.types ty ON ty.user_type_id = c.user_type_id
    LEFT JOIN sys.identity_columns identity_column ON identity_column.object_id = c.object_id AND identity_column.column_id = c.column_id
    LEFT JOIN sys.default_constraints df ON df.object_id = c.default_object_id
), table_definitions AS (
    SELECT object_id, STRING_AGG(definition, N', ') WITHIN GROUP (ORDER BY column_id) AS definition
    FROM column_definitions GROUP BY object_id
), index_keys AS (
    SELECT ic.object_id, ic.index_id,
           STRING_AGG(CONVERT(nvarchar(max), QUOTENAME(c.name)) + CASE ic.is_descending_key WHEN 1 THEN N' DESC' ELSE N' ASC' END, N', ')
             WITHIN GROUP (ORDER BY ic.key_ordinal) AS definition
    FROM sys.index_columns ic
    JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
    WHERE ic.key_ordinal > 0
    GROUP BY ic.object_id, ic.index_id
), index_includes AS (
    SELECT ic.object_id, ic.index_id,
           STRING_AGG(CONVERT(nvarchar(max), QUOTENAME(c.name)), N', ') WITHIN GROUP (ORDER BY ic.index_column_id) AS definition
    FROM sys.index_columns ic
    JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
    WHERE ic.is_included_column = 1
    GROUP BY ic.object_id, ic.index_id
), foreign_keys AS (
    SELECT f.constraint_object_id,
           STRING_AGG(CONVERT(nvarchar(max), QUOTENAME(source_column.name)), N', ')
             WITHIN GROUP (ORDER BY f.constraint_column_id) AS source_definition,
           STRING_AGG(CONVERT(nvarchar(max), QUOTENAME(target_column.name)), N', ')
             WITHIN GROUP (ORDER BY f.constraint_column_id) AS target_definition
    FROM sys.foreign_key_columns f
    JOIN sys.columns source_column ON source_column.object_id = f.parent_object_id AND source_column.column_id = f.parent_column_id
    JOIN sys.columns target_column ON target_column.object_id = f.referenced_object_id AND target_column.column_id = f.referenced_column_id
    GROUP BY f.constraint_object_id
), stock_tables AS (
    SELECT object_id, name, N'[dbo].' + QUOTENAME(name) AS qualified
    FROM sys.tables WHERE schema_id = SCHEMA_ID(N'dbo') AND is_ms_shipped = 0
), objects AS (
    SELECT 0 AS ordinal, N'table' AS kind, t.name, t.name AS table_name,
           N'CREATE TABLE ' + t.qualified + N' (' + d.definition + N')' AS ddl
    FROM stock_tables t JOIN table_definitions d ON d.object_id = t.object_id
    UNION ALL
    SELECT 1, N'constraint', CASE WHEN kc.is_system_named = 1 THEN CASE kc.type WHEN 'PK' THEN N'PRIMARY KEY' ELSE N'UNIQUE' END ELSE kc.name END, t.name,
           N'ALTER TABLE ' + t.qualified + N' ADD ' +
           CASE WHEN kc.is_system_named = 1 THEN N'' ELSE N'CONSTRAINT ' + QUOTENAME(kc.name) + N' ' END +
           CASE kc.type WHEN 'PK' THEN N'PRIMARY KEY ' ELSE N'UNIQUE ' END + i.type_desc + N' (' + k.definition + N')' +
           CASE WHEN i.ignore_dup_key = 1 THEN N' WITH (IGNORE_DUP_KEY = ON)' ELSE N'' END
    FROM stock_tables t
    JOIN sys.key_constraints kc ON kc.parent_object_id = t.object_id
    JOIN sys.indexes i ON i.object_id = t.object_id AND i.index_id = kc.unique_index_id
    JOIN index_keys k ON k.object_id = i.object_id AND k.index_id = i.index_id
    UNION ALL
    SELECT 2, N'index', i.name, t.name,
           N'CREATE ' + CASE WHEN i.is_unique = 1 THEN N'UNIQUE ' ELSE N'' END + i.type_desc +
           N' INDEX ' + QUOTENAME(i.name) + N' ON ' + t.qualified + N' (' + k.definition + N')' +
           CASE WHEN inc.definition IS NOT NULL THEN N' INCLUDE (' + inc.definition + N')' ELSE N'' END +
           CASE WHEN i.has_filter = 1 THEN N' WHERE ' + i.filter_definition ELSE N'' END +
           CASE WHEN i.ignore_dup_key = 1 THEN N' WITH (IGNORE_DUP_KEY = ON)' ELSE N'' END
    FROM stock_tables t
    JOIN sys.indexes i ON i.object_id = t.object_id AND i.is_primary_key = 0 AND i.is_unique_constraint = 0
    JOIN index_keys k ON k.object_id = i.object_id AND k.index_id = i.index_id
    LEFT JOIN index_includes inc ON inc.object_id = i.object_id AND inc.index_id = i.index_id
    UNION ALL
    SELECT 3, N'foreign key', f.name, t.name,
           N'ALTER TABLE ' + t.qualified + N' WITH CHECK ADD CONSTRAINT ' + QUOTENAME(f.name) +
           N' FOREIGN KEY (' + fk.source_definition + N') REFERENCES ' + target.qualified + N' (' + fk.target_definition + N')' +
           N' ON DELETE ' + REPLACE(f.delete_referential_action_desc, N'_', N' ') +
           N' ON UPDATE ' + REPLACE(f.update_referential_action_desc, N'_', N' ') +
           CASE WHEN f.is_not_for_replication = 1 THEN N' NOT FOR REPLICATION' ELSE N'' END
    FROM stock_tables t
    JOIN sys.foreign_keys f ON f.parent_object_id = t.object_id
    JOIN stock_tables target ON target.object_id = f.referenced_object_id
    JOIN foreign_keys fk ON fk.constraint_object_id = f.object_id
    UNION ALL
    SELECT 4, N'check', c.name, t.name,
           N'ALTER TABLE ' + t.qualified + N' WITH CHECK ADD CONSTRAINT ' + QUOTENAME(c.name) + N' CHECK ' +
           CASE WHEN c.is_not_for_replication = 1 THEN N'NOT FOR REPLICATION ' ELSE N'' END + c.definition
    FROM stock_tables t JOIN sys.check_constraints c ON c.parent_object_id = t.object_id
)
SELECT kind, name, table_name, ddl FROM objects
ORDER BY ordinal, table_name COLLATE Latin1_General_100_BIN2, name COLLATE Latin1_General_100_BIN2;
