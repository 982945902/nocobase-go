package demomode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

func (s *Service) ScriptSettings() map[string]any {
	return map[string]any{"demoMode": map[string]any{"enabled": s.Enabled(), "quickSignIn": s.quickSignIn, "allowCollections": s.fixed, "dailyReset": s.schedule}}
}

// Only the authenticated session issuer can set cookies. The VM receives the outcome, not the headers.
type sessionResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *sessionResponse) Header() http.Header { return w.header }
func (w *sessionResponse) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *sessionResponse) Write(b []byte) (int, error) { w.WriteHeader(200); return w.body.Write(b) }

type Invocation struct {
	s                                                           *Service
	request                                                     *http.Request
	op, root, actor                                             string
	manager, canManage, issued, verified, mutated, writeStarted bool
	passphrase                                                  string
	session                                                     *sessionResponse
	accounts                                                    map[string][]Account
}

func (s *Service) Open(r *http.Request, op, root string, principal func(*http.Request) (string, error), permissions func(*http.Request) (*authorization.Permissions, error)) (*Invocation, *authorization.Permissions, error) {
	c := &Invocation{s: s, request: r, op: op, root: root}
	switch op {
	case "status":
		return c, nil, nil
	case "list", "signIn", "signInDefault":
		if s.accountsEnabled() {
			c.actor, _ = principal(r)
		}
		return c, nil, nil
	case "models", "completion":
		if err := s.authorizeModel(r); err != nil {
			return nil, nil, err
		}
		return c, nil, nil
	}
	p, err := permissions(r)
	if err != nil {
		return nil, nil, err
	}
	if op == "passphrase" && p.IsCredential() {
		return nil, nil, demoError(apierror.PermissionDenied, "API_KEY_SESSION_FORBIDDEN", "This operation requires a signed-in session.")
	}
	c.actor = p.Principal().ID
	c.manager = p.IsCredential() || s.PasswordSession != nil && s.PasswordSession(r)
	if !s.Enabled() {
		return nil, nil, demoError(apierror.NotFoundStatus, "DEMO_MODE_REQUIRED", "Demo management is unavailable in this deployment.")
	}
	resource := dataResource
	switch op {
	case "read", "collections", "configureCollections", "configureMocks", "configureChat":
		resource = configurationResource
	case "statusData", "import", "reset", "clear", "passphrase":
	default:
		return nil, nil, errors.New("unknown demo operation")
	}
	write := r.Method != http.MethodGet && r.Method != http.MethodHead
	if write && op != "passphrase" && !c.manager {
		return nil, nil, demoError(apierror.PermissionDenied, "DEMO_PASSWORD_REQUIRED", "Sign in with a password to manage demo data or configuration.")
	}
	if err = p.Require(r.Context(), authorization.ActionAccess(resource, "read")); err != nil {
		return nil, nil, err
	}
	manage := authorization.ActionAccess(resource, "manage")
	c.canManage = c.manager && p.Can(r.Context(), manage)
	if write {
		if op != "passphrase" && !c.canManage {
			if resource == dataResource {
				return nil, nil, demoError(apierror.PermissionDenied, "DEMO_DATA_ACCESS_REQUIRED", "Demo data access is required.")
			}
			return nil, nil, p.Require(r.Context(), manage)
		}
		if s.PreferenceOrigin != nil {
			if err := s.PreferenceOrigin(r); err != nil {
				return nil, nil, err
			}
		}
	}
	return c, p, nil
}

func (c *Invocation) ProtectBody(body []byte) []byte {
	if c.op != "passphrase" {
		return body
	}
	var input map[string]any
	if json.Unmarshal(body, &input) != nil {
		return []byte("{")
	}
	password, ok := input["password"].(string)
	if ok && password != "" {
		c.passphrase = password
		input["password"] = "protected"
	}
	safe, _ := json.Marshal(input)
	return safe
}

