package session

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
)

type cookieClaims struct {
	ID        string   `json:"sid"`
	IssuedAt  int64    `json:"iat"`
	ExpiresAt *float64 `json:"exp"`
	NotBefore *float64 `json:"nbf,omitempty"`
}

func newToken(keys [][sha256.Size]byte, id string, now time.Time, expiresAt int64) (string, error) {
	enc, err := jose.NewEncrypter(jose.A256GCM, jose.Recipient{Algorithm: jose.DIRECT, Key: keys[0][:]}, nil)
	if err != nil {
		return "", err
	}
	exp := float64(expiresAt / 1000)
	payload, err := json.Marshal(cookieClaims{ID: id, IssuedAt: now.Unix(), ExpiresAt: &exp})
	if err != nil {
		return "", err
	}
	token, err := enc.Encrypt(payload)
	if err != nil {
		return "", err
	}
	return token.CompactSerialize()
}

func readToken(keys [][sha256.Size]byte, token string, now time.Time) string {
	object, err := jose.ParseEncryptedCompact(token, []jose.KeyAlgorithm{jose.DIRECT}, []jose.ContentEncryption{jose.A256GCM})
	if err != nil {
		return ""
	}
	for _, key := range keys {
		payload, err := object.Decrypt(key[:])
		if err != nil {
			continue
		}
		var claims cookieClaims
		seconds := float64(now.Unix())
		if json.Unmarshal(payload, &claims) != nil ||
			(claims.ExpiresAt != nil && *claims.ExpiresAt <= seconds) ||
			(claims.NotBefore != nil && *claims.NotBefore > seconds) {
			return ""
		}
		// Session IDs are generated UUIDs. A valid cookie must never select a path or another store key.
		if !validID(claims.ID) {
			return ""
		}
		return claims.ID
	}
	return ""
}

func validID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func cookieScope(base string) string {
	const digits = "0123456789ABCDEF"
	var escaped strings.Builder
	for i := range len(base) {
		b := base[i]
		switch {
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9', strings.ContainsRune("-_.~", rune(b)):
			escaped.WriteByte(b)
		default:
			escaped.WriteByte('%')
			escaped.WriteByte(digits[b>>4])
			escaped.WriteByte(digits[b&15])
		}
	}
	return escaped.String()
}

func requestCookie(r *http.Request, name string) string {
	cookie, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	if value, err := url.PathUnescape(cookie.Value); err == nil {
		return value
	}
	return cookie.Value
}
