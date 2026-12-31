package tsroutes

import (
	"errors"
	"testing"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/tsquery"
)

func TestDemoDatasetGrantBoundary(t *testing.T) {
	owner := &DemoDatasetBinding{root: "deployment.root", Grants: tsquery.Grants{"projects": {Insert: []string{"id"}}}, actions: map[authorization.Check]bool{authorization.ActionAccess("projects", "read"): true}}
	c := datasetCall{owner: owner, op: &demomode.DatasetOperation{ActorID: "operator"}, sets: map[string]bool{"owned": true}, users: map[string]bool{"visitor": true}}
	for _, tc := range []struct{ phase, method, payload string }{
		{"run", "createPermissionSet", `{"key":"deployment.root","title":"x"}`},
		{"run", "createPermissionSet", `{"key":"imported","grants":[{"resource":{"type":"resource","id":"users"},"actions":[{"action":"read"}]}]}`},
		{"run", "createPermissionSet", `{"key":"imported","grants":[{"resource":{"type":"resource","id":"projects"},"actions":[{"action":"manage"}]}]}`},
		{"run", "createAccount", `{"permissionSets":["owned","deployment.root"]}`},
		{"run", "assignPermissionSet", `{"userId":"visitor","permissionSet":"other"}`},
		{"run", "assignPermissionSet", `{"userId":"other","permissionSet":"owned"}`},
		{"run", "track", `{"collection":"@user","key":"id","ids":["visitor"]}`},
		{"run", "track", `{"collection":"projects","key":"other","ids":["1"]}`},
		{"clear", "createAccount", `{"permissionSets":["owned"]}`},
		{"counts", "progress", `{"fraction":1}`},
	} {
		c.method = tc.phase
		if _, err := c.call(t.Context(), "dataset."+tc.method, []byte(tc.payload)); !errors.Is(err, errDatasetAccess) {
			t.Errorf("%s %s: %v", tc.phase, tc.method, err)
		}
	}
}