func (c *Invocation) Call(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	data, err := c.call(ctx, method, raw)
	if err != nil {
		if problem := apierror.Recognize(err); problem != nil {
			return json.Marshal(apierror.Body{Error: problem.Payload("")})
		}
		return nil, err
	}
	return json.Marshal(map[string]any{"data": data})
}

func (c *Invocation) call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	s := c.s
	if method == "managementSession" && c.actor != "" {
		return c.manager, nil
	}
	if method == "beginWrite" && (strings.HasPrefix(c.op, "configure") || c.op == "passphrase" || c.op == "import" || c.op == "reset" || c.op == "clear") && !c.writeStarted {
		c.writeStarted = true
		return nil, nil
	}
	switch c.op {
	case "list", "signIn", "signInDefault":
		if !s.accountsEnabled() {
			if method == "accounts.getSession" {
				return nil, nil
			}
			return nil, errors.New("quick sign-in disabled")
		}
		if !strings.HasPrefix(method, "accounts.") {
			break
		}
		if method == "accounts.getSession" && c.op == "signIn" {
			if c.actor == "" {
				return nil, nil
			}
			return map[string]any{"user": map[string]string{"id": c.actor}}, nil
		}
		if method == "accounts.issue" {
			if c.issued || c.op == "list" {
				break
			}
			c.issued = true
			c.session = &sessionResponse{header: http.Header{}}
		}
		return s.AccountCall(c.request.WithContext(ctx), c.root, c.actor, c.op, method, raw, c.session)
	case "models", "completion":
		if method == "model.authorized" {
			return true, nil
		}
		if method == "configuration.row" {
			return s.ConfigurationCall(ctx, "model", method, raw)
		}
		if method == "model.answer" && c.op == "completion" && !c.mutated {
			c.mutated = true
			return s.answer(ctx, raw)
		}
	case "read", "collections", "configureCollections", "configureMocks", "configureChat":
		if method == "configuration.save" {
			if !c.writeStarted || !c.canManage || c.mutated || !strings.HasPrefix(c.op, "configure") {
				break
			}
			c.mutated = true
		}
		if strings.HasPrefix(method, "configuration.") {
			return s.ConfigurationCall(ctx, c.op, method, raw)
		}
		if method == "data.snapshot" {
			return c.snapshot(ctx)
		}
	case "statusData", "import", "reset", "clear", "passphrase":
		switch method {
		case "configuration.row":
			return s.ConfigurationCall(ctx, "data", method, raw)
		case "data.snapshot":
			return c.snapshot(ctx)
		case "data.hasPassphrase":
			return s.resetPassphrase != "", nil
		case "data.verify":
			if !c.writeStarted || c.op != "passphrase" || c.passphrase == "" {
				break
			}
			err := s.verifyResetPassphrase(context.WithValue(ctx, requestKey{}, (*requestState)(nil)), c.passphrase)
			c.passphrase = ""
			c.verified = err == nil
			return nil, err
		case "data.import", "data.clear", "data.reset":
			op := strings.TrimPrefix(method, "data.")
			if !c.writeStarted || c.mutated || !(c.canManage && c.op == op || c.op == "passphrase" && op == "reset" && c.verified) {
				break
			}
			var input struct{ Language string }
			if json.Unmarshal(raw, &input) != nil || len(input.Language) > 16 || c.op == "passphrase" && input.Language != "" {
				break
			}
			c.mutated = true
			operationCtx := context.WithValue(ctx, requestKey{}, (*requestState)(nil))
			if op == "clear" {
				return nil, s.RunDataset(operationCtx, op, c.actor, "")
			}
			return nil, s.startDataset(operationCtx, op, c.actor, input.Language)
		}
	}
	return nil, errors.New("demo capability outside request scope")
}

