package cliclient

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type identity struct {
	Kind        string    `json:"kind"`
	UserID      string    `json:"userId"`
	DisplayName string    `json:"displayName"`
	RunID       string    `json:"runId,omitempty"`
	Actions     *[]string `json:"actions,omitempty"`
	Settings    *[]string `json:"settings,omitempty"`
}

type withheld struct {
	ID         string   `json:"id"`
	Summary    string   `json:"summary"`
	Reason     string   `json:"reason"`
	Identities []string `json:"identities"`
	Action     string   `json:"action,omitempty"`
}

type command struct {
	ID          string         `json:"id"`
	Summary     string         `json:"summary"`
	Description string         `json:"description,omitempty"`
	OperationID string         `json:"operationId,omitempty"`
	Method      string         `json:"method"`
	Path        string         `json:"path"`
	Parameters  []parameter    `json:"parameters"`
	Body        *bodySpec      `json:"body,omitempty"`
	Output      outputSpec     `json:"output"`
	Idempotency *operationSpec `json:"idempotency,omitempty"`
	ReadBinding *bindingSpec   `json:"readBinding,omitempty"`
	Confirm     string         `json:"confirm,omitempty"`
	Examples    []string       `json:"examples,omitempty"`
	Identities  []string       `json:"identities"`
	Action      string         `json:"action,omitempty"`
	RequiresAll []string       `json:"requiresAll,omitempty"`
	RequiresAny []string       `json:"requiresAny,omitempty"`
}

type bodySpec struct {
	Media    string `json:"media"`
	File     string `json:"file,omitempty"`
	Required bool   `json:"required,omitempty"`
}

type outputSpec struct {
	Kind    string   `json:"kind"`
	Columns []string `json:"columns,omitempty"`
}

type bindingSpec struct {
	Path          string            `json:"path"`
	Params        map[string]string `json:"params"`
	ResponseField string            `json:"responseField"`
	BodyField     string            `json:"bodyField"`
}

type operationSpec struct {
	Header    string `json:"header"`
	Flag      string `json:"flag"`
	MinLength int    `json:"minLength"`
	MaxLength *int   `json:"maxLength,omitempty"`
}

func (o *operationSpec) UnmarshalJSON(raw []byte) error {
	type fields operationSpec
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode((*fields)(o))
}

type parameter struct {
	Name                string            `json:"name"`
	Field               string            `json:"field"`
	In                  string            `json:"in"`
	Position            *int              `json:"position,omitempty"`
	Type                string            `json:"type"`
	Required            bool              `json:"required"`
	Description         string            `json:"description,omitempty"`
	Enum                []string          `json:"enum,omitempty"`
	Default             json.RawMessage   `json:"default,omitempty"`
	Alias               string            `json:"alias,omitempty"`
	ContentFile         bool              `json:"contentFile,omitempty"`
	ContentFileNonEmpty bool              `json:"contentFileNonEmpty,omitempty"`
	Prompt              bool              `json:"prompt,omitempty"`
	FromEnv             string            `json:"fromEnv,omitempty"`
	Env                 []json.RawMessage `json:"env,omitempty"`
	Upload              *uploadSpec       `json:"upload,omitempty"`
	Ticket              *ticketSpec       `json:"ticket,omitempty"`
	Changed             *changedSpec      `json:"changed,omitempty"`
	Binary              bool              `json:"binary,omitempty"`
	Multiple            bool              `json:"multiple,omitempty"`
}

type uploadSpec struct {
	Method   string `json:"method"`
	Path     string `json:"path"`
	Part     string `json:"part"`
	Field    string `json:"field"`
	Multiple bool   `json:"multiple"`
	MaxBytes *int64 `json:"maxBytes,omitempty"`
}

type ticketSpec struct {
	MaxBytes int64    `json:"maxBytes"`
	Accept   []string `json:"accept,omitempty"`
	Optional bool     `json:"optional,omitempty"`
}

