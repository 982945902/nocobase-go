package parity

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresVerificationMutationParity(t *testing.T) {
	upstream, nativeDist := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || nativeDist == "" {
		t.Skip("requires the original and native verification distributions")
	}
	requirePairedPlugin(t, upstream, nativeDist, "@nocobase/app-plugin-verification")
	t.Run("default settings", func(t *testing.T) {
		original, native, password := postgresMutationPair(t)
		compareVerificationMutations(t, original, native, func(t *testing.T, app testApp, _ int) map[string]record {
			m := verificationMutations{t: t, snapshots: make(map[string]record)}
			m.signIn(app, "parityroot", password)
			m.call(app, "unconfigured send", "POST", "codes/send", record{"scene": "bindPhone", "phone": verificationPhone}, "", "", 400)
			m.call(app, "unconfigured bind", "PUT", "me/phone", verificationPhoneInput(verificationPhone, verificationCode), "", "", 400)
			m.call(app, "unconfigured step-up", "POST", "stepUpTokens", verificationStepUpInput(verificationCode), "", "", 400)
			m.phone(app, "unconfigured phone state", nil)
			return m.snapshots
		})
	})
	t.Run("configured policy", func(t *testing.T) {
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			t.Fatal("could not generate fixture key")
		}
		original, native, password, databases := postgresMutationPairWithConfig(t, record{
			"verification": record{
				"defaults": record{"ttlSeconds": 82, "resendSeconds": 65, "hourlyLimit": 2, "maxAttempts": 2},
				"stepUpTtlSeconds": 73,
				"ipHourlyLimit": 2,
				"userHourlyLimit": 8,
				// No notification channel is configured. Reservation runs without contacting any provider.
				"bindPhone": record{"channel": "offline-unconfigured", "template": "bind"},
				"stepUp": record{"channel": "offline-unconfigured", "template": "step-up"},
			},
		}, "7:"+hex.EncodeToString(key[:]))
		derived, err := hkdf.Key(sha256.New, key[:], []byte("nocobase/secrets/v1"), "nocobase/verification/code", 32)
		if err != nil {
			t.Fatal("could not derive fixture key")
		}
		compareVerificationMutations(t, original, native, func(t *testing.T, app testApp, index int) map[string]record {
			db, err := sql.Open("pgx", databases[index].String())
			if err != nil {
				t.Fatal("could not open disposable verification database")
			}
			t.Cleanup(func() { db.Close() })
			m := verificationMutations{t: t, db: db, key: base64.RawURLEncoding.EncodeToString(derived), snapshots: make(map[string]record)}
			m.exercise(app, password)
			return m.snapshots
		})
	})
}

func compareVerificationMutations(t *testing.T, original, native testApp, run func(*testing.T, testApp, int) map[string]record) {
	t.Helper()
	var want, got map[string]record
	originalPassed := t.Run("original", func(t *testing.T) { want = run(t, original, 0) })
	nativePassed := t.Run("native", func(t *testing.T) { got = run(t, native, 1) })
	if !originalPassed || !nativePassed {
		return
	}
	if len(want) != len(got) {
		t.Fatal("different numbers of verification observations")
	}
	var steps []string
	for step := range want {
		steps = append(steps, step)
	}
	slices.Sort(steps)
	for _, step := range steps {
		if reflect.DeepEqual(want[step], got[step]) {
			continue
		}
		left, right := want[step], got[step]
		if originalError, ok := left["error"].(record); ok {
			left, right = originalError, mutationObject(t, right, "error")
		}
		var fields []string
		for field, value := range left {
			if actual, exists := right[field]; !exists || !reflect.DeepEqual(value, actual) {
				fields = append(fields, field)
			}
		}
		for field := range right {
			if _, exists := left[field]; !exists {
				fields = append(fields, field)
			}
		}
		slices.Sort(fields)
		t.Errorf("%s: verification response or persisted state differs in fields %v", step, fields)
	}
}

const (
	verificationPhone   = "+12025550117"
	verificationNext    = "+12025550118"
	verificationCode    = "123456"
	verificationWrong   = "654321"
	verificationPurpose = "verification.changePhone"
)

func verificationPhoneInput(phone, code string) record { return record{"phone": phone, "code": code} }
func verificationStepUpInput(code string) record {
	return record{"purpose": verificationPurpose, "code": code}
}

type verificationMutations struct {
	t         *testing.T
	db        *sql.DB
	key       string
	snapshots map[string]record
}

type verificationTransport func(*http.Request) (*http.Response, error)

