package host

import (
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/moe"
	"os"
	"testing"
)

func TestAgentPermissions(t *testing.T) {
	source, err := os.ReadFile("../../../../../plugins/app-plugin-agents/shared/access.ts")
	if err != nil {
		t.Fatal(err)
	}
	acl := authorization.New(nil)
	if err := registerAccess(t.Context(), moe.Compiler{}, string(source), acl); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		id, action string
		high       bool
	}{{"agents.workspace", "edit.related", false}, {"agents.workspace", "edit.all", false}, {"agents.services", "manage", true}, {"agents.services", "read", false}, {"agents.mcpClient", "use", false}} {
		opts, ok := acl.LookupAction(authorization.ActionAccess(item.id, item.action))
		if !ok || opts.HighRisk != item.high {
			t.Errorf("incorrect registration for %s/%s", item.id, item.action)
		}
	}
	alias := authorization.Check{Resource: authorization.Resource{Type: "settings", ID: "agents.mcp"}, Action: "use"}
	if _, ok := acl.LookupAction(alias); !ok {
		t.Fatal("missing legacy MCP access")
	}
}
