package demomode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
)

type demoTable struct {
	name, table, ddl, fields string
}

// Migrations returns the original optional demo-mode package's migration sources.
func Migrations() []migration.Migration {
	initial := []demoTable{
		{"demoModeDatasets", "demo_mode_datasets", `id varchar(64) NOT NULL, state varchar(16) NOT NULL, operation_id varchar(36), operation varchar(16), language varchar(16), actor_id varchar(64), percent integer NOT NULL DEFAULT 0, data @json@, failure @json@, created_at @time@ NOT NULL, updated_at @time@ NOT NULL, finished_at @time@, PRIMARY KEY (id)`, "id:string state:string operationId:string operation:string language:string actorId:string percent:integer data:json failure:json createdAt:datetimeTz updatedAt:datetimeTz finishedAt:datetimeTz"},
		{"demoModeRecords", "demo_mode_records", `dataset_id varchar(64) NOT NULL, collection varchar(128) NOT NULL, record_id varchar(255) NOT NULL, key_field varchar(64) NOT NULL, ordinal integer NOT NULL, created_at @time@ NOT NULL, CONSTRAINT pk_demo_mode_records PRIMARY KEY (dataset_id, collection, record_id)`, "datasetId:string collection:string recordId:string keyField:string ordinal:integer createdAt:datetimeTz"},
		{"demoModeAccounts", "demo_mode_accounts", `user_id varchar(64) NOT NULL, dataset_id varchar(64) NOT NULL, password_hash varchar(128) NOT NULL, PRIMARY KEY (user_id)`, "userId:string datasetId:string passwordHash:string"},
		{"demoModeConfiguration", "demo_mode_configuration", `id varchar(32) NOT NULL, revision integer NOT NULL DEFAULT 0, value @json@, last_day varchar(16), PRIMARY KEY (id)`, "id:string revision:integer value:json lastDay:string"},
		{"demoModeModel", "demo_mode_model", `id varchar(64) NOT NULL, model_key text NOT NULL, model_service varchar(128), PRIMARY KEY (id)`, "id:string modelKey:text modelService:string"},
	}
	daily := []demoTable{
		{"demoModeDailyResets", "demo_mode_daily_resets", `day varchar(16) NOT NULL, token varchar(36) NOT NULL, state varchar(16) NOT NULL, attempt integer NOT NULL, started_at @time@ NOT NULL, updated_at @time@ NOT NULL, next_at @time@, failure @json@, PRIMARY KEY (day)`, "day:string token:string state:string attempt:integer startedAt:datetimeTz updatedAt:datetimeTz nextAt:datetimeTz failure:json"},
	}
	return []migration.Migration{
		demoMigration("202610200001_demo_mode_create_data_tables", "08db68a81eab3007a25e638c21bcb7f2c463b1d2f97845bb2bde2d7beb79a3c3", initial),
		demoMigration("202610290001_demo_mode_daily_resets", "66c77817bcad63075616f378160ebcdb6aa00b132f7b837720aa7fc4965bd664", daily),
	}
}

var oracleDemoSchema = map[string]string{
	"demo_mode_datasets":      `create table "demo_mode_datasets" ("id" varchar2(64) not null, "state" varchar2(16) not null, "operation_id" varchar2(36), "operation" varchar2(16), "language" varchar2(16), "actor_id" varchar2(64), "percent" number(10, 0) default '0' not null, "data" varchar2(4000) check ("data" is json), "failure" varchar2(4000) check ("failure" is json), "created_at" timestamp(3) with time zone not null, "updated_at" timestamp(3) with time zone not null, "finished_at" timestamp(3) with time zone, constraint "idx_demo_mode_datasets_id" primary key ("id"))`,
	"demo_mode_records":       `create table "demo_mode_records" ("dataset_id" varchar2(64) not null, "collection" varchar2(128) not null, "record_id" varchar2(255) not null, "key_field" varchar2(64) not null, "ordinal" number(10, 0) not null, "created_at" timestamp(3) with time zone not null, constraint "pk_demo_mode_records" primary key ("dataset_id", "collection", "record_id"))`,
	"demo_mode_accounts":      `create table "demo_mode_accounts" ("user_id" varchar2(64) not null, "dataset_id" varchar2(64) not null, "password_hash" varchar2(128) not null, constraint "idx_demo_mode_accounts_user_id" primary key ("user_id"))`,
	"demo_mode_configuration": `create table "demo_mode_configuration" ("id" varchar2(32) not null, "revision" number(10, 0) default '0' not null, "value" varchar2(4000) check ("value" is json), "last_day" varchar2(16), constraint "idx_demo_mode_configuration_id" primary key ("id"))`,
	"demo_mode_model":         `create table "demo_mode_model" ("id" varchar2(64) not null, "model_key" clob not null, "model_service" varchar2(128), constraint "idx_demo_mode_model_id" primary key ("id"))`,
	"demo_mode_daily_resets":  `create table "demo_mode_daily_resets" ("day" varchar2(16) not null, "token" varchar2(36) not null, "state" varchar2(16) not null, "attempt" number(10, 0) not null, "started_at" timestamp(3) with time zone not null, "updated_at" timestamp(3) with time zone not null, "next_at" timestamp(3) with time zone, "failure" varchar2(4000) check ("failure" is json), constraint "idx_demo_mode_daily_resets_day" primary key ("day"))`,
}

