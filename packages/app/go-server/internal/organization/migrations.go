package organization

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/migration"
)

const PackageName = "@nocobase/app-plugin-organization"

type schema struct {
	name, table, columns, indexes, fields string
}

var directorySchemas = []schema{
	{"organizationDepartments", "organization_departments", `id varchar(36), name varchar(100) NOT NULL, parent_id varchar(36), sort integer NOT NULL DEFAULT 0, status varchar(16) NOT NULL DEFAULT 'active', created_at @timestamp@ NOT NULL, updated_at @timestamp@ NOT NULL, CONSTRAINT org_departments_parent_fk FOREIGN KEY(parent_id) REFERENCES organization_departments(id)`, `CREATE INDEX org_departments_parent_idx ON organization_departments(parent_id)`, "id:string name:string parentId:string sort:integer status:string createdAt:datetimeTz updatedAt:datetimeTz"},
	{"organizationPositions", "organization_positions", `id varchar(36), department_id varchar(36) NOT NULL, name varchar(100) NOT NULL, is_head boolean NOT NULL DEFAULT false, is_default boolean NOT NULL DEFAULT false, sort integer NOT NULL DEFAULT 0, status varchar(16) NOT NULL DEFAULT 'active', created_at @timestamp@ NOT NULL, updated_at @timestamp@ NOT NULL, CONSTRAINT org_positions_department_fk FOREIGN KEY(department_id) REFERENCES organization_departments(id)`, `CREATE INDEX org_positions_department_idx ON organization_positions(department_id)`, "id:string departmentId:string name:string isHead:boolean isDefault:boolean sort:integer status:string createdAt:datetimeTz updatedAt:datetimeTz"},
	{"organizationAssignments", "organization_assignments", `id varchar(36), user_id varchar(64) NOT NULL, position_id varchar(36) NOT NULL, is_primary boolean NOT NULL DEFAULT false, start_date @date@ NOT NULL, end_date @date@, status varchar(16) NOT NULL DEFAULT 'active', created_at @timestamp@ NOT NULL, updated_at @timestamp@ NOT NULL, CONSTRAINT org_assignments_user_fk FOREIGN KEY(user_id) REFERENCES "user"(id), CONSTRAINT org_assignments_position_fk FOREIGN KEY(position_id) REFERENCES organization_positions(id)`, `CREATE INDEX org_assignments_user_idx ON organization_assignments(user_id);CREATE INDEX org_assignments_position_idx ON organization_assignments(position_id);CREATE INDEX org_assignments_active_idx ON organization_assignments(status,position_id)`, "id:string userId:string positionId:string isPrimary:boolean startDate:date endDate:date status:string createdAt:datetimeTz updatedAt:datetimeTz"},
}

// Migrations returns the original organization migration sources for optional installation.
func Migrations() []migration.Migration {
	source := func(name, checksum string) migration.Source {
		return migration.Source{PackageName: PackageName, Name: name, Checksum: checksum}
	}
	lock := schema{"organizationWriteLock", "organization_write_lock", "id integer", "", "id:integer"}
	revision := schema{"organizationRevision", "organization_revision", "id integer, revision varchar(36) NOT NULL", "", "id:integer revision:string"}
	return []migration.Migration{
		{Source: source("202612100001_organization_create_tables", "33f1c55817acb2c675d9cb657ad39dc8e0ed91955b856ae0314763041afe5f6a"), Up: func(ctx context.Context, conn migration.Conn) error {
			return createSchemas(ctx, conn, directorySchemas...)
		}, Down: dropSchemas(directorySchemas...)},
		{Source: source("202612100003_organization_create_write_lock", "b5b41b7a92a425e115ed2d6f1eacce2398b34236ac4251c313802cd3dc92b038"), Up: func(ctx context.Context, conn migration.Conn) error {
			if err := createSchemas(ctx, conn, lock); err != nil {
				return err
			}
			_, err := conn.ExecContext(ctx, `INSERT INTO "organization_write_lock"("id") VALUES (1)`)
			return err
		}, Down: dropSchemas(lock)},
		{Source: source("202612130001_organization_create_revision", "f4509bfb668f3fdfa11a059d8eea0d155114f99c2a0ab8dbf5af941474847986"), Up: func(ctx context.Context, conn migration.Conn) error {
			if err := createSchemas(ctx, conn, revision); err != nil {
				return err
			}
			_, err := conn.ExecContext(ctx, `INSERT INTO "organization_revision"("id","revision") VALUES (1,?)`, uuid.NewString())
			return err
		}, Down: dropSchemas(revision)},
	}
}

