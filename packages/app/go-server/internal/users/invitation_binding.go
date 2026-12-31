package users

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/apierror"
)

// invitationState belongs to one request. Only handles cross the guest boundary.
type invitationState struct {
	publicToken string
	publicHash  string
	acceptEmail string
	acceptID    string
	issued      map[string]*sealedInvitation
	minted      map[string]*sealedInvitation
	bound       map[string]*sealedInvitation
	hashes      map[string]string
	handles     map[string]string
	deliveryEnd time.Time
}

type sealedInvitation struct {
	token     string
	id, email string
	manual    bool
	open      bool
}

func (in *Invocation) invitationState() *invitationState {
	if in.invite == nil {
		in.invite = &invitationState{
			issued:  make(map[string]*sealedInvitation),
			minted:  make(map[string]*sealedInvitation),
			bound:   make(map[string]*sealedInvitation),
			hashes:  make(map[string]string),
			handles: make(map[string]string),
		}
	}
	return in.invite
}

func (s *invitationState) sealHash(hash string) string {
	if handle, ok := s.handles[hash]; ok {
		return handle
	}
	handle := uuid.NewString()
	s.hashes[handle] = hash
	s.handles[hash] = handle
	return handle
}

// ProtectInvitation applies the public endpoint limits using the real credential
// and substitutes a request-local handle before the guest sees the body.
func (in *Invocation) ProtectInvitation(body []byte) ([]byte, error) {
	var limiter *invitationLimiter
	switch in.action {
	case "lookup":
		limiter = &in.h.lookupLimit
	case "accept":
		limiter = &in.h.acceptLimit
	default:
		return body, nil
	}
	if err := limiter.request(in.r); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, invalid("", "Expected a JSON object.")
	}
	hash, err := limiter.token(fields["token"])
	if err != nil {
		return nil, err
	}
	s := in.invitationState()
	s.publicToken, s.publicHash = uuid.NewString(), hash
	fields["token"], err = json.Marshal(s.publicToken)
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

// InvitationCommitted opens the delivery phase after the issue or rotation
// transaction has committed. Subsequent reads and status updates use a new tx.
func (in *Invocation) InvitationCommitted() {
	in.invitationState().deliveryEnd = time.Now().Add(30 * time.Second)
}

// RevealInvitations releases only successful issue/resend response links, and
// only for the invitation and recipient bound to the handle on persistence.
func (in *Invocation) RevealInvitations(body string) (string, error) {
	if in.invite == nil || len(in.invite.issued) == 0 {
		return body, nil
	}
	if in.invite.deliveryEnd.IsZero() || (in.action != "invite" && in.action != "resend") {
		return "", errInvitationBinding
	}
	var response map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		return "", err
	}
	reveal := func(result map[string]json.RawMessage) error {
		if result["inviteUrl"] == nil {
			return nil
		}
		var link, id, email string
		if json.Unmarshal(result["inviteUrl"], &link) != nil ||
			json.Unmarshal(result["invitationId"], &id) != nil ||
			json.Unmarshal(result["email"], &email) != nil {
			return errInvitationBinding
		}
		sealed := in.invite.issued[invitationLinkHandle(link)]
		if sealed == nil || sealed.id == "" || sealed.id != id || sealed.email != email {
			return errInvitationBinding
		}
		if !sealed.manual || !sealed.open {
			delete(result, "inviteUrl")
			return nil
		}
		base, err := in.h.linkBase(in.r)
		if err != nil {
			return err
		}
		result["inviteUrl"], err = json.Marshal(base + "/invite/" + sealed.token)
		return err
	}
	var err error
	if in.action == "invite" {
		var results []map[string]json.RawMessage
		if err := json.Unmarshal(response["data"], &results); err != nil {
			return "", err
		}
		for _, result := range results {
			if err := reveal(result); err != nil {
				return "", err
			}
		}
		response["data"], err = json.Marshal(results)
	} else {
		var result map[string]json.RawMessage
		if err := json.Unmarshal(response["data"], &result); err != nil {
			return "", err
		}
		if err := reveal(result); err != nil {
			return "", err
		}
		response["data"], err = json.Marshal(result)
	}
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(response)
	return string(encoded), err
}

