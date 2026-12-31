package tsrepository_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"nocobase.local/server/internal/collection"
)

func fixture(t *testing.T) (func(string, string) (*collection.Collection, error), *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "example.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
CREATE TABLE __nocobase_collection_metadata (name TEXT PRIMARY KEY, document TEXT NOT NULL, revision INTEGER NOT NULL);
CREATE TABLE repository_example_customers (id TEXT PRIMARY KEY, name TEXT, company TEXT, email TEXT, status TEXT);
CREATE TABLE repository_example_contacts (id TEXT PRIMARY KEY, name TEXT, email TEXT, phone TEXT, customer_id TEXT);
CREATE TABLE repository_example_products (id TEXT PRIMARY KEY, name TEXT, sku TEXT UNIQUE, unit_price_cents INTEGER);
CREATE TABLE repository_example_orders (id TEXT PRIMARY KEY, number TEXT UNIQUE, status TEXT, customer_id TEXT, version INTEGER NOT NULL);
CREATE TABLE repository_example_order_items (id TEXT PRIMARY KEY, quantity INTEGER, unit_price_cents INTEGER, order_id TEXT, product_id TEXT);
CREATE TABLE repository_example_atomic_counters (id TEXT PRIMARY KEY, name TEXT, value INTEGER);
CREATE TABLE repository_example_relation_users (id TEXT PRIMARY KEY, name TEXT NOT NULL, email TEXT NOT NULL UNIQUE);
CREATE TABLE repository_example_relation_project_profiles (id TEXT PRIMARY KEY, summary TEXT NOT NULL, project_id TEXT UNIQUE);
CREATE TABLE repository_example_relation_tasks (id TEXT PRIMARY KEY, title TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'draft', points INTEGER NOT NULL DEFAULT 0, project_id TEXT, assignee_id TEXT, private_note TEXT);
CREATE TABLE repository_example_relation_tags (id TEXT PRIMARY KEY, label TEXT NOT NULL UNIQUE);
CREATE TABLE repository_example_relation_project_tags (project_id TEXT NOT NULL, tag_id TEXT NOT NULL, role TEXT, internal_flag TEXT, UNIQUE(project_id, tag_id));
CREATE TABLE repository_example_relation_projects (id TEXT PRIMARY KEY, name TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'draft', owner_id TEXT);
CREATE TABLE repository_example_find_many_records (id TEXT PRIMARY KEY, sequence INTEGER NOT NULL UNIQUE, title TEXT NOT NULL, category TEXT NOT NULL, description TEXT NOT NULL);
INSERT INTO __nocobase_collection_metadata VALUES
 ('repositoryExampleCustomers','{"version":1,"name":"repositoryExampleCustomers"}',1),
 ('repositoryExampleContacts','{"version":1,"name":"repositoryExampleContacts","relations":{"customer":{"type":"belongsTo","target":"repositoryExampleCustomers","foreignKey":"customerId"}}}',1),
 ('repositoryExampleProducts','{"version":1,"name":"repositoryExampleProducts"}',1),
 ('repositoryExampleOrders','{"version":1,"name":"repositoryExampleOrders","optimisticLock":{"field":"version","strategy":"increment"},"relations":{"customer":{"type":"belongsTo","target":"repositoryExampleCustomers","foreignKey":"customerId"},"items":{"type":"hasMany","target":"repositoryExampleOrderItems","foreignKey":"orderId"}}}',1),
 ('repositoryExampleOrderItems','{"version":1,"name":"repositoryExampleOrderItems","relations":{"order":{"type":"belongsTo","target":"repositoryExampleOrders","foreignKey":"orderId"},"product":{"type":"belongsTo","target":"repositoryExampleProducts","foreignKey":"productId"}}}',1),
 ('repositoryExampleAtomicCounters','{"version":1,"name":"repositoryExampleAtomicCounters"}',1),
 ('repositoryExampleRelationUsers','{"version":1,"name":"repositoryExampleRelationUsers"}',1),
 ('repositoryExampleRelationProjectProfiles','{"version":1,"name":"repositoryExampleRelationProjectProfiles"}',1),
 ('repositoryExampleRelationTasks','{"version":1,"name":"repositoryExampleRelationTasks","relations":{"assignee":{"type":"belongsTo","target":"repositoryExampleRelationUsers","foreignKey":"assigneeId"}}}',1),
 ('repositoryExampleRelationTags','{"version":1,"name":"repositoryExampleRelationTags"}',1),
 ('repositoryExampleRelationProjectTags','{"version":1,"name":"repositoryExampleRelationProjectTags"}',1),
 ('repositoryExampleRelationProjects','{"version":1,"name":"repositoryExampleRelationProjects","relations":{"owner":{"type":"belongsTo","target":"repositoryExampleRelationUsers","foreignKey":"ownerId"},"profile":{"type":"hasOne","target":"repositoryExampleRelationProjectProfiles","foreignKey":"projectId"},"tasks":{"type":"hasMany","target":"repositoryExampleRelationTasks","foreignKey":"projectId"},"tags":{"type":"belongsToMany","target":"repositoryExampleRelationTags","through":"repositoryExampleRelationProjectTags","foreignKey":"projectId","otherKey":"tagId"}}}',1),
 ('repositoryExampleFindManyRecords','{"version":1,"name":"repositoryExampleFindManyRecords"}',1);
INSERT INTO repository_example_relation_users VALUES ('u','User','user@example.test');
INSERT INTO repository_example_relation_tags VALUES ('tag','Tag');`)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := collection.Load(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	return func(connection, logical string) (*collection.Collection, error) {
		if connection != "" {
			return nil, fmt.Errorf("unknown connection %q", connection)
		}
		c, ok := catalog.Lookup(logical)
		if !ok {
			return nil, fmt.Errorf("unknown collection %q", logical)
		}
		return c, nil
	}, db
}