func (f verificationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (m verificationMutations) call(app testApp, step, method, path string, input record, apiKey, token string, status int) record {
	m.t.Helper()
	var headers http.Header
	client := *app.client
	client.Transport = verificationTransport(func(r *http.Request) (*http.Response, error) {
		if token != "" {
			r = r.Clone(r.Context())
			r.Header.Set("X-Verification-Token", token)
		}
		res, err := http.DefaultTransport.RoundTrip(r)
		if err == nil {
			headers = res.Header
		}
		return res, err
	})
	app.client = &client
	body := mutationRequest(m.t, app, step, method, "verification/"+path, input, "", apiKey, status)
	if headers.Get("Cache-Control") != "no-store" {
		m.t.Fatalf("%s: expected no-store", step)
	}
	if status >= 400 {
		problem := mutationObject(m.t, body, "error")
		if problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
			m.t.Fatalf("%s: invalid verification error envelope", step)
		}
		if status == 429 {
			metadata := mutationObject(m.t, problem, "metadata")
			seconds, err := strconv.Atoi(headers.Get("Retry-After"))
			retryAt, dateErr := time.Parse(time.RFC3339Nano, mutationString(m.t, metadata, "retryAt"))
			remaining := time.Until(retryAt)
			if err != nil || dateErr != nil || metadata["retryAfterSeconds"] != float64(seconds) || seconds < 1 || remaining > time.Duration(seconds)*time.Second+time.Second || remaining < time.Duration(seconds)*time.Second-5*time.Second {
				m.t.Fatalf("%s: Retry-After disagrees with the retry policy", step)
			}
			metadata["retryAt"], metadata["retryAfterSeconds"] = "validated timestamp", "validated retry interval"
		} else if headers.Get("Retry-After") != "" {
			m.t.Fatalf("%s: unexpected Retry-After", step)
		}
	}
	m.snapshots[step] = body
	return body
}

func (m verificationMutations) signIn(app testApp, username, password string) string {
	m.t.Helper()
	result := mutationRequest(m.t, app, "sign in for verification", "POST", "auth/sign-in/username", record{"username": username, "password": password}, "", "", 200)
	return mutationString(m.t, mutationObject(m.t, result, "user"), "id")
}

func (m verificationMutations) phone(app testApp, step string, expected any) {
	m.t.Helper()
	m.assertPhone(m.call(app, step, "GET", "me/phone", nil, "", "", 200), expected)
}

func (m verificationMutations) assertPhone(body record, expected any) {
	m.t.Helper()
	if !reflect.DeepEqual(body, record{"data": record{"phone": expected}}) {
		m.t.Fatal("unexpected verified phone view")
	}
}

