package tsdatabase

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/script"
)

type stockAccess struct {
	read, write    []string
	insert, remove bool
}

type stockScope map[string]stockAccess

// Builder calls are bound to the captured operations for each direction. Only
// the original backfill can access these additional columns on the same transaction.
var stockBackfills = map[string]stockScope{
	"202610240020_ag_runner_agents": {
		"agAgents":          {read: []string{"id", "deletedAt", "archivedAt"}, write: []string{"status", "deletedAt", "archivedAt", "updatedAt"}},
		"agRuns":            {read: []string{"status", "agentId"}, write: []string{"status", "failureReason", "failureDetail", "finishedAt", "updatedAt"}},
		"agRunRequests":     {read: []string{"status", "agentId"}, write: []string{"status", "settledAt", "note", "updatedAt"}},
		"agChatPreferences": {read: []string{"defaultAgentId"}, write: []string{"defaultAgentId", "updatedAt"}},
		"agSettings":        {read: []string{"key"}, write: []string{"value", "updatedAt"}},
	},
	"202611210001_ag_settings_grants": {
		"authorizationPermissionSets": {read: []string{"key", "grants"}, write: []string{"grants", "revision", "updatedAt"}},
		"agSettings":                  {read: []string{"key", "value"}, write: []string{"key", "value", "updatedById", "updatedAt"}, insert: true, remove: true},
	},
	"202611220004_api_keys_prefix_exemptions": {
		"authorizationPermissionSets": {read: []string{"key"}},
		"user":                        {read: []string{"id", "kind"}},
		"apiKeySystemKeys":            {read: []string{"identityId"}},
		"apiKeyPrefixExemptions":      {read: []string{"permissionSetKey"}, write: []string{"permissionSetKey", "createdAt"}, insert: true},
	},
	"202612020001_ag_chat_agents": {
		"agModelServices": {read: []string{"name", "title", "enabled", "models", "sort"}},
		"agAgents":        {read: []string{"id", "revision"}, insert: true, remove: true, write: []string{"id", "name", "description", "nameText", "descriptionText", "avatar", "type", "source", "status", "tool", "model", "modelEntries", "instructions", "runnerIds", "actions", "confirmChanges", "access", "ownerUserId", "maxConcurrentRuns", "maxAttempts", "toolPolicy", "chatRoles", "lastClaimAt", "lastReportedAt", "archivedAt", "deletedAt", "revision", "createdAt", "updatedAt"}},
		"agAgentChanges":  {read: []string{"id", "agentId"}, insert: true, remove: true, write: []string{"id", "agentId", "revision", "action", "actorUserId", "changes", "createdAt"}},
	},
	"202609200001_notification_channel_names": {
		"notificationDeliveries": {read: []string{"id", "channel", "channelType"}, write: []string{"channel", "channelName", "channelType"}},
	},
	"202609200003_notification_single_provider": {
		"notificationDeliveries":       {read: []string{"id", "providerType"}, write: []string{"providerName"}},
		"notificationDeliveryAttempts": {read: []string{"id", "providerType"}, write: []string{"providerName"}},
	},
	"202610270001_ag_online_agent": {
		"agConversations": {read: []string{"id", "metadata"}},
	},
	"202612180003_add_user_last_disabled_at": {
		"user": {read: []string{"id", "disabledAt"}, write: []string{"lastDisabledAt"}},
	},
	"202611210001_scheduler_index_occurrences": {
		"schedule_occurrences": {read: []string{"id", "startedAt", "scheduledAt"}, write: []string{"scheduledAt"}},
	},
	"202610090002_ag_create_run_requests": {
		"agRuns": {read: []string{"actorUserId", "requestedByUserId"}, write: []string{"requestedByUserId"}},
	},
	"202610120002_ag_add_queue_entered_at": {
		"agRuns": {read: []string{"id", "status", "createdAt", "availableAt"}, write: []string{"queueEnteredAt"}},
	},
	"202610280001_ag_explicit_runner_tools": {
		"agRegistrationTokens": {read: []string{"enabledTools"}, write: []string{"enabledTools"}},
		"agRunners":            {read: []string{"enabledTools"}, write: []string{"enabledTools"}},
	},
	"202610290001_ag_repair_runner_agents": {
		"agAgents": {read: []string{"id", "source", "tool", "model", "modelEntries", "archivedAt", "deletedAt"}, write: []string{"modelEntries", "archivedAt", "deletedAt", "updatedAt"}},
	},
	"202612090001_config_store": {
		"configMeta": {insert: true, write: []string{"id", "revision", "updatedAt"}},
	},
}

