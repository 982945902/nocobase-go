package tsroutes

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"

	"nocobase.local/server/internal/knowledge"
	"nocobase.local/server/internal/script"
)

//go:embed knowledge.js
var knowledgeModule string

type knowledgeRequest struct{}

func knowledgeCall(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	call, _ := ctx.Value(knowledgeRequest{}).(*knowledge.Invocation)
	if call == nil {
		return nil, errors.New("Knowledge read outside a request")
	}
	if method == "searchProviders" || method == "searchRerank" {
		pending, _ := ctx.Value(searchRequestKey{}).(*knowledgeRead)
		if pending == nil || pending.id != "" {
			return nil, errors.New("invalid knowledge search continuation")
		}
		pending.id = strconv.FormatUint(knowledgeReadID.Add(1), 10)
		pending.method, pending.raw = method, raw
		return json.Marshal(pending.id)
	}
	value, err := call.Call(ctx, method, raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

type searchRequestKey struct{}

var knowledgeReadID atomic.Uint64

type knowledgeRead struct {
	id, method string
	raw        json.RawMessage
}

func runKnowledgeSearch(ctx context.Context, call *knowledge.Invocation, invoke invokeScript, payload json.RawMessage) (out json.RawMessage, err error) {
	var pending knowledgeRead
	ctx = context.WithValue(ctx, searchRequestKey{}, &pending)
	defer func() {
		if pending.id != "" && !errors.Is(err, script.ErrPoisoned) && !errors.Is(err, script.ErrClosed) {
			data, _ := json.Marshal(map[string]any{"knowledgeResume": map[string]any{"id": pending.id, "cancel": true}})
			_, cancelErr := invoke(context.WithoutCancel(ctx), data)
			err = errors.Join(err, cancelErr)
		}
	}()
	out, err = invoke(ctx, payload)
	for pending.id != "" && err == nil {
		value, e := call.Call(ctx, pending.method, pending.raw)
		if e != nil {
			return nil, e
		}
		data, e := json.Marshal(map[string]any{"knowledgeResume": map[string]any{"id": pending.id, "value": value}})
		if e != nil {
			return nil, e
		}
		id := pending.id
		pending = knowledgeRead{}
		out, err = invoke(ctx, data)
		if err != nil && pending.id == "" {
			pending.id = id
		}
	}
	return out, err
}

func knowledgeIndexAdmin(path string) bool {
	switch path {
	case "/knowledge/indexingSettings", "/knowledge/indexingSettings/status", "/knowledge/indexingInstances", "/knowledge/embeddingModels", "/knowledge/indexingSettings/rebuild", "/knowledge/indexingSettings/retry":
		return true
	}
	return false
}

func validateKnowledge(spec manifest, o Options) error {
	if !o.InspectSubscriptions && (o.Knowledge == nil || o.Authorization == nil || !o.Authorization.Knowledge) {
		return errors.New("Knowledge host required")
	}
	paths := map[string]bool{
		"PUT /knowledge/indexingSettings": true,
		"POST /knowledge/indexingSettings/rebuild": true,
		"POST /knowledge/indexingSettings/retry": true,
		"GET /knowledge/indexingSettings": true,
		"GET /knowledge/indexingSettings/status": true,
		"GET /knowledge/indexingInstances": true,
		"GET /knowledge/embeddingModels": true,
		"GET /knowledge/capabilities": true,
		"GET /knowledge/proposals": true,
		"POST /knowledge/proposals": true,
		"POST /knowledge/proposals/upload": true,
		"GET /knowledge/proposals/:proposalId": true,
		"GET /knowledge/proposals/:proposalId/file": true,
		"POST /knowledge/proposals/:proposalId/accept": true,
		"POST /knowledge/proposals/:proposalId/reject": true,
		"POST /knowledge/proposals/:proposalId/withdraw": true,
		"GET /knowledge/subjects": true,
		"GET /knowledge/docs/:docId/permissions": true,
		"GET /knowledge/docs/:docId/access": true,
		"GET /knowledge/spaces": true,
		"GET /knowledge/search": true,
		"GET /knowledge/docs/:docId": true,
		"PATCH /knowledge/docs/:docId": true,
		"POST /knowledge/docs": true,
		"POST /knowledge/docs/upload": true,
		"POST /knowledge/docs/:docId/replaceFile": true,
		"POST /knowledge/docs/:docId/reparse": true,
		"GET /knowledge/docs/:docId/versions": true,
		"GET /knowledge/docs/:docId/versions/:version": true,
		"GET /knowledge/docs/:docId/file": true,
		"GET /knowledge/docs/:docId/index": true,
		"GET /knowledge/indexing": true,
		"GET /knowledge/chunking": true,
		"PUT /knowledge/chunking": true,
		"POST /knowledge/docs/:docId/reindex": true,
		"PUT /knowledge/docs/:docId/permissions": true,
		"POST /knowledge/docs/:docId/move": true,
		"POST /knowledge/docs/:docId/archive": true,
		"POST /knowledge/docs/:docId/restore": true,
		"POST /knowledge/tickets/:ticketId/redeem": true,
		"POST /knowledge/docs/:docId/verify": true,
	}
	for _, e := range spec.Routes {
		key := e.Method + " " + e.Path
		if !paths[key] || knowledgeIndexAdmin(e.Path) && (!e.Authz || !e.ScopedKeys) || e.Auth != (key != "POST /knowledge/tickets/:ticketId/redeem") || e.Scope != "api" || e.Repository != nil || e.StandaloneAuth {
			return errors.New("unauthorized Knowledge route")
		}
		delete(paths, key)
	}
	settings, _ := o.Config["knowledge"].(map[string]any)
	if settings["indexingEnabled"] == false {
		delete(paths, "PUT /knowledge/indexingSettings")
		delete(paths, "POST /knowledge/indexingSettings/rebuild")
		delete(paths, "POST /knowledge/indexingSettings/retry")
		delete(paths, "GET /knowledge/indexingSettings")
		delete(paths, "GET /knowledge/indexingSettings/status")
		delete(paths, "GET /knowledge/indexingInstances")
		delete(paths, "GET /knowledge/embeddingModels")
	}
	if settings["proposals"] == false {
		delete(paths, "POST /knowledge/tickets/:ticketId/redeem")
		delete(paths, "GET /knowledge/proposals")
		delete(paths, "POST /knowledge/proposals")
		delete(paths, "POST /knowledge/proposals/upload")
		delete(paths, "GET /knowledge/proposals/:proposalId")
		delete(paths, "GET /knowledge/proposals/:proposalId/file")
		delete(paths, "POST /knowledge/proposals/:proposalId/accept")
		delete(paths, "POST /knowledge/proposals/:proposalId/reject")
		delete(paths, "POST /knowledge/proposals/:proposalId/withdraw")
	}
	if len(paths) != 0 {
		return errors.New("incomplete Knowledge routes")
	}
	return nil
}
