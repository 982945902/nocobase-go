package users

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/locales"
)

const invitationTTL = 7 * 24 * time.Hour

var emailPattern = regexp.MustCompile(`^[^\s@\p{Z}]+@[^\s@\p{Z}]+\.[^\s@\p{Z}]+$`)

type invitation struct {
	ID         string              `json:"id"`
	Email      string              `json:"email"`
	Status     string              `json:"status"`
	InvitedBy  invitationSender    `json:"invitedBy"`
	RoleScopes map[string][]string `json:"roleScopes"`
	Data       map[string]any      `json:"data"`
	Summary    []string            `json:"summary"`
	ExpiresAt  string              `json:"expiresAt"`
	SentAt     *string             `json:"sentAt"`
	Locale     *string             `json:"locale"`
	CreatedAt  string              `json:"createdAt"`
	tokenHash  string
}

type invitationSender struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// InvitationMail is the payload for the host application's invitation template.
type InvitationMail struct {
	To, URL, InviterName, Locale, ExpiresAt string
	Summary                                 []string
}

type invitationResult struct {
	Email        string `json:"email"`
	Outcome      string `json:"outcome"`
	InvitationID string `json:"invitationId,omitempty"`
	UserID       string `json:"userId,omitempty"`
	EmailSent    *bool  `json:"emailSent,omitempty"`
	InviteURL    string `json:"inviteUrl,omitempty"`
}

const invitationSelect = `SELECT i."id", i."email", i."status", i."invited_by_id",
 COALESCE((SELECT u."name" FROM "user" u WHERE u."id" = i."invited_by_id" AND u."deleted_at" IS NULL), i."invited_by_id"),
 i."role_scopes", i."data", i."summary", i."expires_at", i."sent_at", i."locale", i."created_at", i."token_hash"
 FROM "user_invitations" i`

func scanInvitation(s interface{ Scan(...any) error }) (iv invitation, err error) {
	var roles, data, summary []byte
	err = s.Scan(&iv.ID, &iv.Email, &iv.Status, &iv.InvitedBy.ID, &iv.InvitedBy.Name,
		&roles, &data, &summary, &iv.ExpiresAt, &iv.SentAt, &iv.Locale, &iv.CreatedAt, &iv.tokenHash)
	if err != nil {
		return iv, err
	}
	for _, item := range []struct {
		raw  []byte
		into any
	}{{roles, &iv.RoleScopes}, {data, &iv.Data}, {summary, &iv.Summary}} {
		if err := json.Unmarshal(item.raw, item.into); err != nil {
			return iv, err
		}
	}
	for _, date := range []*string{&iv.ExpiresAt, &iv.CreatedAt, iv.SentAt} {
		if date != nil {
			*date, err = dateValue(*date)
			if err != nil {
				return iv, err
			}
		}
	}
	return iv, nil
}

func (iv invitation) status(now time.Time) string {
	if iv.Status == "pending" && iv.ExpiresAt <= utcDate(now) {
		return "expired"
	}
	return iv.Status
}

func tokenHash(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func mintToken() (string, string) {
	var raw [32]byte
	rand.Read(raw[:])
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	return token, tokenHash(token)
}

func (h *handler) getInvitation(ctx context.Context, q queryer, id string) (invitation, error) {
	iv, err := scanInvitation(q.QueryRowContext(ctx, h.invitationQuery(q, ` WHERE i."id"=?`), id))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && iv.ID != id) {
		return iv, usersError(apierror.NotFoundStatus, "INVITATION_NOT_FOUND", "This invitation does not exist.")
	}
	return iv, err
}

func (h *handler) invitationQuery(q queryer, where string) string {
	if _, writing := q.(*sql.Tx); writing && (h.postgres || h.mysql || h.oracle) {
		where += ` FOR UPDATE`
	}
	return invitationSelect + where
}

func (h *handler) openInvitation(ctx context.Context, q queryer, hash string) (invitation, error) {
	iv, err := scanInvitation(q.QueryRowContext(ctx, h.invitationQuery(q, ` WHERE i."token_hash"=?`), hash))
	if errors.Is(err, sql.ErrNoRows) {
		return iv, fieldError(apierror.InvalidArgument, "users", "INVITATION_NOT_FOUND", "token", "This invitation does not exist.")
	}
	if err != nil {
		return iv, err
	}
	if status := iv.status(time.Now()); status != "pending" {
		return iv, usersError(apierror.FailedPrecondition, "INVITATION_"+strings.ToUpper(status), "This invitation has been "+status+".")
	}
	return iv, nil
}

