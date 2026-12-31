package authldap

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/permissionsets"
)

var readSettings = authorization.ActionAccess("authentication.settings", "read")
var testConnection = authorization.Check{Resource: authorization.Resource{Type: "settings", ID: "authLdap.directory"}, Action: "testConnection"}

type service struct {
	host              *host.Host
	auth              *authentication.Service
	settings          ldapSettings
	issues            []issue
	endpointInstalled bool
	testCounter       caching.Counter
}

// Register mounts LDAP settings and diagnostics and installs the sign-in endpoint
// if the deployment explicitly declares the LDAP authentication plugin.
func Register(mux *http.ServeMux, h *host.Host, auth *authentication.Service) error {
	return register(mux, h, auth, false)
}

// RegisterWithAuth mounts LDAP routes for applications that explicitly compose
// the authentication endpoint in code.
func RegisterWithAuth(mux *http.ServeMux, h *host.Host, auth *authentication.Service) error {
	return register(mux, h, auth, true)
}

func register(mux *http.ServeMux, h *host.Host, auth *authentication.Service, explicit bool) error {
	s, err := newService(h, auth, explicit)
	if err != nil {
		return err
	}
	(&Binding{s}).RegisterSignIn(mux)
	mux.HandleFunc("GET /api/authLdap/settings", apierror.HandlerFunc(s.getSettings))
	mux.HandleFunc("POST /api/authLdap/connection/test", AuditConnection(apierror.HandlerFunc(s.testConnection)))
	return nil
}

func AuditConnection(next http.HandlerFunc) http.HandlerFunc {
	captureBody := false
	return audit.DescribeAudit(audit.RouteOptions{
		Action: "authLdap:testConnection", Resource: "authLdap", OperationName: "Test the LDAP connection",
		OperationNameI18n: &audit.Translation{Namespace: "@nocobase/app-plugin-auth-ldap", Key: "audit.operations.testConnection"},
		CaptureBody:       &captureBody,
	}, next)
}

