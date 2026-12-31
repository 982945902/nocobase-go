package knowledge

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

type chunkRunner func(context.Context, *Invocation, any, any) error

func (b *Binding) RunRechunk(ctx context.Context, invoke chunkRunner, logger *slog.Logger) {
	for ctx.Err() == nil {
		spaces, err := readColumns(ctx, b.service.h.DB, "kb_spaces", projection("kb_spaces", strings.Fields("id settings updatedAt")), "ORDER BY id")
		for _, space := range spaces {
			if ctx.Err() != nil {
				return
			}
			settings, _ := space["settings"].(map[string]any)
			if settings["rechunk"] != true {
				continue
			}
			if e := b.rechunkSpace(ctx, space, invoke); e != nil {
				err = e
			}
		}
		if err != nil && ctx.Err() == nil && logger != nil {
			logger.ErrorContext(ctx, "Knowledge rechunking incomplete", "cause", fmt.Sprintf("%T", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-b.service.rechunk:
		}
	}
}

func (b *Binding) rechunkSpace(ctx context.Context, space record, invoke chunkRunner) error {
	id := str(space["id"])
	r := &request{s: b.service, ctx: ctx, db: b.service.h.DB}
	docs, err := readColumns(ctx, r.db, "kb_docs", projection("kb_docs", []string{"id"}), "WHERE space_id=? AND kind<>'folder' ORDER BY id", id)
	if err != nil {
		return err
	}
	stale := false
	current := func() (record, error) {
		row, err := r.spaceByID(id)
		if err != nil {
			return nil, err
		}
		settings, _ := row["settings"].(map[string]any)
		stale = settings["rechunk"] != true || row["updatedAt"] != space["updatedAt"]
		return row, nil
	}
	var failure error
	for _, doc := range docs {
		err = r.transact(func() error {
			row, e := current()
			if e != nil || stale {
				return e
			}
			return r.rechunkDoc(row, str(doc["id"]), invoke)
		})
		if stale || ctx.Err() != nil {
			return err
		}
		if err != nil {
			failure = err
		} else if r.indexDirty && r.s.indexJobs != nil {
			r.s.indexJobs.dispatch(ctx)
		}
	}
	if failure != nil {
		return failure
	}
	return r.transact(func() error {
		row, err := current()
		if err != nil || stale {
			return err
		}
		settings := row["settings"].(map[string]any)
		delete(settings, "rechunk")
		_, err = set(r.ctx, r.db, "kb_spaces", "WHERE id=?", record{"settings": settings, "updatedAt": now()}, id)
		if err != nil {
			return err
		}
		r.changed(id, "", "")
		return nil
	})
}

var priorChunks = projection("kb_chunks", strings.Fields("ordinal hash lineStart lineEnd headingPath"))

func (r *request) rechunkDoc(space record, id string, invoke chunkRunner) error {
	doc, err := r.findDoc(id)
	if err != nil || doc == nil || doc["spaceId"] != space["id"] || doc["kind"] == "folder" {
		return err
	}
	n := integer(doc["currentVersion"])
	version, err := r.findVersion(id, n)
	if err != nil || version == nil {
		return err
	}
	content := str(version["content"])
	if version["fileId"] != nil && version["parseStatus"] != "ready" {
		content = ""
	}
	existing, err := readColumns(r.ctx, r.db, "kb_chunks", priorChunks, "WHERE doc_id=? ORDER BY ordinal", id)
	if err != nil {
		return err
	}
	w := &docMutation{action: "rechunk", revision: &revisionWrite{}, stamp: now()}
	v := &Invocation{r: r, mutation: w, state: docState{doc: doc, space: space}}
	input := record{"doc": record{"id": id, "kind": doc["kind"], "currentVersion": n, "spaceId": space["id"], "aclKey": doc["aclKey"]}, "current": record{"content": content, "parseStatus": version["parseStatus"], "fileId": version["fileId"]}, "space": space, "prior": existing, "defaultChunking": r.chunkDefaults()}
	var p revisionPlan
	if err := invoke(r.ctx, v, input, &p); err != nil {
		return err
	}
	if p.ID != id || p.Versioned || p.Changed || p.Version != nil || len(p.Values) != 0 || p.Replaced != p.Indexed || len(w.revision.ids) != len(p.Chunks) {
		return errReadScope
	}
	if !p.Replaced {
		if len(p.Chunks) != 0 {
			return errReadScope
		}
		return nil
	}
	return v.storeChunks(&p, doc, content, w.revision.ids, float64(n))
}
