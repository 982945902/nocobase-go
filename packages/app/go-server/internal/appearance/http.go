package appearance

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
)

const (
	appearancePath = "/api/config/appearance"
	assetPath      = appearancePath + "/assets"
)

var (
	readAccess   = authorization.ActionAccess("config.appearance", "read")
	manageAccess = authorization.ActionAccess("config.appearance", "manage")
)

// CredentialResolver resolves an API key or returns nil permissions for a session request.
type CredentialResolver func(*http.Request) (authorization.Principal, *authorization.Permissions, error)

type service struct {
	db         *sql.DB
	cfg        config.Config
	principal  func(*http.Request) (authorization.Principal, error)
	credential CredentialResolver
	authz      *authorization.Service
	disk       string
}

// Register installs the settings and branding asset routes and their resource actions.
func Register(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), authz *authorization.Service, cfg config.Config, credential ...CredentialResolver) error {
	for _, check := range []authorization.Check{readAccess, manageAccess} {
		if err := authz.Register(check, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
			return err
		}
	}
	s := service{db: db, cfg: cfg, principal: principal, authz: authz, disk: cfg.DefaultLocalDisk()}
	if len(credential) != 0 {
		s.credential = credential[0]
	}
	mux.HandleFunc("GET "+appearancePath, s.read)
	mux.HandleFunc("PATCH "+appearancePath, s.patch)
	mux.HandleFunc("POST "+assetPath, s.upload)
	mux.HandleFunc("GET "+assetPath+"/{file}", s.asset)
	return nil
}

func (s service) authorize(r *http.Request, check authorization.Check) (authorization.Principal, *authorization.Permissions, error) {
	var principal authorization.Principal
	var permissions *authorization.Permissions
	var err error
	if s.credential != nil {
		principal, permissions, err = s.credential(r)
	}
	if err == nil && permissions == nil {
		principal, err = s.principal(r)
		if err == nil {
			permissions, err = s.authz.Resolve(r.Context(), principal)
		}
	}
	if err != nil {
		return principal, nil, err
	}
	if err := permissions.Require(r.Context(), check); err != nil {
		return principal, nil, err
	}
	return principal, permissions, nil
}

func (s service) read(w http.ResponseWriter, r *http.Request) {
	_, permissions, err := s.authorize(r, readAccess)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	stored, err := snapshot(r.Context(), s.db, s.cfg)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	writeData(w, http.StatusOK, s.view(stored, permissions.Can(r.Context(), manageAccess)))
}

func (s service) patch(w http.ResponseWriter, r *http.Request) {
	principal, _, err := s.authorize(r, manageAccess)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	expected, values, err := parsePatch(w, r)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	takesEffect, hint := "now", "Nothing changed."
	stored := config.StoreSnapshot{Revision: "0"}
	if len(values) == 0 {
		stored, err = snapshot(r.Context(), s.db, s.cfg)
	} else if !s.cfg.StoreEnabled() {
		_, _, _, err = s.prepare(stored, values)
	} else {
		stored, err = config.UpdateStore(r.Context(), s.db, storePaths, expected, principal.ID, func(snapshot config.StoreSnapshot) (map[string]json.RawMessage, error) {
			changes, effect, message, err := s.prepare(snapshot, values)
			takesEffect, hint = effect, message
			return changes, err
		})
	}
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	writeData(w, http.StatusOK, struct {
		view
		TakesEffect string `json:"takesEffect"`
		Hint        string `json:"hint"`
	}{s.view(stored, true), takesEffect, hint})
}

