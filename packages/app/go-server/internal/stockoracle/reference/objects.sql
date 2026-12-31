SELECT LOWER(o.object_type), o.object_name, COALESCE(i.table_name, t.table_name), o.status
FROM user_objects o
LEFT JOIN user_indexes i ON o.object_type = 'INDEX' AND i.index_name = o.object_name
LEFT JOIN user_triggers t ON o.object_type = 'TRIGGER' AND t.trigger_name = o.object_name
WHERE o.subobject_name IS NULL AND o.generated = 'N'
  AND o.object_type NOT IN ('LOB', 'LOB PARTITION', 'INDEX PARTITION', 'TABLE PARTITION')
ORDER BY 1, 2, 3
