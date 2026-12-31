package authentication

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// The token key locates its owner. Only membership in the owner's active set
// grants access. The user row serializes writers across application instances.
// Keep the prior set until PostgreSQL decides the transaction, so a rollback
// neither issues a credential nor invalidates the previous sessions.
type sessionIndex struct {
	Transaction string    `json:"transaction"`
	Before      []session `json:"before,omitempty"`
	Active      []session `json:"active,omitempty"`
}

func (s *Service) sharedSessions() bool { return s.sessionCache != nil }

func (s *Service) sessionIndex(ctx context.Context, db authDB, userID string) (sessionIndex, error) {
	var index sessionIndex
	data, err := s.sessionCache.Get(ctx, "active-sessions-"+userID)
	if err != nil || data == nil {
		return index, err
	}
	if json.Unmarshal(data, &index) != nil || index.Transaction == "" {
		return sessionIndex{}, errors.New("invalid shared session index")
	}
	var status string
	err = db.QueryRowContext(ctx, `SELECT CASE WHEN pg_current_xact_id_if_assigned() = CAST(? AS xid8) THEN 'own' ELSE COALESCE(pg_xact_status(CAST(? AS xid8)), 'unknown') END`, index.Transaction, index.Transaction).Scan(&status)
	if err != nil {
		return sessionIndex{}, err
	}
	switch status {
	case "own":
		return index, nil
	case "committed":
	case "aborted", "in progress":
		index.Active = index.Before
	default:
		return sessionIndex{}, nil
	}
	return sessionIndex{Active: index.Active}, nil
}

func (s *Service) editSessions(ctx context.Context, tx *sql.Tx, userID string, edit func([]session) ([]session, error)) error {
	var xid string
	err := tx.QueryRowContext(ctx, `SELECT pg_current_xact_id()::text FROM "user" WHERE "id" = ? FOR UPDATE`, userID).Scan(&xid)
	if err != nil {
		return err
	}
	index, err := s.sessionIndex(ctx, tx, userID)
	if err != nil {
		return err
	}
	now := s.now()
	index.Active = slices.DeleteFunc(index.Active, func(v session) bool { return !v.ExpiresAt.After(now) })
	if index.Transaction != xid {
		index.Before = slices.Clone(index.Active)
		index.Transaction = xid
	}
	index.Active, err = edit(index.Active)
	if err != nil {
		return err
	}
	var expiry time.Time
	for _, values := range [][]session{index.Before, index.Active} {
		for _, v := range values {
			if v.ExpiresAt.After(expiry) {
				expiry = v.ExpiresAt.Time
			}
		}
	}
	if expiry.IsZero() {
		_, err := s.sessionCache.Delete(ctx, "active-sessions-"+userID)
		return err
	}
	data, err := json.Marshal(index)
	if err != nil {
		return err
	}
	return s.sessionCache.Set(ctx, "active-sessions-"+userID, data, expiry.Sub(now))
}

func (s *Service) cacheSession(ctx context.Context, tx *sql.Tx, value session) error {
	return s.editSessions(ctx, tx, value.UserID, func(values []session) ([]session, error) {
		if err := s.sessionCache.Set(ctx, "token-"+value.Token, []byte(value.UserID), value.ExpiresAt.Sub(s.now())); err != nil {
			return nil, err
		}
		return append(values, value), nil
	})
}

func (s *Service) sharedSession(ctx context.Context, db authDB, token string) (*sessionResult, error) {
	owner, err := s.sessionCache.Get(ctx, "token-"+token)
	if err != nil || owner == nil {
		return nil, err
	}
	index, err := s.sessionIndex(ctx, db, string(owner))
	if err != nil {
		return nil, err
	}
	for _, v := range index.Active {
		if v.Token != token || v.UserID != string(owner) || !v.ExpiresAt.After(s.now()) {
			continue
		}
		found := &sessionResult{Session: v, expiresRaw: s.dateValue(v.ExpiresAt.Time), cached: true}
		err = db.QueryRowContext(ctx, `SELECT `+userFields+`, `+s.factorEnabled+` FROM "user" u WHERE u."id"=? AND `+person, v.UserID).Scan(found.User.scanFields()...)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return found, err
	}
	return nil, nil
}

func (s *Service) activeCachedSessions(ctx context.Context, db authDB, userID string) ([]session, error) {
	index, err := s.sessionIndex(ctx, db, userID)
	if err != nil {
		return nil, err
	}
	active := make([]session, 0, len(index.Active))
	now := s.now()
	for _, v := range index.Active {
		if v.UserID != userID || !v.ExpiresAt.After(now) {
			continue
		}
		owner, err := s.sessionCache.Get(ctx, "token-"+v.Token)
		if err != nil {
			return nil, err
		}
		if string(owner) == userID {
			active = append(active, v)
		}
	}
	slices.SortStableFunc(active, func(a, b session) int { return a.ExpiresAt.Compare(b.ExpiresAt.Time) })
	return active, nil
}

func (s *Service) HasActiveSession(ctx context.Context, userID, sessionID string) (bool, error) {
	return s.hasActiveSession(ctx, s.db, userID, sessionID)
}

