package notification

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

const apiPath = "/api/notifications"

type request struct {
	*http.Request
	userID      string
	permissions *authorization.Permissions
}

func problem(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "notifications", Message: message})
}

func input(w http.ResponseWriter, r request, value any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(value)
	if err == nil {
		var extra any
		if decoder.Decode(&extra) == io.EOF {
			return nil
		}
	}
	return problem(apierror.InvalidArgument, "INVALID_INPUT", "Invalid notification request body.")
}

func respond(w http.ResponseWriter, status int, data any, meta map[string]any) error {
	payload := map[string]any{"data": data}
	if meta != nil {
		payload["meta"] = meta
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(payload)
}

func (s *Service) Register(mux *http.ServeMux, principal func(*http.Request) (authorization.Principal, error), permissions func(*http.Request) (*authorization.Permissions, error), authz *authorization.Service) error {
	if s.keyError != nil {
		return s.keyError
	}
	if mux == nil || s.db == nil || principal == nil || authz == nil {
		return errors.New("notification routes require a router, database, and authorization")
	}
	for _, action := range []string{"read", "manage", "configure"} {
		check := authorization.ActionAccess("notification", action)
		if _, exists := authz.LookupAction(check); !exists {
			alias := authorization.Check{Resource: authorization.Resource{Type: "settings", ID: "notification"}, Action: action}
			if err := authz.Register(check, authorization.ActionOptions{Aliases: []authorization.Check{alias}, CredentialAllowed: true, HighRisk: action != "read"}); err != nil {
				return err
			}
		}
	}
	register := func(method, path, action string, handler func(http.ResponseWriter, request) error) {
		mux.HandleFunc(method+" "+apiPath+path, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			var perms *authorization.Permissions
			var err error
			if permissions != nil {
				perms, err = permissions(r)
				if err != nil {
					return err
				}
			}
			var actor authorization.Principal
			if perms != nil {
				actor = perms.Principal()
			} else {
				actor, err = principal(r)
				if err != nil {
					return err
				}
			}
			if action != "" {
				if perms == nil {
					perms, err = authz.Resolve(r.Context(), actor)
					if err != nil {
						return err
					}
				}
				if err = perms.Require(r.Context(), authorization.ActionAccess("notification", action)); err != nil {
					return err
				}
			} else if actor.Type != authorization.UserPrincipal || actor.ID == "" || (perms != nil && perms.IsCredential()) {
				return problem(apierror.Unauthenticated, "NOTIFICATION_AUTHENTICATION_REQUIRED", "Sign in to access notification preferences.")
			}
			return handler(w, request{r, actor.ID, perms})
		}))
	}
	register("GET", "/channels", "read", s.listChannelsRoute)
	register("POST", "/channels", "configure", s.createChannelRoute)
	register("PATCH", "/channels/{name}", "configure", s.updateChannelRoute)
	register("DELETE", "/channels/{name}", "configure", s.deleteChannelRoute)
	register("POST", "/channels/{name}/test", "manage", s.testChannelRoute)
	register("GET", "/runtimeSettings", "read", s.runtimeSettingsRoute)
	register("PATCH", "/runtimeSettings", "configure", s.updateRuntimeSettingsRoute)
	register("GET", "/kinds", "read", s.listKindsRoute)
	register("GET", "/kinds/{kindId}", "read", s.getKindRoute)
	register("POST", "/kinds/{kindId}/preview", "read", s.previewRoute)
	register("PUT", "/kinds/{kindId}/template", "manage", s.updateTemplateRoute)
	register("GET", "/preferences", "", s.getPreferencesRoute)
	register("PUT", "/preferences", "", s.updatePreferencesRoute)
	register("GET", "/logs", "read", func(w http.ResponseWriter, r request) error {
		data, meta, err := s.listLogs(r.Context(), r.URL.Query())
		if err != nil {
			return err
		}
		return respond(w, 200, data, meta)
	})
	register("GET", "/logs/{logId}", "read", func(w http.ResponseWriter, r request) error {
		data, _, err := s.log(r.Context(), r.PathValue("logId"), true)
		if err != nil {
			return err
		}
		return respond(w, 200, data, nil)
	})
	register("GET", "/deliveries", "read", func(w http.ResponseWriter, r request) error {
		data, meta, err := s.listDeliveries(r.Context(), r.URL.Query())
		if err != nil {
			return err
		}
		return respond(w, 200, data, meta)
	})
	register("GET", "/deliveries/{deliveryId}", "read", func(w http.ResponseWriter, r request) error {
		data, err := s.deliveryDetails(r.Context(), r.PathValue("deliveryId"))
		if err != nil {
			return err
		}
		return respond(w, 200, data, nil)
	})
	register("POST", "/deliveries/{deliveryId}/retry", "manage", func(w http.ResponseWriter, r request) error {
		var body struct {
			Reason string `json:"reason"`
		}
		if err := input(w, r, &body); err != nil {
			return err
		}
		if err := s.allow(w, r, "deliveryRetry"); err != nil {
			return err
		}
		data, err := s.retry(r.Context(), r.PathValue("deliveryId"), r.userID, body.Reason)
		if err != nil {
			return err
		}
		return respond(w, 200, data, nil)
	})
	return nil
}

type rateWindow struct {
	count int
	end   time.Time
}

var rateDefaults = map[string]int{"channelTest": 10, "deliveryRetry": 10, "kindPreview": 60, "preferencesUpdate": 60}

func (s *Service) allow(w http.ResponseWriter, r request, action string) error {
	settings, _, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	limit, _ := settings.Values["notification.rateLimits."+action].(map[string]any)
	max, ms := number(limit["max"], rateDefaults[action]), number(limit["windowMs"], 60000)
	now := time.Now()
	key := action + "\x00" + r.userID
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	window := s.rates[key]
	if !now.Before(window.end) {
		if len(s.rates) >= 10000 {
			oldest := key
			end := now.Add(time.Duration(ms) * time.Millisecond)
			for k, other := range s.rates {
				if !now.Before(other.end) {
					delete(s.rates, k)
				} else if other.end.Before(end) {
					oldest, end = k, other.end
				}
			}
			if len(s.rates) >= 10000 {
				delete(s.rates, oldest)
			}
		}
		window = rateWindow{end: now.Add(time.Duration(ms) * time.Millisecond)}
	}
	if window.count >= max {
		w.Header().Set("Retry-After", strconv.Itoa(int((window.end.Sub(now)+time.Second-1)/time.Second)))
		return problem(apierror.ResourceExhausted, "RATE_LIMITED", "Too many notification requests. Try again later.")
	}
	window.count++
	s.rates[key] = window
	return nil
}
