package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/scheduler"
	"nocobase.local/server/internal/script"
)

type keyRequest struct{}
type idleSweep struct{}

func validateKeyRoutes(spec manifest, o Options) error {
	if !o.InspectSubscriptions && (o.APIKeys == nil || o.Scheduler == nil || o.Authorization == nil || !o.Authorization.APIKeys) {
		return errors.New("missing API key service")
	}
	expected := o.APIKeys.Routes()
	for _, r := range spec.Routes {
		key := r.Method + " " + r.Path
		if expected[key] == "" || r.Scope != "api" || !r.Auth || !r.Authz || r.StandaloneAuth || r.Repository != nil {
			return errors.New("invalid API key route: " + key)
		}
		delete(expected, key)
	}
	if len(expected) > 0 {
		return errors.New("missing API key routes")
	}
	return nil
}

// These routes intersect at e.g. /objects/catalog. Hono uses declaration
// order; ServeMux rejects the patterns before it can dispatch either one.
type keyLookups map[string]http.Handler

func (l keyLookups) match(path string, h http.Handler) bool {
	switch path {
	case "/apiKeys/objects/:business", "/apiKeys/scopeObjects/:group", "/apiKeys/members/:keyId", "/apiKeys/:keyId/catalog":
		l[path] = h
		return true
	}
	return false
}
func (l keyLookups) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	section, value := r.PathValue("section"), r.PathValue("value")
	for _, param := range []string{"business", "group", "keyId"} {
		if h := l["/apiKeys/"+section+"/:"+param]; h != nil {
			r.SetPathValue(param, value)
			h.ServeHTTP(w, r)
			return
		}
	}
	if value == "catalog" {
		r.SetPathValue("keyId", section)
		l["/apiKeys/:keyId/catalog"].ServeHTTP(w, r)
		return
	}
	apierror.NotFound(w, r)
}
func (s *serviceRuntime) sweepIdle(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
	var out map[string]any
	ctx = context.WithValue(script.Maintenance(ctx), idleSweep{}, s)
	err := s.invokeJSON(ctx, map[string]bool{"sweepIdle": true}, &out)
	return out, err
}
func (s *serviceRuntime) keyHost(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	if call, _ := ctx.Value(keyRequest{}).(*apikeys.Invocation); call != nil {
		return call.Call(ctx, method, raw)
	}
	if ctx.Value(idleSweep{}) == s {
		if strings.HasPrefix(method, "apiKeys.idle.") {
			return s.options.APIKeys.Service.IdleCall(ctx, method, raw)
		}
		if method == "apiKeys.remind" && s.options.Notifications != nil {
			var input struct {
				IdempotencyKey string
				Source         struct{ Type, ReferenceID string }
				Messages       map[string]map[string]any
			}
			if json.Unmarshal(raw, &input) == nil && input.Source.Type == "api-keys" && input.Source.ReferenceID != "" && strings.HasPrefix(input.IdempotencyKey, "api-keys:") && len(input.Messages) == 1 {
				for name, msg := range input.Messages {
					if name != s.options.APIKeys.InboxChannel() {
						break
					}
					result, err := s.options.Notifications.Send(ctx, notification.Dispatch{ChannelName: name, SourceType: input.Source.Type, SourceID: input.Source.ReferenceID, Message: msg, IdempotencyKey: input.IdempotencyKey})
					if err != nil {
						return nil, err
					}
					return json.Marshal(result)
				}
			}
		}
	}
	if phase, _ := ctx.Value(startupPhaseKey{}).(*startupPhase); phase != nil && phase.command == "start" && method == "apiKeys.register" {
		var job struct {
			Scope, Name string
			Options     struct{ Cron, TZ string }
			Meta        struct {
				Visibility, Overlap string
				Title, Description  *scheduler.Label
			}
		}
		if json.Unmarshal(raw, &job) == nil && job.Scope == apikeys.PackageName && job.Name == "idle" && job.Meta.Visibility == "system" && job.Meta.Overlap == "skip" {
			return json.RawMessage("null"), s.options.Scheduler.RegisterJob(ctx, scheduler.Job{Scope: job.Scope, Name: job.Name, Cron: job.Options.Cron, Timezone: job.Options.TZ, Visibility: job.Meta.Visibility, TitleLabel: job.Meta.Title, DescriptionLabel: job.Meta.Description, Execute: s.sweepIdle})
		}
	}
	return nil, errors.New("API key service not available in this scope")
}
