package knowledge

import (
	"encoding/json"
	"maps"
	"reflect"
	"strconv"
	"time"

	"github.com/google/uuid"
)

type indexWrite struct {
	operation, hash                       string
	input, settings, previous, generation record
	plan                                  *indexPlan
	stamp                                 string
	ids                                   []string
	staged                                *indexEdits
}

type indexEdits struct {
	Request    record
	Generation record
	Settings   record
	Updates    []struct{ Filter, Values record }
	Work       *struct{ Filter, Values record }
	Dispatch   string
}

func (w *indexWrite) begin(r *request, body []byte) (record, error) {
	action := "rebuild"
	if w.operation == "save" {
		action = "manage"
	}
	if !r.indexAllowed(action) || len(body) > 32<<10 || json.Unmarshal(body, &w.input) != nil {
		return nil, nil
	}
	id := str(w.input["requestId"])
	if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
		return nil, nil
	}
	p := r.permissions.Principal()
	prev, err := one(r.ctx, r.db, "kb_index_requests", "WHERE principal_type=? AND principal_id=? AND request_id=?", p.Type, p.ID, id)
	if err != nil {
		return nil, err
	}
	w.previous = prev
	if prev != nil {
		return record{"previous": prev}, nil
	}
	settings, err := r.indexRow()
	if err != nil || settings == nil {
		return nil, err
	}
	w.settings = settings
	w.stamp = now()
	view := record{"revision": revisionText(settings["revision"])}
	for _, k := range []string{"config", "configHash", "buildingGenerationId", "activeGenerationId"} {
		view[k] = settings[k]
	}
	stock, ok := r.s.options.Index.(*stockIndexer)
	result := record{"settings": view, "ready": !ok || stock.jobs, "stamp": w.stamp}
	result["provider"] = !ok || stock.embedding != nil
	config := settings["config"]
	switch w.operation {
	case "save":
		config = w.input["config"]
	case "retry":
		key := str(w.input["generationId"])
		if key == "" || key != settings["activeGenerationId"] && key != settings["buildingGenerationId"] {
			return result, nil
		}
		w.generation, err = one(r.ctx, r.db, "kb_index_generations", "WHERE id=?", key)
		if err != nil || w.generation == nil {
			return result, err
		}
		config = w.generation["config"]
		generation := record{"id": key, "config": config}
		for _, field := range []string{"configHash", "instanceKey", "type", "contractVersion", "resourceHash"} {
			generation[field] = w.generation[field]
		}
		result["generation"] = generation
	}
	if config == nil {
		return result, nil
	}
	c, err := parseIndexConfig(config)
	if err != nil {
		return result, nil
	}
	var plan indexPlan
	if planner, ok := r.s.options.Index.(indexPlanner); ok {
		plan, err = planner.plan(r.ctx, c)
	} else {
		var instances []IndexInstance
		instances, err = r.s.options.Index.Instances(r.ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range instances {
			if item.Key == c.Key && item.Available {
				plan.Type = item.Type
				break
			}
		}
		if plan.Type == "" {
			result["reason"] = "INDEXING_INSTANCE_UNKNOWN"
			return result, nil
		}
		if err = r.s.options.Index.Validate(r.ctx, c); err != nil {
			result["reason"] = "INDEXING_OPTIONS_INVALID"
			return result, nil
		}
		plan.Config = c
		plan.ConfigHash = canonicalHash(config)
		plan.ResourceHash = plan.ConfigHash
	}
	if err != nil {
		result["reason"], _ = indexFailure(err)
		return result, nil
	}
	w.plan = &plan
	result["identity"] = record{"hash": nilIfEmpty(plan.EmbeddingHash), "dimensions": plan.Dimension}
	return result, nil
}

func (w *indexWrite) call(r *request, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "indexRequestHash":
		var obj struct{ Text string }
		var val record
		if json.Unmarshal(raw, &obj) != nil || json.Unmarshal([]byte(obj.Text), &val) != nil || val["operation"] != w.operation {
			return nil, errReadScope
		}
		delete(val, "operation")
		if !reflect.DeepEqual(val, w.input) {
			return nil, errReadScope
		}
		w.hash = checksum(obj.Text)
		return w.hash, nil
	case "indexID":
		if len(w.ids) >= 2 || w.previous != nil || w.stamp == "" {
			return nil, errReadScope
		}
		id, err := r.persistentID()
		if err != nil {
			return nil, err
		}
		w.ids = append(w.ids, id)
		return id, nil
	case "indexStage":
		if w.staged != nil || w.previous != nil || json.Unmarshal(raw, &w.staged) != nil || w.staged == nil {
			return nil, errReadScope
		}
		return true, nil
	}
	return nil, errReadScope
}