type changedSpec struct {
	Dir      string   `json:"dir"`
	Manifest string   `json:"manifest"`
	MaxBytes int64    `json:"maxBytes"`
	MaxFiles int      `json:"maxFiles"`
	Accept   []string `json:"accept,omitempty"`
}

type manifest struct {
	Version  int        `json:"version"`
	ETag     string     `json:"etag"`
	Identity identity   `json:"identity"`
	Commands []command  `json:"commands"`
	Withheld []withheld `json:"withheld,omitempty"`
}

func (m *manifest) command(id string) *command {
	for i := range m.Commands {
		if m.Commands[i].ID == id {
			return &m.Commands[i]
		}
	}
	return nil
}

var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

var reservedHeaders = strings.Fields("authorization proxy-authorization cookie set-cookie host connection keep-alive proxy-authenticate te trailer transfer-encoding upgrade content-length content-type content-encoding content-disposition accept accept-encoding expect origin referer user-agent range if-match if-none-match if-modified-since if-unmodified-since if-range x-http-method-override x-method-override dnt via date x-api-key x-run-token x-request-id forwarded")

func (cmd *command) validate() error {
	if cmd.ID == "" || cmd.Path == "" || cmd.Parameters == nil || cmd.Identities == nil || !slices.Contains([]string{"GET", "POST", "PUT", "PATCH", "DELETE"}, cmd.Method) {
		return fmt.Errorf("invalid command %q", cmd.ID)
	}
	if !slices.Contains([]string{"data", "list", "empty", "download"}, cmd.Output.Kind) {
		return fmt.Errorf("invalid output kind for %s", commandName(cmd.ID))
	}
	if cmd.Body != nil && cmd.Body.Media != "application/json" && cmd.Body.Media != "multipart/form-data" {
		return fmt.Errorf("invalid body media for %s", commandName(cmd.ID))
	}
	for _, p := range cmd.Parameters {
		if p.Name == "" || p.Field == "" || !slices.Contains([]string{"path", "query", "body", "file"}, p.In) || !slices.Contains([]string{"string", "number", "integer", "boolean", "string[]", "number[]", "json"}, p.Type) {
			return fmt.Errorf("invalid parameter for %s", commandName(cmd.ID))
		}
	}
	if operation := cmd.Idempotency; operation != nil {
		header := strings.ToLower(operation.Header)
		if operation.Flag != "operation-key" || operation.MinLength < 1 || operation.MinLength > 50 || (operation.MaxLength != nil && *operation.MaxLength < 50) || cmd.Method == "GET" || !headerName.MatchString(header) || slices.Contains(reservedHeaders, header) || hasPrefix(header, "x-nocobase-", "x-nb-", "sec-", "proxy-", "x-forwarded-", "access-control-request-") {
			return fmt.Errorf("unsupported operation-key contract for %s", commandName(cmd.ID))
		}
		if cmd.ReadBinding != nil || (cmd.Body != nil && strings.EqualFold(cmd.Body.File, "operation-key")) {
			return fmt.Errorf("unsupported operation-key request flow for %s", commandName(cmd.ID))
		}
		for _, p := range cmd.Parameters {
			if p.Upload != nil || p.Ticket != nil || p.Changed != nil || strings.EqualFold(p.Name, "operation-key") || strings.EqualFold(p.Alias, "operation-key") {
				return fmt.Errorf("unsupported operation-key parameter in %s", commandName(cmd.ID))
			}
		}
	}
	return nil
}

