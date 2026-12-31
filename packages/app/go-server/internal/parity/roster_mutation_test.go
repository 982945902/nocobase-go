package parity

import (
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresRosterMutationParity(t *testing.T) {
	original, native, password := postgresMutationPair(t)
	var want, got map[string]record
	originalOK := t.Run("original", func(t *testing.T) { want = exerciseRosterMutations(t, original, password) })
	nativeOK := t.Run("native", func(t *testing.T) { got = exerciseRosterMutations(t, native, password) })
	if !originalOK || !nativeOK {
		return
	}
	if len(want) != len(got) {
		t.Errorf("compared %d native observations, want %d", len(got), len(want))
	}
	for step, expected := range want {
		actual := got[step]
		if reflect.DeepEqual(actual, expected) {
			continue
		}
		if expected["error"] != nil && actual["error"] != nil {
			expected, actual = mutationObject(t, expected, "error"), mutationObject(t, actual, "error")
		}
		var fields []string
		for field, value := range expected {
			if candidate, ok := actual[field]; !ok || !reflect.DeepEqual(value, candidate) {
				fields = append(fields, field)
			}
		}
		for field := range actual {
			if _, ok := expected[field]; !ok && !slices.Contains(fields, field) {
				fields = append(fields, field)
			}
		}
		slices.Sort(fields)
		t.Errorf("%s differs from the original in %v", step, fields)
	}
}

func exerciseRosterMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const (
		coding       = "agents/runnerAgents"
		chat         = "agents/chatAgents"
		settings     = "settings/agents"
		role         = "parity-roster-read"
		serviceTitle = "Parity Roster Catalog"
	)
	observations := map[string]record{}
	request := func(app testApp, step, method, path string, body record, status int) record {
		t.Helper()
		return mutationRequest(t, app, step, method, path, body, "", "", status)
	}
	login := func(app testApp, username string) {
		t.Helper()
		request(app, "sign in "+username, http.MethodPost, "auth/sign-in/username", record{"username": username, "password": password}, 200)
	}
	login(admin, "parityroot")
	createUser := func(username string) (testApp, string) {
		t.Helper()
		key := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
		user := mutationObject(t, mutationRequest(t, admin, "create "+username, http.MethodPost, "users", record{
			"username": username, "name": username, "email": username + "@example.test", "password": password,
		}, key, "", 201), "data")
		app := newTestApp(t, admin.url)
		login(app, username)
		return app, mutationString(t, user, "id")
	}
	member, _ := createUser("parityrostermember")
	reader, readerID := createUser("parityrosterreader")
	const permissionSets = "authorization/permissionSets"
	mutationRequest(t, admin, "create roster read role", http.MethodPost, permissionSets, record{
		"key": role, "title": "Parity roster reader", "grants": []any{record{
			"resource": record{"type": "resource", "id": "agents.agents"}, "actions": []any{record{"action": "read"}},
		}},
	}, fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()), "", 201)
	request(admin, "assign roster read role", http.MethodPost, permissionSets+"/"+role+"/assignments", record{
		"id": "parity-roster-reader-assignment", "subject": record{"type": "user", "id": readerID},
	}, 201)

	refuse := func(app testApp, step, method, path string, body record, status int, reason string) {
		t.Helper()
		response := request(app, step, method, path, body, status)
		problem := mutationObject(t, response, "error")
		if problem["reason"] != reason || problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
			t.Fatalf("%s: expected structured %s error, got reason %v", step, reason, problem["reason"])
		}
		mutationString(t, problem, "message")
		observations[step] = response
	}
	assertFields := func(step string, value, fields record) {
		t.Helper()
		for field, expected := range fields {
			if actual, ok := value[field]; !ok || !reflect.DeepEqual(actual, expected) {
				t.Errorf("%s: unexpected %s", step, field)
			}
		}
	}
	definition := func(step string, value, fields record) record {
		t.Helper()
		assertFields(step, value, fields)
		normalized := record{}
		for key, item := range value {
			switch key {
			case "createdAt", "updatedAt", "lastReportedAt":
				if item == nil && key == "lastReportedAt" {
					normalized[key] = nil
					continue
				}
				stamp := mutationString(t, value, key)
				if _, err := time.Parse(time.RFC3339Nano, stamp); err != nil {
					t.Fatalf("%s: expected timestamp in %s", step, key)
				}
				normalized[key] = true
			default:
				normalized[key] = item
			}
		}
		observations[step] = normalized
		return value
	}
	read := func(app testApp, step, id string, fields record) record {
		t.Helper()
		return definition(step, mutationObject(t, request(app, step, http.MethodGet, settings+"/"+id, nil, 200), "data"), fields)
	}
	list := func(app testApp, step, path string) (record, []any) {
		t.Helper()
		response := request(app, step, http.MethodGet, path, nil, 200)
		items, ok := response["data"].([]any)
		if !ok {
			t.Fatalf("%s: expected list", step)
		}
		return response, items
	}
	visible := func(app testApp, step, path, id string, want bool) {
		t.Helper()
		response, items := list(app, step, path)
		assertFields(step, mutationObject(t, response, "meta"), record{"total": float64(len(items))})
		for _, item := range items {
			if value, ok := item.(record); ok && value["id"] == id {
				if !want {
					t.Fatalf("%s: unexpected agent in list", step)
				}
				return
			}
		}
		if want {
			t.Fatalf("%s: expected agent in list", step)
		}
	}
	history := func(step, id string, actions ...string) {
		t.Helper()
		response, items := list(admin, step, "agents/"+id+"/history")
		if len(items) != len(actions) {
			t.Fatalf("%s: got %d revisions, want %d", step, len(items), len(actions))
		}
		var actor string
		for i, item := range items {
			change, ok := item.(record)
			if !ok {
				t.Fatalf("%s: expected revision object", step)
			}
			assertFields(step, change, record{"agentId": id, "action": actions[i], "revision": float64(len(actions) - i)})
			mutationString(t, change, "id")
			if _, err := time.Parse(time.RFC3339Nano, mutationString(t, change, "createdAt")); err != nil {
				t.Fatalf("%s: invalid change timestamp", step)
			}
			if userID := mutationString(t, change, "actorUserId"); i == 0 {
				actor = userID
			} else if userID != actor {
				t.Fatalf("%s: inconsistent change actor", step)
			}
			delete(change, "id")
			delete(change, "createdAt")
			delete(change, "actorUserId")
		}
		observations[step] = response
	}

	codingInput := record{"tool": "codex", "model": "gpt-5.4-latest", "displayModel": "Parity [Coding]", "description": "  Reviews local changes  "}
	refuse(member, "member cannot create a Coding Agent", http.MethodPost, coding, codingInput, 403, "FORBIDDEN")
	refuse(member, "member cannot read agent settings", http.MethodGet, settings, nil, 403, "FORBIDDEN")
	refuse(admin, "unsupported coding effort", http.MethodPost, coding, record{"tool": "codex", "model": "gpt-5.4", "effort": "bogus"}, 400, "INVALID_REQUEST")
	refuse(admin, "unknown coding action", http.MethodPost, coding, record{"tool": "codex", "model": "gpt-5.4", "actions": []any{"parity.missing/view"}}, 403, "FORBIDDEN")
	codingCreated := definition("created Coding Agent", mutationObject(t, request(admin, "create Coding Agent", http.MethodPost, coding, codingInput, 201), "data"), record{
		"revision": float64(1), "source": "runner", "status": "enabled", "description": "Reviews local changes", "model": "gpt-5.4-latest", "name": "Codex · Parity (Coding)",
	})
	codingID := url.PathEscape(mutationString(t, codingCreated, "id"))
	codingPath := "agents/" + codingID
	visible(admin, "Coding Agent is listed in settings", settings, codingID, true)
	read(reader, "reader sees persisted Coding Agent", codingID, record{"revision": float64(1), "canDelete": false})
	refuse(reader, "reader cannot patch Coding Agent", http.MethodPatch, codingPath, record{"expectedRevision": 1, "enabled": false}, 403, "FORBIDDEN")
	refuse(admin, "duplicate Coding Agent", http.MethodPost, coding, codingInput, 400, "INVALID_REQUEST")
	refuse(admin, "Coding Agent rejects web search setting", http.MethodPatch, codingPath, record{"expectedRevision": 1, "webSearch": false}, 400, "INVALID_REQUEST")
	refuse(admin, "unsupported effort precedes incompatible coding setting", http.MethodPatch, codingPath, record{"expectedRevision": 1, "webSearch": false, "effort": "bogus"}, 400, "INVALID_REQUEST")
	refuse(admin, "Coding Agent cannot be deleted", http.MethodDelete, codingPath, nil, 400, "INVALID_REQUEST")
	definition("updated Coding Agent", mutationObject(t, request(admin, "patch Coding Agent", http.MethodPatch, codingPath, record{
		"expectedRevision": 1, "name": "  Parity Reviewer  ", "description": "  Reviews patches  ", "permissionMode": "plan", "effort": "high",
	}, 200), "data"), record{"revision": float64(2), "name": "Parity Reviewer", "description": "Reviews patches", "toolPolicy": record{"permissionMode": "plan"}})
	refuse(admin, "stale Coding Agent revision", http.MethodPatch, codingPath, record{"expectedRevision": 1, "name": "Stale edit"}, 409, "REVISION_CONFLICT")
	definition("unchanged Coding Agent patch", mutationObject(t, request(admin, "no-op Coding Agent patch", http.MethodPatch, codingPath, record{"expectedRevision": 2, "name": "Parity Reviewer"}, 200), "data"), record{"revision": float64(2)})
	request(admin, "disable Coding Agent and reset its name", http.MethodPatch, codingPath, record{"expectedRevision": 2, "enabled": false, "name": "  "}, 200)
	read(admin, "disabled Coding Agent remains in settings", codingID, record{"revision": float64(3), "name": "Codex · GPT-5.4", "description": "Reviews patches", "status": "disabled"})
	history("Coding Agent revision history", codingID, "disabled", "updated", "created")

	// This creates a local catalog record only. No model checks or generation are requested.
	service := mutationObject(t, request(admin, "create local model catalog", http.MethodPost, "agents/services", record{
		"title": serviceTitle, "provider": "ollama", "baseUrl": "http://127.0.0.1:1", "models": []any{
			record{"value": "parity-chat", "label": "Roster Chat", "kind": "chat"},
			record{"value": "parity-other", "label": "Roster Other", "kind": "chat"},
		},
	}, 201), "data")
	serviceID := mutationString(t, service, "name")
	chatInput := func(service string, entries ...any) record { return record{"modelService": service, "agents": entries} }
	mainModel := record{"model": "parity-chat", "description": "  Answers roster questions  ", "chatRoles": []any{role}}
	otherModel := record{"model": "  parity-other  ", "actions": []any{}}
	refuse(admin, "missing model catalog precedes duplicates", http.MethodPost, chat, chatInput("missing-parity-catalog", mainModel, mainModel), 400, "INVALID_REQUEST")
	refuse(admin, "chat model listed twice", http.MethodPost, chat, chatInput(serviceID, mainModel, record{"model": "  parity-chat  "}), 400, "INVALID_REQUEST")
	refuse(admin, "unknown model precedes later duplicates", http.MethodPost, chat, chatInput(serviceID, record{"model": "missing-parity-model"}, mainModel, mainModel), 400, "INVALID_REQUEST")
	refuse(admin, "unknown model in chat batch", http.MethodPost, chat, chatInput(serviceID, mainModel, record{"model": "missing-parity-model"}), 400, "INVALID_REQUEST")
	refuse(reader, "reader cannot create Chat Agent", http.MethodPost, chat, chatInput(serviceID, mainModel), 403, "FORBIDDEN")
	createChat := func(step string, model record, fields record) record {
		t.Helper()
		response := request(admin, step, http.MethodPost, chat, chatInput("  "+serviceID+"  ", model), 201)
		assertFields(step, mutationObject(t, response, "meta"), record{"total": float64(1)})
		items, ok := response["data"].([]any)
		if !ok || len(items) != 1 {
			t.Fatalf("%s: expected one created Chat Agent", step)
		}
		return definition(step, mutationObject(t, record{"item": items[0]}, "item"), fields)
	}
	chatCreated := createChat("created Chat Agent", mainModel, record{"revision": float64(1), "source": "service", "description": "Answers roster questions", "chatRoles": []any{role}})
	chatID := url.PathEscape(mutationString(t, chatCreated, "id"))
	chatPath := "agents/" + chatID
	refuse(admin, "existing Chat Agent rolls back the batch", http.MethodPost, chat, chatInput(serviceID, otherModel, mainModel), 400, "INVALID_REQUEST")
	other := createChat("created Chat Agent after the batch rollback", otherModel, record{"revision": float64(1), "model": "parity-other", "actionScope": "custom", "actions": []any{}})
	otherID := url.PathEscape(mutationString(t, other, "id"))
	read(admin, "manager sees persisted Chat Agent", chatID, record{"revision": float64(1), "canDelete": true, "chatRoles": []any{role}})
	read(reader, "reader sees persisted Chat Agent", chatID, record{"revision": float64(1), "canDelete": false, "chatRoles": []any{role}})
	visible(member, "member cannot list the restricted Chat Agent", "agents", chatID, false)
	visible(member, "member can list open Chat Agent", "agents", otherID, true)
	visible(reader, "role member can list restricted Chat Agent", "agents", chatID, true)
	refuse(member, "restricted Chat Agent is hidden by ID", http.MethodGet, chatPath, nil, 404, "AGENT_NOT_FOUND")
	refuse(reader, "reader cannot delete Chat Agent", http.MethodDelete, chatPath, nil, 403, "FORBIDDEN")
	refuse(admin, "Chat Agent rejects coding permissions", http.MethodPatch, chatPath, record{"expectedRevision": 1, "permissionMode": "plan"}, 400, "INVALID_REQUEST")
	refuse(admin, "restricted Chat Agent cannot become team default", http.MethodPatch, "agents/chatSettings", record{"defaultAgentId": chatID}, 400, "INVALID_REQUEST")
	request(admin, "open Chat Agent to everyone", http.MethodPatch, chatPath, record{
		"expectedRevision": 1, "chatRoles": nil, "webSearch": false, "effort": "low", "description": "  ",
	}, 200)
	read(admin, "persisted Chat Agent settings after patch", chatID, record{
		"revision": float64(2), "description": nil, "chatRoles": nil,
		"chat": record{"modelService": serviceID, "model": "parity-chat", "effort": "low", "webSearch": false},
	})
	opened := mutationObject(t, request(member, "unrestricted Chat Agent is visible by ID", http.MethodGet, chatPath, nil, 200), "data")
	assertFields("unrestricted Chat Agent is visible by ID", opened, record{"id": chatID, "description": nil})
	observations["unrestricted Chat Agent is visible by ID"] = opened
	request(admin, "set open Chat Agent as team default", http.MethodPatch, "agents/chatSettings", record{"defaultAgentId": chatID}, 200)
	refuse(admin, "team default cannot be restricted", http.MethodPatch, chatPath, record{"expectedRevision": 2, "chatRoles": []any{role}}, 400, "INVALID_REQUEST")
	refuse(admin, "team default cannot be deleted", http.MethodDelete, chatPath, nil, 400, "INVALID_REQUEST")
	read(admin, "team default stays open and unchanged", chatID, record{"revision": float64(2), "status": "enabled", "chatRoles": nil})
	defaultSettings := func(step string, id any) {
		t.Helper()
		response := request(reader, step, http.MethodGet, settings+"/chatSettings", nil, 200)
		assertFields(step, mutationObject(t, response, "data"), record{"defaultAgentId": id})
		observations[step] = response
	}
	defaultSettings("team default survives rejected changes", chatID)
	request(admin, "clear team default", http.MethodPatch, "agents/chatSettings", record{"defaultAgentId": nil}, 200)
	defaultSettings("team default is cleared", nil)
	history("Chat Agent history before deletion", chatID, "updated", "created")
	request(admin, "delete Chat Agent", http.MethodDelete, chatPath, nil, 204)
	refuse(admin, "deleted Chat Agent disappears from settings", http.MethodGet, settings+"/"+chatID, nil, 404, "AGENT_NOT_FOUND")
	refuse(admin, "repeated Chat Agent delete", http.MethodDelete, chatPath, nil, 404, "AGENT_NOT_FOUND")
	visible(member, "deleted Chat Agent disappears from discovery", "agents", chatID, false)
	visible(admin, "deleted Chat Agent disappears from settings list", settings, chatID, false)
	read(admin, "unrelated Chat Agent survives deletion", otherID, record{"revision": float64(1), "status": "enabled"})
	createChat("restored Chat Agent", mainModel, record{"id": chatID, "revision": float64(4), "chatRoles": []any{role}})
	read(admin, "persisted restored Chat Agent", chatID, record{"revision": float64(4), "status": "enabled", "description": "Answers roster questions"})
	history("Chat Agent history after restore", chatID, "created", "archived", "updated", "created")
	return observations
}
