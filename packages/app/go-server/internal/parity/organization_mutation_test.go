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

func TestPostgresOrganizationMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream != "" && packaged != "" {
		requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-organization")
		requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-users")
	}
	original, native, password := postgresMutationPair(t)
	var want, got map[string]record
	originalOK := t.Run("original", func(t *testing.T) { want = exerciseOrganizationMutations(t, original, password) })
	nativeOK := t.Run("native", func(t *testing.T) { got = exerciseOrganizationMutations(t, native, password) })
	if !originalOK || !nativeOK {
		return
	}
	for step, expected := range want {
		actual, ok := got[step]
		if !ok {
			t.Errorf("%s: missing native response", step)
			continue
		}
		for field, value := range expected {
			if field == "error" {
				wantError := mutationObject(t, expected, field)
				gotError := mutationObject(t, actual, field)
				for key, expectedValue := range wantError {
					if actualValue, ok := gotError[key]; !ok || !reflect.DeepEqual(actualValue, expectedValue) {
						t.Errorf("%s: error field %s differs", step, key)
					}
				}
				for key := range gotError {
					if _, ok := wantError[key]; !ok {
						t.Errorf("%s: unexpected error field %s", step, key)
					}
				}
				continue
			}
			if actualValue, ok := actual[field]; !ok || !reflect.DeepEqual(actualValue, value) {
				t.Errorf("%s: response field %s differs", step, field)
			}
		}
		for field := range actual {
			if _, ok := expected[field]; !ok {
				t.Errorf("%s: unexpected response field %s", step, field)
			}
		}
	}
	for step := range got {
		if _, ok := want[step]; !ok {
			t.Errorf("%s: unexpected native response", step)
		}
	}
}

func exerciseOrganizationMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const (
		base    = "organization/"
		depts   = "departments"
		missing = "7ab09030-5300-42d0-9666-91aaba63a391"
	)
	responses := map[string]record{}
	ids := map[string]string{}
	var normalize func(any) any
	normalize = func(value any) any {
		switch value := value.(type) {
		case record:
			for key, item := range value {
				value[key] = normalize(item)
			}
		case []any:
			for i, item := range value {
				value[i] = normalize(item)
			}
		case string:
			for id, label := range ids {
				value = strings.ReplaceAll(value, id, label)
			}
			return value
		}
		return value
	}
	assert := func(step string, actual, expected any) {
		t.Helper()
		if !reflect.DeepEqual(actual, expected) {
			t.Fatalf("%s: unexpected value", step)
		}
	}
	operation := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	login := func(client testApp, username string) string {
		t.Helper()
		body := mutationRequest(t, client, "sign in "+username, http.MethodPost, "auth/sign-in/username",
			record{"username": username, "password": password}, "", "", http.StatusOK)
		return mutationString(t, mutationObject(t, body, "user"), "id")
	}
	ids[login(admin, "parityroot")] = "<admin>"
	createPerson := func(username, name string) (testApp, string) {
		t.Helper()
		body := mutationRequest(t, admin, "create "+name, http.MethodPost, "users",
			record{"username": username, "name": name, "email": username + "@example.test", "password": password}, operation(), "", http.StatusCreated)
		id := mutationString(t, mutationObject(t, body, "data"), "id")
		ids[id] = "<" + username + ">"
		client := newTestApp(t, admin.url)
		assert("authenticated "+name, login(client, username), id)
		return client, id
	}
	manager, managerID := createPerson("parityorgmanager", "Organization Manager")
	reader, readerID := createPerson("parityorgreader", "Organization Reader")
	outsider, outsiderID := createPerson("parityorgoutsider", "Organization Outsider")
	_, peerID := createPerson("parityorgpeer", "Organization Peer")
	grant := func(key, user string, grants ...record) {
		t.Helper()
		const sets = "authorization/permissionSets"
		mutationRequest(t, admin, "create "+key, http.MethodPost, sets, record{"key": key, "grants": grants}, operation(), "", http.StatusCreated)
		mutationRequest(t, admin, "assign "+key, http.MethodPost, sets+"/"+key+"/assignments",
			record{"id": key + "-assignment", "subject": record{"type": "user", "id": user}}, "", "", http.StatusCreated)
	}
	resource := func(id string, actions ...record) record {
		return record{"resource": record{"type": "resource", "id": id}, "actions": actions}
	}
	grant("parity-org-manager", managerID, resource("organization", record{"action": "manage"}))
	grant("parity-org-reader", readerID, resource("organization", record{"action": "read"}), resource("users", record{
		"action": "view", "policy": record{"type": "composite", "scopes": record{"user": "users.myDepartment"}},
	}))
	call := func(client testApp, step, method, path string, input record, status int) record {
		t.Helper()
		body := mutationRequest(t, client, step, method, base+path, input, "", "", status)
		responses[step] = body
		return body
	}
	write := func(step, method, path string, input record, status int) record {
		t.Helper()
		return call(manager, step, method, path, input, status)
	}
	read := func(step, path string) record {
		t.Helper()
		return call(reader, step, http.MethodGet, path, nil, http.StatusOK)
	}
	reject := func(client testApp, step, method, path string, input record, status int, domain, reason string) {
		t.Helper()
		problem := mutationObject(t, call(client, step, method, path, input, status), "error")
		assert(step+" code", problem["code"], float64(status))
		assert(step+" domain", problem["domain"], domain)
		assert(step+" reason", problem["reason"], reason)
		assert(step+" request ID", problem["requestId"], mutationRequestID)
		mutationString(t, problem, "message")
	}
	refuse := func(step, method, path string, input record, status int, reason string) {
		t.Helper()
		reject(manager, step, method, path, input, status, "organization", reason)
	}
	create := func(label, name string, parent any, sort int) string {
		t.Helper()
		data := mutationObject(t, write("create "+label, http.MethodPost, depts, record{"name": name, "parentId": parent}, http.StatusCreated), "data")
		id := mutationString(t, data, "id")
		ids[id] = "<" + label + ">"
		assert("created "+label, data, record{"id": id, "name": strings.TrimSpace(name), "parentId": parent, "sort": float64(sort), "status": "active"})
		return id
	}
	root := create("root", "Parity Organization", nil, 0)
	east := create("east", " East ", root, 0)
	west := create("west", "West", root, 1)
	nested := create("nested", "Platform", east, 0)
	dept := func(id string) string { return depts + "/" + id }
	members := func(id string) string { return dept(id) + "/members" }
	member := func(id, user string) string { return members(id) + "/" + user }
	userDepartments := "users/" + readerID + "/departments"
	add := func(step, id string, users, added, skipped []any) {
		t.Helper()
		body := write(step, http.MethodPost, members(id), record{"userIds": users}, http.StatusOK)
		assert(step+" add result", body, record{"data": record{"added": added, "skipped": skipped}})
	}
	row := func(id, name string, main, head bool, path ...any) record {
		return record{"id": id, "name": name, "isMain": main, "isHead": head, "path": path}
	}
	checkMemberships := func(step string, rows ...any) {
		t.Helper()
		if rows == nil {
			rows = []any{}
		}
		assert(step, read(step, userDepartments), record{"data": rows, "meta": record{"total": float64(len(rows))}})
	}
	checkUsers := func(step string, expected ...string) {
		t.Helper()
		body := mutationRequest(t, reader, step, http.MethodGet, "users", nil, "", "", http.StatusOK)
		items, ok := body["data"].([]any)
		if !ok {
			t.Fatalf("%s: expected a list of users", step)
		}
		actual := make([]string, 0, len(items))
		for _, item := range items {
			user, ok := item.(record)
			if !ok {
				t.Fatalf("%s: expected a user record", step)
			}
			actual = append(actual, mutationString(t, user, "id"))
		}
		slices.Sort(actual)
		slices.Sort(expected)
		if !slices.Equal(actual, expected) {
			t.Fatalf("%s: unexpected visible users", step)
		}
		assert(step+" total", mutationObject(t, body, "meta")["total"], float64(len(expected)))
	}
	anon := newTestApp(t, admin.url)
	reject(anon, "anonymous creation", http.MethodPost, depts, record{}, http.StatusUnauthorized, "authentication", "AUTHENTICATION_REQUIRED")
	reject(outsider, "outsider read", http.MethodGet, depts, nil, http.StatusForbidden, "authorization", "AUTHORIZATION_DENIED")
	reject(manager, "manage permission alone cannot list people", http.MethodGet, "members", nil, http.StatusForbidden, "authorization", "AUTHORIZATION_DENIED")
	reject(reader, "reader cannot change own role", http.MethodPatch, member(east, readerID), record{"isHead": true}, http.StatusForbidden, "authorization", "AUTHORIZATION_DENIED")
	checkMemberships("initially unassigned")
	checkUsers("scoped users before assignment")
	add("add east members with a repeated ID", east, []any{readerID, outsiderID, readerID}, []any{readerID, outsiderID}, []any{})
	add("repeat existing membership", east, []any{readerID}, []any{}, []any{readerID})
	add("add nested membership", nested, []any{readerID}, []any{readerID}, []any{})
	add("add west member", west, []any{peerID}, []any{peerID}, []any{})
	checkUsers("scoped users in east", readerID, outsiderID)
	write("promote reader to head", http.MethodPatch, member(east, readerID), record{"isHead": true}, http.StatusOK)
	write("replace east head with outsider", http.MethodPatch, member(east, outsiderID), record{"isHead": true}, http.StatusOK)
	checkMemberships("replacement head demotes reader", row(east, "East", true, false, "Parity Organization", "East"), row(nested, "Platform", false, false, "Parity Organization", "East", "Platform"))
	beforeTree := read("populated department tree", depts)
	beforeWest := read("west membership before rejected batch", members(west))
	read("direct east members", members(east)+"?includePeopleTotal=true")
	read("recursive root member search", members(root)+"?includeDescendants=true&q=organization&pageSize=2&page=2")
	read("organization search", "search?q=platform")

	refuse("duplicate root", http.MethodPost, depts, record{"name": "New root", "parentId": nil}, http.StatusConflict, "ROOT_DEPARTMENT_EXISTS")
	refuse("duplicate sibling name", http.MethodPatch, dept(east), record{"name": "West"}, http.StatusConflict, "DEPARTMENT_NAME_TAKEN")
	refuse("create under missing parent", http.MethodPost, depts, record{"name": "Invalid", "parentId": missing}, http.StatusBadRequest, "INVALID_PARENT")
	refuse("move beneath descendant", http.MethodPost, dept(east)+"/move", record{"parentId": nested}, http.StatusBadRequest, "INVALID_PARENT")
	refuse("move root", http.MethodPost, dept(root)+"/move", record{"parentId": east}, http.StatusBadRequest, "ROOT_DEPARTMENT_LOCKED")
	refuse("delete populated department", http.MethodDelete, dept(east), nil, http.StatusBadRequest, "DEPARTMENT_NOT_EMPTY")
	refuse("promote nonmember", http.MethodPatch, member(west, readerID), record{"isHead": true}, http.StatusBadRequest, "NOT_A_MEMBER")
	refuse("batch includes missing user", http.MethodPost, members(west), record{"userIds": []any{readerID, "missing-user"}}, http.StatusNotFound, "USER_NOT_FOUND")
	patch := func(id string, main, head bool) record { return record{"departmentId": id, "isMain": main, "isHead": head} }
	refuse("replace with two primary roles", http.MethodPut, userDepartments, record{"rows": []record{patch(west, true, true), patch(east, true, false)}}, http.StatusBadRequest, "PRIMARY_REQUIRED")
	refuse("replace with missing department", http.MethodPut, userDepartments, record{"rows": []record{patch(missing, true, false)}}, http.StatusNotFound, "DEPARTMENT_NOT_FOUND")
	reject(manager, "mutually exclusive member roles", http.MethodPatch, member(east, readerID), record{"isHead": true, "isMain": true}, http.StatusBadRequest, "app", "INVALID_INPUT")
	reject(manager, "cannot unset primary directly", http.MethodPatch, member(east, readerID), record{"isMain": false}, http.StatusBadRequest, "app", "INVALID_INPUT")
	reject(manager, "duplicate department in role replacement", http.MethodPut, userDepartments, record{"rows": []record{patch(east, true, false), patch(east, false, true)}}, http.StatusBadRequest, "app", "INVALID_INPUT")
	reject(manager, "misspelled preview flag cannot persist a replacement", http.MethodPut, userDepartments, record{"rows": []record{patch(west, true, true)}, "dryrun": true}, http.StatusBadRequest, "app", "INVALID_INPUT")
	reject(manager, "misspelled preview flag cannot persist a transfer", http.MethodPost, "members/transfer", record{"departmentId": west, "userIds": []any{readerID}, "previousMain": "end", "dryrun": true}, http.StatusBadRequest, "app", "INVALID_INPUT")
	reject(manager, "reject an unknown rename field", http.MethodPatch, dept(east), record{"name": "Changed East", "parentId": west}, http.StatusBadRequest, "app", "INVALID_INPUT")
	assert("rejected writes leave the tree unchanged", read("tree after rejected writes", depts), beforeTree)
	assert("rejected batch leaves west membership unchanged", read("west membership after rejected batch", members(west)), beforeWest)
	checkMemberships("memberships after rejected writes", row(east, "East", true, false, "Parity Organization", "East"), row(nested, "Platform", false, false, "Parity Organization", "East", "Platform"))

	move := write("move nested department", http.MethodPost, dept(nested)+"/move", record{"parentId": west}, http.StatusOK)
	assert("moved nested parent", mutationObject(t, move, "data")["parentId"], west)
	write("rename nested department", http.MethodPatch, dept(nested), record{"name": "Infrastructure"}, http.StatusOK)
	write("make nested primary", http.MethodPatch, member(nested, readerID), record{"isMain": true}, http.StatusOK)
	checkMemberships("memberships after move and primary change", row(nested, "Infrastructure", true, false, "Parity Organization", "West", "Infrastructure"), row(east, "East", false, false, "Parity Organization", "East"))
	checkUsers("scoped users after primary change", readerID)
	write("remove primary membership", http.MethodDelete, member(nested, readerID), nil, http.StatusNoContent)
	checkMemberships("remaining assignment becomes primary", row(east, "East", true, false, "Parity Organization", "East"))
	checkUsers("scope restored by primary fallback", readerID, outsiderID)
	write("delete former nested department", http.MethodDelete, dept(nested), nil, http.StatusNoContent)
	reject(reader, "deleted department cannot be read", http.MethodGet, members(nested), nil, http.StatusNotFound, "organization", "DEPARTMENT_NOT_FOUND")

	replacement := []record{patch(west, true, true), patch(east, false, false)}
	preview := write("preview replacement", http.MethodPut, userDepartments, record{"rows": replacement, "dryRun": true}, http.StatusOK)
	checkMemberships("replacement preview leaves old memberships", row(east, "East", true, false, "Parity Organization", "East"))
	checkUsers("replacement preview leaves old scope", readerID, outsiderID)
	committed := write("commit replacement", http.MethodPut, userDepartments, record{"rows": replacement}, http.StatusOK)
	assert("replacement preview equals commit", preview, committed)
	checkMemberships("replacement persisted", row(west, "West", true, true, "Parity Organization", "West"), row(east, "East", false, false, "Parity Organization", "East"))
	checkUsers("scoped users after replacement", readerID, peerID)
	transfer := func(step, target, previous string, dryRun bool, users ...any) record {
		t.Helper()
		return write(step, http.MethodPost, "members/transfer", record{"userIds": users, "departmentId": target, "previousMain": previous, "dryRun": dryRun}, http.StatusOK)
	}
	beforeTransfer := transfer("preview transfer ending previous primary", east, "end", true, readerID, outsiderID)
	checkUsers("transfer preview leaves old scope", readerID, peerID)
	assert("transfer preview equals commit", beforeTransfer, transfer("commit transfer ending previous primary", east, "end", false, readerID, outsiderID))
	assert("transfer moved and skipped IDs", mutationObject(t, beforeTransfer, "data")["done"], []any{readerID})
	assert("transfer skipped current primary", mutationObject(t, beforeTransfer, "data")["skipped"], []any{outsiderID})
	checkMemberships("transfer ends previous primary", row(east, "East", true, false, "Parity Organization", "East"))
	checkUsers("scoped users after transfer", readerID, outsiderID)
	transfer("transfer while keeping former primary", west, "keep", false, readerID)
	checkMemberships("transfer retains former primary", row(west, "West", true, false, "Parity Organization", "West"), row(east, "East", false, false, "Parity Organization", "East"))
	write("clear all memberships", http.MethodPut, userDepartments, record{"rows": []record{}}, http.StatusOK)
	write("clear the remaining east head", http.MethodPatch, member(east, outsiderID), record{"isHead": false}, http.StatusOK)
	assert("clearing head retains membership", read("remaining east head membership", "users/"+outsiderID+"/departments"), record{
		"data": []any{row(east, "East", true, false, "Parity Organization", "East")}, "meta": record{"total": float64(1)},
	})
	checkMemberships("all memberships ended")
	checkUsers("scope cleared after ending assignments")
	read("final organization tree", depts)
	unassigned := read("final people list and unassigned counts", "members?unassigned=true&q=organization")
	assert("final unassigned people counts", unassigned["meta"], record{
		"page": float64(1), "pageSize": float64(20), "total": float64(2),
		"counts": record{"all": float64(4), "unassigned": float64(2)},
	})
	for _, body := range responses {
		normalize(body)
	}
	return responses
}
