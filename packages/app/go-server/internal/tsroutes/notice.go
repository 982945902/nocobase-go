package tsroutes

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/notification"
)

//go:embed notice.js
var noticeModule string

//go:embed notice_query.js
var noticeQueryModule string

//go:embed notice_settings.js
var noticeSettingsModule string

//go:embed notice_channels.js
var noticeChannelsModule string

//go:embed notice_kinds.js
var noticeKindsModule string

var noticeRoutes = map[string]string{
	"GET /notifications/logs":                          "read",
	"GET /notifications/logs/:logId":                   "read",
	"GET /notifications/channels":                      "read",
	"POST /notifications/channels/:name/test":          "manage",
	"POST /notifications/channels":                     "configure",
	"PATCH /notifications/channels/:name":              "configure",
	"DELETE /notifications/channels/:name":             "configure",
	"GET /notifications/runtimeSettings":               "read",
	"PATCH /notifications/runtimeSettings":             "configure",
	"GET /notifications/kinds":                         "read",
	"GET /notifications/kinds/:kindId":                 "read",
	"PUT /notifications/kinds/:kindId/template":        "manage",
	"POST /notifications/kinds/:kindId/preview":        "read",
	"GET /notifications/deliveries":                    "read",
	"GET /notifications/deliveries/:deliveryId":        "read",
	"POST /notifications/deliveries/:deliveryId/retry": "manage",
	"GET /notifications/preferences":                   "personal",
	"PUT /notifications/preferences":                   "personal",
}

func validateNoticeRoutes(spec manifest, o Options) error {
	if !o.InspectSubscriptions && (o.Notifications == nil || o.Authorization == nil || !o.Authorization.Notice || o.Authorization.Service == nil || o.Authorization.Permissions == nil) {
		return errors.New("notification host required")
	}
	seen := make(map[string]bool, len(noticeRoutes))
	for _, e := range spec.Routes {
		key := e.Method + " " + e.Path
		action := noticeRoutes[key]
		admin := action != "personal"
		if action == "" || seen[key] || e.Scope != "api" || !e.Auth || e.ScopedKeys != admin || e.Authz != admin || e.StandaloneAuth || e.Repository != nil {
			return fmt.Errorf("invalid notification route %s", key)
		}
		seen[key] = true
	}
	if len(seen) != len(noticeRoutes) {
		return errors.New("incomplete notification routes")
	}
	return nil
}

type noticeKey struct{}
type noticeRequest struct {
	ctx                                          context.Context
	service                                      *notification.Service
	tx                                           *sql.Tx
	savepoint                                    bool
	actor, email, action, path, method, delivery string
	provisional, attempt                         string
	pending                                      string
	send                                         json.RawMessage
	wait                                         time.Duration
}

