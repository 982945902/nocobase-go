package authldap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/go-ldap/ldap/v3"
	"github.com/google/uuid"
)

const maxUsername = 256
const maxPassword = 1024

type directoryFailure struct {
	stage, code    string
	params         map[string]any
	refused, retry bool
}

func (e *directoryFailure) Error() string { return e.code }

func directoryError(stage, code string) *directoryFailure {
	return &directoryFailure{stage: stage, code: code}
}

func refused(code string) *directoryFailure {
	return &directoryFailure{stage: "search", code: code, refused: true}
}

type directoryUser struct {
	id, login, username, email, name, phone string
	groups                                  []string
}

type directory struct{ settings ldapSettings }

type connection struct {
	ldap *ldap.Conn
	ep   *url.URL
	stop func() bool
}

func (c *connection) close() {
	c.stop()
	_ = c.ldap.Close()
}

func millis(value int) time.Duration { return time.Duration(value) * time.Millisecond }

func (d directory) authenticate(ctx context.Context, username, password string) (directoryUser, error) {
	login, err := d.login(username)
	if err != nil {
		return directoryUser{}, err
	}
	if password == "" || textLength(password) > maxPassword || strings.ContainsRune(password, 0) {
		return directoryUser{}, refused("USER_REFUSED")
	}
	ctx, cancel := context.WithTimeout(ctx, millis(d.settings.Deadline))
	defer cancel()
	template := d.settings.UserDNTemplate
	dn := ""
	if template != "" {
		dn = renderUserDN(template, login)
	}
	c, err := d.open(ctx, dn, password)
	if err != nil {
		return directoryUser{}, err
	}
	defer c.close()
	var entry *ldap.Entry
	if template != "" {
		entry, err = d.readEntry(c, dn, false)
	} else {
		entry, err = d.findUser(c, login)
		if err == nil {
			if failure := d.bind(c, entry.DN, password, true); failure != nil {
				err = failure
			}
		}
	}
	if err != nil {
		return directoryUser{}, err
	}
	if entry == nil {
		return directoryUser{}, refused("USER_NOT_FOUND")
	}
	u, err := d.toUser(entry, login)
	if err != nil {
		return u, err
	}
	if template == "" && (d.groupsNeedSearch() || len(d.rangedKeys(entry)) > 0) {
		if err := d.bind(c, d.settings.BindDN, d.settings.BindPassword, false); err != nil {
			return u, err
		}
	}
	u.groups, err = d.groups(c, entry, u.username)
	return u, err
}

func textLength(value string) int {
	length := 0
	for _, char := range value {
		length += utf16.RuneLen(char)
	}
	return length
}

func (d directory) login(username string) (string, error) {
	username = strings.TrimSpace(username)
	if d.settings.DirectoryType == "activeDirectory" {
		if separator := strings.IndexByte(username, '\\'); separator > 0 {
			username = username[separator+1:]
		}
	}
	if username == "" || textLength(username) > maxUsername || strings.ContainsFunc(username, func(char rune) bool { return char < 0x20 }) {
		return "", refused("USER_REFUSED")
	}
	return username, nil
}

func endpointAddress(ep *url.URL) string {
	port := ep.Port()
	if port == "" {
		port = "389"
		if ep.Scheme == "ldaps" {
			port = "636"
		}
	}
	return net.JoinHostPort(ep.Hostname(), port)
}

func (d directory) open(ctx context.Context, userDN, password string) (*connection, error) {
	last := directoryError("config", "NO_SERVER")
	for _, ep := range d.settings.endpoints {
		if ctx.Err() != nil {
			return nil, directoryError("connect", "DEADLINE_EXCEEDED")
		}
		c, failure := d.connect(ctx, ep)
		if failure != nil {
			if !failure.retry {
				return nil, failure
			}
			last = failure
			continue
		}
		if userDN != "" {
			failure = d.bind(c, userDN, password, true)
		} else {
			failure = d.bind(c, d.settings.BindDN, d.settings.BindPassword, false)
		}
		if failure == nil {
			return c, nil
		}
		c.close()
		if !failure.retry {
			return nil, failure
		}
		last = failure
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, directoryError(last.stage, "DEADLINE_EXCEEDED")
	}
	return nil, last
}

