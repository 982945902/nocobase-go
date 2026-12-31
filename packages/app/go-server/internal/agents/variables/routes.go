package variables

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

// Register installs the settings and personal variable routes.
func Register(mux *http.ServeMux, h *host.Host) error {
	store := NewService(h.DB, h.Config.SecretKeys, h.GenerateID)
	store.cliPrefix = applicationCLIPrefix(h)
	for _, mode := range []struct {
		prefix   string
		personal bool
	}{
		{"/api/settings/agents/variables/{scopeKind}/{scopeID}", false},
		{"/api/me/agents/variables/{scopeKind}/{scopeID}", true},
	} {
		for _, route := range []struct {
			method, suffix string
			manage         bool
			handle         func(http.ResponseWriter, *http.Request, Target, string) error
		}{
			{"GET", "", false, store.listHTTP},
			{"GET", "/audits", true, store.auditsHTTP},
			{"POST", "/reveal", true, store.revealHTTP},
			{"PUT", "/{variableName}", true, store.setHTTP},
			{"DELETE", "/{variableName}", true, store.removeHTTP},
		} {
			mux.HandleFunc(route.method+" "+mode.prefix+route.suffix, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
				target := Target{r.PathValue("scopeKind"), r.PathValue("scopeID")}
				userID, err := authorize(h, r, target, mode.personal, route.manage)
				if err != nil {
					return err
				}
				var issues []apierror.InputIssue
				for _, param := range []struct{ name, value string }{
					{"scopeKind", target.Scope}, {"scopeId", target.ScopeID}, {"variableName", r.PathValue("variableName")},
				} {
					if utf8.RuneCountInString(param.value) > 200 {
						issues = append(issues, apierror.InputIssue{Path: []any{param.name}, Code: "too_big", Message: "Too big: expected string to have <=200 characters"})
					}
				}
				if len(issues) > 0 {
					return apierror.InvalidInput(issues)
				}
				return route.handle(w, r, target, userID)
			}))
		}
	}
	return nil
}

var cliSeparators = regexp.MustCompile(`[^A-Z0-9]+`)

var jsonContentType = regexp.MustCompile(`(?i)^application/([a-z.\-]+\+)?json(;\s*[a-z0-9\-]+=([^;]+))*$`)

func applicationCLIPrefix(h *host.Host) string {
	name, _ := h.Config.Setting("agents.cli.name").Value.(string)
	if name == "" && h.Config.Paths.Code != "" {
		var manifest struct {
			Nocobase struct{ CLI struct{ Bin string } }
		}
		if data, err := os.ReadFile(filepath.Join(h.Config.Paths.Code, "package.json")); err == nil && json.Unmarshal(data, &manifest) == nil {
			name = manifest.Nocobase.CLI.Bin
		}
	}
	if name == "" {
		name = "nocobase-app"
	}
	return cliSeparators.ReplaceAllString(strings.ToUpper(name), "_") + "_"
}

func authorize(h *host.Host, r *http.Request, target Target, personal, manage bool) (string, error) {
	ctx := r.Context()
	if personal {
		permission, err := h.Person(r)
		if err != nil {
			return "", err
		}
		if r.Method != http.MethodGet && permission.IsCredential() {
			return "", problem(apierror.PermissionDenied, "FORBIDDEN", "Sign in to change personal settings.")
		}
		userID := permission.Principal().ID
		return userID, PersonalScope(ctx, h, target, userID, manage)
	}
	permission, err := h.Permissions(r)
	if err != nil {
		return "", err
	}
	action := "read"
	if manage {
		action = "manage"
	}
	if !permission.Can(ctx, authorization.ActionAccess("agents.agents", action)) {
		return "", problem(apierror.PermissionDenied, "FORBIDDEN", "This needs agents.agents "+action+" permission.")
	}
	if target.Scope != "agent" {
		return "", notFound("Scope")
	}
	var id string
	err = h.DB.QueryRowContext(ctx, `SELECT "id" FROM "ag_agents" WHERE "id" = ? AND ("source" = 'runner' OR "deleted_at" IS NULL)`, target.ScopeID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFound("Agent")
	}
	return permission.Principal().ID, err
}

// PersonalScope checks the application's scope contribution without administrative bypass.
func PersonalScope(ctx context.Context, h *host.Host, target Target, userID string, manage bool) error {
	if target.Scope == "agent" || target.Scope == "global" || target.ScopeID == "" || h.ScopeAccess == nil {
		return notFound("Scope")
	}
	visible, canManage, err := h.ScopeAccess(ctx, target.Scope, target.ScopeID, userID)
	if err != nil {
		return err
	}
	if !visible {
		return notFound("Scope")
	}
	if manage && !canManage {
		return problem(apierror.PermissionDenied, "FORBIDDEN", "You may not change this.")
	}
	return nil
}

func (s *Service) listHTTP(w http.ResponseWriter, r *http.Request, target Target, _ string) error {
	items, err := list(r.Context(), s.db, target, "")
	if err != nil {
		return err
	}
	return respond(w, map[string]any{"data": items, "meta": map[string]int{"total": len(items)}})
}

