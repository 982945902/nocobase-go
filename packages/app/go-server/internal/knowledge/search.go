package knowledge

import (
	"context"
	"math"
	"sort"
	"strings"

	"nocobase.local/server/internal/authorization"
)

const semanticProviderName = "knowledgeIndex"

type SearchSpace struct {
	ID            string
	Space         Space
	AllInheriting bool
	ACLKeys       []string
}
type SearchRank struct {
	ChunkID string
	Score   float64
}
type SearchCandidate struct{ ChunkID, Text string }
type SearchProvider interface {
	Name() string
	Search(context.Context, []SearchSpace, string, int) ([]SearchRank, error)
}
type RerankProvider interface {
	Rerank(context.Context, string, []SearchCandidate, int) ([]SearchRank, error)
}

type searchSpace struct {
	SearchSpace
	row       record
	inherited bool
	level     Level
}

func (r *request) searchSpaces() ([]searchSpace, error) {
	q := r.URL.Query()
	var refs []Space
	var rows []record
	scoped := q.Has("scope")
	if scoped {
		ref, err := r.queryScope()
		if err != nil {
			return nil, err
		}
		refs, err = r.scopeTree(ref)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			row, err := r.findSpace(ref)
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
	} else {
		if q.Get("scopeId") != "" {
			return nil, invalid("INVALID_SCOPE", "A non-empty owner requires a scope.")
		}
		var err error
		rows, err = read(r.ctx, r.db, "kb_spaces", `ORDER BY "scope","scope_id"`)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			refs = append(refs, refOf(row))
		}
	}
	out := []searchSpace{}
	for i, ref := range refs {
		ref, err := r.scope(ref.Scope, ref.ScopeID)
		if err != nil {
			if scoped {
				return nil, err
			}
			continue
		}
		level, err := r.rootAccess(ref)
		if err != nil {
			return nil, err
		}
		row := rows[i]
		var aclKeys []string
		if row != nil {
			nodes, err := read(r.ctx, r.db, "kb_docs", `WHERE "space_id"=? AND "acl_key"="id"`, row["id"])
			if err != nil {
				return nil, err
			}
			aclKeys = make([]string, 0, len(nodes))
			for _, node := range nodes {
				access, _, err := r.docAccess(node, row)
				if err != nil {
					return nil, err
				}
				if access >= Read {
					aclKeys = append(aclKeys, str(node["id"]))
				}
			}
		}
		if level < Read && len(aclKeys) == 0 {
			if scoped && i == 0 {
				return nil, failure(404, "SPACE_NOT_FOUND", "Knowledge space not found.")
			}
			continue
		}
		if row != nil {
			out = append(out, searchSpace{SearchSpace{str(row["id"]), ref, level >= Read, aclKeys}, row, scoped && i > 0, level})
		}
	}
	return out, nil
}

var likeEscapes = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func like(term string) string   { return "%" + likeEscapes.Replace(term) + "%" }
func placeholders(n int) string { return strings.TrimRight(strings.Repeat("?,", n), ",") }
func termsOf(q string) []string {
	seen := map[string]bool{}
	terms := make([]string, 0, 8)
	for _, term := range strings.Fields(strings.ToLower(q)) {
		if !seen[term] {
			terms = append(terms, term)
			seen[term] = true
		}
		if len(terms) == 8 {
			break
		}
	}
	return terms
}
func titleHolds(text string, terms []string) bool {
	text = strings.ToLower(text)
	for _, term := range terms {
		if !strings.Contains(text, term) {
			return false
		}
	}
	return len(terms) > 0
}
func excerpt(text string, terms []string) string {
	flat := strings.Join(strings.Fields(text), " ")
	lower := strings.ToLower(flat)
	index := -1
	for _, term := range terms {
		next := strings.Index(lower, term)
		if next >= 0 && (index < 0 || next < index) {
			index = next
		}
	}
	runes := []rune(flat)
	start, end := 0, min(len(runes), 120)
	if index >= 0 {
		at := len([]rune(lower[:index]))
		start, end = max(0, at-60), min(len(runes), at+60)
	}
	value := string(runes[start:end])
	if start > 0 {
		value = "…" + value
	}
	if end < len(runes) {
		value += "…"
	}
	return value
}

