package webpush

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/notification"
)

const PackageName = "@nocobase/app-plugin-notification-web-push"

type Binding struct {
	Service    *Service
	Credential func(*http.Request) (*authorization.Permissions, error)
	Counter    caching.Counter
	Notices    *notification.Service
}

type Invocation struct {
	UserID, DeviceID string
	Session, Test    bool
	settings         *Settings
	opened           *subscription
	sealed           string
	authorized       bool
}

func (b *Binding) Open(r *http.Request, authenticate func(*http.Request) (string, error), test bool) (*Invocation, error) {
	if r.Method == http.MethodHead {
		return nil, apierror.NewHTTP(http.StatusNotFound, "Not found")
	}
	if b.Credential != nil {
		acl, err := b.Credential(r)
		if err != nil {
			return nil, err
		}
		if acl != nil {
			if r.Method != http.MethodGet {
				return nil, apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "API_KEY_SESSION_FORBIDDEN", Domain: "apiKeys", Message: "This operation requires a signed-in session."})
			}
			return &Invocation{UserID: acl.Principal().ID}, nil
		}
	}
	id, err := authenticate(r)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, apierror.New(apierror.Options{Status: apierror.Unauthenticated, Reason: "USER_REQUIRED", Domain: "webPush", Message: "Sign in as a user to manage devices."})
	}
	return &Invocation{UserID: id, DeviceID: r.PathValue("id"), Session: true, Test: test}, nil
}

func (b *Binding) Call(ctx context.Context, inv *Invocation, method string, payload json.RawMessage) (json.RawMessage, error) {
	var p struct {
		ID, UserID, Purpose, Value, Sealed, Channel, Endpoint, Urgency string
		Amount                                                         int
		TTL                                                            *int
		Payload                                                        json.RawMessage
	}
	denied := errors.New("invalid Web Push capability")
	if json.Unmarshal(payload, &p) != nil {
		return nil, denied
	}
	s := b.Service
	switch method {
	case "webPush.ready":
		return json.Marshal(s.keys.Ready())
	case "webPush.settings":
		if inv == nil {
			inv = &Invocation{}
		}
		if inv.settings == nil {
			settings, err := s.settings(ctx)
			if err != nil {
				return nil, err
			}
			inv.settings = &settings
		}
		settings := inv.settings
		view := map[string]any{"channel": settings.Channel, "maxDevices": settings.MaxDevices}
		if settings.PrivateKey != "" {
			key, err := vapidKey(settings.PrivateKey)
			if err != nil {
				return nil, err
			}
			view["publicKey"] = key.public
		}
		if strings.HasPrefix(settings.Contact, "mailto:") {
			local, host, ok := strings.Cut(strings.TrimPrefix(settings.Contact, "mailto:"), "@")
			if ok && local != "" {
				view["contact"] = "mailto:" + string([]rune(local)[0]) + "***@" + host
			}
		} else if u, err := url.Parse(settings.Contact); err == nil && u.Host != "" {
			view["contact"] = u.Scheme + "://" + u.Host
		}
		if proxy, err := pushProxy(settings.ProxyURL); err == nil && proxy != nil {
			view["proxyUrl"] = proxy.Scheme + "://" + proxy.Host
		}
		return json.Marshal(view)
	}
	if inv == nil || inv.UserID == "" {
		return nil, denied
	}
	if method == "webPush.session" && inv.Session {
		return json.Marshal(inv.UserID)
	}
	if method == "webPush.hash" && inv.Session {
		if _, err := endpointURL(p.Endpoint); err != nil {
			return nil, denied
		}
		hash := sha256.Sum256([]byte(p.Endpoint))
		return json.Marshal(hex.EncodeToString(hash[:]))
	}
	if p.UserID != inv.UserID {
		return nil, denied
	}
	switch method {
	case "webPush.seal":
		var sub subscription
		if !inv.Session || p.Purpose != subscriptionPurpose || !uuidPattern.MatchString(p.ID) || json.Unmarshal([]byte(p.Value), &sub) != nil || !pushPublicKey.MatchString(sub.Keys.P256DH) || !pushAuthKey.MatchString(sub.Keys.Auth) {
			return nil, denied
		}
		if _, err := endpointURL(sub.Endpoint); err != nil {
			return nil, denied
		}
		sealed, err := s.sealSubscription(p.ID, p.UserID, sub)
		if err != nil {
			return nil, err
		}
		return json.Marshal(sealed)
	case "webPush.increment":
		if !inv.Test || p.Amount != 1 || p.TTL == nil || time.Duration(*p.TTL) != testCooldown/time.Millisecond {
			return nil, denied
		}
		value, err := b.Counter.Increment(ctx, p.UserID, 1, testCooldown)
		if err != nil {
			return nil, err
		}
		return json.Marshal(value.Count)
	case "webPush.reset":
		if !inv.Test {
			return nil, denied
		}
		return json.RawMessage("null"), b.Counter.Reset(ctx, p.UserID)
	}
	if p.ID == "" || p.ID != inv.DeviceID {
		return nil, denied
	}
	switch method {
	case "webPush.test":
		if !inv.Test || !inv.Session {
			return nil, denied
		}
		inv.authorized = b.Notices.RequireEnabledChannel(ctx, p.Channel, Type) == nil
		return json.Marshal(inv.authorized)
	case "webPush.key":
		if p.Purpose != subscriptionPurpose || inv.Session && !inv.authorized {
			return nil, denied
		}
		sub, err := s.openSubscription(subscriptionRow{device: device{ID: p.ID}, userID: p.UserID, sealed: p.Sealed})
		if err != nil {
			return nil, err
		}
		inv.opened, inv.sealed = &sub, p.Sealed
		return json.Marshal(struct {
			ServerKey string `json:"serverKey,omitempty"`
		}{sub.ServerKey})
	case "webPush.send":
		if inv.opened == nil || inv.sealed != p.Sealed || len(p.Payload) == 0 || len(p.Payload) > 3993 || ctx.Err() != nil {
			return nil, denied
		}
		sub := *inv.opened
		inv.opened = nil
		unavailable := json.RawMessage(`{"unavailable":true}`)
		settings, err := s.settings(ctx)
		if err != nil {
			return nil, err
		}
		key, err := vapidKey(settings.PrivateKey)
		if err != nil || sub.ServerKey != "" && sub.ServerKey != key.public {
			return unavailable, nil
		}
		if settings.Contact == "" {
			settings.Contact = defaultContact
		}
		endpoint, err := endpointURL(sub.Endpoint)
		if err != nil || !validContact(settings.Contact) {
			return unavailable, nil
		}
		ttl := 300
		if p.TTL != nil {
			ttl = *p.TTL
		}
		if p.Urgency == "" {
			p.Urgency = "normal"
		}
		switch p.Urgency {
		case "very-low", "low", "normal", "high":
		default:
			return nil, denied
		}
		if ttl < 0 || ttl > 2419200 {
			return nil, denied
		}
		status, err := s.requestPush(ctx, endpoint, sub, key, settings.Contact, settings.ProxyURL, p.Payload, ttl, p.Urgency)
		if err != nil {
			var failure *pushRequestError
			if !errors.As(err, &failure) {
				return unavailable, nil
			}
			return json.Marshal(map[string]bool{"sent": failure.submitted})
		}
		return json.Marshal(map[string]int{"status": status})
	}
	return nil, denied
}