func hasPrefix(value string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

func (m *manifest) validate() error {
	if m.Version <= 0 || m.ETag == "" || m.Commands == nil || (m.Identity.Kind != "person" && m.Identity.Kind != "run") {
		return fmt.Errorf("incomplete command manifest")
	}
	for i := range m.Commands {
		if err := m.Commands[i].validate(); err != nil {
			return err
		}
	}
	return nil
}

type manifestCache struct {
	ETag     string   `json:"etag"`
	Scope    string   `json:"credentialScope,omitempty"`
	Manifest manifest `json:"manifest"`
}

func hashText(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

func (c *client) manifestCache(s *session) (string, string, *manifestCache) {
	scope := hashText(s.kind + "\x00" + s.key + "\x00" + s.agentSession + "\x00" + s.manifestPath)
	if c.Home == "" {
		return "", scope, nil
	}
	file := filepath.Join(c.Home, "cache", "manifests", hashText(s.server.String() + "\x00" + s.cacheKey)[:24]+".json")
	data, err := os.ReadFile(file)
	var cached manifestCache
	if err != nil || json.Unmarshal(data, &cached) != nil || cached.Scope != scope || cached.ETag == "" || cached.Manifest.validate() != nil {
		return file, scope, nil
	}
	return file, scope, &cached
}

func (c *client) loadManifest(s *session, offline bool) (*manifest, *failure) {
	file, scope, cached := c.manifestCache(s)
	target, err := requestURL(s.server, s.manifestPath, false)
	if err != nil {
		return nil, err
	}
	headers := s.headers()
	headers.Set("Accept", "application/json")
	if cached != nil {
		headers.Set("If-None-Match", `"`+cached.ETag+`"`)
	}
	res, done, err := c.send("GET", target, headers, nil, -1, 15*time.Second, false, nil)
	if err != nil {
		if offline && cached != nil && err.Code == "NETWORK" {
			return &cached.Manifest, nil
		}
		return nil, err
	}
	defer done()
	if res.StatusCode == http.StatusNotModified && cached != nil {
		return &cached.Manifest, nil
	}
	body, err := c.readResponse(res, true)
	if err != nil {
		return nil, err
	}
	data := valueAt(body, "data")
	if data == nil {
		data = body
	}
	encoded, _ := json.Marshal(data)
	var m manifest
	if err := json.Unmarshal(encoded, &m); err != nil {
		return nil, fail("UNEXPECTED_RESPONSE", "The server answered in an unexpected manifest shape.", exitGeneral)
	}
	if err := m.validate(); err != nil {
		return nil, fail("UNEXPECTED_RESPONSE", "The server answered in an unexpected manifest shape: "+err.Error()+".", exitGeneral)
	}
	if file != "" {
		_ = writeAtomic(file, manifestCache{ETag: m.ETag, Scope: scope, Manifest: m})
	}
	return &m, nil
}

func (c *client) withheld(args []string, m *manifest) *failure {
	id, _ := resolveID(args, func(id string) bool {
		return slices.ContainsFunc(m.Withheld, func(item withheld) bool { return id == item.ID })
	})
	for _, item := range m.Withheld {
		if id != item.ID {
			continue
		}
		name := "`" + c.Bin + " " + commandName(id) + "`"
		if item.Reason == "action" {
			message := name + " needs the action " + item.Action + ", which you do not hold."
			advice := "Ask whoever manages permissions in " + c.DisplayName + " for " + item.Action + "."
			if m.Identity.Kind == "run" {
				message = name + " needs the action " + item.Action + ", which this run's agent is not given."
				advice = "Ask whoever configures the agent to give it " + item.Action + ", or a person to do it."
			}
			err := fail("ACTION_REQUIRED", message, exitAuth)
			err.Details = map[string]any{"command": id, "action": item.Action}
			err.Suggestions = []suggestion{{Message: advice}, c.hint("See who you act as and the actions you hold.", "whoami")}
			return err
		}
		message := name + " is only for an agent's run, with its run token."
		if m.Identity.Kind == "run" {
			message = name + " is a person's command; an agent's run cannot call it."
		}
		err := fail("IDENTITY_MISMATCH", message, exitAuth)
		err.Details = map[string]any{"command": id, "identities": item.Identities}
		return err
	}
	return nil
}
