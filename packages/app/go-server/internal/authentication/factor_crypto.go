package authentication

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/chacha20poly1305"
	"nocobase.local/server/internal/config"
)

const factorAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

var factorBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

type factorSecrets struct {
	legacy string
	keys   map[int]string
	active int
}

// resolveSecret validates the ring before these signing keys are used for encryption.
func factorSecretConfig(legacy string, explicit []config.AuthSecret, master []config.SecretKey, active string) factorSecrets {
	ring := factorSecrets{legacy: legacy}
	if len(explicit) != 0 {
		ring.active = explicit[0].Version
		ring.keys = make(map[int]string, len(explicit))
		for _, key := range explicit {
			ring.keys[key.Version] = key.Value
		}
	} else if len(master) != 0 {
		ring.active = master[0].Version
		ring.keys = make(map[int]string, len(master))
		ring.keys[ring.active] = active
		for _, key := range master[1:] {
			value, err := hkdf.Key(sha256.New, decodeMasterKey(key.Key), []byte(secretsSalt), authSecretPurpose, 32)
			if err != nil {
				panic(err) // The hash and fixed output length satisfy the HKDF limits.
			}
			ring.keys[key.Version] = base64.RawURLEncoding.EncodeToString(value)
		}
	}
	return ring
}

func (s *Service) factorKeyring() factorSecrets {
	ring := s.options.factorSecrets
	if ring.keys == nil && ring.legacy == "" {
		ring.legacy = s.options.Secret
	}
	return ring
}

func (r factorSecrets) encrypt(value []byte) string {
	secret := r.legacy
	var prefix string
	if r.keys != nil {
		secret = r.keys[r.active]
		prefix = "$ba$" + strconv.Itoa(r.active) + "$"
	}
	key := sha256.Sum256([]byte(secret))
	cipher, _ := chacha20poly1305.NewX(key[:])
	var nonce [chacha20poly1305.NonceSizeX]byte
	rand.Read(nonce[:])
	return prefix + hex.EncodeToString(cipher.Seal(nonce[:], nonce[:], value, nil))
}

func (r factorSecrets) decrypt(value string) ([]byte, error) {
	secret := r.legacy
	if envelope, ok := strings.CutPrefix(value, "$ba$"); ok {
		version, ciphertext, found := strings.Cut(envelope, "$")
		number, err := strconv.Atoi(version)
		if !found || err != nil || number < 0 {
			return nil, errors.New("invalid two-factor encryption envelope")
		}
		secret, value = r.keys[number], ciphertext
	}
	if secret == "" {
		return nil, errors.New("two-factor encryption key is unavailable")
	}
	ciphertext, err := hex.DecodeString(value)
	if err != nil || len(ciphertext) < chacha20poly1305.NonceSizeX+chacha20poly1305.Overhead {
		return nil, errors.New("invalid encrypted two-factor credential")
	}
	key := sha256.Sum256([]byte(secret))
	cipher, _ := chacha20poly1305.NewX(key[:])
	nonce := ciphertext[:chacha20poly1305.NonceSizeX]
	return cipher.Open(nil, nonce, ciphertext[len(nonce):], nil)
}

func (r factorSecrets) totpKey(encrypted string) (string, error) {
	secret, err := r.decrypt(encrypted)
	if err != nil {
		return "", err
	}
	if encoded, ok := strings.CutPrefix(string(secret), "base32:"); ok {
		encoded = strings.ToUpper(strings.TrimRight(encoded, "="))
		if _, err := factorBase32.DecodeString(encoded); err != nil || encoded == "" {
			return "", errors.New("invalid imported TOTP credential")
		}
		return encoded, nil
	}
	if len(secret) == 0 {
		return "", errors.New("empty TOTP credential")
	}
	return factorBase32.EncodeToString(secret), nil
}

func factorURI(issuer, email, key string) string {
	query := url.Values{"secret": {key}, "issuer": {issuer}, "digits": {"6"}, "period": {"30"}}
	return "otpauth://totp/" + escapeURIComponent(issuer) + ":" + escapeURIComponent(email) + "?" + query.Encode()
}

func validateFactorTOTP(key, code string, now time.Time) bool {
	valid, _ := totp.ValidateCustom(code, key, now.UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: 6})
	return valid
}

func (r factorSecrets) newBackupCodes() ([]string, string) {
	codes := make([]string, 0, 10)
	for len(codes) < cap(codes) {
		code := randomDeviceCode(factorAlphabet, 10)
		code = code[:5] + "-" + code[5:]
		duplicate := false
		for _, existing := range codes {
			duplicate = duplicate || code == existing
		}
		if !duplicate {
			codes = append(codes, code)
		}
	}
	return codes, r.encryptBackupCodes(codes)
}

func (r factorSecrets) encryptBackupCodes(codes []string) string {
	encoded, _ := json.Marshal(codes)
	return r.encrypt(encoded)
}
