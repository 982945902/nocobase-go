package knowledge

import (
	"context"
	"encoding/json"
	"math"
	"nocobase.local/server/internal/authorization"
	"strings"
)

type searchInvocation struct {
	ranked   bool
	reranked int
	scopes   []SearchSpace
	docs     map[string]record
	chunks   map[string]string
}

var searchDocFields = projection("kb_docs", strings.Fields("id spaceId aclKey title kind slug currentVersion updatedAt parentId"))
var searchChunkFields = projection("kb_chunks", strings.Fields("id docId spaceId aclKey version lineStart lineEnd anchor headingPath text"))
var searchMatchFields = projection("kb_chunks", strings.Fields("id docId version lineStart"))
var searchNodes = projection("kb_docs", strings.Fields("id spaceId parentId accessMode aclKey"))

func (v *Invocation) searchSnapshot(ctx context.Context, raw json.RawMessage) (any, error) {
	s, r := v.search, v.r
	if s.docs != nil {
		return nil, errReadScope
	}
	s.docs = map[string]record{}
	s.chunks = map[string]string{}
	var snapshot record
	if r.URL.Query().Has("scope") {
		value, err := v.treeSnapshot(ctx, raw)
		if err != nil || value == nil {
			return nil, err
		}
		snapshot = value.(record)
	} else {
		rows, err := readColumns(ctx, r.db, "kb_spaces", projection("kb_spaces", []string{"scope", "scopeId"}), "ORDER BY id")
		if err != nil {
			return nil, err
		}
		items := make([]record, 0, len(rows))
		for _, row := range rows {
			ref, known, err := r.s.options.Access.ResolveSpace(ctx, refOf(row))
			if err != nil {
				return nil, err
			}
			if !known {
				continue
			}
			item, err := v.treeSpace(ctx, ref, false)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		snapshot = v.snapshot(items)
	}
	names := []string{}
	if _, ok := r.s.options.Index.(SemanticSearchProvider); ok {
		names = append(names, semanticProviderName)
	}
	for _, p := range r.s.options.Search {
		names = append(names, p.Name())
	}
	snapshot["providers"] = names
	snapshot["rerankers"] = len(r.s.options.Rerank)
	snapshot["recall"], _ = r.s.h.Config.Setting("knowledge.recall").Value.(map[string]any)
	snapshot["mayExplain"] = r.URL.Query().Get("explain") == "true" && r.permissions.Can(ctx, authorization.ActionAccess("kb.indexing", "manage"))
	return snapshot, nil
}
func (v *Invocation) searchGates(space record, ref Space, docs []record, level Level) error {
	gate := SearchSpace{ID: str(space["id"]), Space: ref, AllInheriting: level >= Read}
	for _, doc := range docs {
		if doc["aclKey"] != doc["id"] {
			continue
		}
		l, _, err := v.r.docAccess(doc, space)
		if err != nil {
			return err
		}
		if l >= Read {
			gate.ACLKeys = append(gate.ACLKeys, str(doc["id"]))
		}
	}
	if gate.AllInheriting || len(gate.ACLKeys) > 0 {
		v.search.scopes = append(v.search.scopes, gate)
	}
	return nil
}

func (scope SearchSpace) gate(args []any) (string, []any) {
	parts := []string{}
	args = append(args, scope.ID)
	if scope.AllInheriting {
		parts = append(parts, "acl_key IS NULL")
	}
	if len(scope.ACLKeys) > 0 {
		parts = append(parts, "acl_key IN ("+placeholders(len(scope.ACLKeys))+")")
		for _, id := range scope.ACLKeys {
			args = append(args, id)
		}
	}
	return "(space_id=? AND (" + strings.Join(parts, " OR ") + "))", args
}

func (v *Invocation) searchRecords(ctx context.Context, raw json.RawMessage) (any, error) {
	s, r := v.search, v.r
	var in struct {
		Table              string
		Terms, IDs, DocIDs []string
	}
	if json.Unmarshal(raw, &in) != nil || len(in.Terms) > 8 || len(in.IDs) > 100 || len(in.DocIDs) > 500 {
		return nil, errReadScope
	}
	table, fields, column := "kb_docs", searchDocFields, "title"
	clauses := []string{"archived_at IS NULL"}
	switch in.Table {
	case "kbDocs":
		if len(in.DocIDs) > 0 {
			return nil, errReadScope
		}
	case "kbChunks":
		table, fields, column = "kb_chunks", searchChunkFields, "text"
		clauses = []string{"EXISTS (SELECT 1 FROM kb_docs d WHERE d.id=kb_chunks.doc_id AND d.space_id=kb_chunks.space_id AND d.archived_at IS NULL AND d.current_version=kb_chunks.version AND (d.acl_key=kb_chunks.acl_key OR (d.acl_key IS NULL AND kb_chunks.acl_key IS NULL)))"}
		if len(in.IDs) == 0 {
			fields = searchMatchFields
		}
	default:
		return nil, errReadScope
	}
	var gates []string
	var args []any
	for _, scope := range s.scopes {
		var gate string
		gate, args = scope.gate(args)
		gates = append(gates, gate)
	}
	if len(gates) == 0 {
		return []record{}, nil
	}
	clauses = append(clauses, "("+strings.Join(gates, " OR ")+")")
	switch {
	case len(in.IDs) > 0:
		clauses = append(clauses, "id IN ("+placeholders(len(in.IDs))+")")
		for _, id := range in.IDs {
			args = append(args, id)
		}
	case len(in.DocIDs) > 0:
		clauses = append(clauses, "ordinal=0 AND doc_id IN ("+placeholders(len(in.DocIDs))+")")
		for _, id := range in.DocIDs {
			if s.docs[id] == nil {
				return nil, errReadScope
			}
			args = append(args, id)
		}
	case len(in.Terms) > 0:
		for _, term := range in.Terms {
			if term == "" {
				return nil, errReadScope
			}
			clauses = append(clauses, "lower("+column+") LIKE lower(?) ESCAPE '!'")
			args = append(args, like(term))
		}
	default:
		return nil, errReadScope
	}
	rows, err := readColumns(ctx, r.db, table, fields, "WHERE "+strings.Join(clauses, " AND ")+limitRows(r.db, "500"), args...)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		id := str(row["id"])
		if table == "kb_docs" {
			s.docs[id] = row
		} else if len(in.IDs) > 0 && len(r.s.options.Rerank) > 0 {
			s.chunks[id] = str(row["text"])
		}
	}
	return rows, nil
}