func invitationLinkHandle(link string) string {
	const segment = "/invite/"
	if index := strings.LastIndex(link, segment); index >= 0 {
		return link[index+len(segment):]
	}
	return ""
}

var errInvitationBinding = errors.New("invalid invitation bridge operation")

const invitationBindingSelect = `SELECT "id", "email", "token_hash", "role_scopes", "data", "summary",
	"status", "invited_by_id", "expires_at", "sent_at", "send_error", "accepted_user_id", "accepted_at",
	"locale", "created_at", "updated_at" FROM "user_invitations"`

type invitationBindingRow struct {
	ID             string          `json:"id"`
	Email          string          `json:"email"`
	TokenHash      string          `json:"tokenHash"`
	RoleScopes     json.RawMessage `json:"roleScopes"`
	Data           json.RawMessage `json:"data"`
	Summary        json.RawMessage `json:"summary"`
	Status         string          `json:"status"`
	InvitedByID    string          `json:"invitedById"`
	ExpiresAt      string          `json:"expiresAt"`
	SentAt         *string         `json:"sentAt"`
	SendError      *string         `json:"sendError"`
	AcceptedUserID *string         `json:"acceptedUserId"`
	AcceptedAt     *string         `json:"acceptedAt"`
	Locale         *string         `json:"locale"`
	CreatedAt      string          `json:"createdAt"`
	UpdatedAt      string          `json:"updatedAt"`
}

func (s *invitationState) scan(row interface{ Scan(...any) error }) (iv invitationBindingRow, err error) {
	var roles, data, summary []byte
	err = row.Scan(&iv.ID, &iv.Email, &iv.TokenHash, &roles, &data, &summary, &iv.Status, &iv.InvitedByID,
		&iv.ExpiresAt, &iv.SentAt, &iv.SendError, &iv.AcceptedUserID, &iv.AcceptedAt, &iv.Locale, &iv.CreatedAt, &iv.UpdatedAt)
	if err != nil {
		return iv, err
	}
	iv.RoleScopes, iv.Data, iv.Summary = roles, data, summary
	for _, date := range []*string{&iv.ExpiresAt, iv.SentAt, iv.AcceptedAt, &iv.CreatedAt, &iv.UpdatedAt} {
		if date != nil {
			*date, err = dateValue(*date)
			if err != nil {
				return iv, err
			}
		}
	}
	iv.TokenHash = s.sealHash(iv.TokenHash)
	return iv, nil
}

func (in *Invocation) Invitations(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	s := in.invitationState()
	switch method {
	case "uuid":
		if in.action != "invite" || !s.deliveryEnd.IsZero() {
			return nil, errInvitationBinding
		}
		return uuid.NewString(), nil
	case "mint":
		if (in.action != "invite" && in.action != "resend") || !s.deliveryEnd.IsZero() {
			return nil, errInvitationBinding
		}
		if _, err := in.h.linkBase(in.r); err != nil {
			return nil, err
		}
		token, hash := mintToken()
		handle := uuid.NewString()
		sealed := &sealedInvitation{token: token}
		s.issued[handle], s.minted[hash] = sealed, sealed
		return map[string]string{"token": handle, "hash": s.sealHash(hash)}, nil
	case "hash":
		var input struct{ Token string }
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		if (in.action != "accept" && in.action != "lookup") || input.Token == "" || input.Token != s.publicToken {
			return nil, errInvitationBinding
		}
		return s.sealHash(s.publicHash), nil
	case "find":
		return in.findBoundInvitation(ctx, s, raw)
	case "listPending":
		return in.listBoundInvitations(ctx, s, raw)
	case "insert":
		return nil, in.insertBoundInvitation(ctx, s, raw)
	case "update":
		return nil, in.updateBoundInvitation(ctx, s, raw)
	case "claim":
		return in.claimBoundInvitation(ctx, s, raw)
	case "recordDelivery":
		return nil, in.recordBoundInvitationDelivery(ctx, s, raw)
	case "send":
		return in.sendBoundInvitation(ctx, s, raw)
	case "usersByEmail":
		return in.invitationUsersByEmail(ctx, raw)
	default:
		return nil, errInvitationBinding
	}
}

