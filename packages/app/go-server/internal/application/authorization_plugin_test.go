package application

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"nocobase.local/server/internal/authorization"
)

func TestPostgresAuthorizationPlugin(t *testing.T) {
	const settings = `{}`
	cfg, password := stagePostgresPlugins(t, settings, "app-plugin-authorization-example")
	app, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()

	request := pluginRequests(t, &app)
	client := 0
	signIn := func(username, password string) (pluginSession, string) {
		t.Helper()
		client++
		request := pluginRequestsFrom(t, &app, fmt.Sprintf("192.0.2.%d:1234", client))
		var login struct{ User struct{ ID string } }
		session := request(nil, http.MethodPost, "auth/sign-in/username", fmt.Sprintf(`{"username":%q,"password":%q}`, username, password), http.StatusOK, &login)
		if len(session) == 0 || login.User.ID == "" {
			t.Fatalf("sign-in for %s did not return a session and user ID", username)
		}
		return session, login.User.ID
	}
	const demoPassword = "AuthzExample123!"
	admin, _ := signIn("testroot", password)
	assistant, assistantID := signIn("sales_assistant", demoPassword)
	engineer, engineerID := signIn("sales_engineer", demoPassword)
	delivery, deliveryID := signIn("sales_delivery", demoPassword)
	proposal, proposalID := signIn("sales_proposal", demoPassword)

	type selector struct {
		Key         string
		Title       authorization.Label
		Collections []string
	}
	var options struct {
		Data struct {
			Collections []struct {
				Name         string
				Title        authorization.Label
				RecordAccess []string
				Fields       []string
			}
			RecordAccess []selector
		}
	}
	request(admin, http.MethodGet, "authorization/defaultAccess/options", "", http.StatusOK, &options)
	const quoteCollection = "authorizationExampleQuotes"
	const prepared = "example.sales.prepared"
	foundQuotes := false
	for _, item := range options.Data.Collections {
		if slices.Contains(item.RecordAccess, prepared) != (item.Name == quoteCollection) {
			t.Fatalf("wrong selector visibility for %s: %v", item.Name, item.RecordAccess)
		}
		if item.Name == "authorizationExampleOrders" && !slices.Equal(item.Fields, []string{"id", "projectId", "quoteId", "title", "status", "deliveryReference", "carrierId"}) {
			t.Fatalf("unexpected order fields after delivery migration: %v", item.Fields)
		}
		if item.Name == quoteCollection {
			foundQuotes = item.Title.Key == "sales.quotes" && slices.Equal(item.RecordAccess, []string{"allRecords", "customFilter", prepared, "example.sales.own", "example.sales.region", "example.sales.public"})
		}
	}
	if !foundQuotes || !slices.ContainsFunc(options.Data.RecordAccess, func(item selector) bool {
		return item.Key == prepared && item.Title.Key == "sales.scope.prepared" && slices.Equal(item.Collections, []string{quoteCollection})
	}) {
		t.Fatal("missing sales selector declaration or quote metadata")
	}

	const prefix = "authorizationExample/"
	sales := func(session pluginSession, method, route, body string, status int, out any) {
		t.Helper()
		request(session, method, prefix+route, body, status, out)
	}
	failure := func(session pluginSession, method, route, body string, status int, reason string) {
		t.Helper()
		var reply struct{ Error struct{ Reason string } }
		sales(session, method, route, body, status, &reply)
		if reply.Error.Reason != reason {
			t.Fatalf("%s %s: got reason %q, want %q", method, route, reply.Error.Reason, reason)
		}
	}

	for _, action := range []string{"findMany", "findOne", "count", "updateOne"} {
		failure(nil, http.MethodPost, "salesProjects/"+action, `{}`, http.StatusUnauthorized, "AUTHENTICATION_REQUIRED")
	}
	sales(nil, http.MethodGet, "sales/projects", "", http.StatusUnauthorized, nil)
	sales(nil, http.MethodPost, "reset", `{}`, http.StatusUnauthorized, nil)

	for _, account := range []struct {
		session pluginSession
		id      string
		role    string
	}{
		{assistant, assistantID, "example-sales-assistant"},
		{engineer, engineerID, "example-sales-engineer"},
		{delivery, deliveryID, "example-sales-delivery"},
		{proposal, proposalID, "example-sales-engineer"},
		{admin, "", ""},
	} {
		type role struct {
			Key     string
			Sources []authorization.Subject
		}
		var context struct {
			Data struct {
				CanReset *bool
				Roles    []role
			}
		}
		sales(account.session, http.MethodGet, "context", "", http.StatusOK, &context)
		if context.Data.CanReset == nil || *context.Data.CanReset != (account.role == "") {
			t.Fatalf("unexpected reset capability for %q: %+v", account.role, context.Data)
		}
		if account.role == "" && (len(context.Data.Roles) < 2 || context.Data.Roles[0].Key != "root" || context.Data.Roles[1].Key != "member") {
			t.Fatal("expected the administrator's root assignment before member")
		}
		if account.role != "" && !slices.ContainsFunc(context.Data.Roles, func(entry role) bool {
			return entry.Key == account.role && slices.Contains(entry.Sources, authorization.Subject{Type: "user", ID: account.id})
		}) {
			t.Fatalf("role %q lacks the direct user source for %q: %+v", account.role, account.id, context.Data.Roles)
		}
	}

	checkPermission := func(session pluginSession, allowed, denied []authorization.Check) {
		t.Helper()
		var reply struct{ Data authorization.Snapshot }
		request(session, http.MethodGet, "authorization/permissions", "", http.StatusOK, &reply)
		if reply.Data.Unrestricted {
			t.Fatal("sales account received unrestricted permissions")
		}
		has := func(check authorization.Check) bool {
			return slices.ContainsFunc(reply.Data.Permissions, func(permission authorization.Permission) bool {
				return permission.Resource == check.Resource && slices.Contains(permission.Actions, check.Action)
			})
		}
		for _, check := range allowed {
			if !has(check) {
				t.Errorf("permission snapshot lacks %+v", check)
			}
		}
		for _, check := range denied {
			if has(check) {
				t.Errorf("permission snapshot unexpectedly grants %+v", check)
			}
		}
	}
	checkPermission(assistant, []authorization.Check{
		authorization.PageAccess("example.sales.projects"),
		authorization.ActionAccess("example.sales.projects", "view"),
	}, []authorization.Check{authorization.ActionAccess("example.sales.projects", "edit")})
	checkPermission(delivery, []authorization.Check{
		authorization.PageAccess("example.sales.orders"),
		authorization.ActionAccess("example.sales.orders", "deliver"),
	}, []authorization.Check{
		authorization.PageAccess("example.sales.projects"),
		authorization.ActionAccess("example.sales.quotes", "view"),
	})

	var projects struct{ Data []struct{ ID string } }
	sales(engineer, http.MethodPost, "salesProjects/findMany", `{}`, http.StatusOK, &projects)
	var projectIDs []string
	for _, project := range projects.Data {
		projectIDs = append(projectIDs, project.ID)
	}
	slices.Sort(projectIDs)
	if !slices.Equal(projectIDs, []string{"project-1", "project-2", "project-3"}) {
		t.Fatalf("project view scope returned %v", projectIDs)
	}
	var count struct{ Data int }
	sales(engineer, http.MethodPost, "salesProjects/count", `{}`, http.StatusOK, &count)
	if count.Data != 3 {
		t.Fatalf("project count bypassed view scope: %d", count.Data)
	}
	sales(delivery, http.MethodPost, "salesProjects/findMany", `{}`, http.StatusForbidden, nil)
	sales(delivery, http.MethodGet, "sales/quotes", "", http.StatusForbidden, nil)
	const projectUpdate = `{"filter":{"id":"project-2"},"values":{"notes":"Qualified"}}`
	sales(assistant, http.MethodPost, "salesProjects/updateOne", projectUpdate, http.StatusForbidden, nil)
	sales(engineer, http.MethodPost, "salesProjects/updateOne", `{"filter":{"id":"project-3"},"values":{"notes":"Outside edit scope"}}`, http.StatusNotFound, nil)
	sales(engineer, http.MethodPost, "salesProjects/updateOne", projectUpdate, http.StatusOK, nil)
	failure(engineer, http.MethodPost, "salesProjects/updateOne", fmt.Sprintf(`{"filter":{"id":"project-2"},"values":{"notes":"Denied edit","ownerId":%q}}`, assistantID), http.StatusBadRequest, "INVALID_INPUT")
	checkProject := func(notes string) {
		t.Helper()
		var project struct{ Data struct{ ID, OwnerID, Notes string } }
		sales(engineer, http.MethodPost, "salesProjects/findOne", `{"filter":{"id":"project-2"}}`, http.StatusOK, &project)
		if project.Data.ID != "project-2" || project.Data.OwnerID != engineerID || project.Data.Notes != notes {
			t.Fatalf("project after update: %+v, want original owner and notes %q", project.Data, notes)
		}
	}
	checkProject("Qualified")

	type quote struct {
		ID, ProjectID, Notes, Status string
		Amount                       int
		Operations                   struct{ Edit, Submit string }
	}
	quotes := func(session pluginSession) map[string]quote {
		t.Helper()
		var reply struct{ Data []quote }
		sales(session, http.MethodGet, "sales/quotes", "", http.StatusOK, &reply)
		rows := make(map[string]quote, len(reply.Data))
		for _, row := range reply.Data {
			rows[row.ID] = row
		}
		return rows
	}
	if rows := quotes(assistant); len(rows) != 2 || rows["quote-1"].ID == "" || rows["quote-history-1"].ID == "" {
		t.Fatalf("assistant quote view scope returned %+v", rows)
	}
	rows := quotes(engineer)
	if _, visible := rows["quote-4"]; visible {
		t.Fatal("confidential quote visible to its preparer")
	}
	for _, want := range []struct{ id, project, edit, submit string }{
		{"quote-2", "project-2", "allowed", "allowed"},
		{"quote-5", "project-2", "outsideScope", "quoteScope"},
		{"quote-6", "project-3", "allowed", "projectScope"},
	} {
		row := rows[want.id]
		if row.ProjectID != want.project || row.Operations.Edit != want.edit || row.Operations.Submit != want.submit {
			t.Errorf("quote %s eligibility: %+v, want %+v", want.id, row, want)
		}
	}
	failure(engineer, http.MethodPatch, "sales/quotes/quote-5", `{"amount":16000}`, http.StatusForbidden, "FORBIDDEN")
	sales(engineer, http.MethodPatch, "sales/quotes/quote-6", `{"amount":19000}`, http.StatusOK, nil)
	for _, id := range []string{"quote-4", "quote-5", "quote-6", "missing-quote"} {
		failure(engineer, http.MethodPost, "sales/quotes/"+id+"/submit", `{}`, http.StatusForbidden, "FORBIDDEN")
	}
	failure(assistant, http.MethodPost, "sales/quotes/quote-1/submit", `{}`, http.StatusForbidden, "AUTHORIZATION_DENIED")
	sales(engineer, http.MethodPatch, "sales/quotes/quote-2", `{"amount":15000,"notes":"Final price"}`, http.StatusOK, nil)
	sales(engineer, http.MethodPost, "sales/quotes/quote-2/submit", `{}`, http.StatusOK, nil)
	failure(engineer, http.MethodPost, "sales/quotes/quote-2/submit", `{}`, http.StatusBadRequest, "STATE_CONFLICT")
	sales(proposal, http.MethodPatch, "sales/quotes/quote-7", `{"amount":22000}`, http.StatusOK, nil)
	sales(proposal, http.MethodPost, "sales/quotes/quote-7/submit", `{}`, http.StatusOK, nil)
	checkQuote := func(session pluginSession, id, status, notes string, amount int) {
		t.Helper()
		row := quotes(session)[id]
		if row.ID != id || row.Status != status || row.Notes != notes || row.Amount != amount {
			t.Fatalf("quote %s: %+v, want status %q, notes %q and amount %d", id, row, status, notes, amount)
		}
	}
	checkQuote(engineer, "quote-5", "draft", "Prepared by a colleague", 15000)
	checkQuote(engineer, "quote-6", "draft", "Prepared for another region", 19000)
	checkQuote(proposal, "quote-7", "submitted", "Cross-region handover to the proposal engineer", 22000)

	const relationsRoute = "sales/orders/order-1/relations"
	type relationTarget struct{ ID, Title string }
	type orderRelations struct {
		ID, Access string
		Carrier    *relationTarget
		Checks     []struct {
			ID, Title string
			Done      bool
		}
		Collaborators []relationTarget
		Operations    map[string][]string
		Options       map[string][]relationTarget
	}
	relations := func(session pluginSession) orderRelations {
		t.Helper()
		var reply struct{ Data orderRelations }
		sales(session, http.MethodGet, relationsRoute, "", http.StatusOK, &reply)
		return reply.Data
	}
	if row := relations(assistant); row.ID != "order-1" || row.Access != "notGranted" || len(row.Operations["carrier"]) != 0 || len(row.Options) != 0 {
		t.Fatalf("assistant order relation capabilities: %+v", row)
	}
	if row := relations(delivery); row.ID != "order-1" || row.Access != "allowed" || !slices.Contains(row.Operations["carrier"], "connect") {
		t.Fatalf("delivery order relation capabilities: %+v", row)
	} else {
		var ids []string
		for _, carrier := range row.Options["carrier"] {
			ids = append(ids, carrier.ID)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, []string{"express", "freight"}) {
			t.Fatalf("delivery carrier options: %v", ids)
		}
	}
	const connectCarrier = `{"carrier":{"connect":{"id":"express"}}}`
	failure(assistant, http.MethodPatch, relationsRoute, connectCarrier, http.StatusForbidden, "AUTHORIZATION_DENIED")
	failure(delivery, http.MethodPatch, "sales/orders/order-3/relations", connectCarrier, http.StatusForbidden, "FORBIDDEN")
	failure(delivery, http.MethodPatch, relationsRoute, `{"carrierId":"freight"}`, http.StatusBadRequest, "INVALID_INPUT")
	sales(delivery, http.MethodPatch, relationsRoute, connectCarrier, http.StatusOK, nil)
	sales(delivery, http.MethodPatch, relationsRoute, `{"checks":{"create":[{"id":"check-1","title":"Inspect package","done":false}]}}`, http.StatusOK, nil)
	sales(delivery, http.MethodPatch, relationsRoute, `{"checks":{"update":[{"filter":{"id":"check-1"},"values":{"done":true}}]}}`, http.StatusOK, nil)
	sales(delivery, http.MethodPatch, relationsRoute, `{"collaborators":{"connect":[{"where":{"id":"freight"},"through":{"note":"Review"}}]}}`, http.StatusOK, nil)
	sales(delivery, http.MethodPatch, relationsRoute, `{"collaborators":{"connect":[{"where":{"id":"express"},"through":{"internalNote":"Denied"}}]}}`, http.StatusForbidden, nil)
	// A relation after the check create fails. Reload the order to verify the transaction rolled back the check.
	failure(delivery, http.MethodPatch, relationsRoute, `{"checks":{"create":[{"id":"rolled-back-check","title":"Must roll back","done":false}]},"collaborators":{"connect":[{"where":{"id":"missing-carrier"},"through":{"note":"Review"}}]}}`, http.StatusForbidden, "FORBIDDEN")
	if row := relations(delivery); row.Carrier == nil || row.Carrier.ID != "express" || len(row.Checks) != 1 || row.Checks[0].ID != "check-1" || !row.Checks[0].Done || len(row.Collaborators) != 1 || row.Collaborators[0].ID != "freight" {
		t.Fatalf("unexpected relations after denied changes: %+v", row)
	}

	const deliverRoute = "sales/orders/order-1/deliver"
	const deliveryBody = `{"deliveryReference":"SHIP-100"}`
	failure(assistant, http.MethodPost, deliverRoute, deliveryBody, http.StatusForbidden, "AUTHORIZATION_DENIED")
	failure(delivery, http.MethodPost, "sales/orders/order-3/deliver", deliveryBody, http.StatusForbidden, "FORBIDDEN")
	failure(delivery, http.MethodPost, "sales/orders/missing-order/deliver", deliveryBody, http.StatusForbidden, "FORBIDDEN")
	failure(delivery, http.MethodPost, deliverRoute, `{"deliveryReference":"   "}`, http.StatusBadRequest, "DELIVERY_REFERENCE_REQUIRED")
	sales(delivery, http.MethodPost, deliverRoute, deliveryBody, http.StatusOK, nil)
	failure(delivery, http.MethodPost, deliverRoute, `{"deliveryReference":"SHIP-101"}`, http.StatusBadRequest, "STATE_CONFLICT")
	failure(delivery, http.MethodPatch, relationsRoute, connectCarrier, http.StatusBadRequest, "STATE_CONFLICT")
	checkOrder := func(status, reference string) {
		t.Helper()
		type order struct {
			ID, QuoteID, Status string
			DeliveryReference   *string
		}
		var reply struct {
			Data []order
			Meta struct{ Navigation struct{ Projects, Quotes, Orders bool } }
		}
		sales(delivery, http.MethodGet, "sales/orders", "", http.StatusOK, &reply)
		if nav := reply.Meta.Navigation; nav.Projects || nav.Quotes || !nav.Orders {
			t.Errorf("delivery navigation: %+v", nav)
		}
		slices.SortFunc(reply.Data, func(a, b order) int { return strings.Compare(a.ID, b.ID) })
		if len(reply.Data) != 2 || reply.Data[0].ID != "order-1" || reply.Data[1].ID != "order-2" {
			t.Fatalf("delivery order scope: %+v", reply.Data)
		}
		row := reply.Data[0]
		referenceMatches := row.DeliveryReference == nil && reference == "" || row.DeliveryReference != nil && *row.DeliveryReference == reference
		if row.QuoteID != "quote-history-1" || row.Status != status || !referenceMatches {
			t.Fatalf("order-1: %+v, want historical quote, status %q and delivery reference %q", row, status, reference)
		}
	}

	failure(engineer, http.MethodPost, "reset", `{}`, http.StatusForbidden, "FORBIDDEN")
	checkProject("Qualified")
	checkQuote(engineer, "quote-2", "submitted", "Final price", 15000)
	checkOrder("delivered", "SHIP-100")
	var reset struct{ Data struct{ Saved bool } }
	sales(admin, http.MethodPost, "reset", `{}`, http.StatusOK, &reset)
	if !reset.Data.Saved {
		t.Fatal("administrator reset did not report that it saved")
	}
	checkProject("Fictional demonstration record")
	checkQuote(engineer, "quote-2", "draft", "Draft", 12000)
	checkOrder("ready", "")
	if row := relations(delivery); row.Access != "allowed" || row.Carrier != nil || len(row.Checks) != 0 || len(row.Collaborators) != 0 {
		t.Fatalf("relations after administrator reset: %+v", row)
	}
}
