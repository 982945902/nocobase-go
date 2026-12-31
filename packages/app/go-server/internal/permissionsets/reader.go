package permissionsets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"nocobase.local/server/internal/authorization"
)

type Reader struct{ h *handler }

func NewReader(db *sql.DB, authz *authorization.Service, organization bool) *Reader {
	return &Reader{&handler{db: db, authz: authz, organization: organization}}
}
func (reader *Reader) Options(ctx context.Context, p *authorization.Permissions, editor bool) (map[string]any, error) {
	return reader.h.catalogue(ctx, p, false, false, editor)
}
func (reader *Reader) Read(ctx context.Context, p *authorization.Permissions, path string, input json.RawMessage) (any, error) {
	const base = "/authorization/permissionSets"
	var in struct {
		Op, Key, Type, ID, Search string
		Page, PageSize            int64
		IDs                       []string
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	h := reader.h
	switch path {
	case base:
		if in.Op == "list" && (in.Type == "") == (in.ID == "") {
			return h.querySets(ctx, in.Type, in.ID)
		}
		if in.Op == "protection" {
			return h.protection(ctx, h.db, in.Key)
		}
	case base + "/:key", base + "/:key/assignments":
		if in.Op == "get" {
			set, err := lookupSet(ctx, h.db, in.Key)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return set, err
		}
		if path == base+"/:key" && in.Op == "protection" {
			return h.protection(ctx, h.db, in.Key)
		}
		if path == base+"/:key/assignments" && in.Op == "assignments" {
			return queryAssignments(ctx, h.db, in.Key)
		}
	case base + "/subjects/:type", base + "/subjects/:type/resolve":
		if in.Op == "directory" {
			return h.directoryType(in.Type) == nil, nil
		}
		if path == base+"/subjects/:type" && in.Op == "subjects" {
			items, total, err := Directory(ctx, h.db, p, h.organization, in.Type, in.Search, in.Page, in.PageSize, nil)
			if err != nil {
				return nil, err
			}
			return map[string]any{"items": items, "total": total}, nil
		}
		if path == base+"/subjects/:type/resolve" && in.Op == "resolve" && in.IDs != nil {
			items, _, err := Directory(ctx, h.db, p, h.organization, in.Type, "", 0, 0, in.IDs)
			return items, err
		}
	}
	return nil, errors.New("unexpected permission set read")
}