func createSchemas(ctx context.Context, conn migration.Conn, schemas ...schema) error {
	engine, err := connectionDialect(ctx, conn)
	if err != nil {
		return err
	}
	timestamps, dates := "text", "text"
	now := time.Now().UTC()
	var metadataTime any = now.UnixMilli()
	if engine == postgresDialect {
		timestamps, dates = "timestamptz", "date"
		metadataTime = now
	} else if engine == mysqlDialect {
		timestamps, dates = "datetime(3)", "date"
		metadataTime = now
	} else if engine == oracleDialect {
		metadataTime = now
	}
	types := strings.NewReplacer("@timestamp@", timestamps, "@date@", dates)
	for _, item := range schemas {
		if engine == oracleDialect {
			for _, statement := range oracleSchemaDDL[item.table] {
				if _, err := conn.ExecContext(ctx, statement); err != nil {
					return err
				}
			}
			continue
		}
		columns := types.Replace(item.columns)
		if engine == mysqlDialect && item.table == "organization_assignments" {
			var charset, collation string
			if err := conn.QueryRowContext(ctx, `SELECT character_set_name, collation_name FROM information_schema.columns
				WHERE table_schema = DATABASE() AND table_name = 'user' AND column_name = 'id'`).Scan(&charset, &collation); err != nil {
				return err
			}
			columns = strings.Replace(columns, "user_id varchar(64)", "user_id varchar(64) CHARACTER SET "+charset+" COLLATE "+collation, 1)
		}
		stmt := fmt.Sprintf("CREATE TABLE %s (%s, CONSTRAINT idx_%s_id PRIMARY KEY(id))", item.table, columns, item.table)
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
		if item.indexes != "" {
			for _, index := range strings.Split(item.indexes, ";") {
				if _, err := conn.ExecContext(ctx, index); err != nil {
					return err
				}
			}
		}
	}
	for _, item := range schemas {
		var fields []string
		for _, field := range strings.Fields(item.fields) {
			name, kind, _ := strings.Cut(field, ":")
			fields = append(fields, fmt.Sprintf(`%q:{"type":%q}`, name, kind))
		}
		document := fmt.Sprintf(`{"version":1,"name":%q,"fields":{%s}}`, item.name, strings.Join(fields, ","))
		if _, err := conn.ExecContext(ctx, `INSERT INTO "__nocobase_collection_metadata"("name","document","revision","created_at","updated_at") VALUES (?,?,1,?,?)`, item.name, document, metadataTime, metadataTime); err != nil {
			return err
		}
	}
	if engine == oracleDialect {
		return refreshOracleCollectionVersion(ctx, conn)
	}
	return nil
}

func dropSchemas(schemas ...schema) migration.Action {
	return func(ctx context.Context, conn migration.Conn) error {
		engine, err := connectionDialect(ctx, conn)
		if err != nil {
			return err
		}
		for i := len(schemas) - 1; i >= 0; i-- {
			item := schemas[i]
			if _, err := conn.ExecContext(ctx, `DROP TABLE "`+item.table+`"`); err != nil {
				return err
			}
		}
		for _, item := range schemas {
			if _, err := conn.ExecContext(ctx, `DELETE FROM "__nocobase_collection_metadata" WHERE "name"=?`, item.name); err != nil {
				return err
			}
		}
		if engine == oracleDialect {
			return refreshOracleCollectionVersion(ctx, conn)
		}
		return nil
	}
}

func refreshOracleCollectionVersion(ctx context.Context, conn migration.Conn) error {
	_, err := conn.ExecContext(ctx, `MERGE INTO "__nocobase_collection_metadata_cache_8f1e6afc" target
 USING (SELECT 1 AS "id", CAST(? AS VARCHAR2(36)) AS "version" FROM dual) next_version
 ON (target."id"=next_version."id")
 WHEN MATCHED THEN UPDATE SET target."version"=next_version."version"
 WHEN NOT MATCHED THEN INSERT ("id","version") VALUES (next_version."id",next_version."version")`, uuid.NewString())
	return err
}
