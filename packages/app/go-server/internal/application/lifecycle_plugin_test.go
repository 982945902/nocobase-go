package application

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPostgresLifecycleRecoveryAfterLockedRead(t *testing.T) {
	cfg, password := stagePostgresPlugins(t, `{}`, "app-plugin-lifecycle-example")
	app, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	})
	send := pluginRequests(t, &app)
	admin := send(nil, "POST", "auth/sign-in/username", fmt.Sprintf(`{"username":"testroot","password":%q}`, password), 200, nil)
	const route = "lifecycleExample/invoices"
	send(admin, "GET", route, "", 200, nil)
	tx, err := app.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(t.Context(), `LOCK TABLE lifecycle_example_invoices IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	send(admin, "GET", route, "", 500, nil)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var reply struct{ Data []json.RawMessage }
	send(admin, "GET", route, "", 200, &reply)
	if reply.Data == nil {
		t.Fatal("invoice list did not recover")
	}
	send(admin, "GET", route+"/lifecycle", "", 200, nil)
	count := 0
	for _, queue := range app.queues.DescribeQueues() {
		if queue.Scope == "@nocobase/app-plugin-lifecycle-example" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("recovered provider owns %d job queues", count)
	}
}

func TestPostgresLifecyclePlugin(t *testing.T) {
	ctx := t.Context()
	if os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" {
		t.Skip("requires private PostgreSQL cluster")
	}
	const eventBody = `{"id":"check-signature","type":"payment.unknown","occurredAt":"2026-12-01T00:00:00Z","recordId":"1","data":{}}`
	signer := exec.CommandContext(ctx, "node", "--import", "tsx", "--input-type=module", "-e", `
		import { WebhookReceiver } from '../../../../examples/app-plugin-lifecycle-example/server/webhooks/receiver.ts';
		process.stdout.write(new WebhookReceiver().sign(process.argv[1]));`, eventBody)
	signature, err := signer.Output()
	if err != nil {
		t.Fatal(err)
	}
	cfg, password := stagePostgresPlugins(t, `{}`, "app-plugin-lifecycle-example")
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	send := pluginRequests(t, &app)
	const (
		base          = "lifecycleExample/"
		tickets       = base + "tickets"
		orders        = base + "orders"
		fulfilments   = base + "fulfilments"
		events        = base + "sandbox/events"
		ticketTiming  = base + "parameterGroups/ticketTiming?workflow=tickets"
		customer      = "actAs=customer-li"
		otherCustomer = "actAs=customer-wang"
		agent         = "actAs=agent-zhou"
		finance       = "actAs=zhao"
	)
	for _, body := range []string{eventBody + " ", eventBody} {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://localhost:13000/main/api/"+base+"webhooks/payments", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Sandbox-Signature", string(signature))
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		var response struct {
			Error struct{ Reason string }
			Data  struct{ Outcome, Code string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if body == eventBody {
			if w.Code != 200 || response.Data.Outcome != "ignored" || response.Data.Code != "UNKNOWN_EVENT" {
				t.Fatalf("signed webhook returned %d %+v", w.Code, response)
			}
		} else if w.Code != 401 || response.Error.Reason != "INVALID_SIGNATURE" {
			t.Fatalf("altered webhook returned %d %+v", w.Code, response)
		}
	}
	send(nil, "GET", tickets+"?"+customer, "", 401, nil)
	send(nil, "POST", orders, `{"title":"Headphones","customerId":"customer-li","amountCents":39900}`, 401, nil)
	var adminUser, memberUser struct{ User struct{ ID string } }
	admin := send(nil, "POST", "auth/sign-in/username", fmt.Sprintf(`{"username":"testroot","password":%q}`, password), 200, &adminUser)
	member := send(nil, "POST", "auth/sign-up/email", fmt.Sprintf(`{"name":"Member","username":"member","email":"member@example.org","password":%q}`, rand.Text()), 200, &memberUser)
	if adminUser.User.ID == "" || memberUser.User.ID == "" || adminUser.User.ID == memberUser.User.ID {
		t.Fatalf("expected distinct admin and member identities, got admin=%q member=%q", adminUser.User.ID, memberUser.User.ID)
	}

	type record struct {
		ID, Status, RequesterID, AssigneeID, PaymentSessionID, PaymentRef string
	}
	type blocker struct{ Code, Kind string }
	type transition struct {
		Transition, From, To, ActorID, RequestID string
		Input                                    map[string]any
	}
	type view struct {
		Lifecycle, State string
		Version          int
		Record           record
		Replayed         bool
		Management       *struct{ Actions []string }
		Available        []struct {
			Name     string
			Allowed  bool
			Blockers []blocker
		}
		History struct {
			Transitions []transition
			EffectRuns  []struct{ Effect, Status string }
		}
	}
	readView := func(session pluginSession, path string) view {
		t.Helper()
		var reply struct{ Data view }
		send(session, "GET", path, "", 200, &reply)
		return reply.Data
	}
	create := func(path, body, state string) record {
		t.Helper()
		var reply struct{ Data record }
		send(member, "POST", path, body, 201, &reply)
		if reply.Data.ID == "" || reply.Data.Status != state {
			t.Fatalf("%s: expected a new record in %q, got %+v", path, state, reply.Data)
		}
		return reply.Data
	}
	assertHistory := func(current view, want ...string) {
		t.Helper()
		got := make([]string, 0, len(current.History.Transitions))
		for _, step := range current.History.Transitions {
			got = append(got, step.Transition)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s record %s: transition history %v, want %v", current.Lifecycle, current.Record.ID, got, want)
		}
	}
	problem := func(session pluginSession, method, path, body string, status int, reason string, blockers ...blocker) {
		t.Helper()
		var reply struct {
			Error struct {
				Reason, Domain string
				Metadata       struct{ Blockers []blocker }
			}
		}
		send(session, method, path, body, status, &reply)
		if reply.Error.Reason != reason || reply.Error.Domain != "lifecycleExample" || !slices.Equal(reply.Error.Metadata.Blockers, blockers) {
			t.Fatalf("%s %s: error %+v, want %s with blockers %v", method, path, reply.Error, reason, blockers)
		}
	}

	const ticketBody = `{"subject":"Cannot sign in","description":"The account is locked","category":"account","priority":"high"}`
	problem(member, "POST", tickets+"?"+agent, ticketBody, 403, "GUARD_REJECTED", blocker{"customersOnly", "permission"})
	ticket := create(tickets+"?"+customer, ticketBody, "new")
	if ticket.RequesterID != "customer-li" {
		t.Fatalf("ticket requester = %q, want customer-li", ticket.RequesterID)
	}
	ticketPath := tickets + "/" + ticket.ID
	customerView := readView(member, ticketPath+"?"+customer)
	agentView := readView(member, ticketPath+"?"+agent)
	if customerView.Lifecycle != "tickets" || customerView.Record.ID != ticket.ID || customerView.State != "new" || customerView.Management != nil {
		t.Fatalf("unexpected customer view: %+v", customerView)
	}
	assertHistory(customerView, "$create")
	if customerView.History.Transitions[0].ActorID != "customer-li" {
		t.Fatalf("unexpected ticket creation actor: %+v", customerView.History.Transitions[0])
	}
	customerReplyAllowed, customerReplyBlocked, agentReplyAllowed := false, false, false
	for _, action := range customerView.Available {
		if action.Name == "customerReply" {
			customerReplyAllowed = action.Allowed
		}
		if action.Name == "reply" {
			customerReplyBlocked = !action.Allowed && slices.Contains(action.Blockers, blocker{"agentOnly", "permission"})
		}
	}
	for _, action := range agentView.Available {
		if action.Name == "reply" {
			agentReplyAllowed = action.Allowed
		}
	}
	if !customerReplyAllowed || !customerReplyBlocked || !agentReplyAllowed {
		t.Fatalf("unexpected actions: customer=%+v agent=%+v", customerView.Available, agentView.Available)
	}
	adminView := readView(admin, ticketPath+"?"+customer)
	if adminView.Management == nil || !slices.Contains(adminView.Management.Actions, "restartAt") {
		t.Fatalf("admin ticket view lacks restart action: %+v", adminView.Management)
	}
	problem(member, "POST", ticketPath+"/management", `{}`, 403, "MANAGEMENT_FORBIDDEN")

	var group struct {
		Data struct {
			Key, Origin string
			Revision    int
			CanUpdate   bool
			Values      struct{ WaitMinutes int }
		}
	}
	send(member, "GET", ticketTiming+"&"+customer, "", 200, &group)
	if g := group.Data; g.Key != "ticketTiming" || g.Origin != "default" || g.Revision != 0 || g.CanUpdate || g.Values.WaitMinutes != 2 {
		t.Fatalf("unexpected default ticket configuration: %+v", g)
	}
	const configure = `{"values":{"waitMinutes":15},"expectedRevision":0,"requestId":"ticket-timing-1"}`
	problem(member, "PUT", ticketTiming+"&"+customer, configure, 403, "PARAMETER_ACCESS_DENIED")
	for range 2 {
		send(member, "PUT", ticketTiming+"&"+finance, configure, 200, &group)
		if g := group.Data; g.Key != "ticketTiming" || g.Origin != "configuration" || g.Revision != 1 || !g.CanUpdate || g.Values.WaitMinutes != 15 {
			t.Fatalf("unexpected saved ticket configuration: %+v", g)
		}
	}
	problem(member, "PUT", ticketTiming+"&"+finance, `{"values":{"waitMinutes":20},"expectedRevision":0,"requestId":"ticket-timing-stale"}`, 409, "CONFIGURATION_CONFLICT")

	replyBody := fmt.Sprintf(`{"transition":"reply","input":{"message":"Try signing in again"},"requestId":"agent-reply","expectVersion":%d}`, agentView.Version)
	problem(member, "POST", ticketPath+"/fire?"+customer, replyBody, 403, "GUARD_REJECTED", blocker{"agentOnly", "permission"})
	problem(member, "POST", ticketPath+"/fire?"+otherCustomer, `{"transition":"customerReply","input":{"message":"Still locked"},"requestId":"wrong-customer"}`, 403, "GUARD_REJECTED", blocker{"requesterOnly", "permission"})
	var fired struct{ Data view }
	send(member, "POST", ticketPath+"/fire?"+agent, replyBody, 200, &fired)
	if v := fired.Data; v.State != "awaitingCustomer" || v.Record.AssigneeID != "agent-zhou" || v.Replayed || v.Version <= agentView.Version {
		t.Fatalf("unexpected agent reply: %+v", v)
	}
	assertHistory(fired.Data, "$create", "reply")
	step := fired.Data.History.Transitions[1]
	if step.From != "new" || step.To != "awaitingCustomer" || step.ActorID != "agent-zhou" || step.RequestID != "agent-reply" || step.Input["message"] != "Try signing in again" {
		t.Fatalf("unexpected reply history: %+v", step)
	}
	send(member, "POST", ticketPath+"/fire?"+agent, replyBody, 200, &fired)
	if !fired.Data.Replayed || fired.Data.State != "awaitingCustomer" {
		t.Fatalf("unexpected agent reply replay: %+v", fired.Data)
	}
	assertHistory(fired.Data, "$create", "reply")

	order := create(orders, `{"title":"Headphones","customerId":"customer-li","amountCents":39900}`, "draft")
	orderPath := orders + "/" + order.ID
	draft := readView(member, orderPath)
	assertHistory(draft, "$create")
	checkout := fmt.Sprintf(`{"transition":"checkout","requestId":"order-checkout","expectVersion":%d}`, draft.Version)
	send(admin, "POST", orderPath+"/fire?"+customer, checkout, 200, nil)
	var waiting view
	deadline := time.Now().Add(10 * time.Second)
	for {
		waiting = readView(member, orderPath)
		if waiting.State == "awaitingPayment" && slices.ContainsFunc(waiting.History.EffectRuns, func(run struct{ Effect, Status string }) bool {
			return run.Effect == "orders.createCheckout" && run.Status == "succeeded"
		}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("checkout effect did not complete: %+v", waiting)
		}
		time.Sleep(25 * time.Millisecond)
	}
	assertHistory(waiting, "$create", "checkout", "checkoutCreated")
	if waiting.History.Transitions[0].ActorID != memberUser.User.ID || waiting.History.Transitions[1].ActorID != adminUser.User.ID || waiting.Record.PaymentSessionID == "" {
		t.Fatalf("unexpected checkout session or actors: %+v", waiting)
	}

	type event struct {
		EventID, Source, Type, RecordID, Status, Outcome string
		Deliveries                                       int
	}
	var payment, shipmentEvent struct{ Data event }
	send(member, "POST", base+"sandbox/orders/"+order.ID+"/pay", `{"outcome":"paid","hold":true}`, 201, &payment)
	if e := payment.Data; e.EventID == "" || e.Source != "payments" || e.Type != "checkout.paid" || e.RecordID != order.ID || e.Status != "held" || e.Deliveries != 0 || e.Outcome != "" {
		t.Fatalf("unexpected held checkout event: %+v", e)
	}
	shipment := create(fulfilments, `{"title":"Order #1024","customerId":"customer-wang"}`, "preparing")
	shipmentPath := fulfilments + "/" + shipment.ID
	send(member, "POST", events, fmt.Sprintf(`{"source":"payments","type":"payment.captured","recordId":%q,"data":{"paymentRef":"pi_1"}}`, shipment.ID), 201, &shipmentEvent)
	if e := shipmentEvent.Data; e.Outcome != "applied" || e.Deliveries != 1 {
		t.Fatalf("unexpected payment signal: %+v", e)
	}
	if v := readView(member, shipmentPath); v.State != "preparing" {
		t.Fatalf("shipment moved before warehouse signal: %+v", v)
	}

	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	app, err = Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	persisted := readView(member, ticketPath+"?"+customer)
	if persisted.State != "awaitingCustomer" || persisted.Record.AssigneeID != "agent-zhou" {
		t.Fatalf("ticket changed after restart: %+v", persisted)
	}
	assertHistory(persisted, "$create", "reply")
	send(member, "GET", ticketTiming+"&"+customer, "", 200, &group)
	if g := group.Data; g.Revision != 1 || g.Values.WaitMinutes != 15 || g.CanUpdate {
		t.Fatalf("ticket timing changed after restart: %+v", g)
	}
	parameterHistory := base + "parameterHistory/tickets/" + ticket.ID
	var parameters struct {
		Data struct {
			Recorded bool
			Snapshot *struct {
				RecordID string
				Values   struct{ WaitMinutes int }
			}
		}
	}
	send(member, "GET", parameterHistory+"?"+customer, "", 200, &parameters)
	if p := parameters.Data; !p.Recorded || p.Snapshot == nil || p.Snapshot.RecordID != ticket.ID || p.Snapshot.Values.WaitMinutes != 2 {
		t.Fatalf("ticket's original configuration snapshot was lost: %+v", p)
	}
	problem(member, "GET", parameterHistory+"?"+otherCustomer, "", 403, "PARAMETER_ACCESS_DENIED")

	var orderEvents struct{ Data []event }
	send(member, "GET", events+"?lifecycle=orders&recordId="+order.ID, "", 200, &orderEvents)
	if len(orderEvents.Data) != 1 || orderEvents.Data[0] != payment.Data {
		t.Fatalf("held payment event changed after restart: %+v", orderEvents.Data)
	}
	if v := readView(member, orderPath); v.State != "awaitingPayment" || v.Record.PaymentSessionID != waiting.Record.PaymentSessionID {
		t.Fatalf("order changed before webhook delivery: %+v", v)
	}
	var session struct {
		Data struct{ SessionID, OrderID, Status, PaymentRef string }
	}
	send(member, "GET", base+"sandbox/checkouts/"+waiting.Record.PaymentSessionID, "", 200, &session)
	if s := session.Data; s.SessionID != waiting.Record.PaymentSessionID || s.OrderID != order.ID || s.Status != "paid" || s.PaymentRef == "" {
		t.Fatalf("checkout state changed after restart: %+v", s)
	}
	var delivery struct{ Data event }
	deliverPath := events + "/" + payment.Data.EventID + "/deliver"
	for i, outcome := range []string{"applied", "replayed"} {
		send(member, "POST", deliverPath, "", 200, &delivery)
		if e := delivery.Data; e.EventID != payment.Data.EventID || e.Status != "delivered" || e.Outcome != outcome || e.Deliveries != i+1 {
			t.Fatalf("payment delivery %d: got %+v, want %s", i+1, e, outcome)
		}
	}
	paid := readView(member, orderPath)
	if paid.State != "paid" || paid.Record.PaymentRef != session.Data.PaymentRef {
		t.Fatalf("unexpected paid order: %+v", paid)
	}
	assertHistory(paid, "$create", "checkout", "checkoutCreated", "paymentSucceeded")

	inProgress := readView(member, shipmentPath)
	if inProgress.State != "preparing" {
		t.Fatalf("unexpected shipment after restart: %+v", inProgress)
	}
	assertHistory(inProgress, "$create", "paymentCaptured")
	send(member, "POST", events, fmt.Sprintf(`{"source":"warehouse","type":"pick.completed","recordId":%q,"data":{"picker":"Li"}}`, shipment.ID), 201, &shipmentEvent)
	if e := shipmentEvent.Data; e.Outcome != "applied" || e.Deliveries != 1 {
		t.Fatalf("unexpected warehouse signal: %+v", e)
	}
	ready := readView(member, shipmentPath)
	if ready.State != "readyToShip" {
		t.Fatalf("shipment did not retain both signals: %+v", ready)
	}
	assertHistory(ready, "$create", "paymentCaptured", "picked")
}