func (d directory) connect(ctx context.Context, ep *url.URL) (*connection, *directoryFailure) {
	connectCtx, cancel := context.WithTimeout(ctx, millis(d.settings.ConnectTimeout))
	defer cancel()
	dialer := net.Dialer{}
	raw, err := dialer.DialContext(connectCtx, "tcp", endpointAddress(ep))
	if err != nil {
		return nil, classifyTransport("connect", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	success := false
	defer func() {
		if !success {
			stop()
			_ = raw.Close()
		}
	}()
	config := d.settings.tlsConfig.Clone()
	if config.ServerName == "" {
		config.ServerName = ep.Hostname()
	}
	secure := ep.Scheme == "ldaps"
	wire := raw
	if secure {
		tlsConn := tls.Client(raw, config)
		if err := tlsConn.HandshakeContext(connectCtx); err != nil {
			return nil, tlsFailure("TLS_FAILED", err, len(config.Certificates) > 0)
		}
		wire = tlsConn
	}
	client := ldap.NewConn(wire, secure)
	client.SetTimeout(millis(d.settings.Timeout))
	client.Start()
	if !secure {
		// Validation requires StartTLS for every ldap:// endpoint. Bound the
		// handshake with a socket deadline as well as the LDAP response timeout.
		deadline, _ := connectCtx.Deadline()
		_ = raw.SetDeadline(deadline)
		if err := client.StartTLS(config); err != nil {
			_ = raw.Close()
			_ = client.Close()
			return nil, tlsFailure("STARTTLS_FAILED", err, len(config.Certificates) > 0)
		}
		_ = raw.SetDeadline(time.Time{})
	}
	success = true
	return &connection{client, ep, stop}, nil
}

func tlsFailure(code string, err error, hasCertificate bool) *directoryFailure {
	var verifier *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameMismatch x509.HostnameError
	if errors.As(err, &verifier) || errors.As(err, &unknownAuthority) || errors.As(err, &hostnameMismatch) {
		return directoryError("tls", code)
	}
	var alert tls.AlertError
	if errors.As(err, &alert) {
		switch uint8(alert) {
		case 116:
			return directoryError("tls", "CLIENT_CERT_REQUIRED")
		case 42, 43, 44, 45, 46, 48:
			if hasCertificate {
				return directoryError("tls", "CLIENT_CERT_REJECTED")
			}
		}
	}
	// TLS-over-TCP wraps alerts in net.OpError. The LDAP reader may flatten
	// that transport error, but structured LDAP results are never used as hints.
	var remote *net.OpError
	alertText := ""
	if errors.As(err, &remote) && remote.Op == "remote error" {
		alertText = remote.Err.Error()
	} else if transport := ldapReadFailure(err); strings.HasPrefix(transport, "remote error: tls:") {
		alertText = strings.TrimPrefix(transport, "remote error: ")
	}
	switch alertText {
	case "tls: certificate required":
		return directoryError("tls", "CLIENT_CERT_REQUIRED")
	case "tls: bad certificate", "tls: unsupported certificate", "tls: revoked certificate", "tls: expired certificate", "tls: unknown certificate", "tls: unknown certificate authority":
		if hasCertificate {
			return directoryError("tls", "CLIENT_CERT_REJECTED")
		}
	}
	failure := classifyTransport("tls", err)
	if failure.retry {
		switch failure.code {
		case "CONNECTION_CLOSED":
			failure.code = "CLIENT_CERT_REQUIRED"
			if hasCertificate {
				failure.code = "CLIENT_CERT_MAYBE_REJECTED"
			}
		}
		return failure
	}
	return directoryError("tls", code)
}

// ldapReadFailure recognizes the directory client's own socket-read diagnostic.
// Result packets can carry untrusted text and are excluded.
func ldapReadFailure(err error) string {
	if err == nil {
		return ""
	}
	var result *ldap.Error
	if errors.As(err, &result) {
		if result.Packet != nil || result.ResultCode != ldap.ErrorNetwork {
			return ""
		}
		err = result.Err
	}
	text, found := strings.CutPrefix(err.Error(), "unable to read LDAP response packet: ")
	if !found {
		return ""
	}
	return text
}

func classifyTransport(stage string, err error) *directoryFailure {
	code := "UNKNOWN"
	readFailure := ldapReadFailure(err)
	var dns *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), ldap.IsErrorWithCode(err, ldap.LDAPResultTimeout), errors.As(err, &netErr) && netErr.Timeout():
		code = "TIMEOUT"
	case errors.As(err, &dns):
		code = "HOST_NOT_FOUND"
	case errors.Is(err, syscall.ECONNREFUSED):
		code = "CONNECTION_REFUSED"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		code = "HOST_UNREACHABLE"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		code = "CONNECTION_CLOSED"
	case readFailure == "EOF" || readFailure == "unexpected EOF" || strings.HasSuffix(readFailure, ": connection reset by peer"):
		code = "CONNECTION_CLOSED"
	case strings.HasSuffix(readFailure, ": i/o timeout"):
		code = "TIMEOUT"
	case ldap.IsErrorWithCode(err, ldap.ErrorNetwork):
		code = "CONNECTION_CLOSED"
		if strings.Contains(strings.ToLower(err.Error()), "timeout") {
			code = "TIMEOUT"
		}
	}
	return &directoryFailure{stage: stage, code: code, retry: code != "UNKNOWN"}
}