func parsePatch(w http.ResponseWriter, r *http.Request) (string, map[string]any, error) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		return "", nil, apierror.InvalidInput([]apierror.InputIssue{{Path: []any{"revision"}, Code: "invalid_type", Message: "Invalid input: expected string, received undefined"}})
	}
	// Any valid payload fits in this limit, including JSON-escaped UTF-16 units.
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(len(fields))*600_000+16_384))
	var raw map[string]any
	if err := decoder.Decode(&raw); err != nil || raw == nil || decoder.Decode(new(any)) != io.EOF {
		return "", nil, apierror.InvalidInput(nil)
	}
	var issues []apierror.InputIssue
	add := func(name, code, message string) {
		issues = append(issues, apierror.InputIssue{Path: []any{name}, Code: code, Message: message})
	}
	revision, ok := raw["revision"].(string)
	if !ok {
		add("revision", "invalid_type", "Invalid input: expected string.")
	} else if revision == "" {
		add("revision", "too_small", "Too small: expected string to have >=1 characters")
	}
	delete(raw, "revision")
	var unknown []string
	for name, value := range raw {
		if !slices.ContainsFunc(fields, func(f field) bool { return name == f.name }) {
			unknown = append(unknown, name)
			continue
		}
		if value == nil {
			continue
		}
		if name == "watermark" {
			if _, boolean := value.(bool); boolean {
				continue
			}
		}
		text, ok := value.(string)
		if !ok {
			add(name, "invalid_type", "Invalid input: expected string.")
			continue
		}
		limit := 100_000
		if name == "defaultLocale" {
			limit = 64
			if text == "" {
				add(name, "too_small", "Too small: expected string to have >=1 characters")
			}
		}
		if exceedsUTF16(text, limit) {
			add(name, "too_big", fmt.Sprintf("Too big: expected string to have <=%d characters", limit))
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		label := "Unrecognized keys: "
		if len(unknown) == 1 {
			label = "Unrecognized key: "
		}
		for i, name := range unknown {
			unknown[i] = fmt.Sprintf("%q", name)
		}
		issues = append(issues, apierror.InputIssue{Code: "unrecognized_keys", Message: label + strings.Join(unknown, ", ")})
	}
	if len(issues) > 0 {
		slices.SortStableFunc(issues, func(a, b apierror.InputIssue) int {
			if len(a.Path) == 0 || len(b.Path) == 0 {
				return len(b.Path) - len(a.Path)
			}
			return strings.Compare(a.Path[0].(string), b.Path[0].(string))
		})
		return "", nil, apierror.InvalidInput(issues)
	}
	return revision, raw, nil
}

func exceedsUTF16(text string, limit int) bool {
	for _, r := range text {
		limit--
		if r > 0xffff {
			limit--
		}
		if limit < 0 {
			return true
		}
	}
	return false
}

