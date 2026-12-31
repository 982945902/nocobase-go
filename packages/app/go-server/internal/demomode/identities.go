package demomode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"database/sql"

	"github.com/google/uuid"
	"golang.org/x/crypto/scrypt"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

const (
	trackedUser          = "@user"
	trackedPermissionSet = "@permissionSet"
	trackedAssignment    = "@permissionSetAssignment"
)

type AccountSpec struct {
	Username, Name, Email, Password string
	PermissionSets                  []string
}

// CreateAccount creates or re-enables a dataset-owned identity. Matching names and
// email addresses never confer ownership of accounts created outside the dataset.
func (o *DatasetOperation) CreateAccount(ctx context.Context, spec AccountSpec) (string, error) {
	if o.stage != "importing" {
		return "", fmt.Errorf("demo accounts can only be generated during import")
	}
	email, err := mail.ParseAddress(spec.Email)
	if err != nil || email.Address != spec.Email || spec.Name == "" || len(spec.Name) > 255 || !cookieValue.MatchString(spec.Username) || len(spec.Email) > 320 {
		return "", fmt.Errorf("invalid demo account profile")
	}
	password := spec.Password
	if password == "" {
		password = spec.Username + "123"
	}
	if len(password) < 8 || len(password) > 128 {
		return "", fmt.Errorf("demo account password must be 8 to 128 characters")
	}
	tx, err := o.identityTx(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id, address string
	var stored sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT u."id",u."email",d."password_hash" FROM "user" u LEFT JOIN "demo_mode_accounts" d ON d."user_id"=u."id" AND d."dataset_id"=? WHERE lower(u."username")=lower(?)`, o.DatasetID, spec.Username).Scan(&id, &address, &stored)
	created := errors.Is(err, sql.ErrNoRows)
	if err != nil && !created {
		return "", err
	}
	if !created && (!stored.Valid || !strings.EqualFold(address, spec.Email)) {
		return "", demoError(apierror.AlreadyExists, "DEMO_DATA_ACCOUNT_CONFLICT", "The username "+spec.Username+" belongs to another account.")
	}
	fingerprint, err := passwordFingerprint(password, stored.String)
	if err != nil {
		return "", err
	}
	stamp := o.service.datasetTimestamp(time.Now())
	if created {
		id = uuid.NewString()
		verified := "TRUE"
		if database.IsOracle(o.DB) {
			verified = "1"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO "user"("id", "name", "username", "email", "email_verified", "kind", "created_at", "updated_at") VALUES (?,?,?,?,`+verified+`,'person',?,?)`, id, spec.Name, spec.Username, strings.ToLower(spec.Email), stamp, stamp); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO "demo_mode_accounts"("user_id","dataset_id","password_hash") VALUES (?,?,?)`, id, o.DatasetID, fingerprint); err != nil {
			return "", err
		}
	} else {
		result, err := tx.ExecContext(ctx, `UPDATE "user" SET "name"=?,"disabled_at"=NULL,"updated_at"=`+o.service.leaseTimestamp()+` WHERE "id"=? AND "deleted_at" IS NULL AND "kind"='person'`, spec.Name, stamp, id)
		if err != nil {
			return "", err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return "", demoError(apierror.AlreadyExists, "DEMO_DATA_ACCOUNT_CONFLICT", "The demo account is unavailable.")
		}
	}
	if created || fingerprint != stored.String || !o.reset {
		passwordHash, err := authentication.HashPassword(password)
		if err != nil {
			return "", err
		}
		insert := `INSERT INTO "account"("id","account_id","provider_id","user_id","password","created_at","updated_at") VALUES (?,?,'credential',?,?,?,?)`
		if database.IsOracle(o.DB) {
			insert = `MERGE INTO "account" a USING (SELECT ? AS "id", ? AS "account_id", ? AS "user_id", ? AS "password", ? AS "created_at", ? AS "updated_at" FROM dual) b
				ON (a."provider_id"='credential' AND a."account_id"=b."account_id")
				WHEN MATCHED THEN UPDATE SET a."password"=b."password", a."updated_at"=b."updated_at" WHERE a."user_id"=b."user_id"
				WHEN NOT MATCHED THEN INSERT ("id","account_id","provider_id","user_id","password","created_at","updated_at")
				VALUES (b."id",b."account_id",'credential',b."user_id",b."password",b."created_at",b."updated_at")`
		} else if database.IsMySQL(o.DB) {
			const owner = `CAST("account"."user_id" AS BINARY)=CAST(VALUES("user_id") AS BINARY)
				AND CAST("account"."provider_id" AS BINARY)=CAST(VALUES("provider_id") AS BINARY)
				AND CAST("account"."account_id" AS BINARY)=CAST(VALUES("account_id") AS BINARY)`
			insert += ` ON DUPLICATE KEY UPDATE
				"password"=IF(` + owner + `,VALUES("password"),"account"."password"),
				"updated_at"=IF(` + owner + `,VALUES("updated_at"),"account"."updated_at")`
		} else {
			insert += ` ON CONFLICT("provider_id","account_id") DO UPDATE SET "password"=excluded."password","updated_at"=excluded."updated_at" WHERE "account"."user_id"=excluded."user_id"`
		}
		if _, err := tx.ExecContext(ctx, insert, uuid.NewString(), id, id, passwordHash, stamp, stamp); err != nil {
			return "", err
		}
		if !created {
			if _, err := tx.ExecContext(ctx, `UPDATE "demo_mode_accounts" SET "password_hash"=? WHERE "user_id"=? AND "dataset_id"=?`, fingerprint, id, o.DatasetID); err != nil {
				return "", err
			}
			if revoke := o.service.RevokeCachedSessions; revoke != nil {
				if err := revoke(ctx, tx, id); err != nil {
					return "", err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM "session" WHERE "user_id"=?`, id); err != nil {
				return "", err
			}
		}
	}
	if err := o.trackIdentityTx(ctx, tx, trackedUser, "id", id); err != nil {
		return "", err
	}
	sets := append([]string{authorization.MemberSet}, spec.PermissionSets...)
	for _, key := range sets {
		if err := o.assignTx(ctx, tx, id, key); err != nil {
			return "", err
		}
	}
	return id, tx.Commit()
}

