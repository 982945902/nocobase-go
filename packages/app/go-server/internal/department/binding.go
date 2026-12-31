package department

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
)

type Binding struct {
	DB         *sql.DB
	ACL        *authorization.Service
	Principal  func(*http.Request) (authorization.Principal, error)
	ResolveKey func(*http.Request) (*apikeys.Credential, error)
}

func (b *Binding) Permissions(r *http.Request, picker bool) (*authorization.Permissions, error) {
	return requestPermissions(r, b.Principal, b.ResolveKey, b.ACL, picker)
}
func BodyTooLarge(r *http.Request) error { return localizeError(r, failure("BODY_TOO_LARGE", nil)) }

func Lock(ctx context.Context, tx *sql.Tx) error {
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := tx.ExecContext(wait, `SELECT pg_advisory_xact_lock(hashtext('nocobase.department:directory'))`)
	if err != nil && ctx.Err() == nil && errors.Is(wait.Err(), context.DeadlineExceeded) {
		return failure("LOCK_TIMEOUT", nil)
	}
	return err
}

func (b *Binding) Accounts(ctx context.Context, tx *sql.Tx, policy authorization.RecordPolicy, raw json.RawMessage) (any, error) {
	var in struct {
		UserIDs                    []string
		Search, Status, Kind, Sort string
		Page, PageSize             int
	}
	if json.Unmarshal(raw, &in) != nil || in.Status != "enabled" || in.Kind != "person" || in.Sort != "" && in.Sort != "name" || in.Page < 0 || in.PageSize < 1 || in.PageSize > 1000 {
		return nil, errors.New("invalid department account query")
	}
	page := paging{max(in.Page, 1), in.PageSize}
	var where strings.Builder
	where.WriteString(` AND u."disabled_at" IS NULL`)
	var args []any
	if in.UserIDs != nil {
		where.WriteString(` AND u."id" IN (SELECT value FROM json_each(?))`)
		args = append(args, encodeIDs(in.UserIDs))
	}
	items, total, err := candidatePage(ctx, dialectConnection(b.DB, tx), policy, in.Search, page, &where, args)
	if err != nil {
		return nil, err
	}
	return object{"items": items, "page": max(in.Page, 1), "pageSize": in.PageSize, "total": total}, nil
}
func (b *Binding) ScopeRecords(ctx context.Context, name string, resolve func(string) ([]string, error)) (authorization.RecordLimit, error) {
	return scopeFromDirectory(ctx, b.DB, name, resolve)
}
