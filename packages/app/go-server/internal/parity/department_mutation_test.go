package parity

import (
	"fmt"
	"net/http"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresDepartmentMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream != "" && packaged != "" {
		requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-department")
	}
	original, native, password := postgresMutationPair(t)
	var want, got map[string]record
	originalOK := t.Run("original", func(t *testing.T) { want = exerciseDepartmentMutations(t, original, password) })
	nativeOK := t.Run("native", func(t *testing.T) { got = exerciseDepartmentMutations(t, native, password) })
	if originalOK && nativeOK {
		for step, expected := range want {
			if !reflect.DeepEqual(got[step], expected) {
				for field, value := range expected {
					if !reflect.DeepEqual(got[step][field], value) {
						t.Errorf("%s: error field %s differs", step, field)
					}
				}
				for field := range got[step] {
					if _, exists := expected[field]; !exists {
						t.Errorf("%s: unexpected error field %s", step, field)
					}
				}
			}
		}
	}
}

func exerciseDepartmentMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const (
		departments = "departments"
		memberName  = "Parity Department Member"
		username    = "paritydepartmentmember"
	)
	assert := func(step string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s did not match the expected value", step)
		}
	}
	objects := func(step string, value any, count int) []record {
		t.Helper()
		items, ok := value.([]any)
		if !ok || len(items) != count {
			t.Fatalf("%s: expected %d entries", step, count)
		}
		result := make([]record, len(items))
		for i, item := range items {
			result[i], ok = item.(record)
			if !ok {
				t.Fatalf("%s: expected an object at index %d", step, i)
			}
		}
		return result
	}
	call := func(app testApp, step, method, path string, input record, status int) record {
		t.Helper()
		return mutationRequest(t, app, step, method, path, input, "", "", status)
	}
	errors := map[string]record{}
	reject := func(app testApp, step, method, path string, input record, status int, reason, domain string) {
		t.Helper()
		response := call(app, step, method, path, input, status)
		problem := mutationObject(t, response, "error")
		assert(step+" code", problem["code"], float64(status))
		assert(step+" reason", problem["reason"], reason)
		assert(step+" domain", problem["domain"], domain)
		assert(step+" request ID", problem["requestId"], mutationRequestID)
		errors[step] = problem
	}
	rejectDepartment := func(step, method, path string, input record, status int, reason string) {
		t.Helper()
		reject(admin, step, method, path, input, status, reason, "department")
	}
	login := func(app testApp, name string) record {
		t.Helper()
		return mutationObject(t, call(app, "sign in "+name, http.MethodPost, "auth/sign-in/username", record{"username": name, "password": password}, http.StatusOK), "user")
	}
	adminID := mutationString(t, login(admin, "parityroot"), "id")
	operationKey := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
	user := mutationObject(t, mutationRequest(t, admin, "create department member", http.MethodPost, "users", record{
		"name": memberName, "username": username, "email": username + "@example.test", "password": password,
	}, operationKey, "", http.StatusCreated), "data")
	memberID := mutationString(t, user, "id")
	member := newTestApp(t, admin.url)
	assert("member sign-in identity", login(member, username)["id"], memberID)
	anonymous := newTestApp(t, admin.url)
	treePath := departments + "/tree"
	create := func(name string, parent any, path string) string {
		t.Helper()
		created := mutationObject(t, call(admin, "create "+name, http.MethodPost, departments, record{"name": name, "parentId": parent}, http.StatusCreated), "data")
		assert(name+" name", created["name"], name)
		assert(name+" parent", created["parentId"], parent)
		assert(name+" path", created["path"], path)
		assert(name+" initial membership", created["memberCount"], float64(0))
		return mutationString(t, created, "id")
	}
	sales := create("Sales", nil, "Sales")
	engineering := create("Engineering", nil, "Engineering")
	east := create("East", sales, "Sales/East")
	field := create("Field", east, "Sales/East/Field")
	title := mutationObject(t, call(admin, "create job title", http.MethodPost, departments+"/job-titles", record{"name": "Director"}, http.StatusCreated), "data")
	titleID := mutationString(t, title, "id")
	assert("created job title", title, record{"id": titleID, "name": "Director", "enabled": true})
	departmentPath := func(id string) string { return departments + "/" + id }
	memberPath := departments + "/users/" + memberID
	replacePath := memberPath + "/replaceAssignments"
	me := func(step string) record {
		t.Helper()
		return call(member, step, http.MethodGet, departments+"/me", nil, http.StatusOK)
	}
	assert("unassigned member's own departments", me("own departments before assignment")["data"], []any{})

	person := record{"id": memberID, "name": memberName, "username": username, "disabled": false}
	membership := func(userID string, jobTitle any, leader bool) record {
		return record{"userId": userID, "jobTitleId": jobTitle, "isLeader": leader}
	}
	add := func(step, departmentID string, member record) {
		t.Helper()
		added := mutationObject(t, call(admin, step, http.MethodPost, departmentPath(departmentID)+"/addMembers", record{"members": []record{member}}, http.StatusOK), "data")
		assert(step+" count", added, record{"added": float64(1)})
	}
	add("add primary department with title", field, membership(memberID, titleID, true))
	add("add secondary department", engineering, membership(memberID, nil, false))

	checkDirectory := func(step, departmentID string, want ...string) {
		t.Helper()
		candidates := call(admin, step+" candidates", http.MethodGet, departments+"/candidates?departmentId="+departmentID+"&includeDescendants=true", nil, http.StatusOK)
		assert(step+" visible count", mutationObject(t, candidates, "meta")["total"], float64(len(want)))
		people := objects(step+" candidates", candidates["data"], len(want))
		scope := call(admin, step+" users scope", http.MethodPost, "users/scopes/resolve", record{
			"conditions": []record{{"type": "department.members", "params": record{"departmentIds": []string{departmentID}, "includeDescendants": true}}},
		}, http.StatusOK)
		expected := make([]any, len(want))
		for i, id := range want {
			assert(step+" candidate", people[i]["id"], id)
			expected[i] = id
		}
		assert(step+" user IDs", mutationObject(t, scope, "data")["userIds"], expected)
	}
	checkDirectory("old ancestor", sales, memberID)

	type treeNode struct {
		id, name, parent string
		sort, headcount  int
		leader           bool
	}
	readTree := func(step string, expected ...treeNode) record {
		t.Helper()
		body := call(admin, step, http.MethodGet, treePath, nil, http.StatusOK)
		tree := mutationObject(t, body, "data")
		assert(step+" total departments", mutationObject(t, body, "meta")["total"], float64(len(expected)))
		assert(step+" totals", tree["totals"], record{"all": float64(2), "assigned": float64(1), "unassigned": float64(1)})
		rows := objects(step, tree["departments"], len(expected))
		byID := make(map[any]record, len(rows))
		for _, row := range rows {
			byID[mutationString(t, row, "id")] = row
		}
		for _, node := range expected {
			var parent any
			if node.parent != "" {
				parent = node.parent
			}
			leaders := []any{}
			if node.leader {
				leaders = append(leaders, person)
			}
			assert(step+" "+node.name, byID[node.id], record{
				"id": node.id, "name": node.name, "parentId": parent, "sort": float64(node.sort), "headcount": float64(node.headcount), "leaders": leaders,
			})
		}
		return body
	}
	initialTree := []treeNode{
		{sales, "Sales", "", 1, 1, false}, {engineering, "Engineering", "", 2, 1, false},
		{east, "East", sales, 1, 1, false}, {field, "Field", east, 1, 1, true},
	}
	readTree("initial hierarchy", initialTree...)
	assignment := func(id string, jobTitle any, primary, leader bool) record {
		return record{"departmentId": id, "jobTitleId": jobTitle, "isPrimary": primary, "isLeader": leader}
	}
	assignmentView := func(id string, jobTitle any, primary, leader bool, path string) record {
		view := assignment(id, jobTitle, primary, leader)
		view["departmentPath"], view["jobTitleName"], view["jobTitleEnabled"] = path, nil, nil
		if jobTitle != nil {
			view["jobTitleName"], view["jobTitleEnabled"] = "Director", true
		}
		return view
	}
	checkAssignments := func(step string, entry record, assignments ...record) {
		t.Helper()
		assert(step+" user", entry["user"], person)
		for i, row := range objects(step, entry["assignments"], len(assignments)) {
			want := assignments[i]
			want["id"] = mutationString(t, row, "id")
			assert(step+" assignment", row, want)
		}
	}
	list := func(step, id string, descendants bool, assignments ...record) {
		t.Helper()
		url := fmt.Sprintf("%s/members?departmentId=%s&includeDescendants=%t", departments, id, descendants)
		body := call(admin, step, http.MethodGet, url, nil, http.StatusOK)
		count := 0
		if len(assignments) > 0 {
			count = 1
		}
		assert(step+" pagination", body["meta"], record{"total": float64(count), "page": float64(1), "pageSize": float64(20)})
		for _, row := range objects(step, body["data"], count) {
			checkAssignments(step, row, assignments...)
		}
	}
	list("direct Sales membership", sales, false)
	list("recursive Sales membership", sales, true, assignmentView(field, titleID, true, true, "Sales/East/Field"))
	readMember := func(step string) record {
		t.Helper()
		return mutationObject(t, call(admin, step, http.MethodGet, memberPath, nil, http.StatusOK), "data")
	}
	checkAssignments("initial member editor", readMember("read initial member"),
		assignmentView(field, titleID, true, true, "Sales/East/Field"), assignmentView(engineering, nil, false, false, "Engineering"))

	patch := record{"name": "West", "parentId": engineering}
	moved := mutationObject(t, call(admin, "move populated subtree", http.MethodPatch, departmentPath(east), patch, http.StatusOK), "data")
	assert("moved department ID", moved["id"], east)
	assert("moved department parent", moved["parentId"], engineering)
	assert("moved department path", moved["path"], "Engineering/West")
	checkDirectory("former ancestor", sales)
	checkDirectory("new ancestor", engineering, memberID)
	movedTree := []treeNode{
		{sales, "Sales", "", 1, 0, false}, {engineering, "Engineering", "", 2, 1, false},
		{east, "West", engineering, 1, 1, false}, {field, "Field", east, 1, 1, true},
	}
	beforeTree := readTree("tree after move", movedTree...)
	beforeMember := readMember("member after move")
	checkAssignments("assignments after moving ancestor", beforeMember,
		assignmentView(field, titleID, true, true, "Engineering/West/Field"), assignmentView(engineering, nil, false, false, "Engineering"))
	list("former ancestor membership after move", sales, true)
	list("recursive destination membership is deduplicated", engineering, true,
		assignmentView(field, titleID, true, true, "Engineering/West/Field"), assignmentView(engineering, nil, false, false, "Engineering"))
	beforeMe := me("own departments after move")
	assert("member's own departments after move", beforeMe["data"], []any{
		record{"id": field, "name": "Field", "path": "Engineering/West/Field", "isPrimary": true, "isLeader": true, "jobTitleName": "Director"},
		record{"id": engineering, "name": "Engineering", "path": "Engineering", "isPrimary": false, "isLeader": false, "jobTitleName": nil},
	})
	fieldPath := departmentPath(field)
	beforeField := mutationObject(t, call(admin, "read department before rejected writes", http.MethodGet, fieldPath, nil, http.StatusOK), "data")
	version := mutationString(t, beforeField, "membersVersion")

	reject(anonymous, "anonymous create", http.MethodPost, departments, record{"name": "Anonymous", "parentId": nil}, http.StatusUnauthorized, "AUTHENTICATION_REQUIRED", "authentication")
	reject(member, "unprivileged tree read", http.MethodGet, treePath, nil, http.StatusForbidden, "AUTHORIZATION_DENIED", "authorization")
	reject(member, "unprivileged subtree move", http.MethodPatch, departmentPath(east), record{"parentId": sales}, http.StatusForbidden, "AUTHORIZATION_DENIED", "authorization")
	reject(member, "unprivileged self-assignment", http.MethodPost, replacePath, record{"assignments": []record{assignment(sales, nil, true, false)}}, http.StatusForbidden, "AUTHORIZATION_DENIED", "authorization")
	rejectDepartment("reject move beneath descendant", http.MethodPatch, departmentPath(engineering), record{"name": "Cyclic", "parentId": field}, http.StatusBadRequest, "DEPARTMENT_PARENT_INVALID")
	rejectDepartment("reject move to absent parent", http.MethodPatch, departmentPath(east), record{"parentId": "missing-department"}, http.StatusBadRequest, "REFERENCED_RESOURCE_NOT_FOUND")
	rejectDepartment("reject duplicate sibling name", http.MethodPost, departments, record{"name": "Sales", "parentId": nil}, http.StatusConflict, "DEPARTMENT_NAME_TAKEN")
	rejectDepartment("reject duplicate member in batch", http.MethodPost, departmentPath(field)+"/addMembers", record{"members": []record{
		membership(adminID, nil, false), membership(memberID, nil, false),
	}}, http.StatusBadRequest, "ASSIGNMENT_DUPLICATED")
	rejectDepartment("reject replacement with two primary assignments", http.MethodPost, replacePath, record{"assignments": []record{
		assignment(sales, nil, true, false), assignment(engineering, nil, true, false),
	}}, http.StatusBadRequest, "PRIMARY_DEPARTMENT_REQUIRED")

	remove := func(version string) record {
		return record{
			"members": record{"expected": record{"count": 1, "version": version}, "default": record{"departmentId": engineering}, "groups": []record{}},
			"records": record{"mode": "transfer", "departmentId": engineering},
		}
	}
	rejectDepartment("reject stale removal", http.MethodPost, fieldPath+"/remove", remove(version+"-stale"), http.StatusConflict, "MEMBERS_CHANGED")
	assert("failed operations preserved the tree", readTree("tree after rejected writes", movedTree...), beforeTree)
	assert("failed operations preserved member assignments", readMember("member after rejected writes"), beforeMember)
	assert("failed operations preserved own departments", me("own departments after rejected writes"), beforeMe)
	assert("failed batch and stale removal preserved the department", mutationObject(t, call(admin, "read department after rejected writes", http.MethodGet, fieldPath, nil, http.StatusOK), "data"), beforeField)

	call(admin, "remove department and transfer its member", http.MethodPost, fieldPath+"/remove", remove(version), http.StatusNoContent)
	rejectDepartment("removed department is absent", http.MethodGet, fieldPath, nil, http.StatusNotFound, "NOT_FOUND")
	readTree("tree after removal",
		treeNode{sales, "Sales", "", 1, 0, false}, treeNode{engineering, "Engineering", "", 2, 1, false}, treeNode{east, "West", engineering, 1, 0, false})
	list("transferred member in destination", engineering, false, assignmentView(engineering, titleID, true, false, "Engineering"))
	checkAssignments("transfer retains title and primary status", readMember("member after removal"), assignmentView(engineering, titleID, true, false, "Engineering"))
	assert("transferred member's own departments", me("own departments after removal")["data"], []any{
		record{"id": engineering, "name": "Engineering", "path": "Engineering", "isPrimary": true, "isLeader": false, "jobTitleName": "Director"},
	})

	replaced := mutationObject(t, call(admin, "replace assignments and set a new primary", http.MethodPost, replacePath, record{
		"assignments": []record{assignment(sales, nil, true, false), assignment(engineering, titleID, false, false)},
	}, http.StatusOK), "data")
	checkAssignments("replaced assignments", replaced,
		assignmentView(sales, nil, true, false, "Sales"), assignmentView(engineering, titleID, false, false, "Engineering"))
	assert("replacement persisted", readMember("read replaced assignments"), replaced)
	checkDirectory("secondary assignment", engineering, memberID)
	list("replacement in primary department", sales, false, assignmentView(sales, nil, true, false, "Sales"))
	readTree("tree after replacement",
		treeNode{sales, "Sales", "", 1, 1, false}, treeNode{engineering, "Engineering", "", 2, 1, false}, treeNode{east, "West", engineering, 1, 0, false})
	return errors
}