func passwordFingerprint(password, previous string) (string, error) {
	salt, _, _ := strings.Cut(previous, ":")
	if salt == "" {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", err
		}
		salt = hex.EncodeToString(random[:])
	}
	digest, err := scrypt.Key([]byte(password), []byte(salt), 16384, 8, 1, 32)
	if err != nil {
		return "", err
	}
	return salt + ":" + hex.EncodeToString(digest), nil
}

// CreatePermissionSet creates a dataset-owned permission set and observes ownership on reset.
func (o *DatasetOperation) CreatePermissionSet(ctx context.Context, key, title string, grants []authorization.Grant) error {
	if o.stage != "importing" || key == "" || len(key) > 255 || len(title) > 255 {
		return fmt.Errorf("invalid demo permission set")
	}
	if grants == nil {
		grants = []authorization.Grant{}
	}
	value, err := json.Marshal(grants)
	if err != nil {
		return err
	}
	tx, err := o.identityTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stamp := o.service.datasetTimestamp(time.Now())
	inserted, err := tx.ExecContext(ctx, o.service.insertIfMissing(`INSERT INTO "authorization_permission_sets"("id","key","title","grants","created_at","updated_at") VALUES (?,?,?,?,?,?)`, `"key"`, "id"), uuid.NewString(), key, title, string(value), stamp, stamp)
	if err != nil {
		return err
	}
	count, err := inserted.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		if !o.carried[trackedPermissionSet+"\x00"+key] {
			return demoError(apierror.AlreadyExists, "DEMO_DATA_PERMISSION_SET_EXISTS", "A Permission Set "+key+" exists already.")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "authorization_permission_sets" SET "title"=?,"grants"=?,"updated_at"=?,"revision"=? WHERE "key"=?`, title, string(value), stamp, uuid.NewString(), key); err != nil {
			return err
		}
	}
	if err := o.trackIdentityTx(ctx, tx, trackedPermissionSet, "key", key); err != nil {
		return err
	}
	return tx.Commit()
}

// AssignPermissionSet tracks only assignments created by the dataset.
func (o *DatasetOperation) AssignPermissionSet(ctx context.Context, user, key string) error {
	if o.stage != "importing" || user == "" || key == "" {
		return fmt.Errorf("invalid demo permission assignment")
	}
	tx, err := o.identityTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := o.assignTx(ctx, tx, user, key); err != nil {
		return err
	}
	return tx.Commit()
}

func (o *DatasetOperation) assignTx(ctx context.Context, tx *sql.Tx, user, key string) error {
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT "key" FROM "authorization_permission_sets" WHERE "key"=?`, key).Scan(&existing); err != nil {
		if errors.Is(err, sql.ErrNoRows) && key == authorization.MemberSet {
			return nil
		}
		return err
	}
	id := uuid.NewString()
	stamp := o.service.datasetTimestamp(time.Now())
	result, err := tx.ExecContext(ctx, o.service.insertIfMissing(`INSERT INTO "authorization_permission_set_assignments"("id","subject_type","subject_id","permission_set_key","created_at","updated_at") VALUES (?,'user',?,?,?,?)`, "subject_type,subject_id,permission_set_key", "id"), id, user, key, stamp, stamp)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		if err := tx.QueryRowContext(ctx, `SELECT "id" FROM "authorization_permission_set_assignments" WHERE "subject_type"='user' AND "subject_id"=? AND "permission_set_key"=?`, user, key).Scan(&id); err != nil {
			return err
		}
		if !o.carried[trackedAssignment+"\x00"+id] {
			return nil
		}
	}
	return o.trackIdentityTx(ctx, tx, trackedAssignment, "id", id)
}

