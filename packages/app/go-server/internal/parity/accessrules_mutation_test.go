package parity

import (
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresAccessRulesMutationParity(t *testing.T) {
	for _, plugin := range []string{"default-access", "sharing-rules", "restriction-rules"} {
		requirePairedPlugin(t, os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST"), "@nocobase/app-plugin-authz-"+plugin)
	}
	original, native, password := postgresMutationPair(t)
	var want, got map[string]record
	t.Run("original", func(t *testing.T) { want = exerciseAccessRuleMutations(t, original, password) })
	t.Run("native", func(t *testing.T) { got = exerciseAccessRuleMutations(t, native, password) })
	if want == nil || got == nil {
		return
	}
	if len(want) != len(got) {
		t.Fatal("different numbers of rule errors")
	}
	for step, expected := range want {
		actual := got[step]
		if reflect.DeepEqual(actual, expected) {
			continue
		}
		expectedProblem, actualProblem := mutationObject(t, expected, "error"), mutationObject(t, actual, "error")
		var fields []string
		for field, value := range expectedProblem {
			if !reflect.DeepEqual(value, actualProblem[field]) {
				fields = append(fields, field)
			}
		}
		for field := range actualProblem {
			if _, exists := expectedProblem[field]; !exists {
				fields = append(fields, field)
			}
		}
		slices.Sort(fields)
		t.Errorf("%s: structured error differs in fields %v", step, fields)
	}
}

func exerciseAccessRuleMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const (
		defaults       = "authorization/defaultAccess"
		sharing        = "authorization/sharingRules"
		restrictions   = "authorization/restrictionRules"
		permissionSets = "authorization/permissionSets"
		setKey         = "parity-rule-reader"
	)
	operationKey := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	call := func(step, method, path string, body record, status int) record {
		t.Helper()
		key := ""
		if method != http.MethodGet {
			key = operationKey()
		}
		return mutationRequest(t, admin, step, method, path, body, key, "", status)
	}
	signIn := func(client testApp, username string) {
		t.Helper()
		mutationRequest(t, client, "sign in "+username, http.MethodPost, "auth/sign-in/username",
			record{"username": username, "password": password}, "", "", http.StatusOK)
	}
	signIn(admin, "parityroot")
	createUser := func(suffix string) string {
		t.Helper()
		username := "parityrule" + suffix
		data := mutationObject(t, call("create user "+suffix, http.MethodPost, "users", record{
			"username": username, "name": "Parity Rule " + suffix, "email": username + "@example.test", "password": password,
		}, http.StatusCreated), "data")
		return mutationString(t, data, "id")
	}
	readerID, peerID, targetID := createUser("reader"), createUser("peer"), createUser("target")
	reader, peer, target := newTestApp(t, admin.url), newTestApp(t, admin.url), newTestApp(t, admin.url)
	signIn(reader, "parityrulereader")
	signIn(peer, "parityrulepeer")
	signIn(target, "parityruletarget")
	users := record{"type": "resource", "id": "users"}
	userTable := record{"type": "database.collection", "id": "user"}
	subject := func(id string) record { return record{"type": "user", "id": id} }
	call("create self-only grant", http.MethodPost, permissionSets, record{"key": setKey, "grants": []any{record{
		"resource": users, "actions": []any{record{"action": "view", "policy": record{
			"type": "composite", "scopes": record{"user": "users.self"},
		}}},
	}}}, http.StatusCreated)
	for _, id := range []string{readerID, peerID} {
		mutationRequest(t, admin, "assign self-only grant", http.MethodPost, permissionSets+"/"+setKey+"/assignments",
			record{"subject": subject(id)}, "", "", http.StatusCreated)
	}
	problems := make(map[string]record)
	checkProblem := func(step string, response record, status int, reason, domain string, localIDs ...string) {
		t.Helper()
		problem := mutationObject(t, response, "error")
		if problem["reason"] != reason || problem["domain"] != domain || problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
			t.Errorf("%s: expected %s/%s, got %v/%v", step, domain, reason, problem["domain"], problem["reason"])
		}
		// User IDs differ across databases. Replace those IDs wherever they occur in the structured envelope.
		for _, id := range localIDs {
			normalizeAccessRuleError(response, id)
		}
		mutationString(t, problem, "message")
		problems[step] = response
	}
	refuse := func(step, method, path string, body record, status int, reason, domain string, localIDs ...string) {
		t.Helper()
		checkProblem(step, call(step, method, path, body, status), status, reason, domain, localIDs...)
	}
	for _, base := range []string{defaults, sharing, restrictions} {
		options := mutationObject(t, call(base+" options", http.MethodGet, base+"/options", nil, http.StatusOK), "data")
		collections, _ := options["collections"].([]any)
		if !slices.ContainsFunc(collections, func(raw any) bool { item, _ := raw.(record); return item["name"] == "user" }) {
			t.Errorf("%s: user collection missing from rule options", base)
		}
		records := call(base+" record picker", http.MethodGet, base+"/records/user?page=1&pageSize=1", nil, http.StatusOK)
		rows, _ := records["data"].([]any)
		meta := mutationObject(t, records, "meta")
		total, _ := meta["total"].(float64)
		if len(rows) != 1 || total < 3 || meta["pageSize"] != float64(1) {
			t.Errorf("%s: wrong record picker page", base)
		}
		refuse(base+" unknown collection", http.MethodGet, base+"/records/missingCollection", nil, http.StatusNotFound, "COLLECTION_NOT_FOUND", "authorization")
		checkProblem(base+" picker access denied", mutationRequest(t, reader, base+" denied", http.MethodGet, base+"/records/user", nil, "", "", http.StatusForbidden), http.StatusForbidden, "AUTHORIZATION_DENIED", "authorization")
		if base == defaults {
			continue
		}
		path := base + "/subjects/user"
		page := call(base+" search subjects", http.MethodGet, path+"?q=parityrulepeer&page=1&pageSize=1", nil, http.StatusOK)
		if mutationObject(t, page, "meta")["total"] != float64(1) {
			t.Errorf("%s: unfiltered subject list", base)
		}
		resolved := call(base+" resolve subjects", http.MethodPost, path+"/resolve", record{"ids": []any{peerID, "unknown-id"}}, http.StatusOK)
		for _, result := range []record{page, resolved} {
			subjects, _ := result["data"].([]any)
			if len(subjects) != 1 {
				t.Fatalf("%s: unexpected number of subject matches", base)
			}
			subject, _ := subjects[0].(record)
			if subject["id"] != peerID || subject["title"] != "Parity Rule peer" {
				t.Errorf("%s: subject directory returned the wrong user", base)
			}
		}
		refuse(base+" unknown directory", http.MethodGet, base+"/subjects/unknown", nil, http.StatusNotFound, "UNKNOWN_SUBJECT_TYPE", "authorization")
	}
	assertView := func(step string, client testApp, ids ...string) {
		t.Helper()
		response := mutationRequest(t, client, step, http.MethodGet, "users?q=Parity%20Rule", nil, "", "", http.StatusOK)
		items, ok := response["data"].([]any)
		if !ok || len(items) != len(ids) || mutationObject(t, response, "meta")["total"] != float64(len(ids)) {
			t.Errorf("%s: expected %d visible users", step, len(ids))
			return
		}
		visible := make([]string, 0, len(items))
		for _, item := range items {
			user, ok := item.(record)
			if !ok {
				t.Fatalf("%s: expected a user object", step)
			}
			visible = append(visible, mutationString(t, user, "id"))
		}
		slices.Sort(visible)
		slices.Sort(ids)
		if !slices.Equal(visible, ids) {
			t.Errorf("%s: unexpected visible users", step)
		}
	}
	assertList := func(step, path string, expected ...record) {
		t.Helper()
		response := call(step, http.MethodGet, path, nil, http.StatusOK)
		items, ok := response["data"].([]any)
		if !ok || len(items) != len(expected) || mutationObject(t, response, "meta")["total"] != float64(len(expected)) {
			t.Errorf("%s: expected %d persisted rules", step, len(expected))
			return
		}
		for index, item := range items {
			if !reflect.DeepEqual(item, expected[index]) {
				t.Errorf("%s: persisted rule %d differs from its expected record", step, index)
			}
		}
	}
	assertRule := func(step string, response, expected record) {
		t.Helper()
		if !reflect.DeepEqual(mutationObject(t, response, "data"), expected) {
			t.Errorf("%s: returned rule differs from its expected record", step)
		}
	}
	selection := func(ids ...any) record { return record{"type": "records", "ids": append([]any{}, ids...)} }
	view := func(selected record) []any {
		return []any{record{"action": "view", "scopeKey": "user", "selection": selected}}
	}
	read := func(selected record) []any { return []any{record{"action": "read", "selection": selected}} }

	assertView("reader starts with self scope", reader, readerID)
	assertView("peer starts with self scope", peer, peerID)
	defaultRule := record{"key": "baseline", "resource": users, "actions": view(selection(peerID))}
	checkProblem("reader cannot administer defaults", mutationRequest(t, reader, "reader cannot administer defaults", http.MethodPost,
		defaults, defaultRule, operationKey(), "", http.StatusForbidden), http.StatusForbidden, "AUTHORIZATION_DENIED", "authorization")
	checkProblem("default create needs receipt", mutationRequest(t, admin, "default create needs receipt", http.MethodPost,
		defaults, defaultRule, "", "", http.StatusBadRequest), http.StatusBadRequest, "OPERATION_KEY_REQUIRED", "authorization")
	unknownScope := record{"key": "bad", "resource": users,
		"actions": []any{record{"action": "view", "scopeKey": "unknown", "selection": selection(peerID)}}}
	refuse("unknown default scope", http.MethodPost, defaults, unknownScope,
		http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT", "authorization")
	checkProblem("invalid default scope precedes receipt requirement", mutationRequest(t, admin, "invalid default scope precedes receipt requirement",
		http.MethodPost, defaults, unknownScope, "", "", http.StatusBadRequest), http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT", "authorization")
	refuse("reserved rule key", http.MethodPost, defaults, record{"key": "records", "resource": users, "actions": view(selection(peerID))},
		http.StatusBadRequest, "INVALID_INPUT", "app")
	duplicateAction := view(selection(peerID))[0]
	refuse("default rejects duplicate actions", http.MethodPost, defaults, record{"key": "duplicated-action", "resource": users,
		"actions": []any{duplicateAction, duplicateAction}}, http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT", "authorization")
	assertList("defaults empty after rejected writes", defaults)
	receipt := operationKey()
	for _, step := range []string{"create default rule", "replay default rule"} {
		assertRule(step, mutationRequest(t, admin, step, http.MethodPost, defaults, defaultRule, receipt, "", http.StatusCreated), defaultRule)
	}
	checkProblem("reused receipt rejects different input", mutationRequest(t, admin, "reused receipt rejects different input", http.MethodPost,
		defaults, record{"key": "changed", "resource": users, "actions": view(selection(targetID))}, receipt, "", http.StatusConflict),
		http.StatusConflict, "OPERATION_CONFLICT", "app")
	refuse("duplicate default key", http.MethodPost, defaults, defaultRule, http.StatusConflict, "RULE_ALREADY_EXISTS", "authorization")
	refuse("duplicate default resource", http.MethodPost, defaults, record{"key": "different", "resource": users, "actions": view(selection(targetID))},
		http.StatusConflict, "DEFAULT_ACCESS_CONFLICT", "authorization")
	assertList("committed default after conflicts", defaults, defaultRule)
	assertView("default expands reader scope", reader, readerID, peerID)
	assertView("default also applies to peer", peer, peerID)
	checkProblem("default grants no user action", mutationRequest(t, target, "default grants no user action", http.MethodGet, "users", nil, "", "", http.StatusForbidden),
		http.StatusForbidden, "AUTHORIZATION_DENIED", "authorization")

	shareTitle := record{"key": "rule.title", "ns": "parity"}
	shareRule := record{"key": "share", "resource": users, "actions": view(selection(targetID)),
		"subjects": []any{subject(readerID)}, "title": shareTitle, "reason": "Temporary access"}
	refuse("sharing requires recipients", http.MethodPost, sharing, record{"key": "empty", "resource": users, "actions": view(selection(targetID)), "subjects": []any{}},
		http.StatusBadRequest, "INVALID_INPUT", "app")
	refuse("sharing rejects duplicate recipients", http.MethodPost, sharing, record{"key": "duplicate", "resource": users, "actions": view(selection(targetID)), "subjects": []any{subject(readerID), subject(readerID)}},
		http.StatusBadRequest, "INVALID_INPUT", "app", readerID)
	refuse("sharing cannot select all records", http.MethodPost, sharing, record{"key": "wide", "resource": users, "actions": view(record{"type": "all"}), "subjects": []any{subject(readerID)}},
		http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT", "authorization")
	refuse("sharing rejects missing recipient", http.MethodPost, sharing, record{"key": "missing", "resource": users, "actions": view(selection(targetID)), "subjects": []any{subject("parity-missing")}},
		http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT", "authorization")
	assertList("sharing empty after rejected writes", sharing)
	assertRule("create sharing rule", call("create sharing rule", http.MethodPost, sharing, shareRule, http.StatusCreated), shareRule)
	assertList("sharing title and reason persisted", sharing, shareRule)
	refuse("sharing patch requires recipients", http.MethodPatch, sharing+"/share", record{"reason": "Rejected change"},
		http.StatusBadRequest, "INVALID_INPUT", "app")
	refuse("sharing patch rejects blank reason", http.MethodPatch, sharing+"/share", record{"reason": "   ", "subjects": shareRule["subjects"]},
		http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT", "authorization")
	assertList("rejected sharing patch preserved rule", sharing, shareRule)
	assertView("sharing expands only recipient scope", reader, readerID, peerID, targetID)
	assertView("sharing does not expand peer scope", peer, peerID)

	limitRule := record{"key": "limit", "resource": userTable, "actions": read(selection(readerID, targetID)),
		"subjects": []any{subject(readerID)}, "title": "Limited access", "reason": "Exclude peer"}
	refuse("restriction rejects collection create", http.MethodPost, restrictions, record{"key": "invalid", "resource": userTable, "subjects": []any{},
		"actions": []any{record{"action": "create", "selection": selection(readerID)}}}, http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT", "authorization")
	assertRule("create restriction", call("create restriction", http.MethodPost, restrictions, limitRule, http.StatusCreated), limitRule)
	assertView("restriction intersects both expansions", reader, readerID, targetID)
	assertView("restriction leaves unrelated peer unchanged", peer, peerID)
	editReceipt := operationKey()
	checkProblem("invalid restriction edit is rejected", mutationRequest(t, admin, "invalid restriction edit is rejected", http.MethodPatch,
		restrictions+"/limit", record{"actions": read(record{"type": "recordAccess", "key": "parity-unknown"})}, editReceipt, "", http.StatusBadRequest),
		http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT", "authorization")
	assertList("rejected edit preserved restriction", restrictions, limitRule)
	assertView("rejected edit preserved effective scope", reader, readerID, targetID)

	updatedShare := record{"key": "share-renamed", "resource": users, "actions": shareRule["actions"], "subjects": []any{subject(peerID)}}
	assertRule("rename sharing and replace recipients", call("rename sharing and replace recipients", http.MethodPatch, sharing+"/share",
		record{"key": "share-renamed", "subjects": updatedShare["subjects"], "title": nil, "reason": nil}, http.StatusOK), updatedShare)
	refuse("old sharing key is gone", http.MethodDelete, sharing+"/share", nil, http.StatusNotFound, "RULE_NOT_FOUND", "authorization")
	assertList("sharing persisted under new key with cleared metadata", sharing, updatedShare)
	assertView("old recipient loses share", reader, readerID)
	assertView("new recipient gains share", peer, peerID, targetID)
	limitRule["subjects"] = []any{subject(peerID)}
	limitRule["actions"] = read(selection())
	assertRule("reuse rejected receipt to update restriction", mutationRequest(t, admin, "reuse rejected receipt to update restriction", http.MethodPatch,
		restrictions+"/limit", record{"subjects": limitRule["subjects"], "actions": limitRule["actions"]}, editReceipt, "", http.StatusOK), limitRule)
	assertList("restriction edit persisted", restrictions, limitRule)
	assertView("old subject loses restriction", reader, readerID, peerID)
	assertView("empty restriction denies every record", peer)
	limitRule["actions"] = read(record{"type": "recordAccess", "key": "users.self"})
	assertRule("replace restriction with self selector", call("replace restriction with self selector", http.MethodPatch, restrictions+"/limit",
		record{"actions": limitRule["actions"]}, http.StatusOK), limitRule)
	assertList("named selector persisted", restrictions, limitRule)
	assertView("named selector restricts peer to self", peer, peerID)
	call("delete restriction", http.MethodDelete, restrictions+"/limit", nil, http.StatusNoContent)
	assertList("restriction deletion persisted", restrictions)
	assertView("deletion lifts restriction", peer, peerID, targetID)

	defaultRule["key"], defaultRule["actions"] = "baseline-renamed", view(selection(targetID))
	assertRule("rename and update default", call("rename and update default", http.MethodPatch, defaults+"/baseline",
		record{"key": defaultRule["key"], "actions": defaultRule["actions"]}, http.StatusOK), defaultRule)
	assertList("default edit persisted", defaults, defaultRule)
	refuse("old default key is gone", http.MethodPatch, defaults+"/baseline", record{}, http.StatusNotFound, "RULE_NOT_FOUND", "authorization")
	assertView("updated default replaces prior expansion", reader, readerID, targetID)
	call("delete sharing rule", http.MethodDelete, sharing+"/share-renamed", nil, http.StatusNoContent)
	assertList("sharing deletion persisted", sharing)
	call("delete default rule", http.MethodDelete, defaults+"/baseline-renamed", nil, http.StatusNoContent)
	assertList("default deletion persisted", defaults)
	assertView("reader returns to self-only scope", reader, readerID)
	assertView("peer returns to self-only scope", peer, peerID)

	disabled := mutationObject(t, call("disable person", http.MethodPost, "users/"+targetID+"/disable", nil, http.StatusOK), "data")
	if disabled["id"] != targetID || disabled["disabledAt"] == nil {
		t.Error("expected target account to be disabled")
	}
	disabledShare := record{"key": "disabled-recipient", "resource": users, "actions": view(selection(peerID)), "subjects": []any{subject(targetID)}}
	assertRule("create share addressed to a disabled person", call("create share addressed to a disabled person", http.MethodPost, sharing,
		disabledShare, http.StatusCreated), disabledShare)
	assertList("disabled person's assignment persisted", sharing, disabledShare)
	call("delete disabled person's share", http.MethodDelete, sharing+"/disabled-recipient", nil, http.StatusNoContent)
	assertList("disabled person's share deletion persisted", sharing)
	return problems
}

func normalizeAccessRuleError(value any, id string) {
	switch value := value.(type) {
	case record:
		for key, field := range value {
			if text, ok := field.(string); ok {
				value[key] = strings.ReplaceAll(text, id, "<user-id>")
			} else {
				normalizeAccessRuleError(field, id)
			}
		}
	case []any:
		for index, item := range value {
			if text, ok := item.(string); ok {
				value[index] = strings.ReplaceAll(text, id, "<user-id>")
			} else {
				normalizeAccessRuleError(item, id)
			}
		}
	}
}
