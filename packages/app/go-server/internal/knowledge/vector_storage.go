package knowledge

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const vectorMarker = "@nocobase/app-plugin-knowledge/indexing/v1"

type vectorTarget struct {
	instance                     stockInstance
	generation                   IndexGeneration
	name, entries, docs, control string
}

func (item stockInstance) target(g IndexGeneration) vectorTarget {
	prefix := "kb"
	if item.pg != nil {
		prefix = item.table
	}
	name := prefix + "_g_" + checksum(g.Namespace + ":" + g.ID)[:24]
	qualify := func(name string) string {
		if item.pg != nil {
			return quote(item.schema) + "." + quote(name)
		}
		return quote(name)
	}
	return vectorTarget{item, g, name, qualify(name), qualify(name + "_docs"), qualify("__kb_index_targets")}
}
func quote(value string) string { return `"` + strings.ReplaceAll(value, `"`, `""`) + `"` }

type vectorTx struct {
	*sql.Tx
	pg bool
}

func (tx vectorTx) bind(query string) string {
	if !tx.pg {
		return query
	}
	var result strings.Builder
	at := 0
	for index := 1; ; index++ {
		end := strings.IndexByte(query[at:], '?')
		if end < 0 {
			result.WriteString(query[at:])
			return result.String()
		}
		result.WriteString(query[at : at+end])
		result.WriteByte('$')
		result.WriteString(strconv.Itoa(index))
		at += end + 1
	}
}
func (tx vectorTx) exec(ctx context.Context, q string, args ...any) error {
	_, err := tx.ExecContext(ctx, tx.bind(q), args...)
	return err
}
func (tx vectorTx) row(ctx context.Context, q string, args ...any) *sql.Row {
	return tx.QueryRowContext(ctx, tx.bind(q), args...)
}
func (tx vectorTx) rows(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return tx.QueryContext(ctx, tx.bind(q), args...)
}