func (v *Invocation) searchCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	s, r := v.search, v.r
	old := r.ctx
	r.ctx = ctx
	defer func() { r.ctx = old }()
	if method == "tree" || method == "searchAll" {
		return v.searchSnapshot(ctx, raw)
	}
	if s.docs == nil {
		return nil, errReadScope
	}
	if method == "searchRows" {
		return v.searchRecords(ctx, raw)
	}
	var input struct {
		ID           string
		Limit, Index int
		IDs          []string
	}
	if json.Unmarshal(raw, &input) != nil {
		return nil, errReadScope
	}
	q := r.URL.Query().Get("q")
	switch method {
	case "breadcrumbs":
		doc := s.docs[input.ID]
		if doc == nil {
			return nil, errReadScope
		}
		space, err := r.spaceByID(doc["spaceId"])
		if err != nil {
			return nil, err
		}
		if space == nil {
			return nil, errReadScope
		}
		return r.breadcrumbs(doc, space)
	case "searchProviders":
		if input.Limit < 1 || input.Limit > 200 || len(s.scopes) == 0 || s.ranked {
			return nil, errReadScope
		}
		s.ranked = true
		results := [][]record{}
		if semantic, ok := r.s.options.Index.(SemanticSearchProvider); ok {
			ranks, err := r.semanticSearch(semantic, s.scopes, q, input.Limit)
			results = append(results, rankRecords(ranks, input.Limit, err))
		}
		for _, provider := range r.s.options.Search {
			ranks, err := provider.Search(ctx, s.scopes, q, input.Limit)
			results = append(results, rankRecords(ranks, input.Limit, err))
		}
		return results, ctx.Err()
	case "searchRerank":
		if input.Index != s.reranked || input.Index >= len(r.s.options.Rerank) || len(input.IDs) == 0 || len(input.IDs) > 50 {
			return nil, errReadScope
		}
		candidates := make([]SearchCandidate, len(input.IDs))
		for i, id := range input.IDs {
			text, ok := s.chunks[id]
			if !ok {
				return nil, errReadScope
			}
			candidates[i] = SearchCandidate{id, text}
		}
		s.reranked++
		ranks, err := r.s.options.Rerank[input.Index].Rerank(ctx, q, candidates, len(candidates))
		return rankRecords(ranks, len(candidates), err), ctx.Err()
	}
	return nil, errReadScope
}
func rankRecords(ranks []SearchRank, limit int, err error) []record {
	if err != nil {
		return []record{}
	}
	rows := make([]record, 0, min(len(ranks), limit))
	for _, rank := range ranks {
		if !math.IsNaN(rank.Score) && !math.IsInf(rank.Score, 0) {
			rows = append(rows, record{"chunkId": rank.ChunkID, "score": rank.Score})
			if len(rows) == limit {
				break
			}
		}
	}
	return rows
}
