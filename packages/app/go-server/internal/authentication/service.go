// Package authentication implements the database-backed Better Auth browser session.
package authentication

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/locales"
)

// Options contains the effective settings for the session adapter.
// Zero values use NocoBase's defaults unless specified otherwise.
type Options struct {
	Authorization                                                *authorization.Service
	Caching                                                      *caching.Service
	Secret, AppName, BasePath, PublicOrigin                      string
	CookiePrefix, CookiePath, CookieDomain                       string
	CookieNames                                                  map[string]string
	ListenPort                                                   int
	SecureCookies                                                *bool
	Production                                                   bool
	TrustedOrigins                                               []string
	PasswordDisabled, UsernameDisabled, RequireEmailVerification bool
	UsernameCaseSensitive                                        bool
	MinUsernameLength, MaxUsernameLength                         int
	MinPasswordLength, MaxPasswordLength                         int
	RateLimitWindow                                              time.Duration
	RateLimitMax                                                 int
	rateLimitEnabled, explicitLimits                             bool
	clientAddress                                                func(*http.Request) string
	disableIPTracking                                            bool
	PasswordPolicyUnsupported, SessionPolicyUnsupported          bool
	BearerEnabled, BearerRequireSignature                        bool
	ExpiresIn                                                    time.Duration
	UpdateAge                                                    *time.Duration
	DisableRefresh, DeferRefresh                                 bool
	SessionFreshAge                                              *time.Duration
	liveSettings                                                 func(string) bool
	secondaryOnlySessions                                        bool
	preserveSessionInDatabase                                    bool
	DisabledPaths                                                []string
	AllowUnlinkingAll                                            bool
	OnSignOut                                                    func(context.Context, Identity)
	SignInProviders                                              func(context.Context, string) ([]map[string]any, error)
	ProviderAccountOperation                                     func(*http.Request, string, string, string, string) (any, bool, error)
	DeviceAuthenticators                                         map[string]map[string]any
	factorAuthenticators                                         map[string]map[string]any
	factorSecrets                                                factorSecrets
	CheckDeviceAPIKey                                            func(*http.Request) (bool, error)
	EnableDemoPasswordSessions                                   bool
	LegacyAPIKeys                                                LegacyAPIKeyOptions
	SignUpDisabled, SignUpWithoutSession                         bool
	PasswordResetDisabled, PreserveSessionsOnPasswordReset       bool
	PasswordResetExpiresIn, EmailVerificationExpiresIn           time.Duration
	SendVerificationOnSignUp                                     *bool
	SendVerificationOnSignIn, SignInAfterVerification            bool
	ChangeEmailEnabled, UpdateUnverifiedEmail                    bool
	// Mail callbacks deliver links through the host application's provider.
	// Configure PublicOrigin to enable link generation. Failures are reported without exposing link or user data.
	SendPasswordReset, SendEmailVerification, SendChangeEmailConfirmation func(context.Context, AccountEmail) error
	OnMailFailure                                                         func(context.Context, string)
	MailSenderAvailable                                                   func(context.Context) (bool, error)
	// GenerateID supplies Better Auth database row IDs. A nil callback uses local random IDs.
	GenerateID func() (string, error)
}

// Identity identifies a stored browser session for request and socket authorization.
type Identity struct {
	UserID, SessionID string
}

type Service struct {
	db            *sql.DB
	options       Options
	origins       []*url.URL
	cookies       cookieSettings
	factorEnabled string
	factorSchema  bool
	configStore   bool
	postgres      bool
	mysql         bool
	oracle        bool
	updateAge     time.Duration
	now           func() time.Time
	passwordWork  chan struct{}
	resetMailWork chan struct{}
	secondary     *SecondaryStorage
	sessionCache  caching.Cache
	resetCounter  caching.Counter
	limitMu       sync.Mutex
	attempts      map[string]attemptWindow
	prunedAt      time.Time
}