func (s *Service) hasActiveSession(ctx context.Context, db interface {
	authDB
	policyQuery
}, userID, sessionID string) (bool, error) {
	if s.sharedSessions() {
		index, err := s.sessionIndex(ctx, db, userID)
		if err != nil {
			return false, err
		}
		for _, v := range index.Active {
			if v.ID != sessionID || v.UserID != userID || !v.ExpiresAt.After(s.now()) {
				continue
			}
			owner, err := s.sessionCache.Get(ctx, "token-"+v.Token)
			if err != nil {
				return false, err
			}
			if string(owner) != userID {
				break
			}
			var id string
			err = db.QueryRowContext(ctx, `SELECT u."id" FROM "user" u WHERE u."id"=? AND `+person, userID).Scan(&id)
			return err == nil, ignoreMissingFactor(err)
		}
		policy, err := s.currentPolicy(ctx, db)
		if err != nil || policy.secondaryOnlySessions || s.options.preserveSessionInDatabase {
			return false, err
		}
	}
	var id string
	err := db.QueryRowContext(ctx, `SELECT ss."id" FROM "session" ss JOIN "user" u ON ss."user_id"=u."id" WHERE ss."id"=? AND ss."user_id"=? AND `+s.activeExpiration(`ss."expires_at"`)+` AND `+person, sessionID, userID, s.dateValue(s.now())).Scan(&id)
	return err == nil, ignoreMissingFactor(err)
}

func (s *Service) checkCachedSession(ctx context.Context, tx *sql.Tx, found *sessionResult) (bool, error) {
	if err := lockAuthOwner(ctx, tx, found.User.ID); err != nil {
		return false, ignoreMissingFactor(err)
	}
	current, err := s.sharedSession(ctx, tx, found.Session.Token)
	return current != nil && current.Session.ID == found.Session.ID && current.User.ID == found.User.ID && current.Session.ExpiresAt.Equal(found.Session.ExpiresAt.Time), err
}

func (s *Service) refreshCachedSession(ctx context.Context, found *sessionResult, now time.Time, expiresIn time.Duration) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	ok, err := s.checkCachedSession(ctx, tx, found)
	if err != nil || !ok {
		return false, err
	}
	v := found.Session
	v.UpdatedAt = timestamp{now}
	v.ExpiresAt = timestamp{now.Add(expiresIn)}
	err = s.editSessions(ctx, tx, v.UserID, func(values []session) ([]session, error) {
		for i, old := range values {
			if old.Token == v.Token && old.ID == v.ID {
				values[i] = v
				return values, s.sessionCache.Set(ctx, "token-"+v.Token, []byte(v.UserID), max(expiresIn, old.ExpiresAt.Sub(now)))
			}
		}
		return nil, sql.ErrNoRows
	})
	if err != nil {
		return false, ignoreMissingFactor(err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE "session" SET "expires_at"=?,"updated_at"=? WHERE "id"=? AND "token"=? AND "expires_at"=?`, s.dateValue(v.ExpiresAt.Time), s.dateValue(now), v.ID, v.Token, found.expiresRaw); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	found.Session = v
	return true, nil
}

func (s *Service) removeCachedSessions(ctx context.Context, tx *sql.Tx, userID string, remove func(session) bool) ([]Identity, error) {
	var revoked []Identity
	err := s.editSessions(ctx, tx, userID, func(values []session) ([]session, error) {
		return slices.DeleteFunc(values, func(v session) bool {
			if !remove(v) {
				return false
			}
			revoked = append(revoked, Identity{UserID: userID, SessionID: v.ID})
			return true
		}), nil
	})
	return revoked, err
}

func (s *Service) RevokeCachedSessions(ctx context.Context, tx *sql.Tx, userID string) error {
	if !s.sharedSessions() {
		return nil
	}
	_, err := s.removeCachedSessions(ctx, tx, userID, func(session) bool { return true })
	return err
}

func (s *Service) revokeShared(ctx context.Context, tx *sql.Tx, userID, mode, token string) ([]Identity, error) {
	where := `"user_id"=?`
	args := []any{userID}
	switch mode {
	case "single":
		where += ` AND "token"=?`
		args = append(args, token)
	case "other":
		where += ` AND "token"<>? AND "expires_at">?`
		args = append(args, token, s.dateValue(s.now()))
	}
	revoked, err := s.removeCachedSessions(ctx, tx, userID, func(v session) bool {
		return mode == "all" || mode == "single" && v.Token == token || mode == "other" && v.Token != token
	})
	if err != nil {
		return nil, err
	}
	query := `DELETE FROM "session" WHERE ` + where
	if s.options.preserveSessionInDatabase {
		query = `UPDATE "session" SET "expires_at"=? WHERE ` + where + ` AND "expires_at">?`
		now := s.dateValue(s.now())
		args = append(append([]any{now}, args...), now)
	}
	rows, err := tx.QueryContext(ctx, query+` RETURNING "id"`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cached := make(map[string]struct{}, len(revoked))
	for _, identity := range revoked {
		cached[identity.SessionID] = struct{}{}
	}
	for rows.Next() {
		identity := Identity{UserID: userID}
		if err := rows.Scan(&identity.SessionID); err != nil {
			return nil, err
		}
		if _, exists := cached[identity.SessionID]; !exists {
			revoked = append(revoked, identity)
		}
	}
	return revoked, rows.Err()
}

func (s *Service) revokeSharedRequest(ctx context.Context, userID, mode, token string) ([]Identity, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	revoked, err := s.revokeShared(ctx, tx, userID, mode, token)
	if err != nil {
		return nil, err
	}
	return revoked, tx.Commit()
}
