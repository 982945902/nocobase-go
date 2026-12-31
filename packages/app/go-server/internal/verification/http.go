package verification

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
)

// Access binds verification to the host's browser-session and credential resolvers.
// Principal returns a 401 for an absent session, including on the public send route.
type Access struct {
	Principal     func(*http.Request) (authorization.Principal, error)
	Credential    func(*http.Request) (*authorization.Permissions, error)
	ClientAddress func(*http.Request) string
}

// Register mounts an explicitly configured deployment using the shared host.
// Applications with transient SMS delivery should construct one singleton via New and Mount it.
func Register(mux *http.ServeMux, h *host.Host) error {
	if h == nil {
		return errors.New("verification requires an application host")
	}
	if !h.Config.HasPlugin(PackageName) {
		return nil
	}
	cfg, err := ParseConfig(h.Config.Setting("verification").Value)
	if err != nil {
		return err
	}
	service, err := New(h.DB, Options{Config: cfg, SecretKeys: h.Config.SecretKeys})
	if err != nil {
		return err
	}
	var credential func(*http.Request) (*authorization.Permissions, error)
	if h.Permissions != nil {
		credential = func(r *http.Request) (*authorization.Permissions, error) {
			permissions, err := h.Permissions(r)
			if missingSession(err) {
				return nil, nil
			}
			if err != nil || (permissions != nil && permissions.IsCredential()) {
				return permissions, err
			}
			return nil, nil
		}
	}
	address, err := authentication.NewClientAddress(h.Config.Auth.Advanced)
	if err != nil {
		return err
	}
	return service.Mount(mux, Access{Principal: h.Principal, Credential: credential, ClientAddress: address})
}

func (s *Service) Mount(mux *http.ServeMux, access Access) error {
	if mux == nil || access.Principal == nil {
		return errors.New("verification routes require a router and session resolver")
	}
	if access.ClientAddress == nil {
		access.ClientAddress, _ = authentication.NewClientAddress(nil)
	}
	mount := func(pattern string, optional bool, handle func(http.ResponseWriter, *http.Request, string) (any, error)) {
		mux.Handle(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Cache-Control", "no-store")
			userID, err := access.user(r, optional)
			if err != nil {
				return err
			}
			data, err := handle(w, r, userID)
			if err != nil {
				payload := apierror.ToError(err).Payload("")
				if seconds, ok := payload.Metadata["retryAfterSeconds"].(int); ok && payload.Code == http.StatusTooManyRequests && payload.Domain == "verification" {
					w.Header().Set("Retry-After", strconv.Itoa(seconds))
				}
				return err
			}
			w.Header().Set("Content-Type", "application/json")
			return json.NewEncoder(w).Encode(struct {
				Data any `json:"data"`
			}{Data: data})
		}))
	}
	mount("POST /api/verification/codes/send", true, func(w http.ResponseWriter, r *http.Request, userID string) (any, error) {
		input, err := decode(w, r, field{"scene", true, nameIssue}, field{"phone", false, targetLengthIssue}, field{"purpose", false, nameIssue})
		if err != nil {
			return nil, err
		}
		var address string
		if userID == "" {
			address = access.ClientAddress(r)
		}
		return s.Send(r.Context(), SendInput{Scene: input["scene"], Target: input["phone"], UserID: userID, Purpose: input["purpose"], ClientAddress: address})
	})
	mount("GET /api/verification/me/phone", false, func(_ http.ResponseWriter, r *http.Request, userID string) (any, error) {
		return s.GetPhone(r.Context(), userID)
	})
	mount("PUT /api/verification/me/phone", false, func(w http.ResponseWriter, r *http.Request, userID string) (any, error) {
		input, err := decode(w, r, field{"phone", true, phoneIssue}, otpField)
		if err != nil {
			return nil, err
		}
		return s.BindPhone(r.Context(), userID, input["phone"], input["code"], r.Header.Get("X-Verification-Token"))
	})
	mount("POST /api/verification/stepUpTokens", false, func(w http.ResponseWriter, r *http.Request, userID string) (any, error) {
		input, err := decode(w, r, field{"purpose", true, nameIssue}, otpField)
		if err != nil {
			return nil, err
		}
		return s.IssueStepUp(r.Context(), userID, input["purpose"], input["code"])
	})
	return nil
}