func (w *indexWrite) finish(r *request, body string) error {
	var response struct{ Data record }
	if w.hash == "" || json.Unmarshal([]byte(body), &response) != nil {
		return errReadScope
	}
	receipt := response.Data
	if w.previous != nil {
		if w.previous["operation"] != w.operation || w.previous["payloadHash"] != w.hash || !reflect.DeepEqual(w.previous["receipt"], map[string]any(receipt)) {
			return errReadScope
		}
		return nil
	}
	e := w.staged
	s := w.settings
	revision := revisionText(s["revision"])
	if e == nil || len(w.ids) == 0 || w.input["expectedRevision"] != revision {
		return errReadScope
	}
	stamp, err := time.Parse(time.RFC3339Nano, w.stamp)
	if err != nil {
		return err
	}
	p := r.permissions.Principal()

	gen := s["buildingGenerationId"]
	if gen == nil {
		gen = s["activeGenerationId"]
	}
	var hash any
	if w.plan != nil {
		hash = w.plan.ConfigHash
	}
	enabled := w.plan != nil
	changed := w.operation != "save" || s["configHash"] != hash
	if w.operation == "retry" {
		gen = w.input["generationId"]
		if !enabled || w.generation == nil || gen != w.generation["id"] || w.generation["configHash"] != hash || w.generation["instanceKey"] != w.plan.Config.Key || w.generation["type"] != w.plan.Type || integer(w.generation["contractVersion"]) != 1 || w.generation["resourceHash"] != w.plan.ResourceHash || len(e.Updates) != 1 || e.Work == nil || e.Settings != nil || e.Generation != nil || len(w.ids) != 1 || e.Dispatch != gen {
			return errReadScope
		}
		if err := w.retry(r); err != nil {
			return err
		}
	} else if changed {
		n, err := strconv.ParseInt(revision, 10, 64)
		if err != nil || n == 1<<63-1 {
			return errReadScope
		}
		revision = strconv.FormatInt(n+1, 10)
		gen = nil
		if enabled {
			if len(w.ids) != 2 || e.Dispatch != w.ids[0] {
				return errReadScope
			}
			gen = w.ids[0]
		} else if len(w.ids) != 1 || e.Generation != nil || e.Dispatch != "" {
			return errReadScope
		}
		if err := w.replace(r, stamp, revision, gen); err != nil {
			return err
		}
	} else if len(w.ids) != 1 || e.Generation != nil || e.Settings != nil || len(e.Updates) != 0 || e.Dispatch != "" {
		return errReadScope
	}
	if w.operation != "retry" && e.Work != nil {
		return errReadScope
	}
	if !maps.Equal(receipt, record{"requestId": w.input["requestId"], "revision": revision, "changed": changed, "enabled": enabled, "generationId": gen, "acceptedAt": w.stamp}) {
		return errReadScope
	}

	want := record{"id": w.ids[len(w.ids)-1], "principalType": p.Type, "principalId": p.ID, "requestId": w.input["requestId"], "operation": w.operation, "payloadHash": w.hash, "receipt": map[string]any(receipt), "createdAt": w.stamp, "expiresAt": iso(stamp.Add(7 * 24 * time.Hour))}
	if !reflect.DeepEqual(e.Request, want) {
		return errReadScope
	}
	r.indexDirty = changed && enabled
	_, err = set(r.ctx, r.db, "kb_index_requests", "", e.Request)
	return err
}

