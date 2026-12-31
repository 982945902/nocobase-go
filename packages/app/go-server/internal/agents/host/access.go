package host

import (
	"context"
	"encoding/json"
	"fmt"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/script"
	"os"
	"path/filepath"
)

func RegisterAccess(ctx context.Context, c script.Compiler, dir string, acl *authorization.Service) error {
	data, err := os.ReadFile(filepath.Join(dir, "agents-access.ts"))
	if err != nil {
		return err
	}
	return registerAccess(ctx, c, string(data), acl)
}

func registerAccess(ctx context.Context, c script.Compiler, source string, acl *authorization.Service) error {
	p, err := c.Compile("agents-access.ts", source+`
export function permissions() {
 const actions = [];
 for(const [id,names] of Object.entries(SETTINGS_ACTIONS)) {
   for(const action of names) actions.push({id,action,page:SETTINGS_PAGES[id],risk:ACTION_RISKS[id+'/'+action]});
 }
 for(const {business,key} of BUSINESS_KEYS) {
   for(const {name} of levelActionsOf(key)) actions.push({id:business,action:name,risk:ACTION_RISKS[business+'/'+name]});
 }
 return actions;
}`, "permissions")
	if err != nil {
		return err
	}
	result, err := p.Call(ctx, []byte("null"))
	if err != nil {
		return err
	}
	var actions []struct{ ID, Action, Page, Risk string }
	if err := json.Unmarshal(result, &actions); err != nil {
		return err
	}
	if len(actions) == 0 {
		return fmt.Errorf("Agents module declared no actions")
	}
	pages := map[string]bool{}
	for _, a := range actions {
		opts := authorization.ActionOptions{CredentialAllowed: true, HighRisk: a.Risk == "high"}
		var alias authorization.Resource
		switch {
		case a.Page != "":
			if !pages[a.Page] {
				if err := acl.Register(authorization.PageAccess(a.Page), authorization.ActionOptions{}); err != nil {
					return err
				}
				pages[a.Page] = true
			}
			alias = authorization.Resource{Type: "settings", ID: a.ID}
		case a.ID == "agents.workspace":
			alias = authorization.Resource{Type: "agents", ID: "agents.agents"}
		case a.ID == "agents.mcpClient":
			alias = authorization.Resource{Type: "settings", ID: "agents.mcp"}
		}
		if alias.ID != "" {
			opts.Aliases = []authorization.Check{{Resource: alias, Action: a.Action}}
		}
		if err := acl.Register(authorization.ActionAccess(a.ID, a.Action), opts); err != nil {
			return err
		}
	}
	return nil
}