func CaptureStock(ctx context.Context, cmd *exec.Cmd, packages string) ([]byte, error) {
	cmd.Args = append(cmd.Args, "--live", strings.Join(slices.Sorted(maps.Keys(stockBackfills)), ","))
	raw, err := Capture(ctx, cmd)
	if err != nil {
		return nil, err
	}
	var plans []struct {
		Version     int               `json:"version"`
		Dialect     string            `json:"dialect"`
		PackageName string            `json:"packageName"`
		Migrations  []json.RawMessage `json:"migrations"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil {
		return nil, err
	}
	for _, p := range plans {
		for i, entry := range p.Migrations {
			var item struct {
				Name    string `json:"name"`
				Runtime string `json:"runtime"`
			}
			if err := json.Unmarshal(entry, &item); err != nil {
				return nil, err
			}
			if item.Runtime != "stock" {
				continue
			}
			if stockBackfills[item.Name] == nil {
				return nil, fmt.Errorf("unregistered stock backfill %s", item.Name)
			}
			root := filepath.Join(packages, "plugins", strings.TrimPrefix(p.PackageName, "@nocobase/"))
			source := `import task from './database/migrations/` + item.Name + `.ts';
import {runWorkflow} from 'nocobase-tsdatabase:task';
export function run({name,mode}) { if(task.name !== name) throw Error('Mismatched migration'); return runWorkflow(task,mode); }`
			bundle, err := bundleTasks(root, source, map[string]string{
				"nocobase-tsdatabase:task": workflowRuntime,
				"@nocobase/db":             `export const defineMigration = migration => migration;`,
				"node:crypto":              workflowCrypto + `export const randomUUID = () => callHost('uuid', {});`,
			}, nil)
			if err != nil {
				return nil, err
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(entry, &fields); err != nil {
				return nil, err
			}
			fields["callback"], err = json.Marshal(string(bundle))
			if err != nil {
				return nil, err
			}
			p.Migrations[i], err = json.Marshal(fields)
			if err != nil {
				return nil, err
			}
		}
	}
	return json.Marshal(plans)
}

func stockMigration(owner string, item task) (migration.Migration, error) {
	scope := stockBackfills[item.Name]
	if scope == nil || item.Callback == "" || item.Up != nil || item.Down != nil || item.Conditional != "" || item.NonTransactional || item.Irreversible || item.WorkflowUp == nil || item.WorkflowDown == nil {
		return migration.Migration{}, fmt.Errorf("invalid PostgreSQL stock callback %q", item.Name)
	}
	compile := sync.OnceValues(func() (script.HostInstantiator, error) {
		program, err := (moe.Compiler{}).Compile(item.Name+".js", item.Callback, taskExport)
		if err != nil {
			return nil, err
		}
		factory, ok := program.(script.HostInstantiator)
		if !ok {
			return nil, fmt.Errorf("missing host for stock callback %s", item.Name)
		}
		return factory, nil
	})
	bind := func(mode string, ops map[string][]step) migration.Action {
		return func(ctx context.Context, conn migration.Conn) error {
			factory, err := compile()
			if err != nil {
				return err
			}
			return runWorkflow(ctx, conn, factory, "", item.Name, mode, ops, scope)
		}
	}
	return migration.Migration{Source: item.source(owner), Up: bind("up", item.WorkflowUp), Down: bind("down", item.WorkflowDown)}, nil
}

func (s stockScope) allows(method string, req workflowRequest) bool {
	access, ok := s[req.Table]
	if !ok || method == "insert" && !access.insert || method == "update" && (access.insert || len(access.write) == 0) ||
		method == "delete" && (!access.remove || len(req.Where) == 0) || method == "select" && len(req.Columns) == 0 {
		return false
	}
	for _, field := range req.Columns {
		if !slices.Contains(access.read, field) {
			return false
		}
	}
	for _, order := range req.Order {
		if !slices.Contains(access.read, order.Field) {
			return false
		}
	}
	for _, predicate := range req.Where {
		if len(predicate.Or) > 0 {
			for _, part := range predicate.Or {
				if !slices.Contains(access.read, part.Field) {
					return false
				}
			}
		} else if !slices.Contains(access.read, predicate.Field) {
			return false
		}
	}
	for _, row := range req.Rows {
		for field := range row {
			if !slices.Contains(access.write, field) {
				return false
			}
		}
	}
	return true
}
