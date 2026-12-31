package application

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"nocobase.local/server/internal/apierror"
)

func TestPostgresOfficeFlowsPlugin(t *testing.T) {
	ctx := t.Context()
	cfg, password := stagePostgresPlugins(t, `{}`, "app-plugin-office-flows-example")
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}()

	const prefix = "officeFlowsExample/"
	request := pluginRequests(t, &app)
	anonymous := pluginRequestsFrom(t, &app, "192.0.2.15:1234")
	credentials := fmt.Sprintf(`{"username":"testroot","password":%q}`, password)
	session := request(nil, http.MethodPost, "auth/sign-in/username", credentials, http.StatusOK, nil)
	if len(session) == 0 {
		t.Fatal("sign-in did not return cookies")
	}
	call := func(method, route, body string, status int, out any) {
		t.Helper()
		request(session, method, prefix+route, body, status, out)
	}
	assertError := func(route, input string, httpStatus int, status apierror.Status, reason string) {
		t.Helper()
		var body apierror.Body
		call(http.MethodPost, route, input, httpStatus, &body)
		if got := body.Error; got.Status != status || got.Reason != reason || got.Domain != "officeFlowsExample" {
			t.Fatalf("POST %s returned %+v, want %s %s in officeFlowsExample", route, got, status, reason)
		}
	}

	const registrar = "?actAs=zhoujie"
	const title = "关于加强数据安全管理的通知"
	const document = `{"values":{"title":"` + title + `","code":"SW-2026-0101","sender":"监管机构","senderRef":"监管〔2026〕12号","summary":"要求各部门开展数据安全自查。","officeOpinion":"财务部统筹。","distributionType":"review"}}`
	anonymous(nil, http.MethodGet, prefix+"config", "", http.StatusUnauthorized, nil)
	anonymous(nil, http.MethodPost, prefix+"incoming"+registrar, document, http.StatusUnauthorized, nil)
	assertError("incoming?actAs=linfeng", document, http.StatusForbidden, apierror.PermissionDenied, "REGISTRAR_ONLY")

	type department struct {
		ID, Name string
		Clerks   []string
	}
	var reference struct{ Data struct{ Departments []department } }
	call(http.MethodGet, "config", "", http.StatusOK, &reference)
	if !slices.ContainsFunc(reference.Data.Departments, func(department department) bool {
		return department.ID == "财务部" && department.Name == "财务部" && slices.Equal(department.Clerks, []string{"gaoyan", "linfeng"})
	}) {
		t.Fatalf("reference config is missing the seeded finance clerks: %+v", reference.Data.Departments)
	}

	type officeRecord struct {
		ID, Title, Status, RegistrarID, RootID, Kind, LifecycleDefinition string
		LifecycleVersion                                                  int
		SignedBy                                                          []string
	}
	type officePage struct {
		Data []officeRecord
		Meta struct{ Page, PageSize, Total int }
	}
	var created struct{ Data officeRecord }
	call(http.MethodPost, "incoming"+registrar, document, http.StatusCreated, &created)
	if got := created.Data; got.ID == "" || got.Title != title || got.Status != "draft" || got.RegistrarID != "zhoujie" || got.LifecycleDefinition != "incoming" || got.LifecycleVersion != 1 {
		t.Fatalf("unexpected new document: %+v", got)
	}
	var listed officePage
	call(http.MethodGet, "incoming?page=1&pageSize=1", "", http.StatusOK, &listed)
	if listed.Meta.Page != 1 || listed.Meta.PageSize != 1 || listed.Meta.Total != 1 || len(listed.Data) != 1 || listed.Data[0].ID != created.Data.ID || listed.Data[0].Status != "draft" {
		t.Fatalf("incoming page did not contain exactly the draft: %+v", listed)
	}

	type transition struct {
		Transition, ActorID, To string
		Version                 int
	}
	type effectRun struct {
		ID, Effect, Status string
		Error              string
		Result             struct{ Created int }
	}
	type managementGroup struct {
		Name    string
		Members []string
	}
	type parameterSnapshot struct {
		Scope, Lifecycle, RecordID, At string
		Revision                       int
		Values                         struct {
			DispatchRules    struct{ AssigneeRole string }
			ManagementGroups []managementGroup
		}
	}
	type officeDetail struct {
		Record      officeRecord
		Description struct {
			Key     string
			Version int
		}
		History struct {
			Transitions []transition
			EffectRuns  []effectRun
		}
		ParameterSnapshot *parameterSnapshot
		Rows              []struct {
			ID, DepartmentName, ChildID string
			Dispatched                  bool
		}
	}
	detail := func(route string) officeDetail {
		t.Helper()
		var body struct{ Data officeDetail }
		call(http.MethodGet, route, "", http.StatusOK, &body)
		return body.Data
	}
	assertHistory := func(view officeDetail, want ...transition) {
		t.Helper()
		if last := want[len(want)-1]; view.Record.Status != last.To || view.Record.LifecycleVersion != last.Version || !slices.Equal(view.History.Transitions, want) {
			t.Fatalf("record %s is %s at version %d with history %+v, want %+v", view.Record.ID, view.Record.Status, view.Record.LifecycleVersion, view.History.Transitions, want)
		}
	}

	incoming := "incoming/" + created.Data.ID
	draft := detail(incoming + registrar)
	createdTransition := transition{"$create", "zhoujie", "draft", 1}
	assertHistory(draft, createdTransition)
	snapshot := draft.ParameterSnapshot
	if draft.Description.Key != "incoming" || draft.Description.Version != 1 || snapshot == nil || snapshot.Scope != "office" || snapshot.Lifecycle != "incoming" || snapshot.RecordID != created.Data.ID || snapshot.At == "" {
		t.Fatalf("draft did not bind to incoming v1 with a parameter snapshot: version %+v, snapshot %+v", draft.Description, snapshot)
	}
	if snapshot.Values.DispatchRules.AssigneeRole != "clerks" || !slices.ContainsFunc(snapshot.Values.ManagementGroups, func(group managementGroup) bool {
		return group.Name == "公司领导" && slices.Equal(group.Members, []string{"yeqing", "caobin"})
	}) {
		t.Fatalf("draft snapshot did not contain the incoming rules and the seeded management group: %+v", snapshot.Values)
	}

	// The route uses the stored definition binding for every transition.
	documentID, err := strconv.ParseInt(created.Data.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	bindDefinition := func(definition string) {
		t.Helper()
		if _, err := app.db.ExecContext(ctx, `UPDATE office_flows_incoming SET lifecycle_definition = $1 WHERE id = $2`, definition, documentID); err != nil {
			t.Fatal(err)
		}
	}
	const submit = `{"transition":"submit"}`
	bindDefinition("incoming.v999")
	assertError(incoming+"/fire"+registrar, submit, http.StatusBadRequest, apierror.FailedPrecondition, "DEFINITION_MISMATCH")
	bindDefinition("incoming")
	assertHistory(detail(incoming+registrar), createdTransition)

	call(http.MethodPost, incoming+"/fire"+registrar, submit, http.StatusNoContent, nil)
	const approve = `{"transition":"approve"}`
	assertError(incoming+"/fire?actAs=zhengkai", approve, http.StatusForbidden, apierror.PermissionDenied, "GUARD_REJECTED")
	call(http.MethodPost, incoming+"/fire?actAs=wuhua", approve, http.StatusNoContent, nil)
	call(http.MethodPost, incoming+"/fire?actAs=zhengkai", approve, http.StatusNoContent, nil)
	var row struct{ Data struct{ ID string } }
	call(http.MethodPost, incoming+"/rows"+registrar, `{"departmentName":"财务部"}`, http.StatusCreated, &row)
	if row.Data.ID == "" {
		t.Fatal("adding the finance distribution row did not return an ID")
	}
	const dispatch = `{"transition":"dispatchClerks"}`
	call(http.MethodPost, incoming+"/fire"+registrar, dispatch, http.StatusNoContent, nil)

	var dispatched officeDetail
	for deadline := time.Now().Add(8 * time.Second); ; {
		dispatched = detail(incoming + registrar)
		runs := dispatched.History.EffectRuns
		if len(runs) == 1 && runs[0].Status == "succeeded" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("finance dispatch effect did not succeed: %+v", runs)
		}
		time.Sleep(50 * time.Millisecond)
	}
	wantDocumentHistory := []transition{
		createdTransition,
		{"submit", "zhoujie", "headReview", 2},
		{"approve", "wuhua", "leaderReview", 3},
		{"approve", "zhengkai", "dispatching", 4},
		{"dispatchClerks", "zhoujie", "dispatching", 5},
	}
	assertHistory(dispatched, wantDocumentHistory...)
	effect := dispatched.History.EffectRuns[0]
	if effect.ID == "" || effect.Effect != "incoming.dispatchClerks" || effect.Result.Created != 1 {
		t.Fatalf("unexpected dispatch result: %+v", effect)
	}
	if len(dispatched.Rows) != 1 || dispatched.Rows[0].ID != row.Data.ID || dispatched.Rows[0].DepartmentName != "财务部" || !dispatched.Rows[0].Dispatched || dispatched.Rows[0].ChildID == "" {
		t.Fatalf("finance row did not produce a clerk task: %+v", dispatched.Rows)
	}
	clerkID := dispatched.Rows[0].ChildID
	assertTasks := func(actor string, assigned bool) {
		t.Helper()
		var page officePage
		call(http.MethodGet, "tasks?actAs="+actor+"&pageSize=1", "", http.StatusOK, &page)
		if assigned {
			if page.Meta.Total != 1 || len(page.Data) != 1 || page.Data[0].ID != clerkID || page.Data[0].RootID != created.Data.ID || page.Data[0].Kind != "clerk" {
				t.Fatalf("%s did not receive exactly the finance clerk task: %+v", actor, page)
			}
		} else if page.Meta.Total != 0 || len(page.Data) != 0 {
			t.Fatalf("%s saw tasks assigned to others: %+v", actor, page)
		}
	}
	assertTasks("gaoyan", true)
	assertTasks("linfeng", true)
	assertTasks("heming", false)
	anonymous(nil, http.MethodGet, prefix+"tasks?actAs=gaoyan", "", http.StatusUnauthorized, nil)

	const sign = `{"transition":"sign","input":{"decision":"C"}}`
	clerk := "tasks/clerk/" + clerkID
	const firstClerk = "?actAs=gaoyan"
	assertError(clerk+"/fire?actAs=heming", sign, http.StatusForbidden, apierror.PermissionDenied, "GUARD_REJECTED")
	call(http.MethodPost, clerk+"/fire"+firstClerk, sign, http.StatusNoContent, nil)
	clerkCreated := transition{"$create", "system", "signing", 1}
	clerkSigned := transition{"sign", "gaoyan", "signing", 2}
	assertHistory(detail(clerk+firstClerk), clerkCreated, clerkSigned)

	err = app.Close()
	app = nil
	if err != nil {
		t.Fatal(err)
	}
	app, err = Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Repeating the dispatch after restart finds no pending rows to dispatch.
	assertError(incoming+"/fire"+registrar, dispatch, http.StatusBadRequest, apierror.InvalidArgument, "INVALID_INPUT")
	persisted := detail(incoming + registrar)
	assertHistory(persisted, wantDocumentHistory...)
	if !slices.Equal(persisted.History.EffectRuns, []effectRun{effect}) || !slices.Equal(persisted.Rows, dispatched.Rows) || !reflect.DeepEqual(persisted.ParameterSnapshot, snapshot) {
		t.Fatalf("restart or redispatch changed the stored effect, distribution row, or snapshot: %+v", persisted)
	}
	assertTasks("gaoyan", true)
	assertError(clerk+"/fire"+firstClerk, sign, http.StatusForbidden, apierror.PermissionDenied, "GUARD_REJECTED")
	assertHistory(detail(clerk+firstClerk), clerkCreated, clerkSigned)
	call(http.MethodPost, clerk+"/fire?actAs=linfeng", sign, http.StatusNoContent, nil)
	reviewing := detail(clerk + firstClerk)
	assertHistory(reviewing, clerkCreated, clerkSigned, transition{"sign", "linfeng", "reviewing", 3})
	if !slices.Equal(reviewing.Record.SignedBy, []string{"gaoyan", "linfeng"}) {
		t.Fatalf("unexpected persisted countersigners: %v", reviewing.Record.SignedBy)
	}
}