func (s *Service) answer(ctx context.Context, raw json.RawMessage) (any, error) {
	if s.dataset == nil || len(s.dataset.Answers) == 0 {
		return nil, nil
	}
	var request ModelRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	for _, answer := range s.dataset.Answers {
		reply, matched, err := answer(ctx, request)
		if err != nil {
			return nil, err
		}
		if !matched {
			continue
		}
		if len(reply.Calls) == 0 {
			return reply.Text, nil
		}
		calls := make([]map[string]any, len(reply.Calls))
		for i, call := range reply.Calls {
			calls[i] = map[string]any{"name": call.Name, "arguments": call.Arguments}
		}
		return map[string]any{"toolCalls": calls}, nil
	}
	return nil, nil
}

func (c *Invocation) Complete(w http.ResponseWriter, status int, body *string) (bool, error) {
	if h := c.session; h != nil {
		if h.status >= 400 {
			for k, vs := range h.header {
				w.Header()[k] = vs
			}
			w.WriteHeader(h.status)
			_, err := w.Write(h.body.Bytes())
			return true, err
		}
		if status == 200 {
			for _, cookie := range h.header.Values("Set-Cookie") {
				w.Header().Add("Set-Cookie", cookie)
			}
		}
	}
	if status != 200 || body == nil || !c.canManage || len(c.accounts) == 0 {
		return false, nil
	}
	var result struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(*body), &result); err != nil || result.Data == nil {
		return false, errors.New("invalid demo data response")
	}
	if _, ok := result.Data["accountsByLanguage"]; !ok {
		return false, nil
	}
	result.Data["accountsByLanguage"] = c.accounts
	if lang, ok := result.Data["language"].(string); ok {
		if accounts, ok := result.Data["accounts"].([]any); ok && len(accounts) > 0 {
			result.Data["accounts"] = c.accounts[lang]
		}
	}
	data, err := json.Marshal(result)
	if err != nil {
		return false, err
	}
	*body = string(data)
	return false, nil
}

func (c *Invocation) snapshot(ctx context.Context) (any, error) {
	s := c.s
	result := map[string]any{}
	if s.Enabled() && s.db != nil {
		_, name, err := s.modelBinding(ctx)
		if err != nil {
			return nil, err
		}
		if name != "" {
			result["service"] = name
		}
	}
	d := s.dataset
	if d == nil {
		return result, nil
	}
	result["id"], result["languages"] = d.ID, d.Languages
	labels := make(map[string][]Account, len(d.Languages))
	result["accounts"] = labels
	disclose := c.canManage && (c.op == "statusData" || c.op == "clear" || c.op == "reset" || c.op == "import" || c.op == "passphrase")
	if disclose {
		c.accounts = make(map[string][]Account, len(d.Languages))
	}
	for _, lang := range d.Languages {
		a := []Account{}
		if d.Accounts != nil {
			a = append(a, d.Accounts(lang)...)
		}
		if disclose {
			c.accounts[lang] = append([]Account{}, a...)
		}
		for i := range a {
			a[i].Password = ""
		}
		labels[lang] = a
	}
	r, err := s.getDataset(ctx)
	if err != nil || r.state == "" {
		return result, err
	}
	row := map[string]any{"id": d.ID, "state": r.state, "percent": r.percent}
	if r.lang.Valid {
		row["language"] = r.lang.String
	}
	if r.operation.Valid {
		row["operation"] = r.operation.String
	}
	for key, v := range map[string]any{"createdAt": r.created, "updatedAt": r.updated, "finishedAt": r.finished} {
		if t := instant(v); !t.IsZero() {
			row[key] = t.UTC()
		}
	}
	if len(r.failure) > 0 {
		var failure struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(r.failure, &failure) == nil {
			row["failure"] = failure
		}
	}
	result["row"] = row
	counts, err := s.recordCounts(ctx)
	if err != nil {
		return nil, err
	}
	result["summary"] = counts
	if r.state == "ready" && d.Counts != nil {
		custom, err := s.customCounts(ctx, r)
		if err != nil {
			return nil, err
		}
		if custom != nil {
			result["custom"] = custom
		}
	}
	return result, nil
}
