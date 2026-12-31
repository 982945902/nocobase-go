package webpush

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const maxPayload = 3993

var vapidPrivatePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}=?$`)
var mailContactPattern = regexp.MustCompile(`^mailto:[^\s@]+@[^\s@]+$`)

type vapid struct {
	private *ecdsa.PrivateKey
	public  string
}

func vapidKey(value string) (vapid, error) {
	var raw []byte
	var err error
	if len(value) == 64 {
		raw, err = hex.DecodeString(value)
	} else if vapidPrivatePattern.MatchString(value) {
		raw, err = base64URL.DecodeString(strings.TrimSuffix(value, "="))
	}
	if err != nil || len(raw) != 32 {
		return vapid{}, errors.New("Web Push requires a valid 32-byte P-256 private key")
	}
	private, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return vapid{}, errors.New("Web Push requires a valid 32-byte P-256 private key")
	}
	public, err := private.PublicKey.Bytes()
	if err != nil {
		return vapid{}, err
	}
	return vapid{private: private, public: base64URL.EncodeToString(public)}, nil
}

func validContact(value string) bool {
	if mailContactPattern.MatchString(value) {
		return true
	}
	parsed, err := url.Parse(value)
	return err == nil && strings.HasPrefix(value, "https://") && parsed.Hostname() != ""
}

func (key vapid) authorization(audience, contact string, now time.Time) (string, error) {
	const header = `{"typ":"JWT","alg":"ES256"}`
	claims, err := jsonBytes(struct {
		Audience string `json:"aud"`
		Expiry   int64  `json:"exp"`
		Subject  string `json:"sub"`
	}{audience, now.Add(12 * time.Hour).Unix(), contact})
	if err != nil {
		return "", err
	}
	unsigned := base64URL.EncodeToString([]byte(header)) + "." + base64URL.EncodeToString(claims)
	hash := sha256.Sum256([]byte(unsigned))
	r, s, err := ecdsa.Sign(rand.Reader, key.private, hash[:])
	if err != nil {
		return "", err
	}
	var signature [64]byte
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return "vapid t=" + unsigned + "." + base64URL.EncodeToString(signature[:]) + ", k=" + key.public, nil
}

// encryptPayload builds the single-record aes128gcm body defined by RFC 8188 and RFC 8291.
func encryptPayload(sub subscription, payload []byte) ([]byte, error) {
	receiverBytes, publicErr := base64URL.DecodeString(sub.Keys.P256DH)
	authSecret, authErr := base64URL.DecodeString(sub.Keys.Auth)
	if publicErr != nil || authErr != nil || len(authSecret) != 16 || len(payload) > maxPayload {
		return nil, errors.New("invalid Web Push encryption input")
	}
	curve := ecdh.P256()
	receiver, err := curve.NewPublicKey(receiverBytes)
	if err != nil {
		return nil, err
	}
	sender, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	senderBytes := sender.PublicKey().Bytes()
	shared, err := sender.ECDH(receiver)
	if err != nil {
		return nil, err
	}
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return nil, err
	}
	info := append(append([]byte("WebPush: info\x00"), receiverBytes...), senderBytes...)
	ikm, err := hkdf.Key(sha256.New, shared, authSecret, string(info), 32)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Key(sha256.New, ikm, salt[:], "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt[:], "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	body := make([]byte, 0, 21+len(senderBytes)+len(payload)+1+aead.Overhead())
	body = append(body, salt[:]...)
	body = binary.BigEndian.AppendUint32(body, 4096)
	body = append(body, byte(len(senderBytes)))
	body = append(body, senderBytes...)
	plaintext := make([]byte, len(payload)+1)
	copy(plaintext, payload)
	plaintext[len(payload)] = 2
	return aead.Seal(body, nonce, plaintext, nil), nil
}

func pushProxy(value string) (*url.URL, error) {
	if value == "" {
		return nil, nil
	}
	proxy, err := url.Parse(value)
	if err != nil || proxy.Hostname() == "" || (proxy.Path != "" && proxy.Path != "/") || strings.ContainsAny(value, "?#") {
		return nil, errors.New("invalid Web Push proxy URL")
	}
	switch proxy.Scheme {
	case "http", "https", "socks5":
		return proxy, nil
	default:
		return nil, errors.New("invalid Web Push proxy URL")
	}
}

func newPushClient(proxy *url.URL) *http.Client {
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConns:        64, MaxIdleConnsPerHost: 16, MaxConnsPerHost: 64,
		IdleConnTimeout:   90 * time.Second,
		ForceAttemptHTTP2: true,
	}
	if proxy != nil {
		transport.Proxy = http.ProxyURL(proxy)
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type pushRequestError struct{ submitted bool }

func (e *pushRequestError) Error() string { return "Web Push request failed" }

func (s *Service) requestPush(ctx context.Context, endpoint *url.URL, sub subscription, key vapid, contact, proxy string, payload []byte, ttl int, urgency string) (int, error) {
	body, err := encryptPayload(sub, payload)
	if err != nil {
		return 0, err
	}
	authorization, err := key.authorization(endpoint.Scheme+"://"+endpoint.Host, contact, time.Now())
	if err != nil {
		return 0, err
	}
	client, err := s.pushClient(proxy)
	if err != nil {
		return 0, err
	}
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { wrote.Store(true) }})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Authorization", authorization)
	request.Header.Set("Content-Encoding", "aes128gcm")
	request.Header.Set("Content-Type", "application/octet-stream")
	request.Header.Set("TTL", strconv.Itoa(ttl))
	request.Header.Set("Urgency", urgency)
	response, err := client.Do(request)
	if err != nil {
		return 0, &pushRequestError{submitted: wrote.Load()}
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 16_384))
	return response.StatusCode, nil
}

func (s *Service) pushClient(proxy string) (*http.Client, error) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	if s.client == nil || s.proxy != proxy {
		parsed, err := pushProxy(proxy)
		if err != nil {
			return nil, err
		}
		if s.client != nil {
			s.client.CloseIdleConnections()
		}
		s.client = newPushClient(parsed)
		s.proxy = proxy
	}
	return s.client, nil
}
