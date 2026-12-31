package online

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

const maxToolJSON = 1 << 20

var (
	toolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	secrets  = regexp.MustCompile(`fg[or]_[A-Za-z0-9_-]{43}`)
)

// Tool is bound by trusted code. Database-aware executors use the supplied
// permissions for the specific records they actually read or modify.
// A per-record executor can additionally declare RecordID for preflight.
type Tool struct {
	Name     string
	Action   authorization.Check
	RecordID func(map[string]any) string
	Validate func(map[string]any) error
	Execute  func(context.Context, map[string]any) (any, error)
}

type callKey struct{}
type callScope struct {
	execution *Execution
	perms     *authorization.Permissions
}

func ToolPermissions(ctx context.Context) *authorization.Permissions {
	scope, _ := ctx.Value(callKey{}).(callScope)
	return scope.perms
}

// DecodeInput accepts an object of bounded JSON input from a model tool call.
func DecodeInput(raw string) (map[string]any, error) {
	var args map[string]any
	if len(raw) > maxToolJSON || json.Unmarshal([]byte(raw), &args) != nil || args == nil || containsCredential(args) {
		return nil, failure(apierror.InvalidArgument, "ONLINE_AGENT_TOOL_INPUT_INVALID", "Invalid tool input.")
	}
	return args, nil
}

func containsCredential(value any) bool {
	switch value := value.(type) {
	case string:
		return secrets.MatchString(value)
	case []any:
		for _, item := range value {
			if containsCredential(item) {
				return true
			}
		}
	case map[string]any:
		for key, item := range value {
			if secrets.MatchString(key) || containsCredential(item) {
				return true
			}
		}
	}
	return false
}

func ValidToolName(name string) bool {
	return toolName.MatchString(name) && !secrets.MatchString(name)
}

func ValidToolIdentity(name, id string) bool {
	return ValidToolName(name) && id != "" && len(id) <= 200 && !secrets.MatchString(id)
}

// Call resolves current caller and agent permissions before invoking a server
// executor, then takes a detached, JSON-safe snapshot of the result.
func (e *Execution) Call(ctx context.Context, tool Tool, arguments string) (any, error) {
	if !ValidToolName(tool.Name) || tool.Execute == nil {
		return nil, failure(apierror.InvalidArgument, "ONLINE_AGENT_TOOL_UNAVAILABLE", "This tool is unavailable.")
	}
	args, err := DecodeInput(arguments)
	if err != nil {
		return nil, err
	}
	if tool.Validate != nil {
		if err := tool.Validate(args); err != nil {
			return nil, failure(apierror.InvalidArgument, "ONLINE_AGENT_TOOL_INPUT_INVALID", "Invalid tool input.")
		}
	}
	work, leave, err := e.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	permissions, err := e.toolPermissions(work, tool, args)
	if err != nil {
		return nil, err
	}
	output, err := tool.Execute(context.WithValue(work, callKey{}, callScope{execution: e, perms: permissions}), args)
	if err != nil {
		return nil, failure(apierror.InvalidArgument, "ONLINE_AGENT_TOOL_FAILED", "The tool could not complete.")
	}
	return Snapshot(output)
}

// CheckApproval checks current permission before exposing a proposed tool call.
// Call repeats the check when the execution resumes with an approval.
func (e *Execution) CheckApproval(ctx context.Context, tool Tool, arguments string) error {
	args, err := DecodeInput(arguments)
	if err != nil {
		return err
	}
	work, leave, err := e.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	_, err = e.toolPermissions(work, tool, args)
	return err
}

func (e *Execution) toolPermissions(ctx context.Context, tool Tool, args map[string]any) (*authorization.Permissions, error) {
	identity, err := e.service.identity(ctx, e.start, time.Time{})
	if err != nil {
		return nil, err
	}
	permissions := identity.Permissions
	if tool.Action != (authorization.Check{}) {
		if err := permissions.Require(ctx, tool.Action); err != nil {
			return nil, err
		}
		if tool.RecordID != nil {
			policy, err := permissions.Policy(ctx, tool.Action)
			if err != nil {
				return nil, err
			}
			if id := tool.RecordID(args); id == "" || !policy.Allows(id) {
				return nil, denied()
			}
		}
	}
	return permissions, ctx.Err()
}

// Snapshot detaches runtime values before persistence or public projection.
// Execution credentials are removed at the JSON boundary, including from keys.
func Snapshot(value any) (any, error) {
	data, err := json.Marshal(value)
	if err != nil || len(data) > maxToolJSON {
		return nil, failure(apierror.InvalidArgument, "ONLINE_AGENT_TOOL_OUTPUT_INVALID", "The tool did not return a valid JSON result.")
	}
	var result any
	decoder := json.NewDecoder(bytes.NewReader(secrets.ReplaceAll(data, []byte("[redacted]"))))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil {
		return nil, failure(apierror.InvalidArgument, "ONLINE_AGENT_TOOL_OUTPUT_INVALID", "The tool did not return a valid JSON result.")
	}
	return result, nil
}

// Dispatch invokes an explicitly registered application surface in process.
// The surface is responsible for applying Admit to the route's declaration.
// It receives no incoming browser or key credentials from the tool call.
func Dispatch(ctx context.Context, handler http.Handler, method, path string, body []byte) (json.RawMessage, int, error) {
	scope, _ := ctx.Value(callKey{}).(callScope)
	if scope.execution == nil || handler == nil || !strings.HasPrefix(path, "/api/") || len(body) > maxToolJSON {
		return nil, 0, denied()
	}
	request, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil || request.URL.IsAbs() || request.URL.Host != "" || request.URL.Fragment != "" {
		return nil, 0, denied()
	}
	work, leave, err := scope.execution.enter(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer leave()
	token, err := scope.execution.credential()
	if err != nil {
		return nil, 0, err
	}
	request = request.WithContext(work)
	request.Header.Set(TokenHeader, token)
	if len(body) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	response := &commandResponse{header: make(http.Header)}
	handler.ServeHTTP(response, request)
	if response.overflow {
		return nil, response.status, errors.New("application command output exceeded its limit")
	}
	if response.status == 0 {
		response.status = http.StatusOK
	}
	data := secrets.ReplaceAll(response.body.Bytes(), []byte("[redacted]"))
	if len(data) != 0 && !json.Valid(data) {
		return nil, response.status, errors.New("application command did not return JSON")
	}
	return data, response.status, nil
}

type commandResponse struct {
	header   http.Header
	body     bytes.Buffer
	status   int
	overflow bool
}

func (r *commandResponse) Header() http.Header { return r.header }

func (r *commandResponse) WriteHeader(status int) {
	if r.status == 0 && status >= 200 {
		r.status = status
	}
}

func (r *commandResponse) Write(data []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	if r.overflow || len(data) > maxToolJSON-r.body.Len() {
		r.overflow = true
		return 0, errors.New("application command output exceeded its limit")
	}
	return r.body.Write(data)
}
