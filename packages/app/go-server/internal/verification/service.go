package verification

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const maxConflicts = 8

type SendInput struct{ Scene, Target, UserID, Purpose, ClientAddress string }
type VerifyInput struct{ Scene, Target, UserID, Code string }
type CodeTiming struct {
	ExpiresAt string `json:"expiresAt"`
	ResendAt  string `json:"resendAt"`
}
type StepUpCredential struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expiresAt"`
}
type PhoneView struct {
	Phone *string `json:"phone"`
}

type challenge struct {
	id, target, userID string
	scene              registeredScene
}

func failure(status apierror.Status, reason, message string) *apierror.Error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "verification", Message: message})
}
func invalidCode() error {
	return failure(apierror.FailedPrecondition, "VERIFICATION_CODE_INVALID", "The code is incorrect, expired, or already used.")
}
func invalidToken() error {
	return failure(apierror.PermissionDenied, "VERIFICATION_STEP_UP_REQUIRED", "A valid step-up credential is required.")
}
func busy() error {
	return failure(apierror.Unavailable, "VERIFICATION_BUSY", "Verification is temporarily busy. Try again.")
}
func limited(reason string, retry, now time.Time) error {
	return apierror.New(apierror.Options{Status: apierror.ResourceExhausted, Reason: reason, Domain: "verification", Message: "Wait before requesting another code.", Metadata: map[string]any{
		"retryAt": iso(retry), "retryAfterSeconds": max(1, int((retry.Sub(now)+time.Second-1)/time.Second)),
	}})
}

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func digest(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// The Node implementation hashes JSON.stringify arrays, with missing optional fields as null.
func scopeJSON(values ...string) []byte {
	const hexDigits = "0123456789abcdef"
	data := []byte{'['}
	for i, value := range values {
		if i > 0 {
			data = append(data, ',')
		}
		if value == "" {
			data = append(data, "null"...)
			continue
		}
		data = append(data, '"')
		for j := range len(value) {
			b := value[j]
			switch b {
			case '"', '\\':
				data = append(data, '\\', b)
			case '\b':
				data = append(data, '\\', 'b')
			case '\f':
				data = append(data, '\\', 'f')
			case '\n':
				data = append(data, '\\', 'n')
			case '\r':
				data = append(data, '\\', 'r')
			case '\t':
				data = append(data, '\\', 't')
			default:
				if b < 32 {
					data = append(data, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&15])
				} else {
					data = append(data, b)
				}
			}
		}
		data = append(data, '"')
	}
	return append(data, ']')
}

func scopeID(values ...string) string { return digest(scopeJSON(values...)) }
func hashCode(key, id, challengeID, code string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(scopeJSON(id, challengeID, code))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) record(ctx context.Context, event, scene, userID string) {
	if s.audit != nil {
		s.audit(ctx, AuditEvent{event, scene, userID})
	}
}

func (s *Service) scene(name string) (registeredScene, error) {
	s.registry.RLock()
	scene, ok := s.scenes[name]
	s.registry.RUnlock()
	if !ok {
		return scene, failure(apierror.InvalidArgument, "VERIFICATION_SCENE_UNAVAILABLE", "The verification scene is unavailable.")
	}
	return scene, nil
}

func (s *Service) purpose(name string) (int, error) {
	s.registry.RLock()
	ttl := s.purposes[name]
	_, stepUp := s.scenes["stepUp"]
	s.registry.RUnlock()
	if ttl == 0 || !stepUp {
		return 0, failure(apierror.InvalidArgument, "VERIFICATION_PURPOSE_UNAVAILABLE", "The step-up purpose is unavailable.")
	}
	return ttl, nil
}

func makeChallenge(input SendInput, scene registeredScene, binding phoneRow) (challenge, error) {
	userID := input.UserID
	if scene.Audience == AudiencePublic {
		userID = ""
	} else if userID == "" {
		return challenge{}, invalidCode()
	}
	target := input.Target
	if scene.Audience == AudienceVerifiedPhone {
		if binding.bindingID == "" {
			return challenge{}, failure(apierror.FailedPrecondition, "VERIFICATION_PHONE_REQUIRED", "A verified phone is required.")
		}
		if target != "" {
			return challenge{}, failure(apierror.InvalidArgument, "VERIFICATION_TARGET_UNEXPECTED", "This scene uses the account’s verified phone.")
		}
		target = binding.phone
	}
	target = scene.transport.NormalizeTarget(target)
	if target == "" {
		return challenge{}, failure(apierror.InvalidArgument, "VERIFICATION_TARGET_INVALID", "A valid verification target is required.")
	}
	return challenge{scopeID(input.Scene, target, userID, binding.bindingID, input.Purpose), target, userID, scene}, nil
}

