package knowledge

import (
	"database/sql"
	"net/http"
	"strings"

	"nocobase.local/server/internal/authorization"
)

func (r *request) openIndexAdmin(path string) (*Invocation, string, error) {
	if r.s.options.Index == nil {
		return nil, "", errReadScope
	}
	if err := r.authenticate(NoAccess, false); err != nil {
		return nil, "", err
	}
	v := &Invocation{r: r}
	if r.Method != http.MethodGet {
		operation := "save"
		if r.Method == http.MethodPost {
			operation = strings.TrimPrefix(path, "/knowledge/indexingSettings/")
		}
		v.adminWrite = &indexWrite{operation: operation}
		return v, r.id, nil
	}
	if !r.indexAllowed("read") {
		return v, r.id, nil
	}
	var err error
	switch path {
	case "/knowledge/indexingInstances":
		v.adminData = record{}
	case "/knowledge/embeddingModels":
		var models []EmbeddingService
		models, err = r.s.options.Index.EmbeddingModels(r.ctx)
		stock, ok := r.s.options.Index.(*stockIndexer)
		v.adminData = record{"models": models, "provider": !ok || stock.embedding != nil}
	default:
		v.adminData, err = r.indexSnapshot(path == "/knowledge/indexingSettings/status")
	}
	return v, r.id, err
}

func (r *request) indexSnapshot(status bool) (record, error) {
	tx, err := r.s.h.DB.BeginTx(r.ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	settings, err := one(r.ctx, tx, "kb_indexing_settings", "WHERE id='global'")
	if err != nil || settings == nil {
		return nil, err
	}
	row := record{"revision": revisionText(settings["revision"]), "updatedAt": settings["updatedAt"], "config": settings["config"]}
	out := record{"settings": row}
	if !status {
		return out, tx.Commit()
	}

	stock, isStock := r.s.options.Index.(*stockIndexer)
	out["ready"] = !isStock || stock.jobs
	generations := map[string]record{}
	out["generations"] = generations
	var observed record
	for _, key := range []string{"activeGenerationId", "buildingGenerationId"} {
		id := settings[key]
		row[key] = id
		if id == nil {
			continue
		}
		g, err := one(r.ctx, tx, "kb_index_generations", "WHERE id=?", id)
		if err != nil {
			return nil, err
		}
		if g == nil {
			continue
		}
		if observed == nil {
			observed = g
		}
		item := record{"configRevision": revisionText(g["configRevision"])}
		for _, k := range strings.Fields("id state type instanceKey scanComplete dimension createdAt publishedAt cleanupAfter errorReason") {
			item[k] = g[k]
		}
		groups, err := r.indexGroups(tx, id)
		if err != nil {
			return nil, err
		}
		item["groups"] = groups
		generations[str(id)] = item
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if isStock && stock.jobs && observed != nil && settings["config"] != nil {
		g, err := indexGeneration(settings, observed)
		if err != nil {
			return nil, err
		}
		if _, _, err = stock.currentPlan(r.ctx, g); err != nil {
			out["dependencyReason"], _ = indexFailure(err)
		}
	}
	return out, nil
}

func (r *request) indexGroups(tx *sql.Tx, id any) ([]record, error) {
	rows, err := tx.QueryContext(r.ctx, `SELECT CASE WHEN state='running' THEN 'pending' ELSE state END AS work_state, count(*), coalesce(sum(total_chunks),0), coalesce(sum(prepared_chunks),0), min(error_reason) FROM kb_index_work WHERE generation_id=? GROUP BY 1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := []record{}
	for rows.Next() {
		var state string
		var total, chunks, prepared int64
		var reason *string
		if err = rows.Scan(&state, &total, &chunks, &prepared, &reason); err != nil {
			return nil, err
		}
		groups = append(groups, record{"state": state, "total": total, "chunks": chunks, "prepared": prepared, "errorReason": reason})
	}
	return groups, rows.Err()
}

func (v *Invocation) IndexPermissions() *authorization.Permissions { return v.r.permissions }