func (s service) prepare(stored config.StoreSnapshot, values map[string]any) (map[string]json.RawMessage, string, string, error) {
	if value, ok := values["defaultLocale"].(string); ok {
		options := s.localeOptions(stored)
		if !slices.ContainsFunc(options, func(option localeOption) bool { return option.Locale == value }) {
			names := make([]string, 0, len(options))
			for _, option := range options {
				names = append(names, option.Locale)
			}
			return nil, "", "", apierror.New(apierror.Options{
				Status: apierror.InvalidArgument, Domain: "config", Reason: "CONFIG_LOCALE_UNSUPPORTED", Message: "The application does not offer this language.",
				FieldViolations: []apierror.FieldViolation{{Field: "defaultLocale", Description: "Use one of " + strings.Join(names, ", ") + "."}},
			})
		}
	}
	var requested bool
	var refused, invalid []map[string]string
	var readonlyHints, shadowed []string
	changes := make(map[string]json.RawMessage, len(values))
	for _, f := range fields {
		value, present := values[f.name]
		if !present {
			continue
		}
		entry, exists := stored.Entries[f.path]
		if !exists && value == nil {
			continue
		}
		requested = true
		source := s.cfg.Setting(f.path)
		reason := readonly(s.cfg, f, source)
		if reason != "" && (value != nil || reason == "storeDisabled") {
			refused = append(refused, map[string]string{"path": f.path, "reason": reason, "readonlyReason": reason})
			readonlyHints = append(readonlyHints, fmt.Sprintf("Path %s is not writable in the runtime store (%s).", f.path, reason))
			continue
		}
		if source.Variable != "" {
			shadowed = append(shadowed, f.path+" (environment variable "+source.Variable+")")
		}
		if value == nil {
			changes[f.path] = nil
			continue
		}
		if message := f.validation(value); message != "" {
			invalid = append(invalid, map[string]string{"path": f.path, "reason": "invalid", "message": message})
			continue
		}
		if text, ok := value.(string); ok && jsonStringSize(text) > 64*1024 {
			return nil, "", "", configError(apierror.InvalidArgument, "CONFIG_VALUE_TOO_LARGE", "A configuration value cannot exceed 64 KiB.", map[string]any{
				"paths": []any{}, "hint": "List the settings with nocobase config list; only settings whose actions include set can be written.",
			})
		}
		if value != storedValue(f, entry) {
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, "", "", err
			}
			changes[f.path] = encoded
		}
	}
	if !requested {
		return nil, "now", "Nothing changed.", nil
	}
	if !s.cfg.StoreEnabled() {
		return nil, "", "", configError(apierror.FailedPrecondition, "CONFIG_STORE_DISABLED", "Runtime configuration writes are disabled.", map[string]any{
			"paths": refused, "hint": "Set config.store.type to a registered store (available: database). To edit config.yml offline, use nocobase config set --target file.",
		})
	}
	if len(refused) > 0 {
		return nil, "", "", configError(apierror.InvalidArgument, "CONFIG_PATH_NOT_WRITABLE", "One or more configuration paths are read-only.", map[string]any{
			"paths": refused, "hint": strings.Join(readonlyHints, " ") + " To edit config.yml, use nocobase config set --target file.",
		})
	}
	if s.cfg.AllowsCustomSidebarFooter() {
		var title, subtitle, href any
		for _, f := range fields {
			if f.parent() != footerPath {
				continue
			}
			source := s.cfg.Setting(f.path)
			value := source.Value
			if readonly(s.cfg, f, source) == "" && source.Variable == "" {
				entry := stored.Entries[f.path]
				if change, ok := changes[f.path]; ok {
					entry = config.StoreEntry{Value: change}
				}
				if candidate := storedValue(f, entry); candidate != nil {
					value = candidate
				}
			}
			switch f.name {
			case "sidebarFooterTitle":
				title = value
			case "sidebarFooterSubtitle":
				subtitle = value
			case "sidebarFooterHref":
				href = value
			}
		}
		if title == nil && (subtitle != nil || href != nil) {
			invalid = append(invalid, map[string]string{"path": footerPath + ".title", "reason": "invalid", "message": "must be set when subtitle or href is configured."})
		}
	}
	if len(invalid) > 0 {
		return nil, "", "", configError(apierror.InvalidArgument, "CONFIG_INVALID", "The changed configuration does not pass its validation.", map[string]any{
			"paths": invalid, "hint": "Correct the listed paths and submit the changes again with dryRun first.",
		})
	}
	if len(shadowed) > 0 {
		return changes, "shadowed", "Saved, but a higher layer keeps the value in use: " + strings.Join(shadowed, ", ") + ". Remove that override for the stored value to apply.", nil
	}
	return changes, "now", "The running instance uses the new values. Other instances apply them when notified, or at their next poll.", nil
}

// jsonStringSize counts the bytes emitted by JSON.stringify for a UTF-8 string.
func jsonStringSize(text string) int {
	size := 2
	for _, r := range text {
		switch r {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			size += 2
		default:
			if r < 0x20 {
				size += 6
			} else {
				size += utf8.RuneLen(r)
			}
		}
	}
	return size
}

func configError(status apierror.Status, reason, message string, metadata map[string]any) error {
	return apierror.New(apierror.Options{Status: status, Domain: "config", Reason: reason, Message: message, Metadata: metadata})
}

func writeData(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Data any `json:"data"`
	}{data})
}
