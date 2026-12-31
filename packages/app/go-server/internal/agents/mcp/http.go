// Package mcp serves the application's stateless, API-key-only MCP transport.
package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
)

const endpoint = "/api/mcp"
const latestProtocol = "2025-11-25"

var bearerKey = regexp.MustCompile(`(?i)^Bearer\s+(\S+)\s*$`)

type server struct {
	h            *host.Host
	resolve      func(*http.Request) (*apikeys.Credential, error)
	dispatch     http.Handler
	routePattern func(*http.Request) string
	access       distribution.MCPAccess
	catalog      func() (catalog, error)
}

// Wrap mounts the exact MCP transport path around the local API dispatcher after public base-path removal.
// routePattern resolves the same native mux registration as next without invoking a handler.
func Wrap(h *host.Host, resolve func(*http.Request) (*apikeys.Credential, error), next http.Handler, routePattern func(*http.Request) string) http.Handler {
	access := distribution.NewMCPAccess(h)
	s := server{h, resolve, next, routePattern, access, sync.OnceValues(func() (catalog, error) {
		return loadCatalog(access, filepath.Join(h.Config.Paths.Code, "openapi.json"))
	})}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != endpoint {
			next.ServeHTTP(w, r)
			return
		}
		if err := s.serve(w, r); err != nil {
			apierror.Write(w, r, err)
		}
	})
}

func (s server) serve(w http.ResponseWriter, r *http.Request) error {
	mcp, err := s.access.Settings(r)
	if err != nil {
		return err
	}
	if !mcp.Enabled {
		apierror.NotFound(w, r)
		return nil
	}
	if r.Method != http.MethodPost {
		if r.Method != http.MethodGet && r.Method != http.MethodDelete {
			apierror.NotFound(w, r)
			return nil
		}
		w.Header().Set("Allow", "POST")
		return rpcError(w, http.StatusMethodNotAllowed, nil, -32000, "Method not allowed: this MCP Server is stateless; send POST.")
	}
	if !s.acceptsOrigin(r) {
		return rpcError(w, http.StatusForbidden, nil, -32000, "Invalid Origin header")
	}
	keyRequest := requestForKey(r)
	if keyRequest.Header.Get(apikeys.Header) == "" && len(keyRequest.Header.Values(apikeys.Header)) < 2 {
		return mcpError(apierror.Unauthenticated, "MCP_API_KEY_REQUIRED", "The MCP Server takes an API key, as X-API-Key or Authorization: Bearer.")
	}
	// Resolve an explicitly issued run token before the key, as stock does. It can never operate this transport.
	if r.Header.Get("X-Nocobase-Run-Token") != "" {
		if s.h.ResolveRun != nil {
			if _, _, _, err := s.h.ResolveRun(r); err != nil {
				return err
			}
		}
		return mcpError(apierror.PermissionDenied, "MCP_CREDENTIAL_FORBIDDEN", "The MCP Server accepts an API key, not an issued credential.")
	}
	credential, err := s.resolve(keyRequest)
	if err != nil {
		return err
	}
	if credential == nil || credential.ACL == nil || !credential.ACL.IsCredential() {
		return mcpError(apierror.Unauthenticated, "MCP_API_KEY_REQUIRED", "The MCP Server takes an API key, as X-API-Key or Authorization: Bearer.")
	}
	if !credential.ACL.Can(r.Context(), authorization.ActionAccess("agents.mcpClient", "use")) {
		return mcpError(apierror.PermissionDenied, "MCP_FORBIDDEN", "This needs agents.mcpClient/use permission.")
	}
	if !acceptsMCP(r.Header.Values("Accept")) {
		return rpcError(w, http.StatusNotAcceptable, nil, -32000, "Not Acceptable: Client must accept both application/json and text/event-stream")
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		return rpcError(w, http.StatusUnsupportedMediaType, nil, -32000, "Unsupported Media Type: Content-Type must be application/json")
	}
	var raw json.RawMessage
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	err = decoder.Decode(&raw)
	if err == nil {
		err = decoder.Decode(new(any))
		if err == nil {
			return rpcError(w, http.StatusBadRequest, nil, -32700, "Parse error: Invalid JSON")
		}
	}
	if len(raw) == 0 || err != io.EOF {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return rpcError(w, http.StatusRequestEntityTooLarge, nil, -32000, "Request body is too large")
		}
		return rpcError(w, http.StatusBadRequest, nil, -32700, "Parse error: Invalid JSON")
	}
	batch := raw[0] == '['
	frames := []json.RawMessage{raw}
	if batch && (json.Unmarshal(raw, &frames) != nil || len(frames) == 0 || len(frames) > 100) {
		return rpcError(w, http.StatusBadRequest, nil, -32600, "Invalid Request: Invalid batch size")
	}
	requests := make([]rpcRequest, len(frames))
	for i, frame := range frames {
		request := &requests[i]
		if json.Unmarshal(frame, request) != nil || !request.valid() {
			return rpcError(w, http.StatusBadRequest, nil, -32700, "Parse error: Invalid JSON-RPC message")
		}
		if len(requests) > 1 && request.Method == "initialize" {
			return rpcError(w, http.StatusBadRequest, nil, -32600, "Invalid Request: Only one initialization request is allowed")
		}
	}
	if len(requests) != 1 || requests[0].Method != "initialize" {
		if version := r.Header.Get("MCP-Protocol-Version"); version != "" && !supportedProtocol(version) {
			return rpcError(w, http.StatusBadRequest, nil, -32000, "Unsupported MCP protocol version")
		}
	}
	responses := make([]object, 0, len(requests))
	for _, request := range requests {
		if request.ID != nil && request.Method != "" {
			responses = append(responses, s.reply(keyRequest, credential, request))
		}
	}
	if len(responses) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return nil
	}
	if len(responses) == 1 {
		return rpcWrite(w, http.StatusOK, responses[0])
	}
	return rpcWrite(w, http.StatusOK, responses)
}