func (a Access) user(r *http.Request, optional bool) (string, error) {
	if a.Credential != nil {
		credential, err := a.Credential(r)
		if err != nil {
			return "", err
		}
		if credential != nil {
			if !optional && credential.IsCredential() && !credential.CredentialFollowsPerson() {
				return "", apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "SCOPED_KEY_FORBIDDEN", Domain: "authentication", Message: "This endpoint does not accept scoped API keys or service-account keys."})
			}
			return "", apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "API_KEY_SESSION_FORBIDDEN", Domain: "apiKeys", Message: "This operation requires a signed-in session."})
		}
	}
	principal, err := a.Principal(r)
	if err != nil {
		if optional && missingSession(err) {
			return "", nil
		}
		return "", err
	}
	if principal.ID == "" {
		if optional {
			return "", nil
		}
		return "", apierror.New(apierror.Options{Status: apierror.Unauthenticated, Reason: "AUTHENTICATION_REQUIRED", Domain: "authentication", Message: "Authentication required."})
	}
	if principal.Type != authorization.UserPrincipal {
		return "", failure(apierror.PermissionDenied, "VERIFICATION_SESSION_REQUIRED", "A signed-in person is required.")
	}
	return principal.ID, nil
}

func missingSession(err error) bool {
	if err == nil {
		return false
	}
	payload := apierror.ToError(err).Payload("")
	return payload.Code == http.StatusUnauthorized && payload.Reason == "AUTHENTICATION_REQUIRED"
}

type field struct {
	name     string
	required bool
	validate func(string) (code, message string)
}

var otpField = field{"code", true, otpIssue}

func nameIssue(value string) (string, string) {
	if !namePattern.MatchString(value) {
		return "invalid_format", "Invalid string: must match pattern /" + namePattern.String() + "/"
	}
	return "", ""
}

func otpIssue(value string) (string, string) {
	if !codePattern.MatchString(value) {
		return "invalid_format", `Invalid string: must match pattern /^\d{6}$/`
	}
	return "", ""
}

func phoneIssue(value string) (string, string) {
	if !phonePattern.MatchString(value) {
		return "custom", "Expected an E.164 phone number."
	}
	return "", ""
}

func targetLengthIssue(value string) (string, string) {
	if value == "" {
		return "too_small", "Too small: expected string to have >=1 characters"
	}
	if utf8.RuneCountInString(value) > 256 {
		return "too_big", "Too big: expected string to have <=256 characters"
	}
	return "", ""
}

func inputType(raw []byte) string {
	if len(raw) == 0 {
		return "undefined"
	}
	switch raw[0] {
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	case '{':
		return "object"
	case '[':
		return "array"
	default:
		return "number"
	}
}

func decode(w http.ResponseWriter, r *http.Request, fields ...field) (map[string]string, error) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (mediaType != "application/json" && !(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))) {
		return nil, apierror.InvalidInput(nil)
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil || !json.Valid(data) {
		return nil, apierror.InvalidInput(nil)
	}
	data = bytes.TrimSpace(data)
	if received := inputType(data); received != "object" {
		return nil, apierror.InvalidInput([]apierror.InputIssue{{Code: "invalid_type", Message: "Invalid input: expected object, received " + received}})
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	_, _ = decoder.Token()
	raw := make(map[string]json.RawMessage, len(fields))
	var keys []string
	for decoder.More() {
		key, _ := decoder.Token()
		name := key.(string)
		if _, seen := raw[name]; !seen {
			keys = append(keys, name)
		}
		var value json.RawMessage
		_ = decoder.Decode(&value)
		raw[name] = value
	}
	result := make(map[string]string, len(fields))
	var issues []apierror.InputIssue
	for _, f := range fields {
		value, supplied := raw[f.name]
		if !supplied && !f.required {
			continue
		}
		delete(raw, f.name)
		if received := inputType(value); received != "string" {
			issues = append(issues, apierror.InputIssue{Path: []any{f.name}, Code: "invalid_type", Message: "Invalid input: expected string, received " + received})
			continue
		}
		var text string
		_ = json.Unmarshal(value, &text)
		if code, message := f.validate(text); code != "" {
			issues = append(issues, apierror.InputIssue{Path: []any{f.name}, Code: code, Message: message})
			continue
		}
		result[f.name] = text
	}
	if len(raw) != 0 {
		names := make([]string, 0, len(raw))
		for _, name := range keys {
			if _, unknown := raw[name]; unknown {
				names = append(names, `"`+name+`"`)
			}
		}
		label := "Unrecognized key: "
		if len(names) > 1 {
			label = "Unrecognized keys: "
		}
		issues = append(issues, apierror.InputIssue{Message: label + strings.Join(names, ", "), Code: "unrecognized_keys"})
	}
	if len(issues) != 0 {
		return nil, apierror.InvalidInput(issues)
	}
	return result, nil
}