func (o *DatasetOperation) identityTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := o.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := requireLease(tx.ExecContext(ctx, `UPDATE "demo_mode_datasets" SET "updated_at"=`+o.service.leaseTimestamp()+` WHERE "id"=? AND "operation_id"=?`, o.service.datasetTimestamp(time.Now()), o.DatasetID, o.lease)); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (o *DatasetOperation) trackIdentityTx(ctx context.Context, tx *sql.Tx, collection, key, id string) error {
	insert := o.service.insertIfMissing(`INSERT INTO "demo_mode_records"("dataset_id","collection","record_id","key_field","ordinal","created_at") SELECT ?,?,?,?,COALESCE(MAX("ordinal"),0)+1,? FROM "demo_mode_records" tracked WHERE tracked."dataset_id"=?`, "dataset_id,collection,record_id", "demo_mode_records.record_id")
	_, err := tx.ExecContext(ctx, insert, o.DatasetID, collection, id, key, o.service.datasetTimestamp(time.Now()), o.DatasetID)
	return err
}

func (o *DatasetOperation) retireIdentities(ctx context.Context, tx *sql.Tx, keepCurrent bool) error {
	const current = `SELECT 1 FROM "demo_mode_records" WHERE "dataset_id"=? AND "collection"=? AND "record_id"=?`
	var droppedSets []string
	for record := range o.carried {
		collection, id, _ := strings.Cut(record, "\x00")
		if keepCurrent {
			var exists bool
			if err := tx.QueryRowContext(ctx, o.service.existsSQL(current), o.DatasetID, collection, id).Scan(&exists); err != nil {
				return err
			}
			if exists {
				continue
			}
		}
		switch collection {
		case trackedPermissionSet:
			droppedSets = append(droppedSets, id)
		case trackedAssignment:
			if _, err := tx.ExecContext(ctx, `DELETE FROM "authorization_permission_set_assignments" WHERE "id"=? AND NOT ("subject_type"='user' AND "subject_id"=?)`, id, o.ActorID); err != nil {
				return err
			}
		}
	}
	for _, key := range droppedSets {
		if _, err := tx.ExecContext(ctx, `DELETE FROM "authorization_permission_sets" WHERE "key"=? AND NOT EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" WHERE "permission_set_key"=?)`, key, key); err != nil {
			return err
		}
	}
	inactive := `SELECT a."user_id" FROM "demo_mode_accounts" a WHERE a."dataset_id"=? AND a."user_id"<>?`
	args := []any{o.DatasetID, o.ActorID}
	if keepCurrent {
		inactive += ` AND NOT EXISTS (SELECT 1 FROM "demo_mode_records" r WHERE r."dataset_id"=a."dataset_id" AND r."collection"=? AND r."record_id"=a."user_id")`
		args = append(args, trackedUser)
	}
	if revoke := o.service.RevokeCachedSessions; revoke != nil {
		rows, err := tx.QueryContext(ctx, inactive+` ORDER BY a."user_id"`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var userIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			userIDs = append(userIDs, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range userIDs {
			if err := revoke(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM "session" WHERE "user_id" IN (`+inactive+`)`, args...); err != nil {
		return err
	}
	stamp := o.service.datasetTimestamp(time.Now())
	_, err := tx.ExecContext(ctx, `UPDATE "user" SET "disabled_at"=?,"last_disabled_at"=?,"updated_at"=? WHERE "disabled_at" IS NULL AND "deleted_at" IS NULL AND "id" IN (`+inactive+`)`, append([]any{stamp, stamp, stamp}, args...)...)
	return err
}

func (o *DatasetOperation) readCarried(ctx context.Context) error {
	records, err := o.Records(ctx)
	if err != nil {
		return err
	}
	if o.carried == nil {
		o.carried = make(map[string]bool)
	}
	for _, record := range records {
		switch record.Collection {
		case trackedUser, trackedAssignment, trackedPermissionSet:
			o.carried[record.Collection+"\x00"+record.RecordID] = true
		}
	}
	return nil
}