func operationError(stage, code string, err error) *directoryFailure {
	if err == nil {
		return nil
	}
	failure := classifyTransport(stage, err)
	if failure.retry {
		return failure
	}
	failure.code = code
	var result *ldap.Error
	if errors.As(err, &result) {
		failure.params = map[string]any{"result": int(result.ResultCode)}
	}
	return failure
}

func (d directory) bind(c *connection, dn, password string, user bool) *directoryFailure {
	if user && !validDN(dn) {
		return refused("USER_REFUSED")
	}
	var err error
	if dn == "" {
		err = c.ldap.UnauthenticatedBind("")
	} else {
		err = c.ldap.Bind(dn, password)
	}
	if err == nil {
		return nil
	}
	var failure *directoryFailure
	switch {
	case user && ldap.IsErrorAnyOf(err, ldap.LDAPResultConstraintViolation, ldap.LDAPResultInappropriateAuthentication, ldap.LDAPResultInvalidCredentials, ldap.LDAPResultUnwillingToPerform):
		return refused("USER_REFUSED")
	case ldap.IsErrorWithCode(err, ldap.LDAPResultInvalidCredentials):
		failure = directoryError("bind", "SERVICE_BIND_REFUSED")
	case ldap.IsErrorWithCode(err, ldap.LDAPResultStrongAuthRequired):
		failure = directoryError("bind", "STRONGER_AUTH_REQUIRED")
	default:
		// With TLS 1.3 the server can report a client-certificate alert on the first LDAP operation.
		if hinted := tlsFailure("TLS_FAILED", err, len(d.settings.tlsConfig.Certificates) > 0); strings.HasPrefix(hinted.code, "CLIENT_CERT_") {
			return hinted
		}
		failure = operationError("bind", "BIND_FAILED", err)
	}
	if failure.params == nil {
		failure.params = map[string]any{}
	}
	failure.params["url"] = c.ep.String()
	return failure
}

func (d directory) requestedAttributes() []string {
	fields := d.settings.Attributes
	attrs := []string{fields.ID, fields.Username, fields.Email, fields.Name}
	if fields.Phone != nil {
		attrs = append(attrs, *fields.Phone)
	}
	if d.settings.Groups.Mode == "memberOf" && !d.settings.Groups.Nested {
		attrs = append(attrs, d.settings.Groups.Attribute)
	}
	if d.settings.DirectoryType == "activeDirectory" {
		attrs = append(attrs, "userAccountControl")
	}
	return unique(attrs)
}

func request(base string, scope, limit int, filter string, attrs ...string) *ldap.SearchRequest {
	return ldap.NewSearchRequest(base, scope, ldap.NeverDerefAliases, limit, 0, false, filter, attrs, nil)
}