func (n *noticeRequest) close() {
	if n.tx != nil {
		n.tx.Rollback()
		n.tx = nil
	}
}
func (n *noticeRequest) transaction(ctx context.Context, op string) error {
	if n.tx == nil {
		if op != "begin" {
			return errors.New("notification transaction required")
		}
		var err error
		n.tx, err = n.service.ScriptTransaction(n.ctx)
		return err
	}
	switch op {
	case "savepoint":
		if n.action == "personal" && !n.savepoint {
			_, err := n.tx.ExecContext(ctx, "SAVEPOINT notification_preference")
			n.savepoint = err == nil
			return err
		}
	case "release", "undo":
		if n.savepoint {
			if op == "undo" {
				if _, err := n.tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT notification_preference"); err != nil {
					return err
				}
			}
			_, err := n.tx.ExecContext(ctx, "RELEASE SAVEPOINT notification_preference")
			n.savepoint = false
			return err
		}
	case "abort":
		n.close()
		n.savepoint = false
		n.provisional = ""
		return nil
	case "commit":
		if !n.savepoint {
			err := n.tx.Commit()
			n.tx = nil
			if err == nil && n.action != "personal" {
				n.service.ScriptStatusChanged()
			}
			if err == nil && n.provisional != "" {
				n.attempt = n.provisional
			}
			n.provisional = ""
			return err
		}
	}
	return errors.New("invalid notification transaction operation")
}
func (n *noticeRequest) query(ctx context.Context, raw json.RawMessage) (any, error) {
	var op struct{ Operation, Table string }
	if json.Unmarshal(raw, &op) != nil {
		return nil, errors.New("invalid notification query")
	}
	if n.action == "personal" && op.Table != "notificationPreferences" {
		return nil, errors.New("invalid preference table")
	}
	if op.Operation != "select" {
		switch n.action {
		case "personal":
			if n.method != "PUT" || n.tx == nil {
				return nil, errors.New("unauthorized preference write")
			}
		case "manage":
			if n.method != "POST" || n.tx == nil || op.Table == "notificationPreferences" {
				return nil, errors.New("unauthorized notification write")
			}
		case "worker", "timer":
			if op.Table == "notificationPreferences" || op.Table == "notificationDispatches" {
				return nil, errors.New("invalid delivery table")
			}
		default:
			return nil, errors.New("read-only notification operation")
		}
	}
	result, err := n.service.ScriptQuery(ctx, n.tx, raw)
	if err != nil {
		var state interface{ SQLState() string }
		if errors.As(err, &state) && state.SQLState() == "23505" {
			return map[string]any{"uniqueConflict": true}, nil
		}
	}
	return result, err
}
func (n *noticeRequest) call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if n.pending != "" {
		return nil, errors.New("notification operation suspended")
	}
	category, op, _ := strings.Cut(method, ".")
	switch category {
	case "query":
		return n.query(ctx, raw)
	case "tx":
		return nil, n.transaction(ctx, op)
	case "setup":
		if n.action == "timer" || n.action == "configure" || n.action == "manage" {
			return nil, n.service.StartJobs()
		}
	case "recipients":
		if n.action == "read" && (strings.HasPrefix(n.path, "/notifications/logs") || strings.HasPrefix(n.path, "/notifications/deliveries")) {
			return n.service.ScriptRecipients(ctx, raw)
		}
	case "actor":
		if n.action == "personal" {
			return n.email, nil
		}
	case "kind":
		if (op == "save" && n.method == "PUT" && n.action == "manage") || (op == "preview" && n.action == "read") || ((op == "list" || op == "get") && (n.action == "read" || n.action == "manage" || n.action == "personal")) {
			return n.service.ScriptKind(ctx, n.actor, op, raw)
		}
	case "config":
		if op == "read" || op == "update" && n.action == "configure" {
			result, err := n.service.ScriptConfig(ctx, n.actor, op, raw)
			if err != nil {
				if api := apierror.Recognize(err); api != nil {
					return map[string]any{"problem": api.Payload("")}, nil
				}
			}
			return result, err
		}
	case "channel":
		if op == "resolveUsers" && (n.action != "manage" || n.path != "/notifications/channels/:name/test") {
			break
		}
		return n.service.ScriptChannel(ctx, op, raw)
	case "enqueue":
		var payload struct{ DeliveryID string }
		if (n.action == "manage" || n.action == "timer" || n.action == "worker") && n.tx == nil && json.Unmarshal(raw, &payload) == nil {
			return nil, n.service.ScriptEnqueue(ctx, payload.DeliveryID)
		}
	case "submit":
		var payload struct{ DeliveryID, AttemptID string }
		if n.action == "worker" && n.tx == nil && n.attempt != "" && json.Unmarshal(raw, &payload) == nil && payload.DeliveryID == n.delivery && payload.AttemptID == n.attempt {
			n.send = append(json.RawMessage(nil), raw...)
			n.attempt = ""
			n.pending = uuid.NewString()
			return n.pending, nil
		}
	case "sleep":
		var payload struct{ Milliseconds int }
		if n.path == "/notifications/channels/:name/test" && n.tx == nil && json.Unmarshal(raw, &payload) == nil && payload.Milliseconds > 0 && payload.Milliseconds <= 1000 {
			n.wait = time.Duration(payload.Milliseconds) * time.Millisecond
			n.pending = uuid.NewString()
			return n.pending, nil
		}
	}
	return nil, errors.New("notification operation unavailable")
}
func noticeHost(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	n, _ := ctx.Value(noticeKey{}).(*noticeRequest)
	if n == nil {
		return nil, errors.New("notification invocation required")
	}
	value, err := n.call(ctx, strings.TrimPrefix(method, "notice."), raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}
func (n *noticeRequest) execute(ctx context.Context, invoke invokeScript, payload json.RawMessage) (json.RawMessage, error) {
	n.ctx = ctx
	defer n.close()
	ctx = context.WithValue(ctx, noticeKey{}, n)
	if n.action == "personal" {
		ctx = notification.WithScriptQueryScope(ctx, notification.ScriptQueryScope{Actor: n.actor})
	}
	if n.delivery != "" {
		ctx = notification.WithScriptAttempt(ctx, n.delivery, func(id string) { n.provisional = id })
	}
	if n.path == "/notifications/channels/:name/test" {
		ctx = notification.WithScriptQueryScope(ctx, notification.ScriptQueryScope{Owner: notification.PackageName, Direct: true})
	}
	for {
		out, err := invoke(ctx, payload)
		if err != nil {
			return nil, err
		}
		if n.tx != nil {
			return nil, errors.New("notification transaction was left open")
		}
		if n.pending == "" {
			return out, nil
		}
		var value any
		if n.send != nil {
			value, err = n.service.SubmitScriptDelivery(ctx, n.delivery, n.send)
			n.send = nil
		} else {
			timer := time.NewTimer(n.wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				err = ctx.Err()
			case <-timer.C:
			}
			n.wait = 0
		}
		resume := map[string]any{"id": n.pending, "failed": err != nil, "value": value}
		n.pending = ""
		payload, err = json.Marshal(map[string]any{"noticeResume": resume})
		if err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_, _ = invoke(clean, payload)
			return nil, ctx.Err()
		}
	}
}
func (s *serviceRuntime) runNotice(ctx context.Context, id string) error {
	g, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := g.requestContext(ctx)
	defer cancel()
	n := noticeRequest{service: s.options.Notifications, delivery: id, action: "worker"}
	payload, _ := json.Marshal(map[string]string{"noticeJob": id})
	out, err := n.execute(ctx, g.Invoke, payload)
	if err != nil {
		return err
	}
	_, err = serviceResult(out)
	return err
}

