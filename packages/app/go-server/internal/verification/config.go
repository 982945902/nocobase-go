package verification

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/config"
)

const (
	ChangePhonePurpose    = "verification.changePhone"
	AudiencePublic        = "public"
	AudienceSignedIn      = "signedIn"
	AudienceVerifiedPhone = "verifiedPhone"
)

var (
	namePattern      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,63}$`)
	phonePattern     = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	codePattern      = regexp.MustCompile(`^[0-9]{6}$`)
	tokenPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	base64KeyPattern = regexp.MustCompile(`^[A-Za-z0-9+/_-]+={0,2}$`)
)

type CodePolicy struct {
	TTLSeconds    int `json:"ttlSeconds"`
	ResendSeconds int `json:"resendSeconds"`
	HourlyLimit   int `json:"hourlyLimit"`
	MaxAttempts   int `json:"maxAttempts"`
}

type Destination struct {
	Channel  string `json:"channel"`
	Template string `json:"template"`
}

type Config struct {
	Defaults         CodePolicy   `json:"defaults"`
	IPHourlyLimit    int          `json:"ipHourlyLimit"`
	UserHourlyLimit  int          `json:"userHourlyLimit"`
	StepUpTTLSeconds int          `json:"stepUpTtlSeconds"`
	BindPhone        *Destination `json:"bindPhone"`
	StepUp           *Destination `json:"stepUp"`
}

func defaults() Config {
	return Config{Defaults: CodePolicy{300, 60, 5, 5}, IPHourlyLimit: 20, UserHourlyLimit: 20, StepUpTTLSeconds: 300}
}

// ParseConfig accepts the plugin's deployment configuration section.
func ParseConfig(value any) (Config, error) {
	cfg := defaults()
	if value == nil {
		return cfg, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return Config{}, err
	}
	if err := configObject(data, "defaults", "ipHourlyLimit", "userHourlyLimit", "stepUpTtlSeconds", "bindPhone", "stepUp"); err != nil {
		return Config{}, fmt.Errorf("invalid verification settings: %w", err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("invalid verification settings: %w", err)
	}
	return cfg, cfg.validate()
}

func configObject(data []byte, allowed ...string) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return err
	}
	if object == nil {
		return errors.New("expected a verification settings object")
	}
	for key, value := range object {
		found := false
		for _, candidate := range allowed {
			if key == candidate {
				found = true
				break
			}
		}
		if !found || string(value) == "null" {
			return fmt.Errorf("unrecognized or null verification setting %q", key)
		}
		var err error
		switch key {
		case "defaults":
			err = configObject(value, "ttlSeconds", "resendSeconds", "hourlyLimit", "maxAttempts")
		case "bindPhone", "stepUp":
			err = configObject(value, "channel", "template")
		}
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	return nil
}

func (c Config) validate() error {
	if !validPolicy(c.Defaults) || !bounded(c.IPHourlyLimit, 10000) || !bounded(c.UserHourlyLimit, 10000) || !bounded(c.StepUpTTLSeconds, 3600) {
		return errors.New("invalid verification policy")
	}
	for _, d := range []*Destination{c.BindPhone, c.StepUp} {
		if d != nil && (!bounded(len(d.Channel), 128) || !bounded(len(d.Template), 128)) {
			return errors.New("invalid verification SMS destination")
		}
	}
	return nil
}

func bounded(value, max int) bool { return value >= 1 && value <= max }
func validPolicy(p CodePolicy) bool {
	return bounded(p.TTLSeconds, 3600) && bounded(p.ResendSeconds, 3600) && bounded(p.HourlyLimit, 1000) && bounded(p.MaxAttempts, 10)
}

type Delivery struct{ Channel, Template, Target, Code string }
type Method struct {
	ID              string
	NormalizeTarget func(string) string
	Deliver         func(context.Context, Delivery) (bool, error)
}
type Scene struct {
	Method, Channel, Template, Audience string
	CodePolicy
	ShouldDeliver func(context.Context, string) (bool, error)
}
type AuditEvent struct{ Event, Scene, UserID string }
type Options struct {
	Config     Config
	SecretKeys []config.SecretKey
	SMS        Method
	Clock      func() time.Time
	Audit      func(context.Context, AuditEvent)
	// IncrementSender is an optional shared fixed-window counter. The default is local to this service.
	IncrementSender func(context.Context, string, time.Duration) (int, error)
}

type Service struct {
	db              *sql.DB
	config          Config
	keys            map[int]string
	currentKey      int
	clock           func() time.Time
	audit           func(context.Context, AuditEvent)
	incrementSender func(context.Context, string, time.Duration) (int, error)
	registry        sync.RWMutex
	methods         map[string]Method
	scenes          map[string]registeredScene
	purposes        map[string]int
}

type registeredScene struct {
	Scene
	transport Method
}

// NotificationSMS adapts transient Notification transport to verification's SMS method.
// send must accept only enabled SMS channels and submit the payload without storing it.
func NotificationSMS(send func(context.Context, string, map[string]any) (bool, error)) Method {
	return Method{ID: "sms", NormalizeTarget: func(target string) string {
		if phonePattern.MatchString(target) {
			return target
		}
		return ""
	}, Deliver: func(ctx context.Context, d Delivery) (bool, error) {
		if send == nil {
			return false, nil
		}
		return send(ctx, d.Channel, map[string]any{"to": d.Target, "template": d.Template, "params": map[string]any{"code": d.Code}})
	}}
}

func New(db *sql.DB, options Options) (*Service, error) {
	if db == nil {
		return nil, errors.New("verification requires a database")
	}
	cfg := options.Config
	cfg.Defaults = fillPolicy(cfg.Defaults, defaults().Defaults)
	if cfg.IPHourlyLimit == 0 {
		cfg.IPHourlyLimit = defaults().IPHourlyLimit
	}
	if cfg.UserHourlyLimit == 0 {
		cfg.UserHourlyLimit = defaults().UserHourlyLimit
	}
	if cfg.StepUpTTLSeconds == 0 {
		cfg.StepUpTTLSeconds = defaults().StepUpTTLSeconds
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	s := &Service{db: db, config: cfg, keys: make(map[int]string, len(options.SecretKeys)), clock: options.Clock, audit: options.Audit,
		incrementSender: options.IncrementSender, methods: make(map[string]Method), scenes: make(map[string]registeredScene), purposes: make(map[string]int)}
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.audit == nil {
		s.audit = func(ctx context.Context, event AuditEvent) {
			slog.InfoContext(ctx, "Verification event.", "event", event.Event, "scene", event.Scene, "userId", event.UserID)
		}
	}
	if s.incrementSender == nil {
		s.incrementSender = localSenderCounter(s.clock)
	}
	for i, key := range options.SecretKeys {
		if _, ok := s.keys[key.Version]; ok || key.Version < 0 || uint64(key.Version) > 9007199254740991 {
			return nil, errors.New("invalid verification secrets key configuration")
		}
		material := keyMaterial(key.Key)
		if len(material) < 32 {
			return nil, errors.New("invalid verification secrets key configuration")
		}
		derived, err := hkdf.Key(sha256.New, material, []byte("nocobase/secrets/v1"), "nocobase/verification/code", 32)
		if err != nil {
			return nil, err
		}
		s.keys[key.Version] = base64.RawURLEncoding.EncodeToString(derived)
		if i == 0 {
			s.currentKey = key.Version
		}
	}
	sms := options.SMS
	if sms.ID == "" {
		sms = NotificationSMS(nil)
	}
	if sms.ID != "sms" {
		return nil, errors.New("the default verification method must be sms")
	}
	if err := s.RegisterMethod(sms); err != nil {
		return nil, err
	}
	if d := cfg.BindPhone; d != nil {
		if err := s.addScene("bindPhone", Scene{Method: "sms", Channel: d.Channel, Template: d.Template, Audience: AudienceSignedIn}); err != nil {
			return nil, err
		}
	}
	if d := cfg.StepUp; d != nil {
		if err := s.addScene("stepUp", Scene{Method: "sms", Channel: d.Channel, Template: d.Template, Audience: AudienceVerifiedPhone}); err != nil {
			return nil, err
		}
		if err := s.RegisterStepUpPurpose(ChangePhonePurpose, 0); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func keyMaterial(key string) []byte {
	key = strings.Trim(key, "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
	if len(key) >= 64 {
		if decoded, err := hex.DecodeString(key); err == nil {
			return decoded
		}
	}
	if base64KeyPattern.MatchString(key) {
		encoded := strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(key, "="))
		if len(encoded)%4 == 1 {
			encoded = encoded[:len(encoded)-1]
		}
		if decoded, err := base64.RawStdEncoding.DecodeString(encoded); err == nil && len(decoded) >= 32 {
			return decoded
		}
	}
	return []byte(key)
}

func fillPolicy(policy, base CodePolicy) CodePolicy {
	if policy.TTLSeconds == 0 {
		policy.TTLSeconds = base.TTLSeconds
	}
	if policy.ResendSeconds == 0 {
		policy.ResendSeconds = base.ResendSeconds
	}
	if policy.HourlyLimit == 0 {
		policy.HourlyLimit = base.HourlyLimit
	}
	if policy.MaxAttempts == 0 {
		policy.MaxAttempts = base.MaxAttempts
	}
	return policy
}

func (s *Service) RegisterMethod(method Method) error {
	s.registry.Lock()
	defer s.registry.Unlock()
	if _, exists := s.methods[method.ID]; exists || !namePattern.MatchString(method.ID) || method.NormalizeTarget == nil || method.Deliver == nil {
		return errors.New("invalid or duplicate verification method")
	}
	s.methods[method.ID] = method
	return nil
}

func (s *Service) RegisterScene(name string, scene Scene) error {
	if name == "bindPhone" || name == "stepUp" {
		return errors.New("configure reserved verification scenes through verification settings")
	}
	return s.addScene(name, scene)
}

func (s *Service) addScene(name string, scene Scene) error {
	s.registry.Lock()
	defer s.registry.Unlock()
	transport, ok := s.methods[scene.Method]
	_, exists := s.scenes[name]
	scene.CodePolicy = fillPolicy(scene.CodePolicy, s.config.Defaults)
	if !ok || exists || !namePattern.MatchString(name) || scene.Channel == "" || scene.Template == "" || !validPolicy(scene.CodePolicy) {
		return errors.New("invalid or duplicate verification scene")
	}
	if scene.Audience != AudiencePublic && ((scene.Audience != AudienceSignedIn && scene.Audience != AudienceVerifiedPhone) || scene.ShouldDeliver != nil) {
		return errors.New("invalid verification scene audience or eligibility")
	}
	s.scenes[name] = registeredScene{scene, transport}
	return nil
}

func (s *Service) RegisterStepUpPurpose(purpose string, ttlSeconds int) error {
	s.registry.Lock()
	defer s.registry.Unlock()
	if ttlSeconds == 0 {
		ttlSeconds = s.config.StepUpTTLSeconds
	}
	if _, exists := s.purposes[purpose]; exists || !namePattern.MatchString(purpose) || !bounded(ttlSeconds, 3600) {
		return errors.New("invalid or duplicate step-up purpose")
	}
	s.purposes[purpose] = ttlSeconds
	return nil
}

func localSenderCounter(clock func() time.Time) func(context.Context, string, time.Duration) (int, error) {
	var mu sync.Mutex
	var expiry time.Time
	counts := make(map[string]int)
	return func(_ context.Context, key string, ttl time.Duration) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		now := clock()
		if !now.Before(expiry) {
			clear(counts)
			expiry = now.Add(ttl)
		}
		counts[key]++
		return counts[key], nil
	}
}