// New prepares a service over the app's migrated database.
func New(db *sql.DB, opts Options) (*Service, error) {
	if db == nil {
		return nil, errors.New("authentication requires a database")
	}
	if !validSecret(opts.Secret) {
		return nil, errors.New("authentication signing secret is missing or invalid")
	}
	if opts.ExpiresIn < 0 || opts.UpdateAge != nil && *opts.UpdateAge < 0 || opts.SessionFreshAge != nil && *opts.SessionFreshAge < 0 {
		return nil, errors.New("invalid authentication session duration")
	}
	if opts.clientAddress == nil {
		opts.clientAddress, _ = NewClientAddress(nil)
	}
	if opts.ExpiresIn == 0 {
		opts.ExpiresIn = 7 * 24 * time.Hour
	}
	if opts.MinPasswordLength <= 0 {
		opts.MinPasswordLength = 8
	}
	if opts.PasswordResetExpiresIn <= 0 {
		opts.PasswordResetExpiresIn = time.Hour
	}
	if opts.EmailVerificationExpiresIn <= 0 {
		opts.EmailVerificationExpiresIn = time.Hour
	}
	if opts.MaxPasswordLength <= 0 {
		opts.MaxPasswordLength = 128
	}
	if opts.liveSettings == nil {
		opts.explicitLimits = opts.RateLimitMax > 0 || opts.RateLimitWindow > 0
		opts.rateLimitEnabled = opts.Production || opts.explicitLimits
	}
	if opts.RateLimitWindow <= 0 {
		opts.RateLimitWindow = 10 * time.Second
	}
	if opts.RateLimitMax <= 0 {
		opts.RateLimitMax = 100
	}
	if opts.MinUsernameLength <= 0 {
		opts.MinUsernameLength = 3
	}
	if opts.MaxUsernameLength <= 0 {
		opts.MaxUsernameLength = 30
	}
	s := &Service{
		db: db, options: opts, postgres: database.IsPostgres(db), mysql: database.IsMySQL(db), oracle: database.IsOracle(db), now: time.Now, updateAge: 24 * time.Hour,
		passwordWork: make(chan struct{}, 4), resetMailWork: make(chan struct{}, 4), attempts: make(map[string]attemptWindow),
	}
	if opts.UpdateAge != nil {
		s.updateAge = *opts.UpdateAge
	}
	for _, source := range append([]string{opts.PublicOrigin}, opts.TrustedOrigins...) {
		if source == "" {
			continue
		}
		origin, err := parseOrigin(source)
		if err != nil {
			return nil, errors.New("invalid authentication origin")
		}
		s.origins = append(s.origins, origin)
	}
	var err error
	s.cookies, err = newCookieSettings(opts)
	if err != nil {
		return nil, err
	}
	if err := s.inspectSchema(); err != nil {
		return nil, fmt.Errorf("inspect authentication schema: %w", err)
	}
	if opts.Caching != nil {
		s.secondary, err = newSecondaryStorage(opts.Caching)
		if err == nil && s.postgres && s.secondary != nil {
			// An offline restore recreates the tables. Never interpret old transaction IDs against the replacement database.
			var scope string
			err = db.QueryRow(`SELECT oid::text || ':' || '"user"'::regclass::oid::text FROM pg_database WHERE datname=current_database()`).Scan(&scope)
			if err == nil {
				s.sessionCache, err = opts.Caching.GetCache(authStorageNamespace+":sessions:"+scope, "", 0)
			}
		}
		if err == nil {
			s.resetCounter, err = opts.Caching.GetCounter(passwordResetCounterNamespace, "")
		}
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Identity returns nil for an absent, revoked, expired, or unusable session.
// It never refreshes a session, so repeated socket validation is read-only.
func (s *Service) Identity(ctx context.Context, headers http.Header) (*Identity, error) {
	token, _, err := s.authoritativeToken(ctx, headers)
	if err != nil || token == "" {
		return nil, err
	}
	return s.findIdentity(ctx, token, s.now())
}

// Required resolves the app principal and checks write origins for ambient cookies.
func (s *Service) Required(r *http.Request) (*Identity, error) {
	return s.required(r, r.Header)
}

// BrowserOnly requires a signed browser cookie backed by an active stored session.
func (s *Service) BrowserOnly(r *http.Request) (*Identity, error) {
	return s.required(r, http.Header{"Cookie": r.Header.Values("Cookie")})
}

func (s *Service) required(r *http.Request, headers http.Header) (*Identity, error) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		if code, _ := s.originViolation(r, false); code != "" {
			return nil, apierror.New(apierror.Options{
				Status: apierror.PermissionDenied, Reason: "INVALID_CSRF_ORIGIN", Domain: "authentication",
				Message: "The request origin is not trusted for a cookie-authenticated write.",
			})
		}
	}
	identity, err := s.Identity(r.Context(), headers)
	if err == nil && identity == nil {
		err = apierror.New(apierror.Options{
			Status: apierror.Unauthenticated, Reason: "AUTHENTICATION_REQUIRED", Domain: "authentication",
			Message: "Authentication required.",
		})
	}
	return identity, err
}

// PasswordPolicy returns the effective bounds for setting a credential password.
func (s *Service) PasswordPolicy(ctx context.Context) (min, max int, err error) {
	policy, err := s.currentPolicy(ctx, s.db)
	if err != nil {
		return 0, 0, err
	}
	if policy.unsupported || policy.sessionUnsupported || policy.minPasswordLength > policy.maxPasswordLength {
		return 0, 0, errors.New("unsupported authentication password policy")
	}
	return policy.minPasswordLength, policy.maxPasswordLength, nil
}