func (w *indexWrite) replace(r *request, stamp time.Time, revision string, gen any) error {
	e, s := w.staged, w.settings
	p := r.permissions.Principal()
	expected := record{"config": nil, "configHash": nil, "buildingGenerationId": gen, "revision": revision, "updatedAt": w.stamp, "updatedByKind": p.Type, "updatedById": p.ID}
	retire := func(id any, state string) error {
		if id == nil {
			return nil
		}
		if len(e.Updates) == 0 {
			return errReadScope
		}
		op := e.Updates[0]
		e.Updates = e.Updates[1:]
		if !maps.Equal(op.Filter, record{"id": id}) || !maps.Equal(op.Values, record{"state": state, "retiredAt": w.stamp, "cleanupAfter": iso(stamp.Add(indexRetention)), "updatedAt": w.stamp}) {
			return errReadScope
		}
		_, err := set(r.ctx, r.db, "kb_index_generations", "WHERE id=?", op.Values, id)
		return err
	}
	if err := retire(s["buildingGenerationId"], "superseded"); err != nil {
		return err
	}
	if plan := w.plan; plan != nil {
		config := map[string]any{"version": float64(1), "key": plan.Config.Key, "options": plan.Config.Options}
		expected["config"], expected["configHash"] = config, plan.ConfigHash

		var dimension any
		if plan.Dimension != nil {
			dimension = float64(*plan.Dimension)
		}
		g := record{"id": gen, "configRevision": revision, "instanceKey": plan.Config.Key, "type": plan.Type, "contractVersion": float64(1), "config": config, "configHash": plan.ConfigHash, "resourceHash": plan.ResourceHash, "embeddingHash": nilIfEmpty(plan.EmbeddingHash), "dimension": dimension, "state": "queued", "scanCursor": nil, "scanComplete": false, "errorReason": nil, "errorMessage": nil, "createdAt": w.stamp, "updatedAt": w.stamp, "publishedAt": nil, "retiredAt": nil, "cleanupAfter": nil, "target": map[string]any{"resource": nil, "lifecycle": emptyIndexLifecycle()}}
		if !reflect.DeepEqual(g, e.Generation) {
			return errReadScope
		}
		if _, err := set(r.ctx, r.db, "kb_index_generations", "", e.Generation); err != nil {
			return err
		}
	} else {
		if err := retire(s["activeGenerationId"], "retired"); err != nil {
			return err
		}
		expected["activeGenerationId"] = nil
	}
	if len(e.Updates) != 0 || !reflect.DeepEqual(expected, e.Settings) {
		return errReadScope
	}
	_, err := set(r.ctx, r.db, "kb_indexing_settings", "WHERE id='global'", e.Settings)
	return err
}

func emptyIndexLifecycle() map[string]any {
	return map[string]any{"dispatchId": nil, "lastJobId": nil, "lastDispatchedAt": nil, "lastActivityAt": nil, "errorRetryable": nil}
}

func (w *indexWrite) retry(r *request) error {
	e, id := w.staged, w.generation["id"]
	op := e.Updates[0]
	state := "building"
	if id == w.settings["activeGenerationId"] {
		state = "active"
	}
	if !maps.Equal(op.Filter, record{"id": id}) || !reflect.DeepEqual(op.Values, record{"state": state, "errorReason": nil, "errorMessage": nil, "updatedAt": w.stamp, "target": map[string]any{"resource": nil, "lifecycle": emptyIndexLifecycle()}}) {
		return errReadScope
	}
	if !maps.Equal(e.Work.Filter, record{"generationId": id, "state": "failed"}) || !maps.Equal(e.Work.Values, record{"state": "pending", "dispatchId": nil, "lastJobId": nil, "lastDispatchedAt": nil, "lastActivityAt": nil, "errorRevision": nil, "errorRetryable": nil, "errorReason": nil, "errorMessage": nil, "updatedAt": w.stamp}) {
		return errReadScope
	}
	target, _ := w.generation["target"].(map[string]any)
	if target == nil {
		target = map[string]any{}
	}
	target["lifecycle"] = emptyIndexLifecycle()
	delete(target, "openLease")
	op.Values["target"] = target
	if target["openFailed"] == true {
		op.Values["state"] = "queued"
		op.Values["scanCursor"] = nil
	}
	if _, err := set(r.ctx, r.db, "kb_index_generations", "WHERE id=?", op.Values, id); err != nil {
		return err
	}
	_, err := set(r.ctx, r.db, "kb_index_work", "WHERE generation_id=? AND state='failed'", e.Work.Values, id)
	return err
}