func (s server) reply(r *http.Request, credential *apikeys.Credential, request rpcRequest) object {
	params := request.Params
	if params == nil {
		params = object{}
	}
	switch request.Method {
	case "initialize":
		if err := initializeError(request.Params); err != "" {
			return errorFrame(request.ID, -32603, err)
		}
		requested := params["protocolVersion"].(string)
		if !supportedProtocol(requested) {
			requested = latestProtocol
		}
		return resultFrame(request.ID, object{
			"protocolVersion": requested, "capabilities": object{"tools": object{}},
			"serverInfo":   object{"name": "nocobase-app", "title": "NocoBase", "version": "1.0.0"},
			"instructions": "Use list_modules to see what this NocoBase application offers, list_actions to read the input schema of the actions you need, then invoke_action. Every call runs with the permissions of the API key you connected with.",
		})
	case "ping":
		return resultFrame(request.ID, object{})
	case "tools/list", "tools/call":
		mcp, err := s.access.Settings(r)
		if err != nil {
			return errorFrame(request.ID, -32603, "The application's MCP settings are unavailable.")
		}
		if !mcp.Enabled {
			return resultFrame(request.ID, failure("MCP_DISABLED", "The MCP Server is disabled.", http.StatusNotFound))
		}
		if request.Method == "tools/list" {
			return resultFrame(request.ID, object{"tools": tools(mcp.ReadOnly)})
		}
		name, ok := params["name"].(string)
		args, argsOK := params["arguments"].(object)
		_, argsProvided := params["arguments"]
		if !ok || name == "" || argsProvided && !argsOK {
			return errorFrame(request.ID, -32602, "Invalid params")
		}
		result, err := s.tool(r, credential, mcp, name, args)
		if err != nil {
			return errorFrame(request.ID, -32603, "The application's MCP catalog is unavailable.")
		}
		return resultFrame(request.ID, result)
	default:
		return errorFrame(request.ID, -32601, "Method not found")
	}
}

