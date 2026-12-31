package authentication

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var cookiePrefixRun = regexp.MustCompile(`[^a-z0-9]+`)
var rawBearerToken = regexp.MustCompile(`^[A-Za-z0-9]{32}$`)

var cookieKinds = [...]string{"session_token", "session_data", "dont_remember", "two_factor", "trust_device"}

type cookieSettings struct {
	names        map[string]string
	path, domain string
	secure       bool
	partitioned  bool
}

func cookiePrefix(opts Options) string {
	if opts.CookiePrefix != "" {
		return opts.CookiePrefix
	}
	base := strings.Trim(cookiePrefixRun.ReplaceAllString(strings.ToLower(strings.TrimSpace(opts.AppName)), "-"), "-")
	if base == "" {
		base = "nocobase3"
	}
	port := opts.ListenPort
	if opts.PublicOrigin != "" {
		origin, err := url.Parse(opts.PublicOrigin)
		if err == nil {
			port, _ = strconv.Atoi(origin.Port())
			if origin.Scheme == "http" && port == 80 || origin.Scheme == "https" && port == 443 {
				port = 0
			}
		}
	}
	if port > 0 {
		base += "-" + strconv.Itoa(port)
	}
	return base + "__" + escapeURIComponent(mountPath(opts.BasePath))
}

func mountPath(path string) string { return "/" + strings.Trim(strings.TrimSpace(path), "/") }

func escapeURIComponent(value string) string {
	var escaped strings.Builder
	for i := range len(value) {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~", rune(c)) {
			escaped.WriteByte(c)
			continue
		}
		const hex = "0123456789ABCDEF"
		escaped.WriteByte('%')
		escaped.WriteByte(hex[c>>4])
		escaped.WriteByte(hex[c&15])
	}
	return escaped.String()
}

func newCookieSettings(opts Options) (cookieSettings, error) {
	secure := strings.HasPrefix(opts.PublicOrigin, "https://") || opts.PublicOrigin == "" && opts.Production
	if opts.SecureCookies != nil {
		secure = *opts.SecureCookies
	}
	settings := cookieSettings{names: make(map[string]string, len(cookieKinds)), path: opts.CookiePath, domain: opts.CookieDomain,
		secure: secure, partitioned: secure && opts.EnableDemoPasswordSessions && strings.HasPrefix(opts.PublicOrigin, "https://")}
	if settings.path == "" {
		settings.path = mountPath(opts.BasePath)
	}
	prefix := cookiePrefix(opts)
	for _, kind := range cookieKinds {
		name := opts.CookieNames[kind]
		if name == "" {
			name = prefix + "." + kind
		}
		if secure {
			name = "__Secure-" + name
		}
		for _, previous := range settings.names {
			if previous == name {
				return cookieSettings{}, errors.New("authentication cookie names must be distinct")
			}
		}
		settings.names[kind] = name
		if err := settings.cookie(name, "", 0).Valid(); err != nil {
			return cookieSettings{}, errors.New("invalid authentication cookie configuration")
		}
	}
	return settings, nil
}

func (c cookieSettings) cookie(name, value string, maxAge int) *http.Cookie {
	mode := http.SameSiteLaxMode
	if c.partitioned {
		mode = http.SameSiteNoneMode
	}
	return &http.Cookie{
		Name: name, Value: value, Path: c.path, Domain: c.domain,
		HttpOnly: true, Secure: c.secure, SameSite: mode, Partitioned: c.partitioned, MaxAge: maxAge,
	}
}

func cookieSignature(secret, value string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(value))
	return mac.Sum(nil)
}

func signCookie(secret, value string) string {
	return escapeURIComponent(value + "." + base64.StdEncoding.EncodeToString(cookieSignature(secret, value)))
}

func verifyCookie(secret, signed string) string {
	if len(signed) > 512 {
		return ""
	}
	decoded, err := url.PathUnescape(signed)
	if err != nil {
		return ""
	}
	i := strings.LastIndexByte(decoded, '.')
	if i <= 0 || len(decoded)-i-1 != 44 {
		return ""
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(decoded[i+1:])
	if err != nil || !hmac.Equal(signature, cookieSignature(secret, decoded[:i])) {
		return ""
	}
	return decoded[:i]
}

func (s *Service) authoritativeToken(ctx context.Context, headers http.Header) (string, loginPolicy, error) {
	if s.options.SessionPolicyUnsupported || headers.Get("Cookie") == "" && headers.Get("Authorization") == "" {
		return "", loginPolicy{}, nil
	}
	policy, err := s.currentPolicy(ctx, s.db)
	if err != nil || policy.sessionUnsupported {
		return "", policy, err
	}
	return s.requestToken(headers, !policy.bearerDisabled), policy, nil
}

func (s *Service) requestToken(headers http.Header, allowBearer bool) string {
	if allowBearer {
		scheme, value, _ := strings.Cut(headers.Get("Authorization"), " ")
		if strings.EqualFold(scheme, "Bearer") {
			value = strings.TrimSpace(value)
			if token := verifyCookie(s.options.Secret, value); token != "" {
				return token
			}
			if !s.options.BearerRequireSignature && (rawBearerToken.MatchString(value) ||
				s.options.EnableDemoPasswordSessions && rawBearerToken.MatchString(strings.TrimPrefix(value, demoPasswordSessionPrefix))) {
				return value
			}
		}
	}
	return s.signedRequestCookie(headers, "session_token")
}

func (s *Service) signedRequestCookie(headers http.Header, kind string) string {
	r := &http.Request{Header: headers}
	cookie, err := r.Cookie(s.cookies.names[kind])
	if err != nil {
		return ""
	}
	return verifyCookie(s.options.Secret, cookie.Value)
}

func (s *Service) setSessionCookies(w http.ResponseWriter, r *http.Request, token string, remember bool, policy loginPolicy) {
	maxAge := 0
	if remember {
		maxAge = int(policy.expiresIn.Seconds())
	}
	signed := signCookie(s.options.Secret, token)
	http.SetCookie(w, s.cookies.cookie(s.cookies.names["session_token"], signed, maxAge))
	if !policy.bearerDisabled {
		w.Header().Set("Set-Auth-Token", signed)
		w.Header().Add("Access-Control-Expose-Headers", "set-auth-token")
	}
	if !remember {
		http.SetCookie(w, s.cookies.cookie(s.cookies.names["dont_remember"], signCookie(s.options.Secret, "true"), 0))
	} else if s.signedRequestCookie(r.Header, "dont_remember") != "" {
		http.SetCookie(w, s.cookies.cookie(s.cookies.names["dont_remember"], "", -1))
	}
}

func (s *Service) clearSessionCookies(w http.ResponseWriter, r *http.Request) {
	s.clearBrowserSessionCookies(w, r)
	http.SetCookie(w, s.cookies.cookie(s.cookies.names["dont_remember"], "", -1))
}

func (s *Service) clearBrowserSessionCookies(w http.ResponseWriter, r *http.Request) {
	for _, kind := range []string{"session_token", "session_data"} {
		http.SetCookie(w, s.cookies.cookie(s.cookies.names[kind], "", -1))
	}
	prefix := s.cookies.names["session_data"] + "."
	for _, cookie := range r.Cookies() {
		if strings.HasPrefix(cookie.Name, prefix) {
			if _, err := strconv.Atoi(strings.TrimPrefix(cookie.Name, prefix)); err == nil {
				http.SetCookie(w, s.cookies.cookie(cookie.Name, "", -1))
			}
		}
	}
}