func (s *Service) Send(ctx context.Context, input SendInput) (CodeTiming, error) {
	now := s.clock().UTC().Truncate(time.Millisecond)
	if err := s.reserveSender(ctx, input, now); err != nil {
		return CodeTiming{}, err
	}
	scene, err := s.scene(input.Scene)
	if err != nil {
		return CodeTiming{}, err
	}
	if scene.Audience != AudiencePublic && input.UserID == "" {
		return CodeTiming{}, failure(apierror.Unauthenticated, "AUTHENTICATION_REQUIRED", "Sign in to use this verification scene.")
	}
	if input.Scene == "stepUp" {
		if _, err := s.purpose(input.Purpose); err != nil {
			return CodeTiming{}, err
		}
	} else if input.Purpose != "" {
		return CodeTiming{}, failure(apierror.InvalidArgument, "VERIFICATION_PURPOSE_UNEXPECTED", "A purpose is only accepted for step-up codes.")
	}
	var binding phoneRow
	if scene.Audience == AudienceVerifiedPhone || input.Scene == "bindPhone" {
		binding, err = s.phone(ctx, input.UserID)
		if err != nil {
			return CodeTiming{}, err
		}
	}
	c, err := makeChallenge(input, scene, binding)
	if err != nil {
		return CodeTiming{}, err
	}
	key := s.keys[s.currentKey]
	if key == "" {
		return CodeTiming{}, errors.New("verification requires an application secrets key")
	}
	resendAt, err := s.reserveNumber(ctx, c, now)
	if err != nil {
		s.record(ctx, "code.rejected", input.Scene, c.userID)
		return CodeTiming{}, err
	}
	number, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return CodeTiming{}, err
	}
	code := fmt.Sprintf("%06d", number.Int64())
	challengeID, err := uuid.NewRandom()
	if err != nil {
		return CodeTiming{}, err
	}
	expiresAt := now.Add(time.Duration(scene.TTLSeconds) * time.Second)
	version, err := s.replaceCode(ctx, c.id, challengeID.String(), now, expiresAt)
	if err != nil {
		return CodeTiming{}, err
	}
	// Reserve an inactive challenge before delivery. Only the current challenge can become active.
	var active bool
	if eligible(ctx, c) {
		delivered, transportErr := scene.transport.Deliver(ctx, Delivery{scene.Channel, scene.Template, c.target, code})
		if delivered && transportErr == nil {
			active, err = changed(s.db.ExecContext(ctx, `UPDATE "verification_codes" SET "code_hash"=?, "version"="version"+1 WHERE "id"=? AND "version"=? AND "challenge_id"=?`, hashCode(key, c.id, challengeID.String(), code), c.id, version, challengeID.String()))
			if err != nil {
				return CodeTiming{}, err
			}
		}
	}
	event := "code.deliveryFailed"
	if active {
		event = "code.sent"
	}
	s.record(ctx, event, input.Scene, c.userID)
	if !active && scene.Audience != AudiencePublic {
		return CodeTiming{}, failure(apierror.Unavailable, "VERIFICATION_DELIVERY_FAILED", "The verification code could not be delivered.")
	}
	return CodeTiming{ExpiresAt: iso(expiresAt), ResendAt: resendAt}, nil
}

func eligible(ctx context.Context, c challenge) bool {
	if c.scene.ShouldDeliver == nil {
		return true
	}
	deliver, err := c.scene.ShouldDeliver(ctx, c.target)
	return deliver && err == nil
}

func (s *Service) reserveSender(ctx context.Context, input SendInput, now time.Time) error {
	end := now.Truncate(time.Hour).Add(time.Hour)
	kind, value, limit, event, reason := "ip", input.ClientAddress, s.config.IPHourlyLimit, "code.ipLimit", "VERIFICATION_IP_SEND_LIMIT"
	if input.UserID != "" {
		kind, value, limit, event, reason = "user", input.UserID, s.config.UserHourlyLimit, "code.userLimit", "VERIFICATION_USER_SEND_LIMIT"
	}
	count, err := s.incrementSender(ctx, scopeID(kind, value, strconv.FormatInt(end.UnixMilli(), 10)), end.Sub(now))
	if err != nil {
		return err
	}
	if count <= limit {
		return nil
	}
	s.record(ctx, event, "", input.UserID)
	return limited(reason, end, now)
}

func (s *Service) Verify(ctx context.Context, input VerifyInput) error {
	if input.Scene == "bindPhone" || input.Scene == "stepUp" {
		return invalidCode()
	}
	scene, err := s.scene(input.Scene)
	if err != nil {
		return err
	}
	var binding phoneRow
	if scene.Audience == AudienceVerifiedPhone && input.UserID != "" {
		binding, err = s.phone(ctx, input.UserID)
		if err != nil {
			return err
		}
	}
	c, err := makeChallenge(SendInput{Scene: input.Scene, Target: input.Target, UserID: input.UserID}, scene, binding)
	if err != nil {
		return err
	}
	return s.consumeCode(ctx, input.Scene, c, input.Code)
}