// The upstream initialize handler reports ordered schema issues as the JSON-RPC error message.
func initializeError(params object) string {
	type issue struct {
		Expected string   `json:"expected"`
		Code     string   `json:"code"`
		Path     []string `json:"path"`
		Message  string   `json:"message"`
	}
	var issues []issue
	check := func(value any, present bool, expected string, path ...string) bool {
		received := "undefined"
		if present {
			switch value.(type) {
			case nil:
				received = "null"
			case object:
				received = "object"
			case string:
				received = "string"
			case []any:
				received = "array"
			case bool:
				received = "boolean"
			case float64:
				received = "number"
			}
		}
		if received == expected {
			return true
		}
		issues = append(issues, issue{expected, "invalid_type", path, "Invalid input: expected " + expected + ", received " + received})
		return false
	}
	if check(params, params != nil, "object", "params") {
		version, present := params["protocolVersion"]
		check(version, present, "string", "params", "protocolVersion")
		capabilities, present := params["capabilities"]
		check(capabilities, present, "object", "params", "capabilities")
		clientInfo, present := params["clientInfo"]
		if check(clientInfo, present, "object", "params", "clientInfo") {
			client := clientInfo.(object)
			name, present := client["name"]
			check(name, present, "string", "params", "clientInfo", "name")
			version, present := client["version"]
			check(version, present, "string", "params", "clientInfo", "version")
		}
	}
	if len(issues) == 0 {
		return ""
	}
	message, _ := json.MarshalIndent(issues, "", "  ")
	return string(message)
}

type rpcRequest struct {
	JSONRPC string
	ID      json.RawMessage
	Method  string
	Params  object
	Result  json.RawMessage
	Error   json.RawMessage
}

func (r rpcRequest) valid() bool {
	if r.JSONRPC != "2.0" || r.Method == "" && (r.ID == nil || (r.Result == nil) == (r.Error == nil)) || r.Method != "" && (r.Result != nil || r.Error != nil) {
		return false
	}
	if r.ID == nil {
		return true
	}
	if bytes.Equal(r.ID, []byte("null")) {
		return false
	}
	var id json.Number
	if r.ID[0] == '"' || json.Unmarshal(r.ID, &id) == nil {
		return true
	}
	return false
}

func requestForKey(r *http.Request) *http.Request {
	copy := r.Clone(r.Context())
	copy.Header.Del("Cookie")
	copy.Header.Del("Authorization")
	if copy.Header.Get(apikeys.Header) == "" && len(copy.Header.Values(apikeys.Header)) < 2 {
		if values := r.Header.Values("Authorization"); len(values) == 1 {
			if match := bearerKey.FindStringSubmatch(values[0]); len(match) == 2 {
				copy.Header.Set(apikeys.Header, match[1])
			}
		}
	}
	return copy
}

func (s server) acceptsOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	origin, err := url.Parse(origins[0])
	if err != nil || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" || origin.Scheme != "http" && origin.Scheme != "https" {
		return false
	}
	matches := func(value string) bool {
		allowed, err := url.Parse(value)
		return err == nil && allowed.Scheme == origin.Scheme && strings.EqualFold(allowed.Host, origin.Host)
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if matches(scheme+"://"+r.Host) || matches(s.h.Config.App.PublicOrigin) || matches(s.h.Config.Auth.BaseURL) {
		return true
	}
	for _, allowed := range s.h.Config.Auth.TrustedOrigins {
		if matches(allowed) {
			return true
		}
	}
	return false
}

func acceptsMCP(values []string) bool {
	var jsonOK, streamOK bool
	for _, line := range values {
		for value := range strings.SplitSeq(line, ",") {
			media, params, _ := mime.ParseMediaType(strings.TrimSpace(value))
			if q, present := params["q"]; present {
				if quality, err := strconv.ParseFloat(q, 64); err != nil || !(quality > 0 && quality <= 1) {
					continue
				}
			}
			jsonOK = jsonOK || media == "application/json"
			streamOK = streamOK || media == "text/event-stream"
		}
	}
	return jsonOK && streamOK
}

func supportedProtocol(version string) bool {
	switch version {
	case latestProtocol, "2025-06-18", "2025-03-26", "2024-11-05", "2024-10-07":
		return true
	}
	return false
}

func mcpError(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "agents", Message: message})
}

func rpcWrite(w http.ResponseWriter, status int, data any) error {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(data)
}

func rpcError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) error {
	return rpcWrite(w, status, errorFrame(id, code, message))
}

func errorFrame(id json.RawMessage, code int, message string) object {
	return object{"jsonrpc": "2.0", "id": id, "error": object{"code": code, "message": message}}
}

func resultFrame(id json.RawMessage, result any) object {
	return object{"jsonrpc": "2.0", "id": id, "result": result}
}
