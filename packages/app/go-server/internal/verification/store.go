package verification

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

type timestamp struct{ time.Time }

func (t *timestamp) Scan(value any) error {
	switch v := value.(type) {
	case time.Time:
		t.Time = v
		return nil
	case int64:
		t.Time = time.UnixMilli(v)
		return nil
	case []byte:
		return t.Scan(string(v))
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
			if parsed, err := time.Parse(layout, v); err == nil {
				t.Time = parsed
				return nil
			}
		}
	}
	return errors.New("invalid verification timestamp")
}

func (s *Service) dateValue(value time.Time) any {
	if database.IsOracle(s.db) {
		return goora.TimeStampTZ(value.UTC().Truncate(time.Millisecond))
	}
	if database.IsPostgres(s.db) || database.IsMySQL(s.db) {
		return value.UTC().Truncate(time.Millisecond)
	}
	return iso(value)
}

func changed(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *Service) insertIfMissing(ctx context.Context, query, conflictTarget string, args ...any) (bool, error) {
	if !database.IsMySQL(s.db) && !database.IsOracle(s.db) {
		query += ` ON CONFLICT ` + conflictTarget + ` DO NOTHING`
	}
	ok, err := changed(s.db.ExecContext(ctx, query, args...))
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 || oracleUniqueViolation(err) {
		return false, nil
	}
	return ok, err
}

func (s *Service) replaceCode(ctx context.Context, id, challengeID string, now, expires time.Time) (int, error) {
	var version int
	var sent timestamp
	err := s.db.QueryRowContext(ctx, `SELECT "version", "sent_at" FROM "verification_codes" WHERE "id"=?`, id).Scan(&version, &sent)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		ok, err := s.insertIfMissing(ctx, `INSERT INTO "verification_codes" ("id","challenge_id","sent_at","key_version","attempts","expires_at") VALUES (?,?,?,?,0,?)`, "(id)",
			id, challengeID, s.dateValue(now), s.currentKey, s.dateValue(expires))
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, busy()
		}
		return 1, nil
	case err != nil:
		return 0, err
	case !sent.Before(now):
		return 0, busy()
	}
	ok, err := changed(s.db.ExecContext(ctx, `UPDATE "verification_codes" SET "challenge_id"=?,"sent_at"=?,"code_hash"=NULL,"key_version"=?,"attempts"=0,"expires_at"=?,"version"="version"+1 WHERE "id"=? AND "version"=?`,
		challengeID, s.dateValue(now), s.currentKey, s.dateValue(expires), id, version))
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, busy()
	}
	return version + 1, nil
}