func (r *request) contains(spaces []searchSpace, terms []string) ([]SearchRank, error) {
	type hit struct {
		id, docID, updated string
		line               int
		title              bool
	}
	hits := []hit{}
	match := func(column string) string {
		return strings.TrimSuffix(strings.Repeat("lower("+column+") LIKE lower(?) ESCAPE '!' AND ", len(terms)), " AND ")
	}
	title := match(`d."title"`)
	text := match(`c."text"`)
	for _, space := range spaces {
		// The gate is applied before collecting candidates. A title-only match points to the first section.
		gate := `c."acl_key" IS NULL`
		if !space.AllInheriting {
			gate = "1=0"
		}
		if len(space.ACLKeys) > 0 {
			gate += ` OR c."acl_key" IN (` + placeholders(len(space.ACLKeys)) + ")"
		}
		args := make([]any, 0, 1+len(space.ACLKeys)+4*len(terms))
		for _, term := range terms {
			args = append(args, like(term))
		}
		args = append(args, space.ID)
		for _, key := range space.ACLKeys {
			args = append(args, key)
		}
		for range 3 {
			for _, term := range terms {
				args = append(args, like(term))
			}
		}
		sql := `SELECT c."id" AS chunk_id,d."id" AS doc_id,d."updated_at",c."line_start",CASE WHEN ` + title + ` THEN 1 ELSE 0 END AS title_match
    FROM "kb_chunks" c JOIN "kb_docs" d ON d."id"=c."doc_id" AND d."current_version"=c."version"
    WHERE c."space_id"=? AND (` + gate + `) AND d."archived_at" IS NULL AND
     ((` + text + `) OR (c."ordinal"=0 AND (` + title + `) AND NOT EXISTS (
       SELECT 1 FROM "kb_chunks" c2 WHERE c2."doc_id"=c."doc_id" AND c2."version"=c."version" AND ` + match(`c2."text"`) + `)))
    ORDER BY title_match DESC,d."updated_at" DESC,d."id",c."line_start",c."ordinal"` + limitRows(r.db, "500")
		rows, err := r.db.QueryContext(r.ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var item hit
			var t any
			var titleMatch int
			if err := rows.Scan(&item.id, &item.docID, &t, &item.line, &titleMatch); err != nil {
				rows.Close()
				return nil, err
			}
			item.updated = timeText(t)
			item.title = titleMatch == 1
			hits = append(hits, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.title != b.title {
			return a.title
		}
		if a.updated != b.updated {
			return a.updated > b.updated
		}
		if a.docID != b.docID {
			return a.docID < b.docID
		}
		return a.line < b.line
	})
	hits = hits[:min(len(hits), 500)]
	ranked := make([]SearchRank, len(hits))
	for i, item := range hits {
		ranked[i] = SearchRank{item.id, 1 / float64(i+1)}
	}
	return ranked, nil
}

func (r *request) search() error {
	q := r.URL.Query()
	explain := q.Get("explain") == "true"
	if explain && r.s.options.Index == nil {
		return semanticUnavailable()
	}
	recall, _ := r.s.h.Config.Setting("knowledge.recall").Value.(map[string]any)
	fallback := integer(recall["limit"])
	if fallback < 1 || fallback > 100 {
		fallback = 20
	}
	limit, err := parameter(q.Get("pageSize"), fallback, 1, 100)
	if err != nil {
		return err
	}
	spaces, err := r.searchSpaces()
	if err != nil {
		return err
	}
	query := strings.TrimSpace(q.Get("q"))
	output := []record{}
	if query == "" || len(spaces) == 0 {
		return r.json(200, output, record{})
	}
	if explain && !r.permissions.Can(r.ctx, authorization.ActionAccess("kb.indexing", "manage")) {
		explain = q.Has("scope") && spaces[0].level >= Manage && spaces[0].Space.Scope == q.Get("scope") && spaces[0].Space.ScopeID == q.Get("scopeId")
	}
	terms := termsOf(query)
	lexical, err := r.contains(spaces, terms)
	if err != nil {
		return err
	}
	scopes := make([]SearchSpace, len(spaces))
	bySpace := make(map[string]searchSpace, len(spaces))
	for i, space := range spaces {
		scopes[i] = space.SearchSpace
		bySpace[space.ID] = space
	}
	rankings := []struct {
		name  string
		ranks []SearchRank
	}{{"contains", lexical}}
	if provider, ok := r.s.options.Index.(SemanticSearchProvider); ok {
		if ranks, err := r.semanticSearch(provider, scopes, query, 500); err == nil {
			rankings = append(rankings, struct {
				name  string
				ranks []SearchRank
			}{semanticProviderName, ranks[:min(len(ranks), 500)]})
		}
	}
	for _, provider := range r.s.options.Search {
		if ranks, err := provider.Search(r.ctx, scopes, query, 500); err == nil {
			rankings = append(rankings, struct {
				name  string
				ranks []SearchRank
			}{provider.Name(), ranks[:min(len(ranks), 500)]})
		}
	}
	chunkIDs := map[string]struct{}{}
	for _, ranking := range rankings {
		for _, entry := range ranking.ranks {
			chunkIDs[entry.ChunkID] = struct{}{}
		}
	}
	chunks, err := r.searchRows("kb_chunks", chunkIDs)
	if err != nil {
		return err
	}
	docIDs := map[string]struct{}{}
	for _, chunk := range chunks {
		docIDs[str(chunk["docId"])] = struct{}{}
	}
	docs, err := r.searchRows("kb_docs", docIDs)
	if err != nil {
		return err
	}
	levels := map[string]Level{}
	type score struct {
		chunk, doc record
		score      float64
		reranked   any
		providers  []record
	}
	fused := []*score{}
	admitted := map[string]*score{}
	rejected := map[string]bool{}
	best := 0.0
	providerWeights, _ := recall["weights"].(map[string]any)
	for _, ranking := range rankings {
		seen := map[string]bool{}
		weight, ok := providerWeights[ranking.name].(float64)
		if !ok || weight < 0 {
			weight = 1
		}
		rank := 0
		for _, entry := range ranking.ranks {
			if seen[entry.ChunkID] || rejected[entry.ChunkID] || math.IsInf(entry.Score, 0) || math.IsNaN(entry.Score) {
				continue
			}
			seen[entry.ChunkID] = true
			found := admitted[entry.ChunkID]
			if found == nil {
				chunk := chunks[entry.ChunkID]
				docID := str(chunk["docId"])
				doc := docs[docID]
				space, known := bySpace[str(chunk["spaceId"])]
				if !known || doc == nil || doc["spaceId"] != space.ID || doc["archivedAt"] != nil || integer(doc["currentVersion"]) != integer(chunk["version"]) {
					rejected[entry.ChunkID] = true
					continue
				}
				level, cached := levels[docID]
				if !cached {
					level, _, err = r.docAccess(doc, space.row)
					if err != nil {
						return err
					}
					levels[docID] = level
				}
				if level < Read {
					rejected[entry.ChunkID] = true
					continue
				}
				found = &score{chunk: chunk, doc: doc}
				admitted[entry.ChunkID] = found
				fused = append(fused, found)
			}
			rank++
			found.score += weight / float64(60+rank)
			found.providers = append(found.providers, record{"name": ranking.name, "rank": rank, "score": entry.Score})
		}
		if rank > 0 {
			best += weight / 61
		}
	}
	minimum, _ := recall["minScore"].(float64)
	normalized := func(score float64) float64 {
		if best > 0 {
			return score / best
		}
		return 0
	}
	kept := fused[:0]
	for _, item := range fused {
		if normalized(item.score) >= minimum {
			kept = append(kept, item)
		}
	}
	fused = kept
	sort.SliceStable(fused, func(i, j int) bool { return fused[i].score > fused[j].score })
	if len(fused) > 0 && len(r.s.options.Rerank) > 0 {
		count := integer(recall["rerankCandidates"])
		if count < 1 || count > 50 {
			count = 50
		}
		candidates := make([]SearchCandidate, 0, min(count, len(fused)))
		candidatesByID := map[string]*score{}
		for _, item := range fused[:cap(candidates)] {
			id := str(item.chunk["id"])
			candidates = append(candidates, SearchCandidate{id, str(item.chunk["text"])})
			candidatesByID[id] = item
		}
		for _, reranker := range r.s.options.Rerank {
			ranks, err := reranker.Rerank(r.ctx, query, candidates, len(candidates))
			if err != nil {
				continue
			}
			ordered := make([]*score, 0, len(fused))
			for _, rank := range ranks {
				if item := candidatesByID[rank.ChunkID]; item != nil && item.reranked == nil && !math.IsInf(rank.Score, 0) && !math.IsNaN(rank.Score) {
					item.reranked = rank.Score
					ordered = append(ordered, item)
				}
			}
			if len(ordered) == 0 {
				continue
			}
			for _, item := range fused {
				if item.reranked == nil {
					ordered = append(ordered, item)
				}
			}
			fused = ordered
			break
		}
	}
	for _, item := range fused[:min(len(fused), limit)] {
		doc, chunk := item.doc, item.chunk
		space := bySpace[str(doc["spaceId"])]
		title, err := r.s.options.Access.SpaceTitle(r.ctx, space.Space)
		if err != nil {
			return err
		}
		parents, err := r.breadcrumbs(doc, space.row)
		if err != nil {
			return err
		}
		path := make([]any, 0, len(parents))
		for _, parent := range parents {
			path = append(path, parent["title"])
		}
		hit := record{"docId": doc["id"], "kind": doc["kind"], "slug": doc["slug"], "title": doc["title"], "version": doc["currentVersion"], "scope": space.Space.Scope, "scopeId": space.Space.ScopeID, "inherited": space.inherited, "folderPath": path, "spaceTitle": title, "headingPath": chunk["headingPath"], "anchor": chunk["anchor"], "lines": []any{chunk["lineStart"], chunk["lineEnd"]}, "excerpt": excerpt(str(chunk["text"]), terms), "titleMatch": titleHolds(str(doc["title"]), terms), "updatedAt": doc["updatedAt"], "score": item.score, "providers": item.providers, "reranked": item.reranked}
		if explain {
			ranks := make([]record, 0, len(item.providers))
			for _, rank := range item.providers {
				weight, ok := providerWeights[str(rank["name"])].(float64)
				if !ok || weight < 0 {
					weight = 1
				}
				ranks = append(ranks, record{"name": rank["name"], "rank": rank["rank"], "score": rank["score"], "weight": weight})
			}
			hit["explain"] = record{"normalized": normalized(item.score), "providers": ranks, "reranked": item.reranked}
		}
		output = append(output, hit)
	}
	return r.json(200, output, record{})
}

func (r *request) searchRows(table string, ids map[string]struct{}) (map[string]record, error) {
	output := make(map[string]record, len(ids))
	args := make([]any, 0, min(100, len(ids)))
	load := func() error {
		rows, err := read(r.ctx, r.db, table, `WHERE "id" IN (`+placeholders(len(args))+")", args...)
		if err != nil {
			return err
		}
		for _, row := range rows {
			output[str(row["id"])] = row
		}
		return nil
	}
	for id := range ids {
		args = append(args, id)
		if len(args) == 100 {
			if err := load(); err != nil {
				return nil, err
			}
			args = args[:0]
		}
	}
	if len(args) > 0 {
		if err := load(); err != nil {
			return nil, err
		}
	}
	return output, nil
}