func demoMigration(name, checksum string, tables []demoTable) migration.Migration {
	return migration.Migration{
		Source: migration.Source{PackageName: PackageName, Name: name, Checksum: checksum},
		Up: func(ctx context.Context, conn migration.Conn) error {
			dialect := strings.NewReplacer("@time@", "text", "@json@", "text")
			now := time.Now().UTC()
			var created any = now.UnixMilli()
			statement, options := "CREATE TABLE ", ""
			mysql := mysqlMigration(conn)
			oracle := oracleMigration(conn)
			if oracle {
				dialect = nil
			} else if mysql {
				dialect = strings.NewReplacer("@time@", "datetime(3)", "@json@", "json")
				created = database.UTCDateTime(now.Format(time.RFC3339Nano))
				// Both engines implicitly commit DDL before the migration is recorded.
				statement = "CREATE TABLE IF NOT EXISTS "
				options = " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin"
			} else {
				var trueText string
				if err := conn.QueryRowContext(ctx, "SELECT CAST(TRUE AS text)").Scan(&trueText); err != nil {
					return err
				}
				if trueText == "true" {
					dialect = strings.NewReplacer("@time@", "timestamptz", "@json@", "jsonb")
					created = now
				}
			}
			for _, table := range tables {
				ddl := oracleDemoSchema[table.table]
				if !oracle {
					ddl = fmt.Sprintf("%s%s (%s)%s", statement, table.table, dialect.Replace(table.ddl), options)
				}
				if _, err := conn.ExecContext(ctx, ddl); err != nil {
					return err
				}
				fields := make(map[string]map[string]string)
				for _, field := range strings.Fields(table.fields) {
					key, typ, _ := strings.Cut(field, ":")
					fields[key] = map[string]string{"type": typ}
				}
				document, err := json.Marshal(map[string]any{"version": 1, "name": table.name, "fields": fields})
				if err != nil {
					return err
				}
				insert := `INSERT INTO __nocobase_collection_metadata (name, document, revision, created_at, updated_at) VALUES (?, ?, 1, ?, ?)`
				if oracle {
					insert = `INSERT INTO "__nocobase_collection_metadata" ("name", "document", "revision", "created_at", "updated_at") VALUES (?, ?, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`
					if _, err := conn.ExecContext(ctx, insert, table.name, string(document)); err != nil {
						return err
					}
					continue
				}
				if mysql {
					insert += ` ON DUPLICATE KEY UPDATE name=name`
				}
				if _, err := conn.ExecContext(ctx, insert, table.name, string(document), created, created); err != nil {
					return err
				}
			}
			return invalidateDemoMetadata(ctx, conn)
		},
		Down: func(ctx context.Context, conn migration.Conn) error {
			statement := "DROP TABLE "
			if mysqlMigration(conn) {
				statement = "DROP TABLE IF EXISTS "
			}
			for i := len(tables) - 1; i >= 0; i-- {
				if _, err := conn.ExecContext(ctx, statement+`"`+tables[i].table+`"`); err != nil {
					return err
				}
				if _, err := conn.ExecContext(ctx, `DELETE FROM "__nocobase_collection_metadata" WHERE "name" = ?`, tables[i].name); err != nil {
					return err
				}
			}
			return invalidateDemoMetadata(ctx, conn)
		},
	}
}

func invalidateDemoMetadata(ctx context.Context, conn migration.Conn) error {
	if !oracleMigration(conn) {
		return nil
	}
	_, err := conn.ExecContext(ctx, `MERGE INTO "__nocobase_collection_metadata_cache_8f1e6afc" c USING (SELECT ? v FROM dual) x ON (c."id" = 1)
		WHEN MATCHED THEN UPDATE SET c."version" = x.v WHEN NOT MATCHED THEN INSERT ("id", "version") VALUES (1, x.v)`, uuid.NewString())
	return err
}

func mysqlMigration(conn migration.Conn) bool {
	dialect, ok := conn.(interface{ IsMySQL() bool })
	return ok && dialect.IsMySQL()
}

func oracleMigration(conn migration.Conn) bool {
	dialect, ok := conn.(interface{ IsOracle() bool })
	return ok && dialect.IsOracle()
}
