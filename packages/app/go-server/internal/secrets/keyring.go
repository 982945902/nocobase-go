// Package secrets implements the application's versioned nbs1 secret envelope.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/jsjson"
)

var (
	base64URL         = base64.RawURLEncoding
	masterKeyPattern  = regexp.MustCompile(`^[A-Za-z0-9+/_-]+={0,2}$`)
	envelopePattern   = regexp.MustCompile(`^nbs1\.([0-9]+)\.([A-Za-z0-9_-]+)\.([A-Za-z0-9_-]+)\.([A-Za-z0-9_-]*)$`)
	ErrNotConfigured  = errors.New("no secrets key is configured")
	ErrMalformed      = errors.New("invalid sealed secret")
	ErrKeyUnknown     = errors.New("the secret was sealed with an unavailable key version")
	ErrAuthentication = errors.New("sealed secret failed authentication")
)

type Keyring struct {
	purpose  string
	current  int
	versions map[int]cipher.AEAD
}

// New derives the keys for one purpose, with the first version used for new envelopes.
func New(keys []config.SecretKey, purpose string) (Keyring, error) {
	if purpose == "" {
		return Keyring{}, errors.New("a secret purpose is required")
	}
	result := Keyring{purpose: purpose}
	if len(keys) == 0 {
		return result, nil
	}
	result.current = keys[0].Version
	result.versions = make(map[int]cipher.AEAD, len(keys))
	for _, entry := range keys {
		if _, exists := result.versions[entry.Version]; exists {
			return Keyring{}, errors.New("invalid secrets key configuration")
		}
		key, err := derive(entry, purpose)
		if err != nil {
			return Keyring{}, err
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return Keyring{}, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return Keyring{}, err
		}
		result.versions[entry.Version] = aead
	}
	return result, nil
}

// Fingerprint hashes the purpose-specific secret keys for archive compatibility checks.
func Fingerprint(keys []config.SecretKey, purpose string) (map[int]string, error) {
	result := make(map[int]string, len(keys))
	for _, entry := range keys {
		if _, exists := result[entry.Version]; exists {
			return nil, errors.New("invalid secrets key configuration")
		}
		key, err := derive(entry, purpose)
		if err != nil {
			return nil, err
		}
		encoded := base64.RawURLEncoding.AppendEncode(make([]byte, 0, 43), key)
		sum := sha256.Sum256(encoded)
		result[entry.Version] = hex.EncodeToString(sum[:])
	}
	return result, nil
}

// DeriveValue returns the base64url-encoded key used by services that accept a string secret.
func DeriveValue(entry config.SecretKey, purpose string) (string, error) {
	key, err := derive(entry, purpose)
	if err != nil {
		return "", err
	}
	return base64URL.EncodeToString(key), nil
}

func derive(entry config.SecretKey, purpose string) ([]byte, error) {
	material := masterKey(entry.Key)
	if entry.Version < 0 || uint64(entry.Version) > 9007199254740991 || len(material) < 32 || purpose == "" {
		return nil, errors.New("invalid secrets key configuration")
	}
	return hkdf.Key(sha256.New, material, []byte("nocobase/secrets/v1"), purpose, 32)
}

func masterKey(value string) []byte {
	value = strings.Trim(value, "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
	if len(value) >= 64 {
		if key, err := hex.DecodeString(value); err == nil {
			return key
		}
	}
	if masterKeyPattern.MatchString(value) {
		standard := strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(value, "="))
		// Node's Base64 decoder ignores a trailing sextet that cannot make a byte.
		if len(standard)%4 == 1 {
			standard = standard[:len(standard)-1]
		}
		if key, err := base64.RawStdEncoding.DecodeString(standard); err == nil && len(key) >= 32 {
			return key
		}
	}
	return []byte(value)
}

func (k Keyring) Ready() bool { return len(k.versions) != 0 }

func (k Keyring) additionalData(aad []string) []byte {
	data := jsjson.AppendString([]byte{'['}, k.purpose)
	for _, context := range aad {
		data = jsjson.AppendString(append(data, ','), context)
	}
	return append(data, ']')
}

func (k Keyring) Seal(plaintext string, aad ...string) (string, error) {
	aead := k.versions[k.current]
	if aead == nil {
		return "", ErrNotConfigured
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, nonce, []byte(plaintext), k.additionalData(aad))
	split := len(sealed) - aead.Overhead()
	return strings.Join([]string{"nbs1", strconv.Itoa(k.current), base64URL.EncodeToString(nonce), base64URL.EncodeToString(sealed[split:]), base64URL.EncodeToString(sealed[:split])}, "."), nil
}

func (k Keyring) Open(sealed string, aad ...string) (string, error) {
	if !k.Ready() {
		return "", ErrNotConfigured
	}
	parts := envelopePattern.FindStringSubmatch(sealed)
	if parts == nil {
		return "", ErrMalformed
	}
	version, err := strconv.Atoi(parts[1])
	if err != nil || uint64(version) > 9007199254740991 {
		return "", ErrMalformed
	}
	nonce, nonceErr := base64URL.DecodeString(parts[2])
	tag, tagErr := base64URL.DecodeString(parts[3])
	ciphertext, dataErr := base64URL.DecodeString(parts[4])
	if nonceErr != nil || tagErr != nil || dataErr != nil || len(nonce) != 12 || len(tag) != 16 {
		return "", ErrMalformed
	}
	aead := k.versions[version]
	if aead == nil {
		return "", ErrKeyUnknown
	}
	plaintext, err := aead.Open(nil, nonce, append(ciphertext, tag...), k.additionalData(aad))
	if err != nil {
		return "", ErrAuthentication
	}
	return string(plaintext), nil
}
