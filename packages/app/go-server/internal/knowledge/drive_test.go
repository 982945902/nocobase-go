package knowledge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
)

func TestKnowledgeDriveLifecycle(t *testing.T) {
	exerciseKnowledgeDrive(t, knowledgeDB(t, false))
}

func exerciseKnowledgeDrive(t *testing.T, db *sql.DB) {
	var mu sync.Mutex
	objects := make(map[string]string)
	gets := 0
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key, ok := strings.CutPrefix(req.URL.Path, "/kb-test/knowledge/")
		if !ok || !strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=fixture-key/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch req.Method {
		case http.MethodPut:
			if req.Header.Get("x-amz-acl") != "private" {
				t.Error("knowledge object must be private on its initial PUT")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			objects[key] = string(body)
		case http.MethodGet:
			gets++
			body, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			io.WriteString(w, body)
		case http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer cloud.Close()

	h := knowledgeHost(t, db)
	ctx := t.Context()
	sequence, failAt := int64(700000000000000000), int64(0)
	idFailure := errors.New("knowledge ID unavailable")
	h.GenerateID = func() (string, error) {
		sequence++
		if sequence == failAt {
			return "", idFailure
		}
		return strconv.FormatInt(sequence, 10), nil
	}
	root := t.TempDir()
	deployment := func(knowledgeDisk string) config.Config {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"knowledge": map[string]any{"disk": knowledgeDisk, "maxFileSize": 64},
			"drive": map[string]any{"default": "local", "disks": map[string]any{
				"local": map[string]any{"driver": "fs", "location": "filesystem", "visibility": "public"},
				"cloud": map[string]any{"driver": "s3", "region": "us-east-1", "bucket": "kb-test", "endpoint": cloud.URL, "forcePathStyle": true, "visibility": "public",
					"credentials": map[string]any{"accessKeyId": "fixture-key", "secretAccessKey": "fixture-secret"}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "config.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	h.Config = deployment("")
	if _, err := db.ExecContext(ctx, `INSERT INTO "config_entries"("path", "value", "updated_at") VALUES ('drive.default', '"cloud"', CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if database.IsOracle(db) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := db.ExecContext(ctx, `DELETE FROM "config_entries" WHERE "path"='drive.default'`); err != nil {
				t.Error(err)
			}
		})
	}
	h.Drive = drive.New(h.Config, db)
	if err := h.Drive.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	mount := func() *http.ServeMux {
		t.Helper()
		mux := http.NewServeMux()
		if err := RegisterWithOptions(mux, h, Options{Access: fixtureSpaceAccess{}}); err != nil {
			t.Fatal(err)
		}
		return mux
	}
	mux := mount()
	call := func(method, route, actor, contentType, byteRange string, body io.Reader, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/knowledge"+route, body)
		req.Header.Set("X-Actor", actor)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Range", byteRange)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s got %d, want %d: %s", method, route, w.Code, status, w.Body.String())
		}
		return w
	}
	data := func(w *httptest.ResponseRecorder) record {
		t.Helper()
		var envelope struct{ Data record }
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Data
	}
	upload := func(route, content string, fields map[string]string, status int) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for name, value := range fields {
			if err := form.WriteField(name, value); err != nil {
				t.Fatal(err)
			}
		}
		part, err := form.CreateFormFile("file", "notes.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, content); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		return call(http.MethodPost, route, "kb-owner", form.FormDataContentType(), "", &body, status)
	}
	storedFile := func(entry record) record {
		t.Helper()
		id := entry["file"].(map[string]any)["id"]
		row, err := one(ctx, db, "kb_files", `WHERE "id"=?`, id)
		if err != nil || row == nil {
			t.Fatalf("stored file %v: %v", id, err)
		}
		return row
	}

	const original = "This confidential file was stored on the default Drive disk."
	const owner = "kb-owner"
	doc := data(upload("/docs/upload", original, map[string]string{"scope": "default", "title": "First revision"}, 200))
	first := storedFile(doc)
	if doc["id"] != "700000000000000002" || uuid.Validate(str(first["id"])) != nil || first["key"] != "knowledge/"+str(first["id"])+".txt" {
		t.Fatalf("document and Drive identities: doc=%v file=%v", doc["id"], first)
	}
	if versionID := knowledgeJobString(t, db, `SELECT "id" FROM "kb_doc_versions" WHERE "doc_id"=? AND "version"=1`, doc["id"]); versionID != "700000000000000003" {
		t.Fatalf("first version ID = %q", versionID)
	}
	if chunkID := knowledgeJobString(t, db, `SELECT "id" FROM "kb_chunks" WHERE "doc_id"=? AND "ordinal"=0`, doc["id"]); chunkID != "700000000000000004" {
		t.Fatalf("first chunk ID = %q", chunkID)
	}
	digest := sha256.Sum256([]byte(original))
	if first["disk"] != "cloud" || first["sha256"] != hex.EncodeToString(digest[:]) || doc["content"] != original {
		t.Fatalf("cloud file metadata or extraction: %v, %v", first, doc)
	}
	route := "/docs/" + str(doc["id"])
	call(http.MethodPut, route+"/permissions", owner, "application/json", "", strings.NewReader(`{"mode":"custom","entries":[]}`), 200)
	mu.Lock()
	priorGets := gets
	mu.Unlock()
	call(http.MethodGet, route+"/file", "kb-reader", "", "", nil, 404)
	mu.Lock()
	unauthorizedRead := gets != priorGets
	mu.Unlock()
	if unauthorizedRead {
		t.Fatal("permission denial read bytes from Drive")
	}
	if w := call(http.MethodGet, route+"/file?download=true", owner, "", "bytes=0-3", nil, 206); w.Body.String() != "This" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("authorized cloud range download = %q %v", w.Body, w.Header())
	}
	upload("/docs/upload", strings.Repeat("x", 65), nil, 413)
	upload("/docs/upload", "The existing slug makes this fail after storage.", map[string]string{"scope": "default", "slug": str(doc["slug"])}, 409)
	failAt = sequence + 2
	upload("/docs/upload", "The version ID fails after the document insert.", map[string]string{"scope": "default", "slug": "failed-upload"}, 500)
	if count := knowledgeJobString(t, db, `SELECT COUNT(*) FROM "kb_files"`); count != "1" {
		t.Fatalf("failed upload left %s file rows, want 1", count)
	}
	if got := knowledgeJobString(t, db, `SELECT "id" FROM "kb_docs" WHERE "slug"='failed-upload'`); got != "" {
		t.Fatalf("failed upload left document %s", got)
	}
	mu.Lock()
	remaining := len(objects)
	mu.Unlock()
	if remaining != 1 {
		t.Fatalf("cloud upload validation and rollback left %d objects, want 1", remaining)
	}
	proposal := data(upload("/proposals/upload", "Rejected file proposal", map[string]string{"scope": "default", "kind": "create", "reason": "Check orphan cleanup", "title": "Proposal file"}, 200))
	proposed := storedFile(proposal)
	proposalRoute := "/proposals/" + str(proposal["id"])
	call(http.MethodGet, proposalRoute+"/file", "kb-reader", "", "", nil, 404)
	if w := call(http.MethodGet, proposalRoute+"/file", owner, "", "", nil, 200); w.Body.String() != "Rejected file proposal" {
		t.Fatalf("cloud proposal downloaded %q", w.Body)
	}
	call(http.MethodPost, proposalRoute+"/reject", owner, "application/json", "", strings.NewReader(`{}`), 200)

	permissions, err := h.Authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: owner})
	if err != nil {
		t.Fatal(err)
	}
	input := UploadTicketRequest{Kind: "create", Space: Space{Scope: "default"}, Reason: "Ticket rollback", Title: "Ticket upload", Filename: "ticket.txt"}
	failAt = sequence + 1
	if _, err := IssueUploadTicket(ctx, h, Options{}, permissions, authorization.Principal{}, "", input); !errors.Is(err, idFailure) {
		t.Fatalf("failed ticket issuance returned %v", err)
	}
	ticket, err := IssueUploadTicket(ctx, h, Options{}, permissions, authorization.Principal{}, "", input)
	if err != nil || ticket.ID != strconv.FormatInt(sequence, 10) {
		t.Fatalf("ticket ID = %q, error = %v", ticket.ID, err)
	}
	redeem := func(status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/knowledge/tickets/"+ticket.ID+"/redeem", strings.NewReader("A file submitted by ticket"))
		req.Header.Set("Authorization", "Bearer "+ticket.Token)
		req.Header.Set("Content-Type", "text/plain")
		out := httptest.NewRecorder()
		mux.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("redeem got %d, want %d: %s", out.Code, status, out.Body.String())
		}
		return out
	}
	failAt = sequence + 1
	redeem(500)
	mu.Lock()
	remaining = len(objects)
	mu.Unlock()
	if remaining != 2 {
		t.Fatalf("failed redemption left %d Drive objects, want 2", remaining)
	}
	if count := knowledgeJobString(t, db, `SELECT COUNT(*) FROM "kb_files"`); count != "2" {
		t.Fatalf("failed redemption left %s file rows, want 2", count)
	}
	ticketProposal := data(redeem(200))
	if ticketProposal["id"] != strconv.FormatInt(sequence, 10) || uuid.Validate(str(storedFile(ticketProposal)["id"])) != nil {
		t.Fatalf("ticket proposal identities: %v", ticketProposal)
	}
	redeem(401)

	h.Config = deployment("local")
	authz, err := authorization.NewWithRootSet(db, "knowledge-root")
	if err != nil {
		t.Fatal(err)
	}
	h.Authz = authz
	mux = mount()
	rootPath := filepath.Join(root, "filesystem")
	failAt = sequence + 2
	upload(route+"/replaceFile", "Replacement chunk ID fails.", map[string]string{"expectedVersion": "1"}, 500)
	entries, err := os.ReadDir(filepath.Join(rootPath, "knowledge"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed replacement left local objects: %v %v", entries, err)
	}
	if w := call(http.MethodGet, route+"/file", owner, "", "", nil, 200); w.Body.String() != original {
		t.Fatalf("failed replacement changed the current file: %q", w.Body)
	}
	updated := data(upload(route+"/replaceFile", "The current version lives on the filesystem.", map[string]string{"expectedVersion": "1"}, 200))
	second := storedFile(updated)
	if second["disk"] != "local" {
		t.Fatalf("knowledge.disk override selected %v", second["disk"])
	}
	object := filepath.Join(rootPath, filepath.FromSlash(str(second["key"])))
	if stat, err := os.Stat(object); err != nil || stat.Mode().Perm() != 0600 {
		t.Fatalf("filesystem upload permissions: %v (%v)", stat, err)
	}
	// The original Go handler wrote extensionless keys. A retained row still names that exact object.
	legacyKey := "knowledge/" + str(second["id"])
	if err := os.Rename(object, filepath.Join(rootPath, filepath.FromSlash(legacyKey))); err != nil {
		t.Fatal(err)
	}
	if _, err := set(ctx, db, "kb_files", `WHERE "id"=?`, record{"key": legacyKey}, second["id"]); err != nil {
		t.Fatal(err)
	}
	call(http.MethodGet, route+"/file", "kb-reader", "", "", nil, 404)
	call(http.MethodPut, route+"/permissions", owner, "application/json", "", strings.NewReader(`{"mode":"custom","entries":[{"subject":{"type":"user","id":"kb-reader"},"level":"read"}]}`), 200)
	if w := call(http.MethodGet, route+"/file", "kb-reader", "", "", nil, 200); w.Body.String() != updated["content"] {
		t.Fatalf("retained filesystem key downloaded %q", w.Body)
	}
	if w := call(http.MethodGet, route+"/file?version=1", owner, "", "", nil, 200); w.Body.String() != original {
		t.Fatalf("historical cloud version downloaded %q", w.Body)
	}

	if _, err := set(ctx, db, "kb_doc_versions", `WHERE "doc_id"=? AND "version"=1`, record{"parseStatus": "parsing", "content": ""}, doc["id"]); err != nil {
		t.Fatal(err)
	}
	if completed, err := ResumeFileIngestion(ctx, h, Options{}, 10); err != nil || completed != 1 {
		t.Fatalf("resume old cloud ingestion: %d %v", completed, err)
	}
	old, err := one(ctx, db, "kb_doc_versions", `WHERE "doc_id"=? AND "version"=1`, doc["id"])
	if err != nil || old["content"] != original || old["parseStatus"] != "ready" {
		t.Fatalf("old cloud ingestion result: %v %v", old, err)
	}
	if _, err := set(ctx, db, "kb_files", `WHERE "id"=?`, record{"createdAt": iso(time.Now().Add(-time.Hour))}, proposed["id"]); err != nil {
		t.Fatal(err)
	}
	if report, err := newService(h, Options{}).cleanupUploads(ctx, 0); err != nil || report["files"] != 1 {
		t.Fatalf("cleanup of old cloud disk: %v %v", report, err)
	}
	mu.Lock()
	remaining = len(objects)
	mu.Unlock()
	if remaining != 2 {
		t.Fatalf("cleanup left %d cloud objects, want the referenced document and ticket proposal", remaining)
	}
}