func (t vectorTarget) transaction(ctx context.Context, create bool, fn func(vectorTx) error) error {
	if t.instance.pg == nil {
		if create {
			if err := os.MkdirAll(filepath.Dir(t.instance.file), 0700); err != nil {
				return err
			}
			file, err := os.OpenFile(t.instance.file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err == nil {
				if err := file.Close(); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrExist) {
				return err
			}
		}
	}
	db, err := t.instance.open()
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(vectorTx{tx, t.instance.pg != nil}); err != nil {
		return err
	}
	return tx.Commit()
}

func (t vectorTarget) ensureControl(ctx context.Context, tx vectorTx) error {
	if tx.pg {
		if err := tx.exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(?,0))`, t.instance.schema+".__kb_index_targets"); err != nil {
			return err
		}
		var exists bool
		if err := tx.row(ctx, `SELECT to_regclass(?) IS NOT NULL`, t.control).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if err := tx.exec(ctx, `CREATE TABLE `+t.control+` ("namespace" varchar(64) NOT NULL,"generationId" varchar(64) NOT NULL,"identityHash" varchar(64) NOT NULL,"targetName" varchar(63) NOT NULL UNIQUE,"dimension" integer,"contractVersion" integer NOT NULL,"state" varchar(16) NOT NULL,"createdAt" timestamptz NOT NULL,"closedAt" timestamptz,PRIMARY KEY ("namespace","generationId"))`); err != nil {
				return err
			}
			if err := tx.exec(ctx, `COMMENT ON TABLE `+t.control+` IS '`+vectorMarker+`'`); err != nil {
				return err
			}
		}
		return t.verifyTable(ctx, tx, t.control)
	}
	return tx.exec(ctx, `CREATE TABLE IF NOT EXISTS `+t.control+` (namespace TEXT NOT NULL,generationId TEXT NOT NULL,identityHash TEXT NOT NULL,targetName TEXT NOT NULL UNIQUE,dimension INTEGER,contractVersion INTEGER NOT NULL,state TEXT NOT NULL,createdAt TEXT NOT NULL,closedAt TEXT,PRIMARY KEY(namespace,generationId))`)
}
func targetOwnership() error {
	return invalid("INDEXING_TARGET_OWNERSHIP_CONFLICT", "Knowledge index target ownership does not match.")
}
func (t vectorTarget) owner(ctx context.Context, tx vectorTx, lock bool) (dimension int, state string, err error) {
	suffix := ""
	if lock && tx.pg {
		suffix = " FOR UPDATE"
	}
	var identity, name string
	var contract int
	var axis sql.NullInt64
	g := t.generation
	err = tx.row(ctx, `SELECT "identityHash","targetName","dimension","contractVersion","state" FROM `+t.control+` WHERE "namespace"=? AND "generationId"=?`+suffix, g.Namespace, g.ID).Scan(&identity, &name, &axis, &contract, &state)
	if err != nil {
		return 0, "", err
	}
	if identity != g.ConfigHash || name != t.name || contract != 1 || axis.Int64 < 0 || axis.Int64 > 8192 || g.Dimension > 0 && axis.Valid && int(axis.Int64) != g.Dimension {
		return 0, "", targetOwnership()
	}
	return int(axis.Int64), state, nil
}
func (t vectorTarget) occupied(ctx context.Context, tx vectorTx) (bool, error) {
	var exists bool
	var err error
	if tx.pg {
		err = tx.row(ctx, `SELECT (to_regclass(?) IS NOT NULL OR to_regclass(?) IS NOT NULL)`, t.docs, t.entries).Scan(&exists)
	} else {
		err = tx.row(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name IN (?,?))`, t.name, t.name+"_docs").Scan(&exists)
	}
	return exists, err
}
func (t vectorTarget) verifyTable(ctx context.Context, tx vectorTx, name string) error {
	if tx.pg {
		var marker sql.NullString
		if err := tx.row(ctx, `SELECT obj_description(to_regclass(?),'pg_class')`, name).Scan(&marker); err != nil {
			return err
		}
		if marker.String != vectorMarker {
			return targetOwnership()
		}
		return nil
	}
	var query string
	unquoted := strings.Trim(name, `"`)
	if err := tx.row(ctx, `SELECT sql FROM sqlite_master WHERE name=? AND type='table'`, unquoted).Scan(&query); err != nil {
		return err
	}
	if !strings.HasPrefix(strings.ToUpper(query), "CREATE TABLE ") {
		return targetOwnership()
	}
	fields := []string{"docId", "revision", "snapshotHash", "deleted", "updatedAt"}
	if name == t.entries {
		fields = []string{"chunkId", "docId", "spaceId", "revision", "version", "ordinal", "contentHash", "gate", "embedding"}
	}
	rows, err := tx.rows(ctx, `PRAGMA table_info(`+name+`)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var cid, required, pk int
		var key, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &key, &typ, &required, &defaultValue, &pk); err != nil {
			return err
		}
		if i >= len(fields) || key != fields[i] || required != 1 || (pk != 0) != (i == 0) {
			return targetOwnership()
		}
		want := "TEXT"
		switch key {
		case "revision", "version", "ordinal", "deleted":
			want = "INTEGER"
		case "embedding":
			want = "BLOB"
		}
		if strings.ToUpper(typ) != want {
			return targetOwnership()
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if i != len(fields) {
		return targetOwnership()
	}
	return nil
}

func (t vectorTarget) createTables(ctx context.Context, tx vectorTx, axis int) error {
	if err := t.ensureControl(ctx, tx); err != nil {
		return err
	}
	g := t.generation
	dimension, state, err := t.owner(ctx, tx, true)
	if err == sql.ErrNoRows {
		occupied, err := t.occupied(ctx, tx)
		if err != nil {
			return err
		}
		if occupied {
			return targetOwnership()
		}
		if err := tx.exec(ctx, `INSERT INTO `+t.control+` ("namespace","generationId","identityHash","targetName","dimension","contractVersion","state","createdAt") VALUES (?,?,?,?,NULL,1,'open',?)`, g.Namespace, g.ID, g.ConfigHash, t.name, t.timestamp()); err != nil {
			return err
		}
		ddl := ` ("docId" TEXT PRIMARY KEY NOT NULL,"revision" INTEGER NOT NULL,"snapshotHash" TEXT NOT NULL,"deleted" INTEGER NOT NULL,"updatedAt" TEXT NOT NULL)`
		if tx.pg {
			ddl = ` ("docId" varchar(64) PRIMARY KEY,"revision" bigint NOT NULL,"snapshotHash" varchar(64) NOT NULL,"deleted" boolean NOT NULL,"updatedAt" timestamptz NOT NULL)`
		}
		if err := tx.exec(ctx, `CREATE TABLE `+t.docs+ddl); err != nil {
			return err
		}
		if tx.pg {
			if err := tx.exec(ctx, `COMMENT ON TABLE `+t.docs+` IS '`+vectorMarker+`'`); err != nil {
				return err
			}
		}
		state = "open"
	} else if err != nil {
		return err
	}
	if state != "open" {
		return targetOwnership()
	}
	if err := t.verifyTable(ctx, tx, t.docs); err != nil {
		return err
	}
	if dimension > 0 {
		if axis > 0 && dimension != axis {
			return invalid("INDEXING_DIMENSION_MISMATCH", "Indexing vector dimensions do not match.")
		}
		return t.verifyTable(ctx, tx, t.entries)
	}
	if axis == 0 {
		return nil
	}
	ddl := ` ("chunkId" TEXT PRIMARY KEY NOT NULL,"docId" TEXT NOT NULL,"spaceId" TEXT NOT NULL,"revision" INTEGER NOT NULL,"version" INTEGER NOT NULL,"ordinal" INTEGER NOT NULL,"contentHash" TEXT NOT NULL,"gate" TEXT NOT NULL,"embedding" BLOB NOT NULL)`
	if tx.pg {
		vectorSchema, err := vectorTypeSchema(ctx, tx)
		if err != nil {
			return err
		}
		ddl = ` ("chunkId" varchar(64) PRIMARY KEY,"docId" varchar(64) NOT NULL,"spaceId" varchar(64) NOT NULL,"revision" bigint NOT NULL,"version" integer NOT NULL,"ordinal" integer NOT NULL,"contentHash" varchar(64) NOT NULL,"gate" varchar(132) NOT NULL,"embedding" ` + quote(vectorSchema) + `.vector(` + strconv.Itoa(axis) + `) NOT NULL)`
	}
	if err := tx.exec(ctx, `CREATE TABLE `+t.entries+ddl); err != nil {
		return err
	}
	if tx.pg {
		if err := tx.exec(ctx, `COMMENT ON TABLE `+t.entries+` IS '`+vectorMarker+`'`); err != nil {
			return err
		}
	}
	if err := tx.exec(ctx, `CREATE INDEX `+quote(t.name+"_doc")+` ON `+t.entries+` ("docId")`); err != nil {
		return err
	}
	if err := tx.exec(ctx, `CREATE INDEX `+quote(t.name+"_scope")+` ON `+t.entries+` ("spaceId","gate")`); err != nil {
		return err
	}
	return tx.exec(ctx, `UPDATE `+t.control+` SET "dimension"=? WHERE "namespace"=? AND "generationId"=?`, axis, g.Namespace, g.ID)
}
func vectorTypeSchema(ctx context.Context, tx vectorTx) (string, error) {
	var schema string
	err := tx.row(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='vector'`).Scan(&schema)
	if err == sql.ErrNoRows {
		return "", invalid("INDEXING_UNAVAILABLE", "The pgvector extension is not installed on the configured database.")
	}
	return schema, err
}
func (t vectorTarget) timestamp() any {
	if t.instance.pg != nil {
		return time.Now().UTC()
	}
	return now()
}