func (in *Invocation) findBoundInvitation(ctx context.Context, s *invitationState, raw json.RawMessage) (any, error) {
	var filter struct {
		ID        string `json:"id"`
		TokenHash string `json:"tokenHash"`
	}
	if err := json.Unmarshal(raw, &filter); err != nil {
		return nil, err
	}
	var where, value string
	switch in.action {
	case "lookup", "accept":
		value = s.hashes[filter.TokenHash]
		if value == "" || value != s.publicHash || filter.ID != "" {
			return nil, errInvitationBinding
		}
		where = ` WHERE "token_hash"=?`
	case "invite", "resend", "revoke":
		value = filter.ID
		if value == "" || filter.TokenHash != "" ||
			(in.action != "invite" && value != in.r.PathValue("invitationId")) ||
			(in.action == "invite" && s.deliveryEnd.IsZero()) {
			return nil, errInvitationBinding
		}
		where = ` WHERE "id"=?`
	default:
		return nil, errInvitationBinding
	}
	if in.action == "accept" || (s.deliveryEnd.IsZero() && (in.action == "resend" || in.action == "revoke")) {
		where += ` FOR UPDATE`
	}
	row, err := s.scan(in.tx.QueryRowContext(ctx, invitationBindingSelect+where, value))
	if !s.deliveryEnd.IsZero() {
		if sealed := s.bound[filter.ID]; sealed != nil {
			sealed.open = err == nil && sealed == s.minted[s.hashes[row.TokenHash]] &&
				row.Status == "pending" && row.ExpiresAt > utcDate(time.Now())
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if in.action == "accept" && row.Status == "pending" && row.ExpiresAt > utcDate(time.Now()) {
		s.acceptEmail, s.acceptID = row.Email, row.ID
	}
	return row, nil
}

func (in *Invocation) listBoundInvitations(ctx context.Context, s *invitationState, raw json.RawMessage) (any, error) {
	if in.action != "listInvitations" {
		return nil, errInvitationBinding
	}
	var filter struct {
		InvitedByID string `json:"invitedById"`
		Email       string `json:"email"`
	}
	if err := json.Unmarshal(raw, &filter); err != nil {
		return nil, err
	}
	query := invitationBindingSelect + ` WHERE "status"='pending'`
	var args []any
	if filter.InvitedByID != "" {
		query += ` AND "invited_by_id"=?`
		args = append(args, filter.InvitedByID)
	}
	if filter.Email != "" {
		query += ` AND "email"=?`
		args = append(args, filter.Email)
	}
	rows, err := in.tx.QueryContext(ctx, query+` ORDER BY "created_at" DESC, "id" DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []invitationBindingRow{}
	for rows.Next() {
		row, err := s.scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, row)
	}
	return items, rows.Err()
}

func (in *Invocation) insertBoundInvitation(ctx context.Context, s *invitationState, raw json.RawMessage) error {
	if in.action != "invite" || in.actor == "" || !s.deliveryEnd.IsZero() {
		return errInvitationBinding
	}
	var row invitationBindingRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return err
	}
	hash := s.hashes[row.TokenHash]
	sealed := s.unboundToken(hash)
	if sealed == nil || row.InvitedByID != in.actor || row.Status != "pending" {
		return errInvitationBinding
	}
	expires, err := time.Parse(time.RFC3339Nano, row.ExpiresAt)
	if err != nil {
		return err
	}
	created, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
	if err != nil {
		return err
	}
	updated, err := time.Parse(time.RFC3339Nano, row.UpdatedAt)
	if err != nil {
		return err
	}
	_, err = in.tx.ExecContext(ctx, `INSERT INTO "user_invitations"
		("id", "email", "token_hash", "role_scopes", "data", "summary", "status", "invited_by_id",
		 "expires_at", "locale", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?)`,
		row.ID, row.Email, hash, string(row.RoleScopes), string(row.Data), string(row.Summary), in.actor,
		expires, row.Locale, created, updated)
	if err == nil {
		err = s.bind(sealed, row.ID, row.Email, true, row.Data)
	}
	return err
}

func (s *invitationState) unboundToken(hash string) *sealedInvitation {
	sealed := s.minted[hash]
	if sealed == nil || sealed.id != "" {
		return nil
	}
	return sealed
}

func (s *invitationState) bind(sealed *sealedInvitation, id, email string, owner bool, encoded []byte) error {
	var data map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &data); err != nil {
		return err
	}
	sealed.id, sealed.email, sealed.manual = id, email, owner && len(data) == 0
	s.bound[id] = sealed
	return nil
}

func (in *Invocation) updateBoundInvitation(ctx context.Context, s *invitationState, raw json.RawMessage) error {
	var params struct {
		ID     string `json:"id"`
		Values struct {
			TokenHash string `json:"tokenHash"`
			ExpiresAt string `json:"expiresAt"`
			Status    string `json:"status"`
		} `json:"values"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return err
	}
	if params.ID == "" || params.ID != in.r.PathValue("invitationId") || !s.deliveryEnd.IsZero() {
		return errInvitationBinding
	}
	now := in.h.instant(time.Now())
	const pending = ` WHERE "id"=? AND "status"='pending'`
	closed := usersError(apierror.Aborted, "INVITATION_CLOSED", "Only pending invitations can be changed.")
	switch in.action {
	case "resend":
		hash := s.hashes[params.Values.TokenHash]
		sealed := s.unboundToken(hash)
		if sealed == nil || params.Values.ExpiresAt == "" {
			return errInvitationBinding
		}
		expires, err := time.Parse(time.RFC3339Nano, params.Values.ExpiresAt)
		if err != nil {
			return err
		}
		var owner, email string
		var data []byte
		err = in.tx.QueryRowContext(ctx, `UPDATE "user_invitations" SET "token_hash"=?, "expires_at"=?,
			"sent_at"=NULL, "send_error"=NULL, "updated_at"=?`+pending+` RETURNING "invited_by_id", "email", "data"`,
			hash, expires, now, params.ID).Scan(&owner, &email, &data)
		if errors.Is(err, sql.ErrNoRows) {
			return closed
		}
		if err != nil {
			return err
		}
		return s.bind(sealed, params.ID, email, owner == in.actor, data)
	case "revoke":
		if params.Values.Status != "revoked" {
			return errInvitationBinding
		}
		var id string
		err := in.tx.QueryRowContext(ctx, `UPDATE "user_invitations" SET "status"='revoked', "updated_at"=?`+pending+` RETURNING "id"`, now, params.ID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return closed
		}
		return err
	default:
		return errInvitationBinding
	}
}

func (in *Invocation) claimBoundInvitation(ctx context.Context, s *invitationState, raw json.RawMessage) (any, error) {
	var params struct {
		ID        string `json:"id"`
		UserID    string `json:"userId"`
		TokenHash string `json:"tokenHash"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	hash := s.hashes[params.TokenHash]
	if in.action != "accept" || params.ID == "" || params.ID != s.acceptID || hash == "" || hash != s.publicHash ||
		params.UserID == "" || (params.UserID != in.created && (in.created != "" || params.UserID != in.actor)) {
		return nil, errInvitationBinding
	}
	now := in.h.instant(time.Now())
	result, err := in.tx.ExecContext(ctx, `UPDATE "user_invitations" AS i SET "status"='accepted', "accepted_user_id"=?,
		"accepted_at"=?, "updated_at"=? WHERE i."id"=? AND i."status"='pending' AND i."token_hash"=?
		AND EXISTS (SELECT 1 FROM "user" u WHERE u."id"=? AND u."email"=i."email" AND u."kind"='person' AND u."deleted_at" IS NULL)`,
		params.UserID, now, now, params.ID, hash, params.UserID)
	if err != nil {
		return nil, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

func (in *Invocation) recordBoundInvitationDelivery(ctx context.Context, s *invitationState, raw json.RawMessage) error {
	var params struct {
		ID        string  `json:"id"`
		TokenHash string  `json:"tokenHash"`
		Error     *string `json:"error"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return err
	}
	hash := s.hashes[params.TokenHash]
	sealed := s.minted[hash]
	if s.deliveryEnd.IsZero() || (in.action != "invite" && in.action != "resend") || sealed == nil || sealed.id == "" || sealed.id != params.ID {
		return errInvitationBinding
	}
	now := in.h.instant(time.Now())
	var sentAt any = now
	if params.Error != nil {
		sentAt = nil
		if message := []rune(*params.Error); len(message) > 1000 {
			truncated := string(message[:1000])
			params.Error = &truncated
		}
	}
	_, err := in.tx.ExecContext(ctx, `UPDATE "user_invitations" SET "sent_at"=?, "send_error"=?, "updated_at"=?
		WHERE "id"=? AND "status"='pending' AND "token_hash"=?`, sentAt, params.Error, now, params.ID, hash)
	return err
}

func (in *Invocation) sendBoundInvitation(ctx context.Context, s *invitationState, raw json.RawMessage) (any, error) {
	var mail InvitationMail
	if err := json.Unmarshal(raw, &mail); err != nil {
		return nil, err
	}
	sealed := s.issued[invitationLinkHandle(mail.URL)]
	if s.deliveryEnd.IsZero() || (in.action != "invite" && in.action != "resend") || in.h.options.PublicOrigin == "" ||
		sealed == nil || !sealed.open || sealed.email != mail.To {
		return nil, errInvitationBinding
	}
	if in.h.options.SendInvitation == nil {
		return "No invitation email channel is configured.", nil
	}
	base, err := in.h.linkBase(in.r)
	if err != nil {
		return nil, err
	}
	mail.URL = base + "/invite/" + sealed.token
	delivery, cancel := context.WithDeadline(ctx, s.deliveryEnd)
	defer cancel()
	const timeout = "Invitation email delivery timed out; delivery is unknown."
	if delivery.Err() != nil {
		return timeout, nil
	}
	result := make(chan error, 1)
	go func() { result <- in.h.options.SendInvitation(delivery, mail) }()
	select {
	case err := <-result:
		if err != nil {
			return "Invitation email delivery failed.", nil
		}
		return nil, nil
	case <-delivery.Done():
		return timeout, nil
	}
}

func (in *Invocation) invitationUsersByEmail(ctx context.Context, raw json.RawMessage) (any, error) {
	if in.action != "invite" && in.action != "accept" {
		return nil, errInvitationBinding
	}
	var params struct {
		Emails []string `json:"emails"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	if len(params.Emails) == 0 || len(params.Emails) > 50 || (in.action == "accept" && len(params.Emails) != 1) {
		return nil, errInvitationBinding
	}
	var query strings.Builder
	query.WriteString(`SELECT "id", "email", "deleted_at", "kind" FROM "user" WHERE "email" IN (`)
	args := make([]any, len(params.Emails))
	for i, email := range params.Emails {
		if i > 0 {
			query.WriteByte(',')
		}
		query.WriteByte('?')
		args[i] = email
	}
	query.WriteByte(')')
	rows, err := in.tx.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type userRow struct {
		ID        string  `json:"id"`
		Email     string  `json:"email"`
		DeletedAt *string `json:"deletedAt"`
		Kind      string  `json:"kind"`
	}
	users := []userRow{}
	for rows.Next() {
		var user userRow
		if err := rows.Scan(&user.ID, &user.Email, &user.DeletedAt, &user.Kind); err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	return users, rows.Err()
}
