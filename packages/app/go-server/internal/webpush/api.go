package webpush

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

func pushError(code string) *apierror.Error {
	status := map[string]apierror.Status{
		"missing": apierror.NotFoundStatus, "owned": apierror.PermissionDenied,
		"unavailable": apierror.Unavailable, "limited": apierror.ResourceExhausted,
		"endpoint": apierror.InvalidArgument, "payload": apierror.InvalidArgument,
		"paused": apierror.Unavailable, "expired": apierror.FailedPrecondition,
		"network": apierror.Unavailable, "gateway_auth": apierror.FailedPrecondition,
		"gateway_limited": apierror.Unavailable, "gateway": apierror.Unavailable,
		"device_limit_reached": apierror.Aborted,
	}[code]
	return apierror.New(apierror.Options{Status: status, Reason: "PUSH_" + strings.ToUpper(code), Domain: "webPush", Message: "Web Push " + code + "."})
}

// RegisterAPI installs the application-local device API, separate from public static assets.
func (s *Service) RegisterAPI(mux *http.ServeMux, principal func(*http.Request) (authorization.Principal, error), credential func(*http.Request) (*authorization.Permissions, error), checkChannel func(context.Context, string, string) error) {
	register := func(pattern string, write bool, handler func(http.ResponseWriter, *http.Request, string) error) {
		mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Cache-Control", "no-store")
			if r.Method == http.MethodHead {
				return apierror.NewHTTP(http.StatusNotFound, "Not found")
			}
			if credential != nil {
				acl, err := credential(r)
				if err != nil {
					return err
				}
				if acl != nil {
					if write {
						return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "API_KEY_SESSION_FORBIDDEN", Domain: "apiKeys", Message: "This operation requires a signed-in session."})
					}
					return handler(w, r, acl.Principal().ID)
				}
			}
			user, err := principal(r)
			if err != nil {
				return err
			}
			if user.Type != authorization.UserPrincipal || user.ID == "" {
				return apierror.New(apierror.Options{Status: apierror.Unauthenticated, Reason: "USER_REQUIRED", Domain: "webPush", Message: "Sign in as a user to manage devices."})
			}
			return handler(w, r, user.ID)
		}))
	}
	register("GET /api/webPush/key", false, s.readKey)
	register("GET /api/webPush/subscriptions", false, s.listDevices)
	register("POST /api/webPush/subscriptions", true, s.saveDevice)
	register("PATCH /api/webPush/subscriptions/{id}", true, s.updateDevice)
	register("DELETE /api/webPush/subscriptions/{id}", true, s.deleteDevice)
	register("POST /api/webPush/subscriptions/{id}/test", true, func(w http.ResponseWriter, r *http.Request, userID string) error {
		return s.testDevice(w, r, userID, checkChannel)
	})
}

func (s *Service) readKey(w http.ResponseWriter, r *http.Request, _ string) error {
	settings, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	var publicKey any
	if settings.PrivateKey != "" && s.keys.Ready() {
		key, err := vapidKey(settings.PrivateKey)
		if err != nil {
			return err
		}
		publicKey = key.public
	}
	return jsonResponse(w, http.StatusOK, map[string]any{"data": map[string]any{"publicKey": publicKey}})
}

func (s *Service) listDevices(w http.ResponseWriter, r *http.Request, userID string) error {
	devices, err := s.list(r.Context(), userID)
	if err != nil {
		return err
	}
	return jsonResponse(w, http.StatusOK, map[string]any{"data": devices, "meta": map[string]int{"total": len(devices)}})
}

func (s *Service) saveDevice(w http.ResponseWriter, r *http.Request, userID string) error {
	var input saveInput
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if err := input.validate(); err != nil {
		return err
	}
	settings, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	if settings.PrivateKey == "" || !s.keys.Ready() {
		return pushError("unavailable")
	}
	key, err := vapidKey(settings.PrivateKey)
	if err != nil {
		return err
	}
	limit := settings.MaxDevices
	if limit <= 0 {
		limit = defaultMaxDevices
	}
	device, err := s.subscribe(r.Context(), userID, input, key.public, limit)
	if err != nil {
		return err
	}
	return jsonResponse(w, http.StatusOK, map[string]any{"data": device})
}

func requestID(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		return "", invalidField("id", "Invalid UUID.")
	}
	return id, nil
}

func (s *Service) updateDevice(w http.ResponseWriter, r *http.Request, userID string) error {
	id, err := requestID(r)
	if err != nil {
		return err
	}
	var input struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if input.Enabled == nil {
		return invalidField("enabled", "Expected a boolean.")
	}
	device, err := s.update(r.Context(), userID, id, *input.Enabled)
	if err != nil {
		return err
	}
	return jsonResponse(w, http.StatusOK, map[string]any{"data": device})
}

func (s *Service) deleteDevice(w http.ResponseWriter, r *http.Request, userID string) error {
	id, err := requestID(r)
	if err != nil {
		return err
	}
	if err := s.remove(r.Context(), userID, id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) testDevice(w http.ResponseWriter, r *http.Request, userID string, checkChannel func(context.Context, string, string) error) error {
	id, err := requestID(r)
	if err != nil {
		return err
	}
	if err := s.test(r.Context(), userID, id, checkChannel); err != nil {
		return err
	}
	return jsonResponse(w, http.StatusAccepted, map[string]any{"data": map[string]bool{"ok": true}})
}

func invalidField(field, message string) error {
	return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{field}, Message: message}})
}

func readJSON(w http.ResponseWriter, r *http.Request, dest any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		var wrongType *json.UnmarshalTypeError
		if errors.As(err, &wrongType) && wrongType.Field != "" {
			return invalidField(wrongType.Field, "Invalid value.")
		}
		return invalidField("body", "Invalid JSON object.")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return invalidField("body", "Invalid JSON object.")
	}
	return nil
}

func jsonResponse(w http.ResponseWriter, status int, body any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(body)
}