func newService(h *host.Host, auth *authentication.Service, explicit bool) (*service, error) {
	if h == nil || h.DB == nil || auth == nil {
		return nil, errors.New("LDAP requires database and authentication services")
	}
	declared, err := h.Config.LDAPAuthPlugin()
	if err != nil {
		return nil, err
	}
	cache := auth.Caching()
	if cache == nil {
		cache, err = caching.New(nil)
		if err != nil {
			return nil, err
		}
	}
	counter, err := cache.GetCounter("auth-ldap-connection-tests", "")
	if err != nil {
		return nil, err
	}
	s := &service{
		host: h, auth: auth, testCounter: counter,
		endpointInstalled: (explicit || declared) && endpointEnabled(h.Config),
	}
	s.settings, s.issues = configSettings(h.Config, false)
	if h.Authz == nil {
		s.issues = append(s.issues, authorizationIssues(s.settings)...)
	}
	if s.settings.Enabled && !s.endpointInstalled {
		s.issues = append(s.issues, issue{"error", "enabled", "ENDPOINT_NOT_SERVED", map[string]any{}, "is true, but no LDAP endpoint is served. Add the LDAP plugin to auth.plugins and enable its sign-in route."})
	}
	if invalid := firstError(s.issues); invalid != nil {
		return nil, fmt.Errorf("ldap.%s %s", invalid.Path, invalid.Message)
	}
	if h.Authz != nil {
		if err := h.Authz.Register(testConnection, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func authorizationIssues(s ldapSettings) []issue {
	var issues []issue
	for _, check := range []struct {
		path       string
		configured bool
	}{{"users.defaultPermissionSets", len(s.Users.DefaultPermissionSets) > 0}, {"groups.mappings", len(s.Groups.Mappings) > 0}} {
		if check.configured {
			issues = append(issues, issue{"error", check.path, "AUTHORIZATION_MISSING", map[string]any{}, "requires the authorization plugin."})
		}
	}
	return issues
}

func (s *service) signIn(w http.ResponseWriter, r *http.Request) {
	if !s.settings.Enabled {
		writeLoginError(w, &loginError{404, "LDAP_SIGN_IN_DISABLED", "Directory sign-in is not enabled."})
		return
	}
	if !s.auth.PrepareExternalSignIn(w, r) {
		return
	}
	var body struct {
		Username, Password *string
		RememberMe         *bool
	}
	if !decode(w, r, &body, false) || body.Username == nil || body.Password == nil || textLength(*body.Username) > maxUsername || textLength(*body.Password) > maxPassword {
		writeLoginError(w, &loginError{400, "VALIDATION_ERROR", "Invalid sign-in data"})
		return
	}
	u, err := (directory{s.settings}).authenticate(r.Context(), *body.Username, *body.Password)
	if err != nil {
		var failure *directoryFailure
		if errors.As(err, &failure) && failure.refused {
			writeLoginError(w, &loginError{401, "INVALID_USERNAME_OR_PASSWORD", "Invalid username or password."})
		} else {
			writeLoginError(w, &loginError{503, "LDAP_UNAVAILABLE", "The directory cannot be reached. Try again later."})
		}
		return
	}
	id, err := resolveAccount(r.Context(), s.host.DB, s.settings, u, s.host.Authz)
	if err != nil {
		var refusal *loginError
		if errors.As(err, &refusal) {
			writeLoginError(w, refusal)
		} else {
			apierror.Write(w, r, err)
		}
		return
	}
	user, err := s.auth.FinishExternalSignIn(w, r, id, body.RememberMe == nil || *body.RememberMe)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if user != nil {
		writeJSON(w, http.StatusOK, map[string]any{"redirect": false, "user": user})
	}
}

func writeLoginError(w http.ResponseWriter, err *loginError) {
	writeJSON(w, err.status, map[string]string{"code": err.code, "message": err.message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func decode(w http.ResponseWriter, r *http.Request, value any, strict bool) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	if strict {
		decoder.DisallowUnknownFields()
	}
	return decoder.Decode(value) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF
}

func (s *service) authorize(r *http.Request, check authorization.Check, missingCode string) (authorization.Principal, error) {
	if s.host.Permissions == nil || s.host.Authz == nil {
		if s.host.Principal != nil {
			principal, err := s.host.Principal(r)
			if err != nil {
				return authorization.Principal{}, err
			}
			principal.SetAuditScope(r.Context())
		}
		return authorization.Principal{}, fault(apierror.PermissionDenied, missingCode, "This operation requires the authorization plugin.")
	}
	p, err := s.host.Permissions(r)
	if err != nil {
		return authorization.Principal{}, err
	}
	p.SetAuditScope(r.Context())
	if check == readSettings {
		if !p.Can(r.Context(), check) {
			return p.Principal(), apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "AUTHORIZATION_DENIED", Domain: "authorization", Message: "Authorization denied"})
		}
		return p.Principal(), nil
	}
	return p.Principal(), p.Require(r.Context(), check)
}

func fault(status apierror.Status, code, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: code, Domain: "authLdap", Message: message})
}

type permissionSet struct {
	Key    string          `json:"key"`
	Title  json.RawMessage `json:"title"`
	Exists bool            `json:"exists"`
}

func (s *service) describeSets(ctx context.Context, settings ldapSettings) ([]permissionSet, []issue, error) {
	managed := managedSets(settings.Groups)
	keys := unique(append(append([]string{}, settings.Users.DefaultPermissionSets...), managed...))
	sets := make([]permissionSet, 0, len(keys))
	missing := make(map[string]bool)
	for _, key := range keys {
		set := permissionSet{Key: key}
		if s.host.Authz != nil {
			var title sql.NullString
			err := s.host.DB.QueryRowContext(ctx, `SELECT "title" FROM "authorization_permission_sets" WHERE "key" = ?`, key).Scan(&title)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, nil, err
			}
			set.Exists = err == nil
			set.Title = permissionsets.DecodeTitle(title)
		}
		missing[key] = !set.Exists
		sets = append(sets, set)
	}
	var issues []issue
	for _, source := range []struct {
		path string
		keys []string
	}{{"users.defaultPermissionSets", settings.Users.DefaultPermissionSets}, {"groups.mappings", managed}} {
		var unknown []string
		for _, key := range source.keys {
			if missing[key] {
				unknown = append(unknown, key)
			}
		}
		if len(unknown) > 0 {
			list := strings.Join(unknown, ", ")
			issues = append(issues, issue{"error", source.path, "PERMISSION_SET_MISSING", map[string]any{"keys": list}, "names permission sets that do not exist: " + list + ". Sign-ins of users who would get them are refused until they are created."})
		}
	}
	return sets, issues, nil
}

