package tsdatabase

import (
	"context"
	"encoding/json"
	"testing"
)

func TestStockMigrationGrants(t *testing.T) {
	chat := workflowHost{scope: stockBackfills["202612020001_ag_chat_agents"]}
	for _, trial := range []struct{ method, request string }{
		{"select", `{"table":"agModelServices","columns":["apiKeyEncrypted"]}`},
		{"delete", `{"table":"agAgents"}`},
		{"delete", `{"table":"agModelServices","where":[{"field":"name","operator":"=","value":"offline"}]}`},
		{"update", `{"table":"agAgents","where":[{"field":"id","operator":"=","value":"1"}],"rows":[{"revision":2}]}`},
	} {
		if _, err := chat.call(t.Context(), trial.method, json.RawMessage(trial.request)); err == nil || err.Error() != "stock migration query outside granted scope" {
			t.Errorf("%s %s: %v", trial.method, trial.request, err)
		}
	}
	h := workflowHost{scope: stockBackfills["202612180003_add_user_last_disabled_at"]}
	for _, trial := range []struct{ method, request string }{
		{"select", `{"table":"user"}`},
		{"select", `{"table":"user","columns":["email"]}`},
		{"select", `{"table":"user","columns":["id"],"where":[{"or":[{"field":"email","operator":"is not","value":null}]}]}`},
		{"select", `{"table":"user","columns":["id"],"order":[{"field":"email","direction":"asc"}]}`},
		{"select", `{"table":"agRuns","columns":["id"]}`},
		{"update", `{"table":"user","where":[{"field":"id","operator":"=","value":"1"}],"rows":[{"disabledAt":null}]}`},
		{"insert", `{"table":"user","rows":[{"lastDisabledAt":null}]}`},
	} {
		if _, err := h.call(context.Background(), trial.method, json.RawMessage(trial.request)); err == nil || err.Error() != "stock migration query outside granted scope" {
			t.Errorf("%s %s: %v", trial.method, trial.request, err)
		}
	}
}