func (d directory) findUser(c *connection, login string) (*ldap.Entry, error) {
	search := d.settings.UserSearch
	scope := ldap.ScopeWholeSubtree
	if search.Scope == "one" {
		scope = ldap.ScopeSingleLevel
	}
	filter := render(search.Filter, ldap.EscapeFilter(login), "")
	result, err := c.ldap.Search(request(search.Base, scope, 2, filter, d.requestedAttributes()...))
	if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
		return nil, directoryError("search", "SEARCH_BASE_MISSING")
	}
	if ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) || err == nil && len(result.Entries) > 1 {
		return nil, refused("USER_AMBIGUOUS")
	}
	if err != nil {
		return nil, operationError("search", "SEARCH_FAILED", err)
	}
	if len(result.Entries) == 0 {
		return nil, refused("USER_NOT_FOUND")
	}
	return result.Entries[0], nil
}

func (d directory) readEntry(c *connection, dn string, hidden bool) (*ldap.Entry, error) {
	result, err := c.ldap.Search(request(dn, ldap.ScopeBaseObject, 1, "(objectClass=*)", d.requestedAttributes()...))
	if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) || hidden && ldap.IsErrorWithCode(err, ldap.LDAPResultInsufficientAccessRights) {
		return nil, nil
	}
	if err != nil {
		return nil, operationError("search", "SEARCH_FAILED", err)
	}
	if len(result.Entries) == 0 {
		return nil, nil
	}
	return result.Entries[0], nil
}

func firstText(entry *ldap.Entry, attribute string) string {
	values := entry.GetEqualFoldAttributeValues(attribute)
	if strings.EqualFold(attribute, "dn") || strings.EqualFold(attribute, "distinguishedName") {
		values = entry.GetEqualFoldAttributeValues("distinguishedName")
		if len(values) == 0 {
			return entry.DN
		}
	}
	for _, value := range values {
		if text := strings.TrimSpace(value); text != "" {
			return text
		}
	}
	return ""
}

func (d directory) toUser(entry *ldap.Entry, login string) (directoryUser, error) {
	if d.settings.DirectoryType == "activeDirectory" {
		flags, _ := strconv.ParseUint(firstText(entry, "userAccountControl"), 10, 32)
		if flags&2 != 0 {
			return directoryUser{}, refused("USER_DISABLED")
		}
	}
	attrs := d.settings.Attributes
	raw := entry.GetEqualFoldRawAttributeValue(attrs.ID)
	var id uuid.UUID
	var err error
	if attrs.ID == "objectGUID" && len(raw) == 16 {
		id = uuid.UUID{raw[3], raw[2], raw[1], raw[0], raw[5], raw[4], raw[7], raw[6], raw[8], raw[9], raw[10], raw[11], raw[12], raw[13], raw[14], raw[15]}
	} else {
		text := strings.TrimSpace(string(raw))
		if len(text) != 36 || text[8] != '-' || text[13] != '-' || text[18] != '-' || text[23] != '-' {
			err = errors.New("invalid UUID")
		} else {
			id, err = uuid.Parse(text)
		}
	}
	if err != nil {
		failure := refused("USER_NO_IDENTIFIER")
		failure.params = map[string]any{"attribute": attrs.ID}
		return directoryUser{}, failure
	}
	u := directoryUser{id: id.String(), login: login, username: firstText(entry, attrs.Username), email: firstText(entry, attrs.Email), name: firstText(entry, attrs.Name)}
	if attrs.Phone != nil {
		u.phone = firstText(entry, *attrs.Phone)
	}
	return u, nil
}

func (d directory) groupsNeedSearch() bool {
	g := d.settings.Groups
	return g.Mode == "search" || g.Mode == "memberOf" && g.Nested
}