func (s *Service) setHTTP(w http.ResponseWriter, r *http.Request, target Target, userID string) error {
	var input setInput
	if jsonContentType.MatchString(r.Header.Get("Content-Type")) {
		var err error
		input, err = parseSetInput(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			return err
		}
	}
	v, err := s.set(r.Context(), target, r.PathValue("variableName"), userID, input)
	if err != nil {
		return err
	}
	return respond(w, map[string]any{"data": v})
}

func parseSetInput(body io.Reader) (setInput, error) {
	var input setInput
	data, err := io.ReadAll(body)
	if err != nil || !json.Valid(data) {
		return input, apierror.NewHTTP(http.StatusBadRequest, "Malformed JSON in request body")
	}
	if data = bytes.TrimSpace(data); data[0] != '{' {
		return input, inputIssue("", "invalid_type", "Invalid input: expected object, received "+inputType(data))
	}
	var value, teamOnly, fromRunner json.RawMessage
	var unknown []string
	seen := map[string]bool{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	_, _ = decoder.Token()
	for decoder.More() {
		key, _ := decoder.Token()
		name := key.(string)
		var raw json.RawMessage
		_ = decoder.Decode(&raw)
		switch name {
		case "value":
			value = raw
		case "teamRunnersOnly":
			teamOnly = raw
		case "fromRunner":
			fromRunner = raw
		default:
			if !seen[name] {
				unknown = append(unknown, `"`+name+`"`)
				seen[name] = true
			}
		}
	}
	var issues []apierror.InputIssue
	for _, field := range []struct {
		name, kind  string
		raw         json.RawMessage
		destination any
	}{
		{"value", "string", value, &input.Value},
		{"teamRunnersOnly", "boolean", teamOnly, &input.TeamRunnersOnly},
		{"fromRunner", "boolean", fromRunner, &input.FromRunner},
	} {
		if len(field.raw) == 0 {
			continue
		}
		if received := inputType(field.raw); received != field.kind {
			issues = append(issues, apierror.InputIssue{Path: []any{field.name}, Code: "invalid_type", Message: "Invalid input: expected " + field.kind + ", received " + received})
			continue
		}
		_ = json.Unmarshal(field.raw, field.destination)
		if field.name == "value" && utf8.RuneCountInString(*input.Value) > 100_000 {
			issues = append(issues, apierror.InputIssue{Path: []any{"value"}, Code: "too_big", Message: "Too big: expected string to have <=100000 characters"})
		}
	}
	if len(unknown) != 0 {
		label := "Unrecognized key: "
		if len(unknown) > 1 {
			label = "Unrecognized keys: "
		}
		issues = append(issues, apierror.InputIssue{Code: "unrecognized_keys", Message: label + strings.Join(unknown, ", ")})
	}
	if len(issues) != 0 {
		return input, apierror.InvalidInput(issues)
	}
	return input, nil
}

func inputType(raw []byte) string {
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

func (s *Service) removeHTTP(w http.ResponseWriter, r *http.Request, target Target, userID string) error {
	if err := s.remove(r.Context(), target, r.PathValue("variableName"), userID); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) revealHTTP(w http.ResponseWriter, r *http.Request, target Target, userID string) error {
	values, err := s.reveal(r.Context(), target, userID)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	return respond(w, map[string]any{"data": values})
}

func (s *Service) auditsHTTP(w http.ResponseWriter, r *http.Request, target Target, _ string) error {
	query := r.URL.Query()
	pageSize := 50
	if query.Has("pageSize") {
		n, err := strconv.ParseFloat(strings.TrimSpace(query.Get("pageSize")), 64)
		if err != nil || n < 1 || n > 100 || float64(int(n)) != n {
			return inputIssue("pageSize", "invalid_type", "Expected an integer between 1 and 100.")
		}
		pageSize = int(n)
	}
	var position *auditPosition
	if query.Has("pageToken") {
		var fields struct {
			At *string `json:"at"`
			ID *string `json:"id"`
		}
		token := query.Get("pageToken")
		if token == "" || len(token) > 2000 {
			return inputIssue("pageToken", "invalid_type", "Invalid continuation token.")
		}
		data, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || json.Unmarshal(data, &fields) != nil || fields.At == nil || fields.ID == nil {
			return invalidPageToken()
		}
		position = &auditPosition{At: *fields.At, ID: *fields.ID}
	}
	items, err := s.audits(r.Context(), target, pageSize+1, position)
	if err != nil {
		return err
	}
	meta := map[string]string{}
	if len(items) > pageSize {
		items = items[:pageSize]
		last := items[len(items)-1]
		data, err := json.Marshal(auditPosition{At: last.At, ID: last.ID})
		if err != nil {
			return err
		}
		meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString(data)
	}
	return respond(w, map[string]any{"data": items, "meta": meta})
}

func invalidPageToken() error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_PAGE_TOKEN", Domain: "agents", Message: "pageToken is not one this API gave.", FieldViolations: []apierror.FieldViolation{{Field: "pageToken", Description: "Not a page token of this list."}}})
}

func notFound(what string) error {
	return problem(apierror.NotFoundStatus, strings.ToUpper(what)+"_NOT_FOUND", what+" not found.")
}

func inputIssue(path, code, message string) error {
	var segments []any
	if path != "" {
		segments = []any{path}
	}
	return apierror.InvalidInput([]apierror.InputIssue{{Path: segments, Message: message, Code: code}})
}

func respond(w http.ResponseWriter, value any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(value)
}
