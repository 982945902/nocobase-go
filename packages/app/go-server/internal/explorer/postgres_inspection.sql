-- Fixed catalog read for PostgresSchemaInspector (db-postgres/src/inspectors/postgres.ts).
SELECT row_to_json(inspected) FROM (
  SELECT collection.*,
    coalesce((SELECT json_agg(rows) FROM (
      select
        a.attnum,
        a.attname as column_name,
        pg_catalog.format_type(a.atttypid, a.atttypmod) as native_type,
        t.typname as native_type_name,
        tn.nspname as native_type_schema,
        co.collname as collation,
        cn.nspname as collation_schema,
        a.attcollation as collation_oid,
        case when t.typcategory = 'S' then current_setting('server_encoding') end as character_set,
        not a.attnotnull as nullable,
        pg_catalog.pg_get_expr(ad.adbin, ad.adrelid) as default_expression,
        a.attidentity as identity_kind,
        a.attgenerated as generated_kind,
        pg_catalog.col_description(a.attrelid, a.attnum) as comment
      from pg_catalog.pg_attribute a
      join pg_catalog.pg_type t on t.oid = a.atttypid
      join pg_catalog.pg_namespace tn on tn.oid = t.typnamespace
      left join pg_catalog.pg_collation co on co.oid = a.attcollation
      left join pg_catalog.pg_namespace cn on cn.oid = co.collnamespace
      left join pg_catalog.pg_attrdef ad
        on ad.adrelid = a.attrelid and ad.adnum = a.attnum
      where a.attrelid = collection.oid
        and a.attnum > 0
        and not a.attisdropped
      order by a.attnum
    ) AS rows), '[]'::json) AS columns,
    coalesce((SELECT json_agg(rows) FROM (
      select
        con.conname as constraint_name,
        con.contype as constraint_type,
        coalesce(array(
          select a.attname::text
          from unnest(con.conkey) with ordinality as keys(attnum, position)
          join pg_catalog.pg_attribute a
            on a.attrelid = con.conrelid and a.attnum = keys.attnum
          order by keys.position
        ), array[]::text[]) as columns,
        rn.nspname as referenced_schema,
        rc.relname as referenced_table,
        case when con.contype = 'f' then array(
          select a.attname::text
          from unnest(con.confkey) with ordinality as keys(attnum, position)
          join pg_catalog.pg_attribute a
            on a.attrelid = con.confrelid and a.attnum = keys.attnum
          order by keys.position
        ) else null end as referenced_columns,
        con.confupdtype as on_update,
        con.confdeltype as on_delete,
        con.condeferrable as deferrable,
        con.condeferred as initially_deferred,
        case when con.contype = 'c'
          then pg_catalog.pg_get_expr(con.conbin, con.conrelid)
          else null
        end as check_expression
      from pg_catalog.pg_constraint con
      left join pg_catalog.pg_class rc on rc.oid = con.confrelid
      left join pg_catalog.pg_namespace rn on rn.oid = rc.relnamespace
      where con.conrelid = collection.oid
        and con.contype in ('p', 'u', 'f', 'c')
      order by con.conname
    ) AS rows), '[]'::json) AS constraints,
    coalesce((SELECT json_agg(rows) FROM (
      select
        i.indexrelid as index_oid,
        ic.relname as index_name,
        i.indisunique as unique,
        (i.indisvalid and i.indisready) as valid,
        i.indisprimary as primary,
        am.amname as method,
        pg_catalog.pg_get_expr(i.indpred, i.indrelid) as predicate,
        i.indnkeyatts as key_count,
        i.indnatts as attribute_count,
        i.indkey::text as attribute_numbers,
        i.indoption::text as options,
        i.indcollation::text as collation_oids,
        array(
          select coalesce(opc.opcdefault and (
            opc.opcintype = a.atttypid or (
              a.atttypid = 'pg_catalog.varchar'::regtype and
              opc.opcintype = 'pg_catalog.text'::regtype
            )
          ), false)
          from unnest(i.indclass) with ordinality as classes(oid, position)
          join pg_catalog.pg_opclass opc on opc.oid = classes.oid
          left join pg_catalog.pg_attribute a
            on a.attrelid = i.indrelid
            and a.attnum = i.indkey[(classes.position - 1)::integer]
          order by classes.position
        ) as column_equalities,
        con.conname as constraint_name,
        con.contype as constraint_type,
        array(
          select case when i.indkey[position - 1] = 0
            then pg_catalog.pg_get_indexdef(i.indexrelid, position, true)
            else null end
          from generate_series(1, i.indnkeyatts) as position
          order by position
        ) as definitions
      from pg_catalog.pg_index i
      join pg_catalog.pg_class ic on ic.oid = i.indexrelid
      join pg_catalog.pg_am am on am.oid = ic.relam
      left join pg_catalog.pg_constraint con on con.conindid = i.indexrelid
      where i.indrelid = collection.oid
      order by ic.relname, con.oid
    ) AS rows), '[]'::json) AS indexes
  FROM (
    select
      c.oid,
      n.nspname as schema,
      c.relname as table_name,
      c.relkind,
      exists (
        select 1
        from pg_catalog.pg_inherits i
        join pg_catalog.pg_class child on child.oid = i.inhrelid
        where i.inhparent = c.oid and not child.relispartition
      ) as has_inherited_children,
      pg_catalog.obj_description(c.oid, 'pg_class') as comment,
      case when c.relkind in ('v', 'm')
        then pg_catalog.pg_get_viewdef(c.oid, true)
        else null
      end as view_definition
    from pg_catalog.pg_class c
    join pg_catalog.pg_namespace n on n.oid = c.relnamespace
    where c.relname = $1
      and pg_catalog.pg_table_is_visible(c.oid)
      and n.nspname = ANY(pg_catalog.current_schemas(false))
      and c.relkind in ('r', 'p', 'f', 'v', 'm')
      and n.nspname !~ '^pg_'
      and n.nspname <> 'information_schema'
      and has_schema_privilege(n.oid, 'USAGE')
    limit 1
  ) AS collection
) AS inspected