func (s *Service) consumeCode(ctx context.Context, name string, c challenge, code string) error {
	var expectedID string
	for range maxConflicts {
		var challengeID string
		var stored sql.NullString
		var version, keyVersion, attempts int
		var expiresAt timestamp
		err := s.db.QueryRowContext(ctx, `SELECT "challenge_id", "code_hash", "version", "key_version", "attempts", "expires_at" FROM "verification_codes" WHERE "id"=?`, c.id).Scan(&challengeID, &stored, &version, &keyVersion, &attempts, &expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if !stored.Valid || !expiresAt.After(s.clock()) || attempts >= c.scene.MaxAttempts || (expectedID != "" && expectedID != challengeID) {
			break
		}
		expectedID = challengeID
		key := s.keys[keyVersion]
		if key == "" {
			break
		}
		valid := codePattern.MatchString(code) && hmac.Equal([]byte(stored.String), []byte(hashCode(key, c.id, challengeID, code)))
		attempts++
		if valid || attempts >= c.scene.MaxAttempts {
			stored = sql.NullString{}
		}
		updated, err := changed(s.db.ExecContext(ctx, `UPDATE "verification_codes" SET "code_hash"=?, "attempts"=?, "version"="version"+1 WHERE "id"=? AND "version"=? AND "challenge_id"=?`, stored, attempts, c.id, version, challengeID))
		if err != nil {
			return err
		}
		if !updated {
			continue
		}
		if valid {
			s.record(ctx, "code.verified", name, c.userID)
			return nil
		}
		break
	}
	s.record(ctx, "code.failed", name, c.userID)
	return invalidCode()
}

func (s *Service) IssueStepUp(ctx context.Context, userID, purpose, code string) (StepUpCredential, error) {
	ttl, err := s.purpose(purpose)
	if err != nil {
		return StepUpCredential{}, err
	}
	binding, err := s.phone(ctx, userID)
	if err != nil {
		return StepUpCredential{}, err
	}
	if binding.bindingID == "" {
		return StepUpCredential{}, invalidToken()
	}
	scene, err := s.scene("stepUp")
	if err != nil {
		return StepUpCredential{}, err
	}
	c, err := makeChallenge(SendInput{Scene: "stepUp", UserID: userID, Purpose: purpose}, scene, binding)
	if err != nil {
		return StepUpCredential{}, err
	}
	if err := s.consumeCode(ctx, "stepUp", c, code); err != nil {
		return StepUpCredential{}, err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return StepUpCredential{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(random[:])
	expiresAt := s.clock().Add(time.Duration(ttl) * time.Second)
	const insert = `INSERT INTO "verification_step_up_tokens" ("id","user_id","binding_id","token_hash","expires_at") VALUES (?,?,?,?,?)`
	hash, expires := digest([]byte(token)), s.dateValue(expiresAt)
	args := []any{scopeID(userID, purpose), userID, binding.bindingID, hash, expires}
	upsert := ` ON CONFLICT ("id") DO UPDATE SET "binding_id"=excluded."binding_id", "token_hash"=excluded."token_hash", "expires_at"=excluded."expires_at", "version"="verification_step_up_tokens"."version"+1`
	if database.IsMySQL(s.db) {
		upsert = ` ON DUPLICATE KEY UPDATE "binding_id"=?, "token_hash"=?, "expires_at"=?, "version"="version"+1`
		args = append(args, binding.bindingID, hash, expires)
	}
	if database.IsOracle(s.db) {
		_, err = s.db.ExecContext(ctx, `MERGE INTO "verification_step_up_tokens" t USING (SELECT ? AS id, ? AS user_id, ? AS binding_id, ? AS token_hash, CAST(? AS TIMESTAMP WITH TIME ZONE) AS expires_at FROM dual) v
			ON (t."id" = v.id) WHEN MATCHED THEN UPDATE SET t."binding_id"=v.binding_id,t."token_hash"=v.token_hash,t."expires_at"=v.expires_at,t."version"=t."version"+1
			WHEN NOT MATCHED THEN INSERT ("id","user_id","binding_id","token_hash","expires_at") VALUES (v.id,v.user_id,v.binding_id,v.token_hash,v.expires_at)`, args...)
		if oracleUniqueViolation(err) {
			_, err = s.db.ExecContext(ctx, `UPDATE "verification_step_up_tokens" SET "binding_id"=?, "token_hash"=?, "expires_at"=?, "version"="version"+1 WHERE "id"=?`, binding.bindingID, hash, expires, args[0])
		}
	} else {
		_, err = s.db.ExecContext(ctx, insert+upsert, args...)
	}
	if err != nil {
		return StepUpCredential{}, err
	}
	s.record(ctx, "stepUp.issued", "", userID)
	return StepUpCredential{token, iso(expiresAt)}, nil
}