func (s *Service) reserveNumber(ctx context.Context, c challenge, now time.Time) (string, error) {
	resend := time.Duration(max(c.scene.ResendSeconds, s.config.Defaults.ResendSeconds)) * time.Second
	limit := min(c.scene.HourlyLimit, s.config.Defaults.HourlyLimit)
	id := scopeID(c.scene.Method, c.target)
	for range maxConflicts {
		var version, count int
		var start, sent timestamp
		err := s.db.QueryRowContext(ctx, `SELECT "version","window_count","window_started_at","sent_at" FROM "verification_number_limits" WHERE "id"=?`, id).Scan(&version, &count, &start, &sent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		cooldown := sent.Add(resend)
		if !now.Before(start.Add(time.Hour)) {
			start.Time, count = now, 0
		}
		if count >= limit {
			retry := start.Add(time.Hour)
			if cooldown.After(retry) {
				retry = cooldown
			}
			return "", limited("VERIFICATION_NUMBER_SEND_LIMIT", retry, now)
		}
		if cooldown.After(now) {
			return "", limited("VERIFICATION_SEND_TOO_FREQUENT", cooldown, now)
		}
		var reserved bool
		if version == 0 {
			reserved, err = s.insertIfMissing(ctx, `INSERT INTO "verification_number_limits" ("id","sent_at","window_started_at","window_count") VALUES (?,?,?,?)`, "(id)",
				id, s.dateValue(now), s.dateValue(start.Time), count+1)
		} else {
			reserved, err = changed(s.db.ExecContext(ctx, `UPDATE "verification_number_limits" SET "sent_at"=?,"window_started_at"=?,"window_count"=?,"version"="version"+1 WHERE "id"=? AND "version"=?`,
				s.dateValue(now), s.dateValue(start.Time), count+1, id, version))
		}
		if err != nil {
			return "", err
		}
		if reserved {
			retry := now.Add(resend)
			if windowEnd := start.Add(time.Hour); count+1 == limit && windowEnd.After(retry) {
				retry = windowEnd
			}
			return iso(retry), nil
		}
	}
	return "", busy()
}

type phoneRow struct {
	phone, bindingID string
	version          int
}

func (s *Service) phone(ctx context.Context, userID string) (phoneRow, error) {
	var row phoneRow
	err := s.db.QueryRowContext(ctx, `SELECT "phone","binding_id","version" FROM "user_phones" WHERE "user_id"=?`, userID).Scan(&row.phone, &row.bindingID, &row.version)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return row, err
}

func phoneView(phone string) PhoneView {
	if phone == "" {
		return PhoneView{}
	}
	masked := "••••" + phone[max(0, len(phone)-4):]
	return PhoneView{Phone: &masked}
}

func (s *Service) GetPhone(ctx context.Context, userID string) (PhoneView, error) {
	row, err := s.phone(ctx, userID)
	return phoneView(row.phone), err
}

func (s *Service) FindUserIDByPhone(ctx context.Context, phone string) (string, error) {
	if !phonePattern.MatchString(phone) {
		return "", nil
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT "user_id" FROM "user_phones" WHERE "phone"=?`, phone).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, err
}

// Find returns verified numbers for Notification's server-side user phone directory.
func (s *Service) Find(ctx context.Context, users []string) (map[string]string, error) {
	phones := make(map[string]string)
	const batchSize = 500
	for start := 0; start < len(users); start += batchSize {
		batch := users[start:min(start+batchSize, len(users))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT "user_id","phone" FROM "user_phones" WHERE "user_id" IN (?`+strings.Repeat(",?", len(args)-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, number string
			if err := rows.Scan(&id, &number); err != nil {
				rows.Close()
				return nil, err
			}
			phones[id] = number
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return phones, nil
}

type stepUpRow struct {
	id, bindingID string
	expiresAt     timestamp
	version       int
}

func (s *Service) checkCredential(ctx context.Context, userID, purpose, token string, binding phoneRow) (stepUpRow, error) {
	s.registry.RLock()
	registered := s.purposes[purpose] != 0
	s.registry.RUnlock()
	var row stepUpRow
	if binding.bindingID != "" && registered && tokenPattern.MatchString(token) {
		var stored sql.NullString
		row.id = scopeID(userID, purpose)
		err := s.db.QueryRowContext(ctx, `SELECT "token_hash","binding_id","expires_at","version" FROM "verification_step_up_tokens" WHERE "id"=?`, row.id).Scan(&stored, &row.bindingID, &row.expiresAt, &row.version)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return row, err
		}
		if err == nil && stored.Valid && row.bindingID == binding.bindingID && row.expiresAt.After(s.clock()) && hmac.Equal([]byte(stored.String), []byte(digest([]byte(token)))) {
			return row, nil
		}
	}
	s.record(ctx, "stepUp.rejected", "", userID)
	return row, invalidToken()
}

func (s *Service) consumeCredential(ctx context.Context, userID string, row stepUpRow) error {
	if row.expiresAt.After(s.clock()) {
		ok, err := changed(s.db.ExecContext(ctx, `UPDATE "verification_step_up_tokens" SET "token_hash"=NULL,"version"="version"+1 WHERE "id"=? AND "version"=?
			AND EXISTS (SELECT 1 FROM "user_phones" WHERE "user_id"=? AND "binding_id"=?)`, row.id, row.version, userID, row.bindingID))
		if err != nil {
			return err
		}
		if ok {
			s.record(ctx, "stepUp.used", "", userID)
			return nil
		}
	}
	s.record(ctx, "stepUp.rejected", "", userID)
	return invalidToken()
}

func (s *Service) ConsumeStepUp(ctx context.Context, userID, purpose, token string) error {
	binding, err := s.phone(ctx, userID)
	if err != nil {
		return err
	}
	credential, err := s.checkCredential(ctx, userID, purpose, token, binding)
	if err != nil {
		return err
	}
	return s.consumeCredential(ctx, userID, credential)
}

func (s *Service) BindPhone(ctx context.Context, userID, phone, code, token string) (PhoneView, error) {
	binding, err := s.phone(ctx, userID)
	if err != nil {
		return PhoneView{}, err
	}
	scene, err := s.scene("bindPhone")
	if err != nil {
		return PhoneView{}, err
	}
	var credential stepUpRow
	if binding.bindingID != "" {
		credential, err = s.checkCredential(ctx, userID, ChangePhonePurpose, token, binding)
		if err != nil {
			return PhoneView{}, err
		}
	}
	c, err := makeChallenge(SendInput{Scene: "bindPhone", Target: phone, UserID: userID}, scene, binding)
	if err != nil {
		return PhoneView{}, err
	}
	if err := s.consumeCode(ctx, "bindPhone", c, code); err != nil {
		return PhoneView{}, err
	}
	if credential.id != "" {
		if err := s.consumeCredential(ctx, userID, credential); err != nil {
			return PhoneView{}, err
		}
	}
	nextID, err := uuid.NewRandom()
	if err != nil {
		return PhoneView{}, err
	}
	now := s.dateValue(s.clock())
	var updated bool
	if binding.bindingID == "" {
		updated, err = s.insertIfMissing(ctx, `INSERT INTO "user_phones" ("user_id","phone","binding_id","verified_at") VALUES (?,?,?,?)`, "", userID, c.target, nextID.String(), now)
	} else {
		updated, err = changed(s.db.ExecContext(ctx, `UPDATE "user_phones" SET "phone"=?,"binding_id"=?,"verified_at"=?,"version"="version"+1 WHERE "user_id"=? AND "version"=?`, c.target, nextID.String(), now, userID, binding.version))
	}
	if err != nil && !uniqueViolation(err) {
		return PhoneView{}, err
	}
	if !updated {
		return PhoneView{}, failure(apierror.Aborted, "VERIFICATION_PHONE_BINDING_CONFLICT", "The phone could not be bound. Start verification again.")
	}
	s.record(ctx, "phone.bound", "bindPhone", userID)
	return phoneView(c.target), nil
}

func uniqueViolation(err error) bool {
	var pg interface{ SQLState() string }
	var sqlite interface{ Code() int }
	var mysqlErr *mysql.MySQLError
	return (errors.As(err, &pg) && pg.SQLState() == "23505") || (errors.As(err, &sqlite) && sqlite.Code() == 2067) ||
		(errors.As(err, &mysqlErr) && mysqlErr.Number == 1062) || oracleUniqueViolation(err)
}

func oracleUniqueViolation(err error) bool {
	var oracleErr *network.OracleError
	return errors.As(err, &oracleErr) && oracleErr.ErrCode == 1
}