func (m verificationMutations) exercise(admin testApp, password string) {
	t := m.t
	anon, person, other := newTestApp(t, admin.url), newTestApp(t, admin.url), newTestApp(t, admin.url)
	m.signIn(admin, "parityroot", password)
	addPerson := func(client testApp, username string) string {
		t.Helper()
		created := mutationObject(t, mutationRequest(t, admin, "create local verification user", "POST", "users", record{
			"username": username, "name": username, "email": username + "@example.test", "password": password,
		}, fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()), "", 201), "data")
		id := m.signIn(client, username, password)
		if created["id"] != id {
			t.Fatal("verification login returned a different identity")
		}
		return id
	}
	personID := addPerson(person, "parityverifyowner")
	addPerson(other, "parityverifyother")
	key := mutationObject(t, mutationRequest(t, admin, "create session-ineligible key", "POST", "apiKeys", record{
		"name": "Verification parity read key", "expiresInDays": 10, "permissions": record{"grants": []any{record{
			"resource": record{"type": "resource", "id": "users"},
			"actions":  []any{record{"action": "view", "policy": record{"type": "composite", "scopes": record{"user": record{"type": "records", "ids": []any{personID}}}}}},
		}}},
	}, "", "", 201), "data")
	secret := mutationString(t, key, "secret")
	binding := verificationPhoneInput(verificationPhone, verificationCode)
	send := record{"scene": "bindPhone", "phone": verificationPhone}
	m.call(anon, "anonymous phone read", "GET", "me/phone", nil, "", "", 401)
	m.call(anon, "anonymous phone write", "PUT", "me/phone", binding, "", "", 401)
	m.call(anon, "anonymous step-up write", "POST", "stepUpTokens", verificationStepUpInput(verificationCode), "", "", 401)
	m.call(anon, "key phone read", "GET", "me/phone", nil, secret, "", 403)
	m.call(anon, "key phone write", "PUT", "me/phone", binding, secret, "", 403)
	m.call(anon, "key step-up write", "POST", "stepUpTokens", verificationStepUpInput(verificationCode), secret, "", 403)
	m.call(anon, "key send", "POST", "codes/send", send, secret, "", 403)
	m.call(anon, "anonymous signed-in scene", "POST", "codes/send", send, "", "", 401)
	m.call(anon, "anonymous unknown scene", "POST", "codes/send", record{"scene": "unknown"}, "", "", 400)
	m.call(anon, "anonymous sender limit", "POST", "codes/send", send, "", "", 429)
	m.call(person, "invalid send input", "POST", "codes/send", record{"scene": "bad scene", "phone": "", "purpose": nil, "unexpected": 1}, "", "", 400)
	m.call(person, "bounded Unicode send target", "POST", "codes/send", record{"scene": "bindPhone", "phone": strings.Repeat("🙂", 256)}, "", "", 400)
	m.call(person, "oversized send target", "POST", "codes/send", record{"scene": "bindPhone", "phone": strings.Repeat("🙂", 257), "unexpected": 1, "extra": 2}, "", "", 400)
	m.call(person, "invalid phone input", "PUT", "me/phone", record{"phone": "invalid", "code": "invalid", "unexpected": 1}, "", "", 400)
	m.call(person, "invalid step-up input", "POST", "stepUpTokens", record{"code": 123456}, "", "", 400)
	m.call(person, "step-up without verified phone", "POST", "stepUpTokens", verificationStepUpInput(verificationCode), "", "", 403)
	m.call(person, "send step-up without verified phone", "POST", "codes/send", record{"scene": "stepUp", "purpose": verificationPurpose}, "", "", 400)
	m.call(person, "unregistered purpose", "POST", "stepUpTokens", record{"purpose": "unknown", "code": verificationCode}, "", "", 400)
	m.call(person, "unexpected send purpose", "POST", "codes/send", record{"scene": "bindPhone", "phone": verificationPhone, "purpose": verificationPurpose}, "", "", 400)
	m.call(person, "invalid destination", "POST", "codes/send", record{"scene": "bindPhone", "phone": "invalid"}, "", "", 400)
	m.phone(person, "initial phone state", nil)
	m.counts(0, 0, 0, 0)

	m.call(person, "offline reservation", "POST", "codes/send", send, "", "", 503)
	firstID := verificationScope("bindPhone", verificationPhone, personID, nil, nil)
	numberID := verificationScope("sms", verificationPhone)
	first := m.challenge(firstID, 0, 1, false)
	m.numberPolicy(numberID, 1)
	m.call(person, "target resend cooldown", "POST", "codes/send", send, "", "", 429)
	m.call(person, "inactive reservation cannot bind", "PUT", "me/phone", binding, "", "", 400)
	if first != m.challenge(firstID, 0, 1, false) {
		t.Fatal("denied requests replaced the reserved challenge")
	}
	m.numberPolicy(numberID, 1)
	m.phone(person, "inactive reservation phone state", nil)
	// Age only the persisted cooldown to exercise another send inside the same number window.
	m.exec(`UPDATE verification_number_limits SET sent_at = sent_at - INTERVAL '66 seconds' WHERE id = $1`, numberID)
	m.call(person, "offline replacement", "POST", "codes/send", send, "", "", 503)
	if first == m.challenge(firstID, 0, 2, false) {
		t.Fatal("new reservation retained the old challenge identity")
	}
	m.call(other, "number limit shared by users", "POST", "codes/send", send, "", "", 429)
	m.numberPolicy(numberID, 2)
	m.counts(1, 1, 0, 0)

	// Activate the disposable challenge with known fixture proof. Neither application sends a message.
	m.activate(firstID, verificationCode)
	m.call(other, "code rejected for another user", "PUT", "me/phone", binding, "", "", 400)
	m.challenge(firstID, 0, 3, true)
	for attempt := 1; attempt <= 2; attempt++ {
		m.call(person, fmt.Sprintf("failed code attempt %d", attempt), "PUT", "me/phone", verificationPhoneInput(verificationPhone, verificationWrong), "", "", 400)
		m.challenge(firstID, attempt, 3+attempt, attempt < 2)
	}
	m.call(person, "correct code refused after attempt limit", "PUT", "me/phone", binding, "", "", 400)
	m.challenge(firstID, 2, 5, false)
	m.phone(person, "exhausted challenge phone state", nil)
	m.activate(firstID, verificationCode)
	m.exec(`UPDATE verification_codes SET sent_at = sent_at - INTERVAL '83 seconds', expires_at = expires_at - INTERVAL '83 seconds' WHERE id = $1`, firstID)
	m.call(person, "expired challenge cannot bind", "PUT", "me/phone", binding, "", "", 400)
	m.challenge(firstID, 0, 6, true)
	m.phone(person, "expired challenge phone state", nil)
	m.exec(`UPDATE verification_codes SET sent_at = sent_at + INTERVAL '83 seconds', expires_at = expires_at + INTERVAL '83 seconds' WHERE id = $1`, firstID)
	m.assertPhone(m.call(person, "bind verified phone", "PUT", "me/phone", binding, "", "", 200), "••••0117")
	m.challenge(firstID, 1, 7, false)
	m.phone(person, "bound phone read", "••••0117")
	m.phone(other, "other account phone read", nil)
	oldBinding := m.binding(personID, verificationPhone, 1)
	m.call(person, "explicit step-up target refused", "POST", "codes/send", record{"scene": "stepUp", "purpose": verificationPurpose, "phone": verificationNext}, "", "", 400)
	m.call(person, "signed-in sender limit", "POST", "codes/send", send, "", "", 429)
	m.counts(1, 1, 1, 0)

	stepUpID := verificationScope("stepUp", verificationPhone, personID, oldBinding, verificationPurpose)
	replacementID := verificationScope("bindPhone", verificationNext, personID, oldBinding, nil)
	m.seed(stepUpID, verificationCode)
	m.seed(replacementID, verificationCode)
	m.call(person, "phone change without step-up", "PUT", "me/phone", verificationPhoneInput(verificationNext, verificationCode), "", "", 403)
	m.challenge(replacementID, 0, 1, true)
	m.phone(person, "proof refusal retains old binding", "••••0117")
	m.call(person, "wrong step-up code", "POST", "stepUpTokens", verificationStepUpInput(verificationWrong), "", "", 400)
	m.challenge(stepUpID, 1, 2, true)
	m.counts(3, 1, 1, 0)
	before := time.Now()
	issued := m.call(person, "issue step-up", "POST", "stepUpTokens", verificationStepUpInput(verificationCode), "", "", 200)
	credential := mutationObject(t, issued, "data")
	token := mutationString(t, credential, "token")
	parsedToken, decodeErr := base64.RawURLEncoding.DecodeString(token)
	expires, dateErr := time.Parse(time.RFC3339Nano, mutationString(t, credential, "expiresAt"))
	if decodeErr != nil || len(parsedToken) != 32 || dateErr != nil || len(credential) != 2 || expires.Before(before.Truncate(time.Millisecond).Add(73*time.Second)) || expires.After(time.Now().Add(73*time.Second)) {
		t.Fatal("step-up credential has an invalid shape or configured lifetime")
	}
	credential["token"], credential["expiresAt"] = "validated opaque token", "validated configured expiry"
	m.challenge(stepUpID, 2, 3, false)
	m.token(personID, oldBinding, token, expires, 1, true)
	m.call(person, "step-up code replay", "POST", "stepUpTokens", verificationStepUpInput(verificationCode), "", "", 400)
	m.call(other, "step-up token cannot transfer phone", "PUT", "me/phone", verificationPhoneInput(verificationNext, verificationCode), "", token, 400)
	m.call(person, "step-up with wrong new-phone code", "PUT", "me/phone", verificationPhoneInput(verificationNext, verificationWrong), "", token, 400)
	m.challenge(replacementID, 1, 2, true)
	m.token(personID, oldBinding, token, expires, 1, true)
	m.phone(person, "failed replacement retains old binding", "••••0117")
	m.assertPhone(m.call(person, "replace verified phone", "PUT", "me/phone", verificationPhoneInput(verificationNext, verificationCode), "", token, 200), "••••0118")
	m.challenge(replacementID, 2, 3, false)
	m.token(personID, oldBinding, token, expires, 2, false)
	if m.binding(personID, verificationNext, 2) == oldBinding {
		t.Fatal("replacement reused the previous binding identity")
	}
	m.call(person, "consumed step-up replay", "PUT", "me/phone", binding, "", token, 403)
	m.phone(person, "replacement read after replay", "••••0118")
	m.phone(other, "other account read after replay", nil)
	m.counts(3, 1, 1, 1)
}