func (d directory) groups(c *connection, entry *ldap.Entry, username string) ([]string, error) {
	g := d.settings.Groups
	if g.Mode == "none" {
		return nil, nil
	}
	if !d.groupsNeedSearch() {
		keys := d.rangedKeys(entry)
		switch len(keys) {
		case 0:
			groups := []string{}
			for _, value := range entry.GetEqualFoldAttributeValues(g.Attribute) {
				if strings.TrimSpace(value) != "" {
					groups = append(groups, value)
				}
			}
			return groups, nil
		case 1:
			return d.rangedGroups(c, entry, keys[0])
		default:
			return nil, directoryError("groups", "GROUPS_INCOMPLETE")
		}
	}
	filter := g.SearchFilter
	if g.Nested {
		filter = "(&(objectClass=group)(member:" + matchingRule + ":={{dn}}))"
	}
	if username == "" && slices.ContainsFunc(placeholderPattern.FindAllStringSubmatch(filter, -1), func(token []string) bool { return token[1] == "username" }) {
		failure := directoryError("groups", "GROUPS_USERNAME_MISSING")
		failure.params = map[string]any{"attribute": d.settings.Attributes.Username}
		return nil, failure
	}
	base := d.settings.UserSearch.Base
	if g.SearchBase != nil {
		base = *g.SearchBase
	}
	query := request(base, ldap.ScopeWholeSubtree, 0, render(filter, ldap.EscapeFilter(username), ldap.EscapeFilter(entry.DN)), "1.1")
	paging := ldap.NewControlPaging(500)
	query.Controls = []ldap.Control{paging}
	groups := []string{}
	for {
		result, err := c.ldap.Search(query)
		if ldap.IsErrorAnyOf(err, ldap.LDAPResultReferral, ldap.LDAPResultSizeLimitExceeded, ldap.LDAPResultAdminLimitExceeded) {
			return nil, directoryError("groups", "GROUPS_INCOMPLETE")
		}
		if err != nil {
			return nil, operationError("groups", "GROUPS_FAILED", err)
		}
		if len(result.Referrals) > 0 {
			return nil, directoryError("groups", "GROUPS_INCOMPLETE")
		}
		for _, entry := range result.Entries {
			groups = append(groups, entry.DN)
		}
		control := ldap.FindControl(result.Controls, ldap.ControlTypePaging)
		if control == nil && len(paging.Cookie) == 0 {
			return groups, nil
		}
		next, ok := control.(*ldap.ControlPaging)
		if !ok {
			return nil, directoryError("groups", "GROUPS_INCOMPLETE")
		}
		if len(next.Cookie) == 0 {
			return groups, nil
		}
		paging.SetCookie(next.Cookie)
	}
}

func (d directory) rangedKeys(entry *ldap.Entry) []string {
	g := d.settings.Groups
	if g.Mode != "memberOf" || g.Nested {
		return nil
	}
	prefix := strings.ToLower(g.Attribute) + ";range="
	var keys []string
	for _, attribute := range entry.Attributes {
		if strings.HasPrefix(strings.ToLower(attribute.Name), prefix) {
			keys = append(keys, attribute.Name)
		}
	}
	return keys
}

func (d directory) rangedGroups(c *connection, entry *ldap.Entry, key string) ([]string, error) {
	incomplete := directoryError("groups", "GROUPS_INCOMPLETE")
	groups := []string{}
	base := entry.DN
	want := 0
	for range 100 {
		_, span, _ := strings.Cut(key, "=")
		startText, endText, ok := strings.Cut(span, "-")
		start, err := strconv.Atoi(startText)
		if !ok || err != nil || start != want {
			return nil, incomplete
		}
		values := entry.GetEqualFoldAttributeValues(key)
		if slices.ContainsFunc(values, func(value string) bool { return strings.TrimSpace(value) == "" }) {
			return nil, incomplete
		}
		groups = append(groups, values...)
		if endText == "*" {
			return groups, nil
		}
		end, err := strconv.Atoi(endText)
		if err != nil || end < start || end-start != len(values)-1 {
			return nil, incomplete
		}
		want = end + 1
		if want <= end {
			return nil, incomplete
		}
		next := fmt.Sprintf("%s;range=%d-*", d.settings.Groups.Attribute, want)
		result, err := c.ldap.Search(request(base, ldap.ScopeBaseObject, 1, "(objectClass=*)", next))
		if err != nil {
			return nil, operationError("groups", "GROUPS_FAILED", err)
		}
		if len(result.Referrals) > 0 || len(result.Entries) != 1 {
			return nil, incomplete
		}
		entry = result.Entries[0]
		keys := d.rangedKeys(entry)
		if len(keys) != 1 {
			return nil, incomplete
		}
		key = keys[0]
	}
	return nil, incomplete
}