func (s *stockIndexer) Open(ctx context.Context, g IndexGeneration) (map[string]any, int, error) {
	instance, plan, err := s.currentPlan(ctx, g)
	if err != nil {
		return nil, 0, err
	}
	axis := g.Dimension
	if axis == 0 && plan.Dimension != nil {
		axis = *plan.Dimension
	}
	target := instance.target(g)
	if err := target.transaction(ctx, true, func(tx vectorTx) error { return target.createTables(ctx, tx, axis) }); err != nil {
		return nil, 0, err
	}
	return record{"table": target.name}, axis, nil
}

func encodeVector(values []float32) []byte {
	raw := make([]byte, 4*len(values))
	for i, v := range values {
		binary.LittleEndian.PutUint32(raw[i*4:], math.Float32bits(v))
	}
	return raw
}
func decodeVector(raw []byte) []float32 {
	if len(raw)%4 != 0 || len(raw)/4 > 8192 {
		return nil
	}
	vector := make([]float32, len(raw)/4)
	for i := range vector {
		vector[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return vector
}

func (t vectorTarget) reusable(ctx context.Context, doc IndexDocument) (map[string][]float32, error) {
	vectors := map[string][]float32{}
	if doc.ForceEmbedding || len(doc.Chunks) == 0 {
		return vectors, nil
	}
	err := t.transaction(ctx, false, func(tx vectorTx) error {
		dimension, state, err := t.owner(ctx, tx, false)
		if err != nil {
			return err
		}
		if state != "open" {
			return targetOwnership()
		}
		if dimension == 0 {
			return nil
		}
		if err := t.verifyTable(ctx, tx, t.entries); err != nil {
			return err
		}
		vector := `"embedding"`
		if tx.pg {
			vector += `::text`
		}
		rows, err := tx.rows(ctx, `SELECT "contentHash",`+vector+` FROM `+t.entries+` WHERE "docId"=?`, doc.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var hash string
			var value []byte
			if err := rows.Scan(&hash, &value); err != nil {
				return err
			}
			vector := decodeVector(value)
			if tx.pg {
				vector = nil
				if err := json.Unmarshal(value, &vector); err != nil {
					return err
				}
			}
			if len(vector) == dimension {
				vectors[hash] = vector
			}
		}
		return rows.Err()
	})
	return vectors, err
}

func (s *stockIndexer) Replace(ctx context.Context, g IndexGeneration, doc IndexDocument) error {
	instance, plan, err := s.currentPlan(ctx, g)
	if err != nil {
		return err
	}
	target := instance.target(g)
	vectors, err := target.reusable(ctx, doc)
	if err != nil {
		return err
	}
	model, err := parseEmbedding(plan.Config, instance)
	if err != nil {
		return err
	}
	values, hashes := []string{}, []string{}
	queued := map[string]bool{}
	for _, chunk := range doc.Chunks {
		if vectors[chunk.Hash] == nil && !queued[chunk.Hash] {
			queued[chunk.Hash] = true
			hashes = append(hashes, chunk.Hash)
			values = append(values, chunk.Text)
		}
	}
	axis := g.Dimension
	for len(values) > 0 {
		batch := min(len(values), 16)
		output, err := s.embedding.embed(ctx, model, values[:batch], false)
		if err != nil {
			return err
		}
		for i, vector := range output {
			vectors[hashes[i]] = vector
		}
		values, hashes = values[batch:], hashes[batch:]
	}
	for _, vector := range vectors {
		if axis == 0 {
			axis = len(vector)
		}
		if axis != len(vector) {
			return invalid("INDEXING_DIMENSION_MISMATCH", "Indexing vector dimensions do not match.")
		}
	}
	return target.replace(ctx, doc, vectors, axis)
}

func (t vectorTarget) replace(ctx context.Context, doc IndexDocument, vectors map[string][]float32, axis int) error {
	items := make([]record, 0, len(doc.Chunks))
	for _, c := range doc.Chunks {
		items = append(items, record{"chunkId": c.ID, "docId": doc.ID, "spaceId": doc.SpaceID, "version": doc.Version, "ordinal": c.Ordinal, "contentHash": c.Hash, "gate": c.Gate})
	}
	hash := canonicalHash(record{"docId": doc.ID, "spaceId": doc.SpaceID, "revision": strconv.FormatInt(doc.Revision, 10), "deleted": doc.Deleted, "chunks": items})
	return t.transaction(ctx, false, func(tx vectorTx) error {
		if err := t.createTables(ctx, tx, axis); err != nil {
			return err
		}
		stored, state, err := t.owner(ctx, tx, true)
		if err != nil {
			return err
		}
		if state != "open" {
			return targetOwnership()
		}
		var previous int64
		var previousHash string
		err = tx.row(ctx, `SELECT "revision","snapshotHash" FROM `+t.docs+` WHERE "docId"=?`, doc.ID).Scan(&previous, &previousHash)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && previous >= doc.Revision {
			if previous == doc.Revision && hash != previousHash {
				return failure(409, "INDEXING_SNAPSHOT_CONFLICT", "Knowledge index snapshot does not match.")
			}
			return nil
		}
		if stored > 0 {
			if err := tx.exec(ctx, `DELETE FROM `+t.entries+` WHERE "docId"=?`, doc.ID); err != nil {
				return err
			}
			input := "?"
			if tx.pg {
				schema, err := vectorTypeSchema(ctx, tx)
				if err != nil {
					return err
				}
				input = `CAST(? AS ` + quote(schema) + `.vector)`
			}
			q := `INSERT INTO ` + t.entries + ` ("chunkId","docId","spaceId","revision","version","ordinal","contentHash","gate","embedding") VALUES (?,?,?,?,?,?,?,?,` + input + `)`
			stmt, err := tx.PrepareContext(ctx, tx.bind(q))
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, chunk := range doc.Chunks {
				vector := vectors[chunk.Hash]
				if len(vector) != stored {
					return invalid("INDEXING_DIMENSION_MISMATCH", "Indexing vector dimensions do not match.")
				}
				var value any
				if tx.pg {
					encoded, err := json.Marshal(vector)
					if err != nil {
						return err
					}
					value = string(encoded)
				} else {
					value = encodeVector(vector)
				}
				if _, err := stmt.ExecContext(ctx, chunk.ID, doc.ID, doc.SpaceID, doc.Revision, doc.Version, chunk.Ordinal, chunk.Hash, chunk.Gate, value); err != nil {
					return err
				}
			}
		}
		return tx.exec(ctx, `INSERT INTO `+t.docs+` ("docId","revision","snapshotHash","deleted","updatedAt") VALUES (?,?,?,?,?) ON CONFLICT("docId") DO UPDATE SET "revision"=excluded."revision","snapshotHash"=excluded."snapshotHash","deleted"=excluded."deleted","updatedAt"=excluded."updatedAt"`, doc.ID, doc.Revision, hash, doc.Deleted, t.timestamp())
	})
}

func (s *stockIndexer) Drop(ctx context.Context, g IndexGeneration) error {
	instance, err := s.resource(g)
	if err != nil {
		return err
	}
	t := instance.target(g)
	return t.transaction(ctx, true, func(tx vectorTx) error {
		if err := t.ensureControl(ctx, tx); err != nil {
			return err
		}
		axis, state, err := t.owner(ctx, tx, true)
		if err == sql.ErrNoRows {
			occupied, err := t.occupied(ctx, tx)
			if err != nil {
				return err
			}
			if occupied {
				return targetOwnership()
			}
			return tx.exec(ctx, `INSERT INTO `+t.control+` ("namespace","generationId","identityHash","targetName","dimension","contractVersion","state","createdAt","closedAt") VALUES (?,?,?,?,NULL,1,'closed',?,?)`, g.Namespace, g.ID, g.ConfigHash, t.name, t.timestamp(), t.timestamp())
		}
		if err != nil {
			return err
		}
		if state == "closed" {
			return nil
		}
		if state != "open" {
			return targetOwnership()
		}
		if axis > 0 {
			if err := t.verifyTable(ctx, tx, t.entries); err != nil {
				return err
			}
			if err := tx.exec(ctx, `DROP TABLE `+t.entries); err != nil {
				return err
			}
		}
		if err := t.verifyTable(ctx, tx, t.docs); err != nil {
			return err
		}
		if err := tx.exec(ctx, `DROP TABLE `+t.docs); err != nil {
			return err
		}
		return tx.exec(ctx, `UPDATE `+t.control+` SET "state"='closed',"closedAt"=? WHERE "namespace"=? AND "generationId"=?`, t.timestamp(), g.Namespace, g.ID)
	})
}

func (s *stockIndexer) indexDimension(ctx context.Context, g IndexGeneration) (int, error) {
	instance, err := s.resource(g)
	if err != nil {
		return 0, err
	}
	target := instance.target(g)
	dimension := 0
	err = target.transaction(ctx, false, func(tx vectorTx) error {
		var err error
		dimension, _, err = target.owner(ctx, tx, false)
		return err
	})
	return dimension, err
}

func (s *stockIndexer) SearchIndex(ctx context.Context, g IndexGeneration, spaces []SearchSpace, query string, limit int) ([]SearchRank, error) {
	if !s.jobs {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	instance, plan, err := s.currentPlan(ctx, g)
	if err != nil {
		return nil, err
	}
	target := instance.target(g)
	var entries bool
	err = target.transaction(ctx, false, func(tx vectorTx) error {
		dimension, state, err := target.owner(ctx, tx, false)
		if err != nil {
			return err
		}
		if state != "open" {
			return targetOwnership()
		}
		if dimension == 0 {
			return nil
		}
		return tx.row(ctx, `SELECT EXISTS(SELECT 1 FROM `+target.entries+`)`).Scan(&entries)
	})
	if err != nil || !entries {
		return nil, err
	}
	model, err := parseEmbedding(plan.Config, instance)
	if err != nil {
		return nil, err
	}
	vectors, err := s.embedding.embed(ctx, model, []string{query}, true)
	if err != nil {
		return nil, err
	}
	return target.search(ctx, spaces, vectors[0], limit)
}

func rankOrder(a, b SearchRank) bool {
	return a.Score > b.Score || a.Score == b.Score && a.ChunkID < b.ChunkID
}

type rankHeap []SearchRank

func (h rankHeap) Len() int           { return len(h) }
func (h rankHeap) Less(i, j int) bool { return rankOrder(h[j], h[i]) }
func (h rankHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *rankHeap) Push(v any)        { *h = append(*h, v.(SearchRank)) }
func (h *rankHeap) Pop() any          { last := len(*h) - 1; item := (*h)[last]; *h = (*h)[:last]; return item }
func (h *rankHeap) offer(rank SearchRank, limit int) {
	if len(*h) < limit {
		heap.Push(h, rank)
	} else if rankOrder(rank, (*h)[0]) {
		(*h)[0] = rank
		heap.Fix(h, 0)
	}
}

func (t vectorTarget) search(ctx context.Context, spaces []SearchSpace, query []float32, limit int) ([]SearchRank, error) {
	if limit < 1 || len(spaces) == 0 {
		return nil, nil
	}
	ranked := make(rankHeap, 0, limit)
	err := t.transaction(ctx, false, func(tx vectorTx) error {
		dimension, state, err := t.owner(ctx, tx, false)
		if err != nil {
			return err
		}
		if state != "open" {
			return targetOwnership()
		}
		if dimension == 0 {
			return nil
		}
		if len(query) != dimension {
			return invalid("INDEXING_DIMENSION_MISMATCH", "Indexing vector dimensions do not match.")
		}
		if err := t.verifyTable(ctx, tx, t.entries); err != nil {
			return err
		}
		var queryNorm float64
		for _, value := range query {
			queryNorm += float64(value) * float64(value)
		}
		var pgType string
		var encoded []byte
		if tx.pg {
			pgType, err = vectorTypeSchema(ctx, tx)
			if err != nil {
				return err
			}
			encoded, err = json.Marshal(query)
			if err != nil {
				return err
			}
		}
		for _, scope := range spaces {
			gates := make([]any, 0, len(scope.ACLKeys)+1)
			if scope.AllInheriting {
				gates = append(gates, "space:"+scope.ID)
			}
			for _, key := range scope.ACLKeys {
				gates = append(gates, "node:"+key)
			}
			for len(gates) > 0 {
				n := min(len(gates), 200)
				where := ` WHERE "spaceId"=? AND "gate" IN (` + placeholders(n) + `)`
				args := []any{scope.ID}
				args = append(args, gates[:n]...)
				gates = gates[n:]
				if tx.pg {
					q := `SELECT "chunkId",1-("embedding" OPERATOR(` + quote(pgType) + `.<=>) CAST(? AS ` + quote(pgType) + `.vector)) AS score FROM ` + t.entries + where + ` ORDER BY score DESC,"chunkId" LIMIT ?`
					rows, err := tx.rows(ctx, q, append(append([]any{string(encoded)}, args...), limit)...)
					if err != nil {
						return err
					}
					err = scanRanks(rows, &ranked, limit)
					if err != nil {
						return err
					}
				} else {
					rows, err := tx.rows(ctx, `SELECT "chunkId","embedding" FROM `+t.entries+where, args...)
					if err != nil {
						return err
					}
					err = scanCosine(rows, query, queryNorm, &ranked, limit)
					if err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(ranked, func(i, j int) bool { return rankOrder(ranked[i], ranked[j]) })
	return ranked, nil
}
func scanRanks(rows *sql.Rows, ranks *rankHeap, limit int) error {
	defer rows.Close()
	for rows.Next() {
		var rank SearchRank
		if err := rows.Scan(&rank.ChunkID, &rank.Score); err != nil {
			return err
		}
		if !math.IsNaN(rank.Score) {
			ranks.offer(rank, limit)
		}
	}
	return rows.Err()
}
func scanCosine(rows *sql.Rows, query []float32, queryNorm float64, ranks *rankHeap, limit int) error {
	defer rows.Close()
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		if len(raw) != len(query)*4 {
			return errors.New("invalid stored embedding dimensions")
		}
		var norm, dot float64
		for i, value := range query {
			v := float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:])))
			norm += v * v
			dot += v * float64(value)
		}
		if norm > 0 && queryNorm > 0 {
			score := dot / math.Sqrt(norm*queryNorm)
			if !math.IsNaN(score) {
				ranks.offer(SearchRank{id, score}, limit)
			}
		}
	}
	return rows.Err()
}

var _ SemanticIndexer = (*stockIndexer)(nil)
var _ SemanticSearchProvider = (*stockIndexer)(nil)
