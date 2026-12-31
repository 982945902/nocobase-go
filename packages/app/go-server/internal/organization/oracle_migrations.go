package organization

// oracleSchemaDDL preserves the original Oracle collection builder's columns,
// constraints, and indexes.
var oracleSchemaDDL = map[string][]string{
	"organization_departments": {
		`create table "organization_departments" ("id" varchar2(36), "name" varchar2(100) not null, "parent_id" varchar2(36) null, "sort" number(10, 0) default '0' not null, "status" varchar2(16) default 'active' not null, "created_at" timestamp(3) with time zone not null, "updated_at" timestamp(3) with time zone not null)`,
		`alter table "organization_departments" add constraint "idx_organization_departments_id" primary key ("id")`,
		`alter table "organization_departments" add constraint "org_departments_parent_fk" foreign key ("parent_id") references "organization_departments" ("id")`,
		`create index "org_departments_parent_idx" on "organization_departments" ("parent_id")`,
	},
	"organization_positions": {
		`create table "organization_positions" ("id" varchar2(36), "department_id" varchar2(36) not null, "name" varchar2(100) not null, "is_head" number(1, 0) default '0' not null check ("is_head" in ('0', '1')), "is_default" number(1, 0) default '0' not null check ("is_default" in ('0', '1')), "sort" number(10, 0) default '0' not null, "status" varchar2(16) default 'active' not null, "created_at" timestamp(3) with time zone not null, "updated_at" timestamp(3) with time zone not null)`,
		`alter table "organization_positions" add constraint "idx_organization_positions_id" primary key ("id")`,
		`alter table "organization_positions" add constraint "org_positions_department_fk" foreign key ("department_id") references "organization_departments" ("id")`,
		`create index "org_positions_department_idx" on "organization_positions" ("department_id")`,
	},
	"organization_assignments": {
		`create table "organization_assignments" ("id" varchar2(36), "user_id" varchar2(64) not null, "position_id" varchar2(36) not null, "is_primary" number(1, 0) default '0' not null check ("is_primary" in ('0', '1')), "start_date" date not null, "end_date" date null, "status" varchar2(16) default 'active' not null, "created_at" timestamp(3) with time zone not null, "updated_at" timestamp(3) with time zone not null)`,
		`alter table "organization_assignments" add constraint "idx_organization_assignments_id" primary key ("id")`,
		`alter table "organization_assignments" add constraint "org_assignments_user_fk" foreign key ("user_id") references "user" ("id")`,
		`alter table "organization_assignments" add constraint "org_assignments_position_fk" foreign key ("position_id") references "organization_positions" ("id")`,
		`create index "org_assignments_user_idx" on "organization_assignments" ("user_id")`,
		`create index "org_assignments_position_idx" on "organization_assignments" ("position_id")`,
		`create index "org_assignments_active_idx" on "organization_assignments" ("status", "position_id")`,
	},
	"organization_write_lock": {
		`create table "organization_write_lock" ("id" number(10, 0))`,
		`alter table "organization_write_lock" add constraint "idx_organization_write_lock_id" primary key ("id")`,
	},
	"organization_revision": {
		`create table "organization_revision" ("id" number(10, 0), "revision" varchar2(36) not null)`,
		`alter table "organization_revision" add constraint "idx_organization_revision_id" primary key ("id")`,
	},
}
