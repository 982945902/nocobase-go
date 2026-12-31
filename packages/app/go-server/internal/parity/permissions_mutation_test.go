package parity

import (
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresPermissionSetMutationParity(t *testing.T) {
	original, candidate, password := postgresMutationPair(t)
	var want, got map[string]record
	originalPassed := t.Run("original", func(t *testing.T) {
		want = exercisePermissionSetMutations(t, original, password)
	})
	candidatePassed := t.Run("native", func(t *testing.T) {
		got = exercisePermissionSetMutations(t, candidate, password)
	})
	if originalPassed && candidatePassed {
		for step, expected := range want {
			actual := got[step]
			if reflect.DeepEqual(expected, actual) {
				continue
			}
			if expected["error"] == nil {
				for field, value := range expected {
					if !reflect.DeepEqual(value, actual[field]) {
						t.Errorf("%s: mismatch at %s", step, field)
					}
				}
				if len(expected) != len(actual) {
					t.Errorf("%s: different response keys", step)
				}
				continue
			}
			var fields []string
			for field, value := range mutationObject(t, expected, "error") {
				if !reflect.DeepEqual(mutationObject(t, actual, "error")[field], value) {
					fields = append(fields, field)
				}
			}
			if len(fields) == 0 {
				t.Errorf("%s: unexpected fields in the error envelope", step)
			} else {
				t.Errorf("%s: error envelope differs in %s", step, strings.Join(fields, ", "))
			}
		}
	}
}

func exercisePermissionSetMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const base = "authorization/permissionSets"
	const key = "parity-role-reader"
	const renamed = "parity-role-reader-renamed"
	const username = "parityrolereader"
	const assignmentID = "parity-role-reader-assignment"
	const oldPath = "/" + key
	const newPath = "/" + renamed
	const assignments = "/assignments"
	operation := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	limited := newTestApp(t, admin.url)
	login := func(client testApp, user string) {
		t.Helper()
		mutationRequest(t, client, "sign in "+user, http.MethodPost, "auth/sign-in/username",
			record{"username": user, "password": password}, "", "", http.StatusOK)
	}
	login(admin, "parityroot")
	user := mutationObject(t, mutationRequest(t, admin, "create limited user", http.MethodPost, "users",
		record{"username": username, "name": "Parity Role Reader", "email": username + "@example.test", "password": password},
		operation(), "", http.StatusCreated), "data")
	userID := mutationString(t, user, "id")
	login(limited, username)
	call := func(client testApp, step, method, path string, body record, status int) record {
		t.Helper()
		var operationKey string
		if method != http.MethodGet && !strings.Contains(path, assignments) {
			operationKey = operation()
		}
		return mutationRequest(t, client, step, method, base+path, body, operationKey, "", status)
	}
	problems := map[string]record{}
	refuse := func(client testApp, step, method, path string, body record, status int, reason string, localIDs ...string) {
		t.Helper()
		response := call(client, step, method, path, body, status)
		problem := mutationObject(t, response, "error")
		if problem["code"] != float64(status) || problem["reason"] != reason || problem["requestId"] != mutationRequestID {
			t.Fatalf("%s: expected the structured %s error", step, reason)
		}
		message := mutationString(t, problem, "message")
		for _, id := range localIDs {
			message = strings.ReplaceAll(message, id, "<assignment-id>")
		}
		problem["message"] = message
		problems[step] = response
	}
	list := func(client testApp, step, path string) []any {
		t.Helper()
		response := call(client, step, http.MethodGet, path, nil, http.StatusOK)
		items, ok := response["data"].([]any)
		if !ok || mutationObject(t, response, "meta")["total"] != float64(len(items)) {
			t.Fatalf("%s: expected a list with a matching total", step)
		}
		return items
	}
	assertAssignmentList := func(step, path string, want ...record) {
		t.Helper()
		items := list(admin, step, path+assignments)
		if len(items) != len(want) {
			t.Fatalf("%s: expected %d persisted assignments", step, len(want))
		}
		for i, item := range items {
			if !reflect.DeepEqual(item, want[i]) {
				t.Fatalf("%s: persisted assignment differs from the requested subject and set", step)
			}
		}
	}
	assertHeld := func(step, wanted string) {
		t.Helper()
		for _, item := range list(admin, step, "?subjectType=user&subjectId="+url.QueryEscape(userID)) {
			set, ok := item.(record)
			if !ok {
				t.Fatalf("%s: expected a permission set", step)
			}
			if set["key"] == key || set["key"] == renamed {
				if set["key"] != wanted {
					t.Fatalf("%s: user held an unexpected set", step)
				}
				wanted = ""
			}
		}
		if wanted != "" {
			t.Fatalf("%s: user did not hold the requested set", step)
		}
	}
	assertSet := func(step string, set record, expectedKey string, title any, grants []any) string {
		t.Helper()
		if set["key"] != expectedKey || !reflect.DeepEqual(set["title"], title) || !reflect.DeepEqual(set["grants"], grants) {
			t.Fatalf("%s: unexpected key, title, or grants", step)
		}
		return mutationString(t, set, "revision")
	}
	denyRead := func(step string) {
		t.Helper()
		refuse(limited, step, http.MethodGet, "", nil, http.StatusForbidden, "AUTHORIZATION_DENIED")
	}
	grant := func(action string) []any {
		return []any{record{
			"resource": record{"type": "resource", "id": "authorization.roles"},
			"actions":  []any{record{"action": action}},
		}}
	}
	const title = "Parity role reader"
	create := record{"key": key, "title": title, "grants": []any{}}
	const grantsPath = "/grantableOptions"
	const readOptions = "/options"
	readSurface := func(step string, client testApp, canView bool) {
		t.Helper()
		snap := mutationObject(t, mutationRequest(t, client, step+" snapshot", http.MethodGet, "authorization/permissions", nil, "", "", 200), "data")
		if snap["unrestricted"] != (step == "administrator") {
			t.Fatalf("%s: wrong unrestricted flag", step)
		}
		problems[step+" snapshot"] = snap
		granted := mutationObject(t, call(client, step+" grantable", http.MethodGet, grantsPath, nil, 200), "data")
		if !reflect.DeepEqual(granted["subjectTypes"], []any{}) {
			t.Fatal("grantable catalogue disclosed subject types")
		}
		problems[step+" grantable"] = granted
		if !canView {
			extra := mutationObject(t, call(client, step+" injected grants", http.MethodGet, grantsPath+"?include=authorization.roles&roleEditor=true", nil, 200), "data")
			if !reflect.DeepEqual(extra, granted) {
				t.Fatal("query widened grantable catalogue")
			}
			refuse(client, step+" hidden options", http.MethodGet, readOptions, nil, 403, "AUTHORIZATION_DENIED")
			return
		}
		problems[step+" options"] = mutationObject(t, call(client, step+" options", http.MethodGet, readOptions, nil, 200), "data")
	}
	anonymous := newTestApp(t, admin.url)
	for _, path := range []string{"authorization/permissions", base + grantsPath, base + readOptions} {
		mutationRequest(t, anonymous, "anonymous "+path, http.MethodGet, path, nil, "", "", 401)
	}
	readSurface("administrator", admin, true)
	readSurface("before grant", limited, false)
	const inspectBase = "authorization/inspector/"
	inspect := func(c testApp, method, path string, body record, status int) record {
		t.Helper()
		return mutationRequest(t, c, "inspect "+path, method, inspectBase+path, body, "", "", status)
	}
	inspect(anonymous, "GET", "health", nil, 401)
	inspect(limited, "POST", "decide", record{}, 403)
	for _, path := range []string{"health", "options"} {
		problems["inspector "+path] = mutationObject(t, inspect(admin, "GET", path, nil, 200), "data")
	}
	for _, q := range []struct {
		method, path string
		body         record
	}{{"GET", "subjects/user?q=" + username, nil}, {"POST", "subjects/user/resolve", record{"ids": []string{userID, "absent"}}}} {
		res := inspect(admin, q.method, q.path, q.body, 200)
		items, ok := res["data"].([]any)
		if !ok || len(items) != 1 || items[0].(record)["id"] != userID {
			t.Fatal("unexpected inspector directory result")
		}
		items[0].(record)["id"] = "<subject>"
		problems["inspector "+q.path] = res
	}
	inspect(admin, "GET", "subjects/unknown", nil, 404)
	probeRole := func(step string, granted bool) {
		t.Helper()
		sub := record{"type": "user", "id": userID}
		resource := record{"type": "resource", "id": "authorization.roles"}
		check := record{"resource": resource, "action": "view"}
		single := inspect(admin, "POST", "decide", record{"subject": sub, "resource": resource, "action": "view"}, 200)
		decision := mutationObject(t, single, "data")
		want := "deny"
		if granted {
			want = "permit"
		}
		if decision["effect"] != want {
			t.Fatalf("%s: incorrect inspected effect %v", step, decision["effect"])
		}
		problems[step+" decision"] = single
		checks := make([]record, 100)
		for n := range checks {
			checks[n] = check
		}
		checks[1] = record{"resource": resource, "action": "edit"}
		batch := inspect(admin, "POST", "batchDecide", record{"subject": sub, "checks": checks}, 200)["data"].([]any)
		if len(batch) != 100 || !reflect.DeepEqual(batch[99].(record)["decision"], decision) || mutationObject(t, batch[1].(record), "decision")["effect"] != "deny" {
			t.Fatal("inspector batch lost order or authorization")
		}
		inspect(admin, "POST", "batchDecide", record{"subject": sub, "checks": append(checks, check)}, 400)
		configured := mutationObject(t, inspect(admin, "GET", "configuredAccess?subjectType=user&subjectId="+url.QueryEscape(userID), nil, 200), "data")
		found := false
		for _, entry := range configured["sets"].([]any) {
			set := entry.(record)
			if set["key"] == renamed {
				found = true
				if !reflect.DeepEqual(set["sources"], []any{sub}) {
					t.Fatal("invalid permission set source")
				}
			}
			for _, source := range set["sources"].([]any) {
				if source.(record)["id"] == userID {
					source.(record)["id"] = "<subject>"
				}
			}
		}
		if found != granted || configured["unrestricted"] != false {
			t.Fatal("inspector returned stale roles")
		}
		problems[step+" configured"] = configured
	}
	probeRole("unassigned", false)
	denyRead("limited read before assignment")
	const directory = "/subjects/user"
	const resolve = directory + "/resolve"
	for _, tc := range []struct {
		step, method, path string
		body               record
	}{
		{"list directory", http.MethodGet, directory + "?q=" + username, nil},
		{"resolve directory", http.MethodPost, resolve, record{"ids": []string{userID, "missing-subject"}}},
	} {
		response := call(admin, tc.step, tc.method, tc.path, tc.body, 200)
		items, ok := response["data"].([]any)
		if !ok || len(items) != 1 {
			t.Fatalf("%s: expected one visible subject", tc.step)
		}
		item, ok := items[0].(record)
		if !ok || item["id"] != userID {
			t.Fatalf("%s: wrong subject", tc.step)
		}
		item["id"] = "<subject>"
		problems[tc.step] = response
	}
	page := call(admin, "empty directory page", http.MethodGet, directory+"?page=2&pageSize=1&q="+username, nil, 200)
	if !reflect.DeepEqual(page["data"], []any{}) || mutationObject(t, page, "meta")["total"] != float64(1) {
		t.Fatal("incorrect subject paging")
	}
	problems["empty directory page"] = page
	refuse(admin, "incomplete subject filter", http.MethodGet, "?subjectType=user", nil, 400, "INVALID_INPUT")
	refuse(admin, "unknown subject wins over assignments", http.MethodGet, "/subjects/assignments", nil, 404, "UNKNOWN_SUBJECT_TYPE")
	refuse(admin, "missing set assignments", http.MethodGet, newPath+assignments, nil, 404, "PERMISSION_SET_NOT_FOUND")
	refuse(admin, "invalid directory page", http.MethodGet, directory+"?pageSize=101", nil, 400, "INVALID_INPUT")
	refuse(admin, "strict resolve", http.MethodPost, resolve, record{"ids": []string{}, "extra": true}, 400, "INVALID_INPUT")
	refuse(limited, "blocked directory", http.MethodGet, directory, nil, 403, "AUTHORIZATION_DENIED")
	refuse(limited, "blocked resolver", http.MethodPost, resolve, record{"ids": []string{userID}}, 403, "AUTHORIZATION_DENIED")
	refuse(limited, "limited create", http.MethodPost, "", create, http.StatusForbidden, "AUTHORIZATION_DENIED")
	refuse(admin, "unknown grant action", http.MethodPost, "", record{"key": key, "grants": grant("parityUnknown")},
		http.StatusBadRequest, "INVALID_AUTHORIZATION_INPUT")
	missingKey := mutationObject(t, mutationRequest(t, admin, "missing role operation key", http.MethodPost, base, create, "", "", 400), "error")
	if missingKey["reason"] != "OPERATION_KEY_REQUIRED" {
		t.Fatal("wrong missing operation key error")
	}
	problems["missing role operation key"] = record{"error": missingKey}
	createOp := operation()
	created := mutationObject(t, mutationRequest(t, admin, "create permission set", http.MethodPost, base, create, createOp, "", 201), "data")
	if again := mutationObject(t, mutationRequest(t, admin, "replay permission set", http.MethodPost, base, create, createOp, "", 201), "data"); !reflect.DeepEqual(created, again) {
		t.Fatal("permission set replay changed response")
	}
	conflict := mutationObject(t, mutationRequest(t, admin, "reuse creation key", http.MethodPost, base, record{"key": key, "title": "Other", "grants": []any{}}, createOp, "", 409), "error")
	if conflict["reason"] != "OPERATION_CONFLICT" {
		t.Fatal("wrong creation conflict")
	}
	problems["creation receipt conflict"] = record{"error": conflict}
	revision := assertSet("create permission set", created, key, title, []any{})
	refuse(admin, "duplicate set", http.MethodPost, "", create, http.StatusConflict, "PERMISSION_SET_CONFLICT")
	assertAssignmentList("new set has no assignments", oldPath)
	assertHeld("limited user initially holds no test set", "")

	subject := record{"type": "user", "id": userID}
	assignment := record{"id": assignmentID, "subject": subject}
	assertAssigned := func(path, setKey string) record {
		t.Helper()
		actual := mutationObject(t, call(admin, "assign set", http.MethodPost, path+assignments, assignment, http.StatusCreated), "data")
		want := record{"id": assignmentID, "subject": subject, "permissionSet": setKey}
		if !reflect.DeepEqual(actual, want) {
			t.Fatal("assignment response differs from the requested subject and set")
		}
		return want
	}
	const topic = "authorization:permissions-changed"
	socket := paritySocket{t}
	watch := func(client testApp, name string) func(bool) {
		t.Helper()
		c := socket.dial(client, admin.url, http.StatusSwitchingProtocols)
		subscribed := socket.frame(c, record{"type": "subscribe", "topic": name, "id": "grant"}, "subscribed")
		if subscribed["topic"] != name {
			t.Fatal("incorrect permission subscription")
		}
		return func(changed bool) {
			t.Helper()
			defer c.CloseNow()
			if changed {
				event := socket.frame(c, nil, "event")
				if event["topic"] != name || !reflect.DeepEqual(event["payload"], record{"type": "permissions-changed"}) {
					t.Fatal("incorrect permissions change event")
				}
			}
			socket.frame(c, record{"type": "ping", "id": "done"}, "pong")
		}
	}
	watchUser := watch(limited, topic)
	watchOther := watch(admin, topic)
	watchGlobal := watch(anonymous, topic+":global")
	refuse(limited, "cannot self-assign", http.MethodPost, oldPath+assignments, record{"subject": subject}, 403, "AUTHORIZATION_DENIED")
	refuse(admin, "extra assignment field", http.MethodPost, oldPath+assignments, record{"subject": subject, "permissionSet": "root"}, 400, "INVALID_INPUT")
	implicit := mutationObject(t, call(admin, "automatic assignment id", http.MethodPost, oldPath+assignments, record{"subject": subject}, 201), "data")
	implicitID := "user:" + userID + ":" + key
	if implicit["id"] != implicitID || implicit["permissionSet"] != key || !reflect.DeepEqual(implicit["subject"], subject) {
		t.Fatal("incorrect default assignment")
	}
	watchUser(true)
	watchOther(false)
	watchGlobal(false)
	noChange := watch(limited, topic)
	assertAssignmentList("stored automatic assignment", oldPath, implicit)
	refuse(admin, "revoke from a different permission set", http.MethodDelete, "/root"+assignments+"/"+url.PathEscape(implicitID), nil, 404, "ASSIGNMENT_NOT_FOUND", implicitID)
	noChange(false)
	call(admin, "revoke automatic assignment", http.MethodDelete, oldPath+assignments+"/"+url.PathEscape(implicitID), nil, 204)
	assertAssignmentList("removed automatic assignment", oldPath)
	globalChange := watch(anonymous, topic+":global")
	call(admin, "assign authenticated audience", http.MethodPost, oldPath+assignments, record{"id": "parity-audience", "subject": record{"type": "authenticated", "id": "*"}}, 201)
	globalChange(true)
	call(admin, "remove authenticated audience", http.MethodDelete, oldPath+assignments+"/parity-audience", nil, 204)
	wantAssignment := assertAssigned(oldPath, key)
	refuse(admin, "repeat the same assignment", http.MethodPost, oldPath+assignments,
		assignment, http.StatusConflict, "PERMISSION_SET_CONFLICT")
	refuse(admin, "duplicate grant with different assignment ID", http.MethodPost, oldPath+assignments,
		record{"id": "parity-duplicate-assignment", "subject": subject}, http.StatusConflict, "PERMISSION_SET_CONFLICT")
	assertAssignmentList("assignment remains unique", oldPath, wantAssignment)
	assertHeld("limited user holds empty set", key)
	denyRead("limited read with empty set")

	grants := grant("view")
	renameOp := operation()
	changes := record{"key": renamed, "title": nil, "grants": grants, "expectedRevision": revision}
	updated := mutationObject(t, mutationRequest(t, admin, "rename set and grant read", http.MethodPatch, base+oldPath, changes, renameOp, "", 200), "data")
	if again := mutationObject(t, mutationRequest(t, admin, "replay rename on missing old key", http.MethodPatch, base+oldPath, changes, renameOp, "", 200), "data"); !reflect.DeepEqual(updated, again) {
		t.Fatal("rename replay changed the saved role")
	}
	newRevision := assertSet("rename set and grant read", updated, renamed, nil, grants)
	if newRevision == revision {
		t.Fatal("updating the set did not change its revision")
	}
	refuse(admin, "stale grant update", http.MethodPatch, newPath, record{"grants": []any{}, "expectedRevision": revision},
		http.StatusConflict, "PERMISSION_SET_CONFLICT")
	refuse(admin, "old set key after rename", http.MethodGet, oldPath, nil, http.StatusNotFound, "PERMISSION_SET_NOT_FOUND")
	wantAssignment["permissionSet"] = renamed
	assertAssignmentList("renaming moved the persisted assignment", newPath, wantAssignment)
	assertHeld("limited user holds renamed set", renamed)
	readSurface("assigned", limited, true)
	probeRole("assigned", true)
	inspect(limited, "GET", "options", nil, 403)
	visible := mutationObject(t, call(limited, "limited read after grant", http.MethodGet, newPath, nil, http.StatusOK), "data")
	if assertSet("limited read after grant", visible, renamed, nil, grants) != newRevision {
		t.Fatal("stale update changed the persisted revision")
	}
	refuse(limited, "read grant cannot revoke", http.MethodDelete, newPath+assignments+"/"+assignmentID, nil,
		http.StatusForbidden, "AUTHORIZATION_DENIED")
	assertAssignmentList("denied revoke preserved assignment", newPath, wantAssignment)

	root := list(admin, "read root assignments", "/root"+assignments)
	if len(root) != 1 {
		t.Fatal("expected exactly one administrator assignment in the stock fixture")
	}
	rootAssignment, ok := root[0].(record)
	if !ok {
		t.Fatal("expected a root assignment object")
	}
	rootID := mutationString(t, rootAssignment, "id")
	refuse(admin, "assignment ID already used by another grant", http.MethodPost, newPath+assignments,
		record{"id": assignmentID, "subject": rootAssignment["subject"]}, http.StatusInternalServerError, "INTERNAL_ERROR")
	assertAssignmentList("assignment ID collision preserved original grant", newPath, wantAssignment)
	refuse(admin, "revoke last root assignment", http.MethodDelete, "/root"+assignments+"/"+url.PathEscape(rootID), nil,
		http.StatusBadRequest, "LAST_ASSIGNMENT", rootID)
	const ghostGrant = "parity-dangling-root"
	call(admin, "assign an absent user", http.MethodPost, "/root"+assignments, record{"id": ghostGrant, "subject": record{"type": "user", "id": "parity-nonexistent-user"}}, 201)
	refuse(admin, "an absent holder cannot replace the last administrator", http.MethodDelete, "/root"+assignments+"/"+url.PathEscape(rootID), nil, 400, "LAST_ASSIGNMENT", rootID)
	call(admin, "remove absent assignment", http.MethodDelete, "/root"+assignments+"/"+ghostGrant, nil, 204)
	refuse(admin, "assign root to broad audience", http.MethodPost, "/root"+assignments,
		record{"subject": record{"type": "authenticated", "id": "*"}}, http.StatusBadRequest, "PERMISSION_SET_SUBJECT_NOT_ALLOWED")
	refuse(admin, "delete protected root", http.MethodDelete, "/root", nil, http.StatusBadRequest, "PROTECTED_PERMISSION_SET")
	assertAssignmentList("root guards preserved the administrator assignment", "/root", rootAssignment)

	assignmentPath := newPath + assignments + "/" + assignmentID
	call(admin, "revoke user assignment", http.MethodDelete, assignmentPath, nil, http.StatusNoContent)
	refuse(admin, "revoke missing assignment", http.MethodDelete, assignmentPath, nil, http.StatusNotFound, "ASSIGNMENT_NOT_FOUND")
	assertAssignmentList("revoked assignment is absent", newPath)
	assertHeld("limited user no longer holds test set", "")
	denyRead("limited read after revocation")
	readSurface("revoked", limited, false)
	probeRole("revoked", false)
	refuse(limited, "revoked directory", http.MethodGet, directory, nil, 403, "AUTHORIZATION_DENIED")

	assertAssigned(newPath, renamed)
	call(limited, "limited read after reassigning", http.MethodGet, newPath, nil, http.StatusOK)
	deleteOp := operation()
	mutationRequest(t, admin, "delete assigned set", http.MethodDelete, base+newPath, nil, deleteOp, "", 204)
	mutationRequest(t, admin, "replay deletion", http.MethodDelete, base+newPath, nil, deleteOp, "", 204)
	refuse(admin, "read deleted set", http.MethodGet, newPath, nil, http.StatusNotFound, "PERMISSION_SET_NOT_FOUND")
	assertHeld("deleted set no longer effective", "")
	denyRead("limited read after set deletion")
	call(admin, "recreate deleted set", http.MethodPost, "", record{"key": renamed, "grants": grants}, http.StatusCreated)
	mutationRequest(t, admin, "old delete cannot delete recreated role", http.MethodDelete, base+newPath, nil, deleteOp, "", 204)
	assertAssignmentList("recreation does not revive deleted assignments", newPath)
	denyRead("limited read after set recreation")
	call(admin, "remove recreated set", http.MethodDelete, newPath, nil, http.StatusNoContent)
	refuse(admin, "assign missing set", http.MethodPost, newPath+assignments, assignment, http.StatusNotFound, "PERMISSION_SET_NOT_FOUND")
	return problems
}