func verificationScope(values ...any) string {
	data, _ := json.Marshal(values) // Fixture scopes contain only ASCII strings and nulls.
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (m verificationMutations) exec(query string, args ...any) {
	m.t.Helper()
	res, err := m.db.ExecContext(m.t.Context(), query, args...)
	if err != nil {
		m.t.Fatal("could not prepare verification fixture row")
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		m.t.Fatal("verification fixture did not affect exactly one row")
	}
}

func (m verificationMutations) codeHash(id, challengeID, code string) string {
	data, _ := json.Marshal([]string{id, challengeID, code})
	mac := hmac.New(sha256.New, []byte(m.key))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

func (m verificationMutations) activate(id, code string) {
	m.t.Helper()
	var challengeID string
	if err := m.db.QueryRowContext(m.t.Context(), `SELECT challenge_id FROM verification_codes WHERE id = $1`, id).Scan(&challengeID); err != nil {
		m.t.Fatal("could not locate challenge fixture")
	}
	m.exec(`UPDATE verification_codes SET code_hash = $1, attempts = 0, version = version + 1 WHERE id = $2`, m.codeHash(id, challengeID, code), id)
}

func (m verificationMutations) seed(id, code string) {
	m.t.Helper()
	challengeID := uuid.NewString()
	m.exec(`INSERT INTO verification_codes (id, challenge_id, sent_at, code_hash, key_version, attempts, expires_at)
		VALUES ($1,$2,CURRENT_TIMESTAMP,$3,7,0,CURRENT_TIMESTAMP + INTERVAL '82 seconds')`, id, challengeID, m.codeHash(id, challengeID, code))
}

func (m verificationMutations) challenge(id string, attempts, version int, active bool) string {
	m.t.Helper()
	var challengeID string
	var actualAttempts, actualVersion, keyVersion int
	var actualActive bool
	var sent, expires time.Time
	err := m.db.QueryRowContext(m.t.Context(), `SELECT challenge_id, attempts, version, key_version, code_hash IS NOT NULL, sent_at, expires_at
		FROM verification_codes WHERE id = $1`, id).Scan(&challengeID, &actualAttempts, &actualVersion, &keyVersion, &actualActive, &sent, &expires)
	if _, parseErr := uuid.Parse(challengeID); err != nil || parseErr != nil || actualAttempts != attempts || actualVersion != version || keyVersion != 7 || actualActive != active || expires.Sub(sent) != 82*time.Second {
		m.t.Fatal("persisted challenge differs from its configured policy or expected version")
	}
	return challengeID
}

func (m verificationMutations) numberPolicy(id string, count int) {
	m.t.Helper()
	var actualCount, version int
	var started, sent time.Time
	err := m.db.QueryRowContext(m.t.Context(), `SELECT window_count, version, window_started_at, sent_at FROM verification_number_limits WHERE id = $1`, id).
		Scan(&actualCount, &version, &started, &sent)
	if err != nil || actualCount != count || version != count || !started.Before(time.Now()) || sent.Before(started) || sent.Sub(started) >= time.Hour {
		m.t.Fatal("persisted number window disagrees with expected reservation")
	}
}

func (m verificationMutations) binding(userID, phone string, version int) string {
	m.t.Helper()
	var id, storedPhone string
	var storedVersion int
	err := m.db.QueryRowContext(m.t.Context(), `SELECT binding_id, phone, version FROM user_phones WHERE user_id = $1`, userID).Scan(&id, &storedPhone, &storedVersion)
	if _, parseErr := uuid.Parse(id); err != nil || parseErr != nil || storedPhone != phone || storedVersion != version {
		m.t.Fatal("persisted phone binding differs from the successful write")
	}
	return id
}

func (m verificationMutations) token(userID, bindingID, token string, expires time.Time, version int, active bool) {
	m.t.Helper()
	id := verificationScope(userID, verificationPurpose)
	var storedBinding string
	var storedVersion int
	var storedExpiry time.Time
	var storedHash sql.NullString
	err := m.db.QueryRowContext(m.t.Context(), `SELECT binding_id, token_hash, version, expires_at FROM verification_step_up_tokens WHERE id = $1 AND user_id = $2`, id, userID).
		Scan(&storedBinding, &storedHash, &storedVersion, &storedExpiry)
	digest := sha256.Sum256([]byte(token))
	if err != nil || storedBinding != bindingID || storedVersion != version || !storedExpiry.Equal(expires) || storedHash.Valid != active || active && storedHash.String != hex.EncodeToString(digest[:]) {
		m.t.Fatal("persisted step-up proof differs from the expected binding or consumption state")
	}
}

func (m verificationMutations) counts(codes, numbers, phones, tokens int) {
	m.t.Helper()
	var actual [4]int
	err := m.db.QueryRowContext(m.t.Context(), `SELECT (SELECT count(*) FROM verification_codes),
		(SELECT count(*) FROM verification_number_limits), (SELECT count(*) FROM user_phones), (SELECT count(*) FROM verification_step_up_tokens)`).
		Scan(&actual[0], &actual[1], &actual[2], &actual[3])
	if err != nil || actual != [4]int{codes, numbers, phones, tokens} {
		m.t.Fatal("verification writes persisted an unexpected set of records")
	}
}