// SessionCookieName is the configured name of the signed browser session cookie.
func (s *Service) SessionCookieName() string { return s.cookies.names["session_token"] }

const demoPasswordSessionPrefix = "demo-password_"

// IsDemoPasswordSession reports whether the request carries an active password sign-in for a demo.
func (s *Service) IsDemoPasswordSession(r *http.Request) bool {
	if !s.options.EnableDemoPasswordSessions {
		return false
	}
	token, _, err := s.authoritativeToken(r.Context(), r.Header)
	if err != nil || !strings.HasPrefix(token, demoPasswordSessionPrefix) {
		return false
	}
	identity, err := s.findIdentity(r.Context(), token, s.now())
	return err == nil && identity != nil
}

func protocolIdentity(r *http.Request, userID, keyID string) {
	if scope := audit.ScopeFrom(r.Context()); scope != nil {
		scope.Actor = audit.Actor{Type: "user", UserID: userID}
		if keyID != "" {
			scope.Value = keyID
		}
	}
}

func (s *Service) registerAuthRoute(mux *http.ServeMux, pattern string, handler http.HandlerFunc) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if slices.Contains(s.options.DisabledPaths, strings.TrimPrefix(r.URL.Path, "/api/auth")) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("Not Found"))
			return
		}
		policy, err := s.currentPolicy(r.Context(), s.db)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if s.allowAttempt(w, r, policy) {
			ctx := context.WithValue(r.Context(), requestPolicyKey{}, &requestPolicy{s, policy})
			handler(w, r.WithContext(ctx))
		}
	})
}

// Register mounts the Better Auth endpoints under the internal API prefix.
func (s *Service) Register(mux *http.ServeMux) {
	s.RegisterProtocol(mux)
	mux.HandleFunc("GET /api/authentication/signIn", s.signInProviders)
	mux.HandleFunc("GET /api/authentication/capabilities", s.capabilities)
}

func (s *Service) RegisterProtocol(mux *http.ServeMux) {
	s.registerAuthRoute(mux, "POST /api/auth/sign-in/email", s.signIn(false))
	s.registerAuthRoute(mux, "POST /api/auth/sign-in/username", s.signIn(true))
	s.registerAuthRoute(mux, "GET /api/auth/get-session", s.getSession)
	s.registerAuthRoute(mux, "POST /api/auth/get-session", s.getSession)
	s.registerAuthRoute(mux, "POST /api/auth/sign-out", s.signOut)
	s.registerAuthRoute(mux, "POST /api/auth/sign-up/email", s.signUp)
	s.registerAuthRoute(mux, "POST /api/auth/is-username-available", s.usernameAvailable)
	s.registerAuthRoute(mux, "POST /api/auth/request-password-reset", s.requestPasswordReset)
	s.registerAuthRoute(mux, "GET /api/auth/reset-password/{token}", s.resetPasswordCallback)
	s.registerAuthRoute(mux, "POST /api/auth/reset-password", s.resetPassword)
	s.registerAuthRoute(mux, "POST /api/auth/change-password", s.changePassword)
	s.registerAuthRoute(mux, "POST /api/auth/send-verification-email", s.sendVerification)
	s.registerAuthRoute(mux, "GET /api/auth/verify-email", s.verifyEmail)
	s.registerAuthRoute(mux, "POST /api/auth/change-email", s.changeEmail)
	s.registerAuthRoute(mux, "GET /api/auth/ok", func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusOK, map[string]bool{"ok": true})
	})
	s.registerAccountOperations(mux)
	s.registerTwoFactor(mux)
	s.registerDevices(mux)
	s.registerLegacyKeys(mux)
}

func (s *Service) signInProviders(w http.ResponseWriter, r *http.Request) {
	providers := []map[string]any{}
	if s.options.SignInProviders != nil {
		entries, err := s.options.SignInProviders(r.Context(), locales.Preference(r))
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if entries != nil {
			providers = entries
		}
	}
	respond(w, http.StatusOK, map[string]any{"data": providers, "meta": map[string]int{"total": len(providers)}})
}

func (s *Service) capabilities(w http.ResponseWriter, r *http.Request) {
	data, err := s.Capabilities(r.Context())
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func (s *Service) Capabilities(ctx context.Context) (map[string]any, error) {
	policy, err := s.currentPolicy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"passwordSignInAvailable": !policy.passwordDisabled && !policy.unsupported && !policy.sessionUnsupported,
		"passwordResetAvailable":  s.resetAvailable(policy) && s.mailAvailable(ctx),
		"trustDeviceDays":         policy.factor.trustDays,
	}, nil
}