func (h *handler) listInvitations(w http.ResponseWriter, r request) error {
	if _, err := r.policy("invite"); err != nil {
		return err
	}
	rows, err := h.db.QueryContext(r.Context(), invitationSelect+` WHERE i."status"='pending' ORDER BY i."created_at" DESC, i."id" DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items, now := []invitation{}, time.Now()
	for rows.Next() {
		iv, err := scanInvitation(rows)
		if err != nil {
			return err
		}
		iv.Status = iv.status(now)
		ivData := map[string]any{}
		if len(iv.Data) > 0 {
			ivData["redacted"] = true
		}
		iv.Data = ivData
		items = append(items, iv)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]any{"data": items, "meta": map[string]int{"total": len(items)}})
}

func (h *handler) linkBase(r *http.Request) (string, error) {
	origin := h.options.PublicOrigin
	if origin == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		origin = scheme + "://" + r.Host
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", usersError(apierror.InvalidArgument, "INVALID_INVITATION", "Invitation links require a valid HTTP or HTTPS origin.")
	}
	return parsed.Scheme + "://" + parsed.Host + strings.TrimRight(h.options.PublicBasePath, "/"), nil
}

func invitationAssignmentPolicy(r request) error {
	policy, err := r.policy("assignRole")
	if err != nil {
		return err
	}
	if !policy.All {
		return userActionDenied()
	}
	return nil
}

func (h *handler) defaultLocale(ctx context.Context) string {
	if locale := locales.DefaultFromContext(ctx); locale != "" {
		return locale
	}
	return h.options.DefaultLocale
}

func (h *handler) offered(ctx context.Context, locale string) bool {
	return locale == h.defaultLocale(ctx) || slices.Contains(h.options.Locales, locale)
}

func (h *handler) invitationLocale(r *http.Request, raw json.RawMessage) (string, error) {
	if raw != nil {
		locale, err := textField(raw, "locale", true)
		if err != nil {
			return "", err
		}
		if stringLength(locale) > 35 {
			return "", invalid("locale", "Expected at most 35 characters.")
		}
		return locale, nil
	}
	ctx := r.Context()
	for _, entry := range strings.Split(locales.Preference(r), ",") {
		tag, _, _ := strings.Cut(entry, ";")
		if tag = strings.TrimSpace(tag); h.offered(ctx, tag) {
			return tag, nil
		}
	}
	return h.defaultLocale(ctx), nil
}

// Reserve the SQLite writer before reading any state on which the write depends.
func (h *handler) invitationTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if h.postgres || h.mysql || h.oracle {
		return tx, nil // Row mutations lock the invitation when reading it.
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "user_invitations" SET "updated_at" = "updated_at" WHERE 0`); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func invitationIdentity(ctx context.Context, q queryer, email string, index int) (string, error) {
	var id, kind string
	var deleted bool
	err := q.QueryRowContext(ctx, `SELECT "id", "kind", CASE WHEN "deleted_at" IS NOT NULL THEN 1 ELSE 0 END FROM "user" WHERE "email"=?`, email).Scan(&id, &kind, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if deleted || kind != "person" {
		if index >= 0 {
			return "", fieldError(apierror.AlreadyExists, "authentication", "USER_IDENTITY_CONFLICT", fmt.Sprintf("emails.%d", index), "An account already uses this email address.")
		}
		return "", invitationConflict()
	}
	return id, nil
}

func invitationConflict() error {
	return domainError(apierror.AlreadyExists, "authentication", "USER_IDENTITY_CONFLICT", "A user with this email or username already exists")
}

func (h *handler) invite(w http.ResponseWriter, r request) error {
	if _, err := r.policy("invite"); err != nil {
		return err
	}
	var body struct {
		Emails     []string        `json:"emails"`
		RoleScopes json.RawMessage `json:"roleScopes"`
		Locale     json.RawMessage `json:"locale"`
	}
	if err := decodeObject(w, r.Request, &body); err != nil {
		return err
	}
	if len(body.Emails) == 0 {
		return invalid("emails", "Enter at least one email address.")
	}
	emails := []string{}
	indices := make(map[string]int)
	for i, raw := range body.Emails {
		email := strings.ToLower(strings.TrimSpace(raw))
		if email == "" {
			return invalid(fmt.Sprintf("emails.%d", i), "Expected a nonempty string.")
		}
		if stringLength(email) > 255 || !emailPattern.MatchString(email) {
			return usersError(apierror.InvalidArgument, "INVALID_INVITATION", email+" is not a valid email address.")
		}
		if _, ok := indices[email]; !ok {
			indices[email] = i
			emails = append(emails, email)
		}
	}
	if len(emails) > 50 {
		return usersError(apierror.InvalidArgument, "INVALID_INVITATION", "At most 50 addresses at once.")
	}
	roles, err := readRoleScopes(body.RoleScopes)
	if err != nil {
		return err
	}
	if roles != nil {
		if err := invitationAssignmentPolicy(r); err != nil {
			return err
		}
	} else {
		roles = map[string][]string{}
	}
	locale, err := h.invitationLocale(r.Request, body.Locale)
	if err != nil {
		return err
	}
	if !h.offered(r.Context(), locale) {
		return usersError(apierror.InvalidArgument, "INVALID_INVITATION", fmt.Sprintf("This application does not offer the language %q.", locale))
	}
	base, err := h.linkBase(r.Request)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(roles)
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := h.invitationTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if requested, ok := roles["app"]; ok {
		if err := h.assertRoleChanges(ctx, tx, r.actor, nil, requested); err != nil {
			return err
		}
	}
	items := make([]invitationResult, 0, len(emails))
	for _, email := range emails {
		id, err := invitationIdentity(ctx, tx, email, indices[email])
		if err != nil {
			return err
		}
		if id != "" {
			items = append(items, invitationResult{Email: email, Outcome: "existingUser", UserID: id})
			continue
		}
		id = uuid.NewString()
		token, hash := mintToken()
		now := time.Now()
		_, err = tx.ExecContext(ctx, `INSERT INTO "user_invitations"
			("id", "email", "token_hash", "role_scopes", "data", "summary", "status", "invited_by_id", "expires_at", "created_at", "updated_at", "locale")
			VALUES (?, ?, ?, ?, '{}', '[]', 'pending', ?, ?, ?, ?, ?)`, id, email, hash, string(encoded), r.actor,
			h.instant(now.Add(invitationTTL)), h.instant(now), h.instant(now), locale)
		if err != nil {
			return err
		}
		items = append(items, newInvitationResult(email, id, base, token))
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := h.deliverInvitations(ctx, items, true, locale); err != nil {
		return err
	}
	return dataResponse(w, http.StatusCreated, items)
}

func newInvitationResult(email, id, base, token string) invitationResult {
	sent := false
	return invitationResult{Email: email, Outcome: "invited", InvitationID: id, EmailSent: &sent, InviteURL: base + "/invite/" + token}
}

func (h *handler) resend(w http.ResponseWriter, r request) error {
	if _, err := r.policy("invite"); err != nil {
		return err
	}
	send := r.URL.Query().Get("sendEmail")
	if r.URL.Query().Has("sendEmail") && send != "true" && send != "false" {
		return invalid("sendEmail", "Expected true or false.")
	}
	base, err := h.linkBase(r.Request)
	if err != nil {
		return err
	}
	ctx, id := r.Context(), r.PathValue("invitationId")
	// Resolve the directory-wide role policy before taking the writer connection.
	roleAccess := invitationAssignmentPolicy(r)
	tx, err := h.invitationTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	iv, err := h.getInvitation(ctx, tx, id)
	if err != nil {
		return err
	}
	canReturn := iv.InvitedBy.ID == r.actor && len(iv.Data) == 0
	if !canReturn && send == "false" {
		return usersError(apierror.PermissionDenied, "INVITATION_LINK_FORBIDDEN", "Only the original inviter can retrieve a link through the originating application.")
	}
	if len(iv.RoleScopes) > 0 && roleAccess != nil {
		return roleAccess
	}
	if iv.Status != "pending" {
		return usersError(apierror.Aborted, "INVITATION_CLOSED", "Only a pending invitation can be sent again.")
	}
	if roles, ok := iv.RoleScopes["app"]; ok {
		if err := h.assertRoleChanges(ctx, tx, r.actor, nil, roles); err != nil {
			return err
		}
	}
	token, hash := mintToken()
	now := time.Now()
	_, err = tx.ExecContext(ctx, `UPDATE "user_invitations" SET "token_hash"=?, "expires_at"=?, "sent_at"=NULL, "send_error"=NULL, "updated_at"=? WHERE "id"=?`,
		hash, h.instant(now.Add(invitationTTL)), h.instant(now), id)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	items := []invitationResult{newInvitationResult(iv.Email, id, base, token)}
	locale, err := h.invitationLocale(r.Request, nil)
	if err != nil {
		return err
	}
	if err := h.deliverInvitations(ctx, items, send != "false", locale); err != nil {
		return err
	}
	if !canReturn {
		items[0].InviteURL = ""
	}
	return dataResponse(w, http.StatusOK, items[0])
}

func (h *handler) revokeInvitation(w http.ResponseWriter, r request) error {
	if _, err := r.policy("invite"); err != nil {
		return err
	}
	ctx, id := r.Context(), r.PathValue("invitationId")
	tx, err := h.invitationTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	iv, err := h.getInvitation(ctx, tx, id)
	if err != nil {
		return err
	}
	if iv.Status != "pending" {
		return usersError(apierror.Aborted, "INVITATION_CLOSED", "Only a pending invitation can be revoked.")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "user_invitations" SET "status"='revoked', "updated_at"=? WHERE "id"=?`, h.instant(time.Now()), id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *handler) lookupInvitation(w http.ResponseWriter, r *http.Request) error {
	if err := h.lookupLimit.request(r); err != nil {
		return err
	}
	var body struct {
		Token json.RawMessage `json:"token"`
	}
	if err := decodeObject(w, r, &body); err != nil {
		return err
	}
	hash, err := h.lookupLimit.token(body.Token)
	if err != nil {
		return err
	}
	iv, err := h.openInvitation(r.Context(), h.db, hash)
	if err != nil {
		return err
	}
	policy, err := h.passwordPolicy(r.Context())
	if err != nil {
		return err
	}
	return dataResponse(w, http.StatusOK, map[string]any{"email": iv.Email, "inviterName": iv.InvitedBy.Name, "summary": iv.Summary,
		"expiresAt": iv.ExpiresAt, "locale": iv.Locale, "passwordPolicy": policy})
}

func (h *handler) acceptInvitation(w http.ResponseWriter, r *http.Request) error {
	if err := h.acceptLimit.request(r); err != nil {
		return err
	}
	var body struct{ Token, Name, Username, Password, Locale json.RawMessage }
	if err := decodeObject(w, r, &body); err != nil {
		return err
	}
	name, err := textField(body.Name, "name", true)
	if err != nil {
		return err
	}
	password, err := textField(body.Password, "password", false)
	if err != nil {
		return err
	}
	var username *string
	if body.Username != nil {
		value, err := textField(body.Username, "username", true)
		if err != nil {
			return err
		}
		value = strings.ToLower(value)
		username = &value
	}
	var locale string
	if body.Locale != nil {
		locale, err = h.invitationLocale(r, body.Locale)
		if err != nil {
			return err
		}
	}
	hash, err := h.acceptLimit.token(body.Token)
	if err != nil {
		return err
	}
	if err := h.rejectCredential(r); err != nil {
		return err
	}
	actor, err := h.principal(r)
	if err != nil && apierror.ToError(err).HTTPStatus() != http.StatusUnauthorized {
		return err
	}
	ctx := r.Context()
	policy, err := h.passwordPolicy(ctx)
	if err != nil {
		return err
	}
	tx, err := h.invitationTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	iv, err := h.openInvitation(ctx, tx, hash)
	if err != nil {
		return err
	}
	id, err := invitationIdentity(ctx, tx, iv.Email, -1)
	if err != nil {
		return err
	}
	existing := id != ""
	if existing && (actor.Type != authorization.UserPrincipal || id != actor.ID) {
		return usersError(apierror.FailedPrecondition, "INVITATION_SIGN_IN_REQUIRED", "Sign in with the invited account before accepting this invitation.")
	}
	if !existing {
		if err := policy.validate(password); err != nil {
			return err
		}
		if username != nil {
			if err := validateUsername(*username); err != nil {
				return err
			}
			if err := h.checkIdentity(ctx, tx, "email", *username, ""); err != nil {
				if apierror.ToError(err).HTTPStatus() == http.StatusConflict {
					return invitationConflict()
				}
				return err
			}
		}
		passwordHash, err := authentication.HashPassword(password)
		if err != nil {
			return err
		}
		id, err = h.insertUser(ctx, tx, name, iv.Email, username, passwordHash)
		if err != nil {
			if apierror.ToError(err).HTTPStatus() == http.StatusConflict {
				return invitationConflict()
			}
			return err
		}
		for scope, roles := range iv.RoleScopes {
			if scope != "app" {
				return unknownScope(scope, apierror.NotFoundStatus)
			}
			if err := h.replaceRoles(ctx, tx, iv.InvitedBy.ID, id, roles); err != nil {
				return err
			}
		}
		if !h.offered(ctx, locale) && iv.Locale != nil {
			locale = *iv.Locale
		}
		if h.offered(ctx, locale) {
			encoded, err := json.Marshal(locale)
			if err != nil {
				return err
			}
			if err := h.setPreference(ctx, tx, id, "i18n.locale", encoded); err != nil {
				return err
			}
		}
	}
	now := h.instant(time.Now())
	if _, err := tx.ExecContext(ctx, `UPDATE "user_invitations" SET "status"='accepted', "accepted_user_id"=?, "accepted_at"=?, "updated_at"=?
		WHERE "id"=? AND "token_hash"=? AND "status"='pending'`, id, now, now, iv.ID, hash); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	h.authz.NotifyUserPermissionsChanged(id)
	return dataResponse(w, http.StatusOK, map[string]any{"email": iv.Email, "existingAccount": existing})
}

func (h *handler) deliverInvitations(ctx context.Context, items []invitationResult, send bool, fallbackLocale string) error {
	delivery, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	jobs := make(chan int, len(items))
	failures := make(chan error, len(items))
	for i, item := range items {
		if item.Outcome == "invited" {
			jobs <- i
		}
	}
	close(jobs)
	for range min(5, len(jobs)) {
		wg.Go(func() {
			for i := range jobs {
				if err := h.deliverInvitation(ctx, delivery, &items[i], send, fallbackLocale); err != nil {
					failures <- err
				}
			}
		})
	}
	wg.Wait()
	close(failures)
	return <-failures
}

func (h *handler) deliverInvitation(ctx, delivery context.Context, item *invitationResult, send bool, fallbackLocale string) error {
	ctx = context.WithoutCancel(ctx)
	index := strings.LastIndexByte(item.InviteURL, '/')
	hash := tokenHash(item.InviteURL[index+1:])
	id := item.InvitationID
	if send && h.options.PublicOrigin != "" && delivery.Err() == nil {
		iv, err := h.getInvitation(ctx, h.db, id)
		if err != nil {
			return err
		}
		if iv.tokenHash == hash && iv.status(time.Now()) == "pending" {
			locale := fallbackLocale
			if iv.Locale != nil {
				locale = *iv.Locale
			}
			var failure *string
			var sentAt any
			now := h.instant(time.Now())
			if h.options.SendInvitation == nil {
				message := "No invitation email channel is configured."
				failure = &message
			} else {
				err := h.options.SendInvitation(delivery, InvitationMail{To: iv.Email, URL: item.InviteURL,
					InviterName: iv.InvitedBy.Name, Locale: locale, ExpiresAt: iv.ExpiresAt, Summary: iv.Summary})
				if err != nil {
					message := "Invitation email delivery failed."
					failure = &message
				} else {
					sentAt = now
					*item.EmailSent = true
				}
			}
			if _, err := h.db.ExecContext(ctx, `UPDATE "user_invitations" SET "sent_at"=?, "send_error"=?, "updated_at"=?
				WHERE "id"=? AND "status"='pending' AND "token_hash"=?`, sentAt, failure, now, id, hash); err != nil {
				return err
			}
		}
	}
	var open bool
	err := h.db.QueryRowContext(ctx, h.booleanQuery(`EXISTS (SELECT 1 FROM "user_invitations" WHERE "id"=? AND "token_hash"=?
		AND "status"='pending' AND "expires_at">?)`), id, hash, h.instant(time.Now())).Scan(&open)
	if !open {
		item.InviteURL = ""
		*item.EmailSent = false
	}
	return err
}

type invitationLimiter struct {
	mu      sync.Mutex
	entries map[string]invitationWindow
}

type invitationWindow struct {
	count int
	until time.Time
}

func (lim *invitationLimiter) check(key string, maxRequests int) error {
	lim.mu.Lock()
	defer lim.mu.Unlock()
	if lim.entries == nil {
		lim.entries = make(map[string]invitationWindow)
	}
	now := time.Now()
	window := lim.entries[key]
	if !window.until.After(now) {
		if len(lim.entries) >= 20000 {
			for id, entry := range lim.entries {
				if !entry.until.After(now) {
					delete(lim.entries, id)
				}
			}
			if len(lim.entries) >= 20000 {
				return usersError(apierror.ResourceExhausted, "RATE_LIMITED", "Too many invitation requests. Try again later.")
			}
		}
		window = invitationWindow{until: now.Add(time.Minute)}
	}
	if window.count >= maxRequests {
		return usersError(apierror.ResourceExhausted, "RATE_LIMITED", "Too many invitation requests. Try again later.")
	}
	window.count++
	lim.entries[key] = window
	return nil
}

func (lim *invitationLimiter) request(r *http.Request) error {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return lim.check("ip:"+host, 60)
}

func (lim *invitationLimiter) token(raw json.RawMessage) (string, error) {
	token, err := textField(raw, "token", true)
	if err != nil {
		return "", err
	}
	hash := tokenHash(token)
	return hash, lim.check("token:"+hash, 10)
}