func (s *service) getSettings(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.authorize(r, readSettings, "AUTHENTICATION_SETTINGS_FORBIDDEN"); err != nil {
		return err
	}
	settings := s.settings
	sets, issues, err := s.describeSets(r.Context(), settings)
	if err != nil {
		return err
	}
	data := map[string]any{
		"enabled": settings.Enabled, "endpointInstalled": s.endpointInstalled, "label": nullable(settings.Label), "labels": settings.Labels,
		"directoryType": settings.DirectoryType, "providerId": settings.ProviderID, "urls": settings.urls, "startTls": settings.StartTLS,
		"allowInsecureTransport": settings.AllowInsecureTransport, "connectTimeout": settings.ConnectTimeout, "timeout": settings.Timeout, "deadline": settings.Deadline,
		"tls":    map[string]any{"caConfigured": settings.TLS.CA != "", "clientCertificateConfigured": settings.TLS.Cert != "" && settings.TLS.Key != "", "rejectUnauthorized": settings.TLS.RejectUnauthorized, "serverName": nullable(settings.TLS.ServerName)},
		"bindDn": nullable(settings.BindDN), "bindPasswordConfigured": settings.BindPassword != "", "userSearch": settings.UserSearch, "userDnTemplate": nullable(settings.UserDNTemplate),
		"attributes": settings.Attributes, "users": settings.Users, "groups": settings.Groups, "permissionSets": sets, "issues": append(append([]issue{}, s.issues...), issues...),
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
	return nil
}

type testStage struct {
	Stage   string         `json:"stage"`
	Status  string         `json:"status"`
	Code    string         `json:"code"`
	Params  map[string]any `json:"params"`
	Message string         `json:"message"`
}

type testResult struct {
	OK     bool        `json:"ok"`
	URL    *string     `json:"url"`
	Stages []testStage `json:"stages"`
	Groups []struct {
		DN             string   `json:"dn"`
		PermissionSets []string `json:"permissionSets"`
	} `json:"groups"`
}

var stageMessages = map[string]string{
	"CONNECTION_REFUSED": "The server refused the connection.", "HOST_NOT_FOUND": "The host name could not be resolved.", "HOST_UNREACHABLE": "The host cannot be reached.", "CONNECTION_CLOSED": "The server closed the connection.", "TIMEOUT": "The server did not answer in time.",
	"TLS_FAILED": "The TLS handshake failed: the server certificate is not trusted or does not match the host name.", "STARTTLS_FAILED": "StartTLS failed: the server refused it, or its certificate is not trusted or does not match the host name.",
	"SERVICE_BIND_REFUSED": "The directory refused the service account (bindDn / bindPassword).", "BIND_FAILED": "The bind failed with LDAP result {{result}}.", "STRONGER_AUTH_REQUIRED": "The directory refuses a simple bind on this connection (strongerAuthRequired).",
	"SEARCH_BASE_MISSING": "The user search base does not exist.", "SEARCH_FAILED": "The search failed with LDAP result {{result}}.", "GROUPS_FAILED": "Reading the user’s groups failed with LDAP result {{result}}.",
	"GROUPS_INCOMPLETE": "The user’s groups could not be read completely: the directory returned a partial list or referred to another server.", "GROUPS_USERNAME_MISSING": "The group search filter needs the user’s {{attribute}} attribute, which the directory did not return.",
	"GROUPS_MAPPING_AMBIGUOUS": "The mapping by name {{group}} matches more than one of the user’s groups, so the user’s sign-in is refused. Map those groups by full DN.",
	"CLIENT_CERT_REQUIRED":     "The server may demand a client certificate (tls.cert, tls.key).", "CLIENT_CERT_MAYBE_REJECTED": "Every server closed the connection after the client certificate was presented, without saying why.", "CLIENT_CERT_REJECTED": "The server refused the client certificate presented.",
	"NO_SERVER": "No usable server URL is configured.", "DEADLINE_EXCEEDED": "The directory did not finish within the deadline.", "UNKNOWN": "The directory could not be used.", "USER_NOT_FOUND": "No user matches the filter.", "USER_AMBIGUOUS": "More than one user matches the filter; make it match one entry.", "USER_DISABLED": "The user is disabled in the directory.", "USER_NO_IDENTIFIER": "The user has no usable {{attribute}} identifier.", "USER_REFUSED": "The user cannot sign in.", "NOT_REACHED": "Not reached.",
	"RESOLVED": "Resolved.", "PARTLY_RESOLVED": "Resolved; not resolved: {{hosts}}.", "CONNECTED": "Connected to {{url}}.", "CONNECTED_STARTTLS": "Connected to {{url}} and started TLS.", "SERVICE_BOUND": "The service account signed in.", "ANONYMOUS_BOUND": "Bound anonymously.",
	"DN_TEMPLATE_NOT_TESTED": "Users bind directly by DN template; enter a user name to read the entry it names.", "DN_TEMPLATE_UNREADABLE": "The entry {{dn}} does not exist or cannot be read without the user’s password, so the lookup and the groups were not tested.", "SEARCH_BASE_READABLE": "The user search base can be read.", "USER_FOUND": "Found {{dn}}.", "GROUPS_NOT_READ": "Groups are not read.", "GROUPS_COUNTED": "{{count}} group(s).",
}

func stage(name, status, code string, params map[string]any) testStage {
	if params == nil {
		params = map[string]any{}
	}
	message := stageMessages[code]
	for key, value := range params {
		message = strings.ReplaceAll(message, "{{"+key+"}}", fmt.Sprint(value))
	}
	if message == "" || strings.Contains(message, "{{result}}") {
		message = "The directory could not be used."
	}
	return testStage{name, status, code, params, message}
}

func (s *service) testConnection(w http.ResponseWriter, r *http.Request) error {
	actor, err := s.authorize(r, testConnection, "AUTH_LDAP_CONNECTION_TEST_FORBIDDEN")
	if err != nil {
		return err
	}
	count, err := s.testCounter.Increment(r.Context(), actor.ID, 1, time.Minute)
	if err != nil {
		return err
	}
	if count.Count > 6 {
		w.Header().Set("Retry-After", "60")
		return fault(apierror.ResourceExhausted, "AUTH_LDAP_CONNECTION_TEST_LIMITED", "Too many connection tests. Try again in a minute.")
	}
	var body *struct{ Username json.RawMessage }
	if !decode(w, r, &body, true) || body == nil {
		return fault(apierror.InvalidArgument, "VALIDATION_ERROR", "Invalid connection test data.")
	}
	var username *string
	if len(body.Username) > 0 && (json.Unmarshal(body.Username, &username) != nil || username == nil || textLength(strings.TrimSpace(*username)) > maxUsername) {
		return fault(apierror.InvalidArgument, "VALIDATION_ERROR", "Invalid connection test data.")
	}
	settings, issues := configSettings(s.host.Config, true)
	if s.host.Authz == nil {
		issues = append(issues, authorizationIssues(settings)...)
	}
	var result testResult
	if firstError(issues) == nil {
		name := ""
		if username != nil {
			name = *username
		}
		result = (directory{settings}).probe(r.Context(), name)
		_, missing, err := s.describeSets(r.Context(), settings)
		if err != nil {
			return err
		}
		issues = append(issues, missing...)
	}
	for _, entry := range issues {
		if entry.Level != "error" {
			continue
		}
		entry.Params["path"] = entry.Path
		result.Stages = append(result.Stages, testStage{"config", "failed", entry.Code, entry.Params, "ldap." + entry.Path + " " + entry.Message})
		result.OK = false
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": result})
	return nil
}

func (d directory) probe(ctx context.Context, username string) (result testResult) {
	var groups []string
	result = d.probeDirectory(ctx, username, &groups)
	if groups == nil {
		return result
	}
	_, ambiguous := mappedSets(d.settings.Groups, groups)
	result.OK = ambiguous == ""
	if ambiguous != "" {
		result.Stages = append(result.Stages, stage("groups", "failed", "GROUPS_MAPPING_AMBIGUOUS", map[string]any{"group": ambiguous}))
	}
	result.Groups = make([]struct {
		DN             string   `json:"dn"`
		PermissionSets []string `json:"permissionSets"`
	}, len(groups))
	for index, dn := range groups {
		sets, _ := mappedSets(d.settings.Groups, []string{dn})
		result.Groups[index].DN = dn
		result.Groups[index].PermissionSets = sets
	}
	return result
}

func (d directory) probeDirectory(ctx context.Context, username string, found *[]string) (result testResult) {
	ctx, cancel := context.WithTimeout(ctx, millis(d.settings.Deadline))
	defer cancel()
	add := func(name, status, code string, params map[string]any) {
		result.Stages = append(result.Stages, stage(name, status, code, params))
	}
	appendFailure := func(err error) {
		var failure *directoryFailure
		if errors.As(err, &failure) {
			add(failure.stage, "failed", failure.code, failure.params)
		} else {
			add("search", "failed", "UNKNOWN", nil)
		}
	}
	failedHosts := []string{}
	for _, ep := range d.settings.endpoints {
		if net.ParseIP(ep.Hostname()) != nil {
			continue
		}
		dnsCtx, cancel := context.WithTimeout(ctx, millis(d.settings.ConnectTimeout))
		_, err := net.DefaultResolver.LookupHost(dnsCtx, ep.Hostname())
		cancel()
		if err != nil {
			failedHosts = append(failedHosts, ep.Hostname())
		}
	}
	if len(failedHosts) == len(d.settings.endpoints) {
		code := "HOST_NOT_FOUND"
		if ctx.Err() != nil {
			code = "DEADLINE_EXCEEDED"
		}
		add("dns", "failed", code, nil)
		for _, name := range []string{"connect", "bind", "search"} {
			add(name, "skipped", "NOT_REACHED", nil)
		}
		return result
	}
	if len(failedHosts) > 0 {
		add("dns", "ok", "PARTLY_RESOLVED", map[string]any{"hosts": strings.Join(failedHosts, ", ")})
	} else {
		add("dns", "ok", "RESOLVED", nil)
	}
	c, err := d.open(ctx, "", "")
	if err != nil {
		var failure *directoryFailure
		if errors.As(err, &failure) && failure.stage == "bind" {
			add("connect", "ok", "CONNECTED", map[string]any{"url": failure.params["url"]})
			appendFailure(err)
		} else {
			appendFailure(err)
			add("bind", "skipped", "NOT_REACHED", nil)
		}
		add("search", "skipped", "NOT_REACHED", nil)
		return result
	}
	defer c.close()
	result.URL = nullable(c.ep.String())
	connected := "CONNECTED"
	if d.settings.StartTLS {
		connected = "CONNECTED_STARTTLS"
	}
	add("connect", "ok", connected, map[string]any{"url": *result.URL})
	bound := "ANONYMOUS_BOUND"
	if d.settings.BindDN != "" {
		bound = "SERVICE_BOUND"
	}
	add("bind", "ok", bound, nil)
	template := d.settings.UserDNTemplate
	username = strings.TrimSpace(username)
	if template != "" && username == "" {
		add("search", "skipped", "DN_TEMPLATE_NOT_TESTED", nil)
		result.OK = true
		return result
	}
	if template == "" {
		base, err := c.ldap.Search(request(d.settings.UserSearch.Base, ldap.ScopeBaseObject, 1, "(objectClass=*)", "1.1"))
		if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) || err == nil && len(base.Entries) == 0 {
			add("search", "failed", "SEARCH_BASE_MISSING", nil)
			return result
		}
		if err != nil {
			appendFailure(operationError("search", "SEARCH_FAILED", err))
			return result
		}
	}
	if username == "" {
		add("search", "ok", "SEARCH_BASE_READABLE", nil)
		result.OK = true
		return result
	}
	login, err := d.login(username)
	if err != nil {
		appendFailure(err)
		return result
	}
	var entry *ldap.Entry
	if template == "" {
		entry, err = d.findUser(c, login)
	} else {
		dn := renderUserDN(template, login)
		entry, err = d.readEntry(c, dn, true)
		if err == nil && entry == nil {
			add("search", "skipped", "DN_TEMPLATE_UNREADABLE", map[string]any{"dn": dn})
			result.OK = true
			return result
		}
	}
	if err != nil {
		appendFailure(err)
		return result
	}
	u, err := d.toUser(entry, login)
	if err != nil {
		appendFailure(err)
		return result
	}
	add("search", "ok", "USER_FOUND", map[string]any{"dn": entry.DN})
	if d.settings.Groups.Mode == "none" {
		add("groups", "ok", "GROUPS_NOT_READ", nil)
		result.OK = true
		return result
	}
	groups, err := d.groups(c, entry, u.username)
	if err != nil {
		appendFailure(err)
		return result
	}
	add("groups", "ok", "GROUPS_COUNTED", map[string]any{"count": len(groups)})
	*found = append([]string{}, groups...)
	result.OK = true
	return result
}