func noticeAudit(path, method string, next http.Handler) http.Handler {
	if method != "PUT" || path != "/notifications/kinds/:kindId/template" {
		return next
	}
	capture := false
	return audit.DescribeAudit(audit.RouteOptions{Resource: "settings:notification", Action: "update", OperationName: "Update the text of a notification kind", OperationNameI18n: &audit.Translation{Namespace: notification.PackageName, Key: "audit.updateKindTemplate"}, CaptureBody: &capture, Target: func(r *http.Request) audit.Targets {
		return audit.Targets{Targets: []audit.Target{{Collection: "notificationKinds", Key: map[string]any{"kind": r.PathValue("kindId")}}}}
	}}, next.ServeHTTP)
}
func openNotice(r *http.Request, o Options, d declaration) (*noticeRequest, *authorization.Permissions, error) {
	p, err := o.Authorization.Permissions(r)
	if err != nil {
		return nil, nil, err
	}
	n := &noticeRequest{service: o.Notifications, action: noticeRoutes[d.Method+" "+d.Path], actor: p.Principal().ID, path: d.Path, method: d.Method}
	if n.action == "personal" {
		n.email, err = n.service.ScriptAccount(r, p)
	} else {
		err = p.Require(r.Context(), authorization.ActionAccess("notification", n.action))
	}
	return n, p, err
}
func (n *noticeRequest) protect(ctx context.Context, r *http.Request, body []byte) (context.Context, []byte, error) {
	if n.action == "configure" {
		switch n.method + " " + n.path {
		case "POST /notifications/channels", "PATCH /notifications/channels/:name":
			return n.service.ProtectChannelSettings(ctx, r.PathValue("name"), body)
		case "PATCH /notifications/runtimeSettings":
			return n.service.ProtectRuntimeSettings(ctx, body)
		}
	}
	return ctx, body, nil
}
