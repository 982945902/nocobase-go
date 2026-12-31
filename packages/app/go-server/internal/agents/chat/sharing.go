package chat

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"

	"nocobase.local/server/internal/database"
)

var kindPattern = regexp.MustCompile(`^[a-z][a-zA-Z0-9_-]{0,63}$`)

type link struct {
	id, conversation, kind, target, origin string
	at                                     database.UTCDateTime
}

func readLink(row scanner) (v link, err error) {
	err = row.Scan(&v.id, &v.conversation, &v.kind, &v.target, &v.origin, &v.at)
	return
}
func linkView(v link, kind LinkKind, view object) object {
	item := object{"id": v.id, "conversationId": v.conversation, "kind": v.kind, "targetId": v.target, "origin": v.origin, "createdAt": v.at, "view": nil}
	if view != nil {
		item["view"] = view
	}
	if kind.Title != nil {
		item["title"] = kind.Title
	}
	return item
}
func (s *service) links(ctx context.Context, c conversation) ([]object, error) {
	result := []object{}
	if len(s.options.LinkKinds) == 0 {
		return result, nil
	}
	rows, err := s.h.DB.QueryContext(ctx, `SELECT "id","conversation_id","kind","target_id","origin","created_at" FROM "ag_conversation_links" WHERE "conversation_id"=? ORDER BY "created_at","id"`+pageLimit(s.h.DB, "200"), c.id)
	if err != nil {
		return nil, err
	}
	var found []link
	for rows.Next() {
		v, err := readLink(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		found = append(found, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, v := range found {
		kind, ok := s.options.LinkKinds[v.kind]
		if !ok {
			continue
		}
		var view object
		if kind.Resolve != nil {
			view, err = kind.Resolve(ctx, s.h.DB, c.owner, v.target)
			if err != nil {
				return nil, err
			}
			if view == nil {
				continue
			}
		}
		result = append(result, linkView(v, kind, view))
	}
	return result, nil
}
func (s *service) listLinks(w http.ResponseWriter, r *http.Request, a actor) error {
	c, share, err := accessible(r.Context(), s.h.DB, queryID(r), a.id)
	if err != nil {
		return err
	}
	result := []object{}
	if share == nil {
		result, err = s.links(r.Context(), c)
		if err != nil {
			return err
		}
	}
	return response(w, 200, result, object{"total": len(result)})
}
func (s *service) tie(ctx context.Context, tx *sql.Tx, c conversation, kind, target string) (link, bool, error) {
	const selectLink = `SELECT "id","conversation_id","kind","target_id","origin","created_at" FROM "ag_conversation_links" WHERE "conversation_id"=? AND "kind"=? AND "target_id"=?`
	v, err := readLink(tx.QueryRowContext(ctx, selectLink, c.id, kind, target))
	if !errors.Is(err, sql.ErrNoRows) {
		return v, false, err
	}
	id, err := nextID(s.h)
	if err != nil {
		return link{}, false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "ag_conversation_links" ("id","conversation_id","kind","target_id","origin","created_by_id","created_at") VALUES (?,?,?,?,?,?,?)`, id, c.id, kind, target, "user", c.owner, now())
	if err != nil {
		return link{}, false, err
	}
	v, err = readLink(tx.QueryRowContext(ctx, selectLink, c.id, kind, target))
	return v, err == nil, err
}
func (s *service) createLink(w http.ResponseWriter, r *http.Request, a actor) error {
	var in struct {
		Kind   string `json:"kind"`
		Target string `json:"targetId"`
	}
	if err := body(w, r, &in); err != nil {
		return err
	}
	if !kindPattern.MatchString(in.Kind) || in.Target == "" || !length(in.Target, 255) {
		return invalid("Invalid link target.")
	}
	ctx := r.Context()
	id := queryID(r)
	if _, err := owned(ctx, s.h.DB, id, a.id); err != nil {
		return err
	}
	kind, ok := s.options.LinkKinds[in.Kind]
	if !ok {
		return invalid("Unknown conversation link kind.")
	}
	var view object
	if kind.Resolve != nil {
		var err error
		view, err = kind.Resolve(ctx, s.h.DB, a.id, in.Target)
		if err != nil {
			return err
		}
		if view == nil {
			return invalid("targetId names nothing you may see.")
		}
	}
	status := 200
	v, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (link, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return link{}, err
		}
		v, created, err := s.tie(ctx, tx, c, in.Kind, in.Target)
		if created {
			status = 201
		}
		return v, err
	})
	if err != nil {
		return err
	}
	if status == 201 {
		s.changed(ctx, a.id, id, nil)
	}
	return response(w, status, linkView(v, kind, view))
}
func (s *service) deleteLink(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := queryID(r)
	_, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		if _, err := lockOwned(ctx, tx, id, a.id); err != nil {
			return false, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM "ag_conversation_links" WHERE "conversation_id"=? AND "id"=?`, id, r.PathValue("linkId"))
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err == nil && n != 1 {
			err = missing("Link")
		}
		return n == 1, err
	})
	if err != nil {
		return err
	}
	s.changed(ctx, a.id, id, nil)
	return noContent(w)
}

const activePerson = `"kind"='person' AND "disabled_at" IS NULL AND "deleted_at" IS NULL`

func (s *service) shareCandidates(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	if _, err := owned(ctx, s.h.DB, queryID(r), a.id); err != nil {
		return err
	}
	rows, err := s.h.DB.QueryContext(ctx, `SELECT "id","name" FROM "user" WHERE `+activePerson+` AND "id"<>? ORDER BY "name","id"`, a.id)
	if err != nil {
		return err
	}
	defer rows.Close()
	result := []object{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		result = append(result, object{"id": id, "name": name})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return response(w, 200, result, object{"total": len(result)})
}
func shareView(user string, name any, cutoff int, at, updated database.UTCDateTime) object {
	return object{"userId": user, "name": name, "cutoffSeq": cutoff, "snapshotAt": at, "updatedAt": updated}
}
func (s *service) listShares(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := queryID(r)
	if _, err := owned(ctx, s.h.DB, id, a.id); err != nil {
		return err
	}
	rows, err := s.h.DB.QueryContext(ctx, `SELECT s."user_id",u."name",s."cutoff_seq",s."snapshot_at",s."updated_at" FROM "ag_conversation_shares" s LEFT JOIN "user" u ON u."id"=s."user_id" WHERE s."conversation_id"=? ORDER BY s."created_at",s."id"`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	result := []object{}
	for rows.Next() {
		var user string
		var at, updated database.UTCDateTime
		var name sql.NullString
		var cutoff int
		if err := rows.Scan(&user, &name, &cutoff, &at, &updated); err != nil {
			return err
		}
		result = append(result, shareView(user, nullable(name), cutoff, at, updated))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return response(w, 200, result, object{"total": len(result)})
}
func (s *service) grantShare(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id, user := queryID(r), r.PathValue("userId")
	v, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (object, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return nil, err
		}
		if user == a.id {
			return nil, invalid("Select an available application user.")
		}
		var name string
		err = tx.QueryRowContext(ctx, `SELECT "name" FROM "user" WHERE "id"=? AND `+activePerson, user).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, invalid("Select an available application user.")
		}
		if err != nil {
			return nil, err
		}
		cutoff := c.lastSeq
		runID, _, _, err := openRun(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if runID != "" {
			var first sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT MIN("seq") FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "run_id"=?`, id, runID).Scan(&first); err != nil {
				return nil, err
			}
			if first.Valid {
				cutoff = int(first.Int64) - 1
			} else {
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX("seq"),0) FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "run_id"<>?`, id, runID).Scan(&cutoff); err != nil {
					return nil, err
				}
			}
		}
		call := obj(obj(jsonObject(c.metadata)["onlineAgent"])["call"])
		if call["state"] == "running" || call["state"] == "waitingApproval" || call["closing"] == true {
			var first int
			err = tx.QueryRowContext(ctx, `SELECT "seq" FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "id"=?`, id, text(call["inputMessageId"])).Scan(&first)
			if errors.Is(err, sql.ErrNoRows) {
				first = 1
			} else if err != nil {
				return nil, err
			}
			cutoff = min(cutoff, first-1)
		}
		var old snapshot
		err = tx.QueryRowContext(ctx, `SELECT "cutoff_seq","snapshot_at","updated_at" FROM "ag_conversation_shares" WHERE "conversation_id"=? AND "user_id"=?`, id, user).Scan(&old.cutoff, &old.at, &old.updated)
		if err == nil && old.cutoff > cutoff {
			return shareView(user, name, old.cutoff, old.at, old.updated), nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		isNew := errors.Is(err, sql.ErrNoRows)
		at := c.createdAt
		err = tx.QueryRowContext(ctx, `SELECT "created_at" FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "seq"<=? ORDER BY "seq" DESC`, id, cutoff).Scan(&at)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		title := nullable(c.title)
		if cutoff < c.lastSeq && c.titleSource != "user" {
			var first sql.NullString
			err = tx.QueryRowContext(ctx, `SELECT "search_text" FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "role"='user' AND "seq"<=? ORDER BY "seq"`+pageLimit(s.h.DB, "1"), id, cutoff).Scan(&first)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			title = null(autoTitle(first.String))
		}
		updated := now()
		if isNew {
			shareID, generateErr := nextID(s.h)
			if generateErr != nil {
				return nil, generateErr
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO "ag_conversation_shares" ("id","conversation_id","user_id","cutoff_seq","snapshot_at","title","created_at","updated_at") VALUES (?,?,?,?,?,?,?,?)`, shareID, id, user, cutoff, at, title, updated, updated)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE "ag_conversation_shares" SET "cutoff_seq"=?,"snapshot_at"=?,"title"=?,"updated_at"=? WHERE "conversation_id"=? AND "user_id"=?`, cutoff, at, title, updated, id, user)
		}
		if err != nil {
			return nil, err
		}
		return shareView(user, name, cutoff, at, updated), nil
	})
	if err != nil {
		return err
	}
	return response(w, 200, v)
}
func (s *service) revokeShare(w http.ResponseWriter, r *http.Request, a actor) error {
	ctx := r.Context()
	id := queryID(r)
	_, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (bool, error) {
		if _, err := lockOwned(ctx, tx, id, a.id); err != nil {
			return false, err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM "ag_conversation_shares" WHERE "conversation_id"=? AND "user_id"=?`, id, r.PathValue("userId"))
		return true, err
	})
	if err != nil {
		return err
	}
	return noContent(w)
}
