package chat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/agents/runs"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockmysql"
)

func chatDatabase(t *testing.T) *sql.DB {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	cfg := config.Database{Dialect: "sqlite", Filename: filepath.Join(root, "chat.sqlite")}
	if path := os.Getenv("NB_CHAT_TEST_MYSQL_DSN_FILE"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		opts, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
		if err != nil || opts.Net != "unix" {
			t.Fatal("expected a private MySQL test socket")
		}
		cfg = config.Database{Name: "main", Connections: map[string]map[string]any{"main": {"dialect": "mysql", "username": opts.User, "password": opts.Passwd, "socketPath": opts.Addr, "database": opts.DBName}}}
	}
	if pgHost := os.Getenv("NOCOBASE_CHAT_TEST_PG_HOST"); pgHost != "" && cfg.Dialect == "sqlite" {
		cfg = config.Database{Dialect: "postgres", Host: pgHost, Database: "postgres", Username: "nbparity"}
		admin, err := database.NewManager(cfg, root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { admin.Close() })
		connection, err := admin.Open(ctx, "main")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Database = "nb_chat_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := connection.ExecContext(ctx, "CREATE DATABASE "+cfg.Database+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := connection.ExecContext(ctx, "DROP DATABASE "+cfg.Database); err != nil {
				t.Error(err)
			}
		})
	}
	m, err := database.NewManager(cfg, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	db, err := m.Open(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if database.IsMySQL(db) {
		if _, err := stockmysql.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	} else if cfg.Dialect == "sqlite" {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

type streamRecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
	once    sync.Once
}

func (r *streamRecorder) Flush() {
	r.ResponseRecorder.Flush()
	r.once.Do(func() { close(r.flushed) })
}

func TestConversationHTTP(t *testing.T) {
	ctx := context.Background()
	db := chatDatabase(t)
	at := now()
	execute := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"chat-owner", "chat-share", "chat-inactive"} {
		execute(`INSERT INTO "user" (id,name,email,created_at,updated_at,disabled_at) VALUES (?,?,?,?,?,?)`, id, id, id+"@example.test", at, at, map[bool]any{true: at}[id == "chat-inactive"])
	}
	execute(`INSERT INTO ag_model_services (name,title,provider,models,created_at,updated_at) VALUES (?,?,?,?,?,?)`, "chat-fixture", "Chat fixture", "ollama", `[{"kind":"chat","value":"model","label":"Model"}]`, at, at)
	execute(`INSERT INTO ag_agents (id,name,owner_user_id,access,source,status,type,model_entries,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)`, roster.ChatAgentID("chat-fixture", "model"), "Chat fixture Model", "chat-owner", "everyone", "service", "enabled", "online", `[{"modelService":"chat-fixture","model":"model","effort":"high","webSearch":false}]`, at, at)
	execute(`INSERT INTO ag_agents (id,name,owner_user_id,access,source,status,type,model_entries,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)`, "chat-runner", "Chat runner", "chat-owner", "everyone", "runner", "enabled", "runner", `[{"tool":"claude","model":"local"}]`, at, at)
	execute(`INSERT INTO ag_runners (id,name,hostname,os,arch,version,protocol_version,tools,trust,owner_user_id,created_at,updated_at) VALUES ('chat-runtime','Chat runtime','local','linux','x64','1',1,?,'ownerOnly','chat-owner',?,?)`, `[{"kind":"claude","authenticated":true,"models":[{"id":"local"}]}]`, at, at)
	h := &host.Host{DB: db, Config: config.Config{Paths: config.Paths{Storage: t.TempDir()}, App: config.App{PublicBasePath: "/fixture"}}, Authz: authorization.New(db), Principal: func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("X-Actor")}, nil
	}}
	h.ResolveRun = func(r *http.Request) (string, authorization.Principal, []string, error) { return runs.ResolveRun(r, h) }
	mux := http.NewServeMux()
	options := Options{LinkKinds: map[string]LinkKind{"ticket": {Resolve: func(_ context.Context, _ *sql.DB, user, id string) (object, error) {
		if user == "chat-owner" && id == "t-1" {
			return object{"title": "Ticket"}, nil
		}
		return nil, nil
	}}}}
	if err := RegisterWithOptions(mux, h, options); err != nil {
		t.Fatal(err)
	}
	handler := apierror.ServeMux(mux)
	request := func(user, method, path, data string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/agents"+path, strings.NewReader(data))
		r.Header.Set("X-Actor", user)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		return w
	}
	view := func(w *httptest.ResponseRecorder) object {
		t.Helper()
		var payload object
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return obj(payload["data"])
	}
	owner, share := "chat-owner", "chat-share"
	pref := view(request(owner, "PATCH", "/chatPreferences", `{"runnerPreference":"personal"}`, 200))
	if pref["runnerPreference"] != "personal" {
		t.Fatalf("preferences = %v", pref)
	}
	const conversationBody = `{"agentId":"online","title":" Planning   notes ","selectedModel":{"modelService":"chat-fixture","model":"model"}}`
	unavailable := func() (string, error) { return "", errors.New("ID source unavailable") }
	h.GenerateID = unavailable
	request(owner, "POST", "/conversations", conversationBody, http.StatusInternalServerError)
	var conversations int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ag_conversations WHERE user_id=?`, owner).Scan(&conversations); err != nil || conversations != 0 {
		t.Fatalf("failed creation left %d conversations: %v", conversations, err)
	}
	h.GenerateID = func() (string, error) { return "700000000000000001", nil }
	online := view(request(owner, "POST", "/conversations", conversationBody, 201))
	if online["title"] != "Planning notes" || online["mode"] != "online" || online["id"] != "700000000000000001" {
		t.Fatalf("conversation = %v", online)
	}
	id := text(online["id"])
	path := "/conversations/" + id
	configView := view(request(owner, "GET", path+"/config", "", 200))
	if configView["thinking"] != "high" || configView["webSearch"] != false || configView["agentId"] != "online" {
		t.Fatalf("chat configuration = %v", configView)
	}
	configView = view(request(owner, "PATCH", path+"/config", `{"config":{"thinking":"minimal","webSearch":true}}`, 200))
	if configView["thinking"] != "minimal" || configView["webSearch"] != false {
		t.Fatalf("chat configuration override = %v", configView)
	}
	request(owner, "GET", path+"/events", "", 204)
	request(owner, "POST", path+"/approval", `{"messageId":"m","executionId":"e","approval":{"id":"a"}}`, 400)
	request(owner, "POST", path+"/approval", `{"messageId":"m","executionId":"e","approval":{"id":"a","approved":true}}`, 409)
	const linkBody = `{"kind":"ticket","targetId":"t-1"}`
	h.GenerateID = func() (string, error) { return "700000000000000002", nil }
	if linked := view(request(owner, "POST", path+"/links", linkBody, 201)); linked["id"] != "700000000000000002" {
		t.Fatalf("link = %v", linked)
	}
	h.GenerateID = unavailable
	if linked := view(request(owner, "POST", path+"/links", linkBody, 200)); linked["id"] != "700000000000000002" {
		t.Fatalf("repeated link = %v", linked)
	}
	h.GenerateID = nil
	request(owner, "POST", path+"/links", `{"kind":"ticket","targetId":"invisible"}`, 400)
	w := request(owner, "GET", path+"/shareCandidates", "", 200)
	if strings.Contains(w.Body.String(), "chat-inactive") || !strings.Contains(w.Body.String(), share) {
		t.Fatalf("share candidates: %s", w.Body.String())
	}
	uploadFile := func(name, content string) object {
		t.Helper()
		var upload bytes.Buffer
		multipartWriter := multipart.NewWriter(&upload)
		part, err := multipartWriter.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := multipartWriter.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/api/agents/chatAttachments", &upload)
		req.Header.Set("X-Actor", owner)
		req.Header.Set("Content-Type", multipartWriter.FormDataContentType())
		uploaded := httptest.NewRecorder()
		handler.ServeHTTP(uploaded, req)
		if uploaded.Code != 201 {
			t.Fatalf("upload = %d: %s", uploaded.Code, uploaded.Body.String())
		}
		return view(uploaded)
	}
	file := uploadFile("notes.txt", "private attachment")
	fid := text(file["id"])
	if !strings.HasPrefix(text(file["contentUrl"]), "/fixture/api/agents/") {
		t.Fatalf("attachment URL = %v", file["contentUrl"])
	}
	filePath := "/chatAttachments/" + fid + "/content"
	request(share, "GET", filePath, "", 404)
	s := &service{h: h, files: drive.New(h.Config, h.DB), active: map[string]*turn{}}
	assertDiscarded := func(file attachment) {
		t.Helper()
		disk, err := s.files.Use(file.Disk)
		if err != nil {
			t.Fatal(err)
		}
		content, err := disk.Open(file.Key)
		if err == nil {
			content.Close()
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected attachment %s to be discarded, got %v", file.ID, err)
		}
	}
	attached, err := findAttachment(ctx, db, fid)
	if err != nil {
		t.Fatal(err)
	}
	_, err = transact(ctx, db, func(tx *sql.Tx) (bool, error) {
		c, err := lockOwned(ctx, tx, id, owner)
		if err != nil {
			return false, err
		}
		files, err := attachFiles(ctx, tx, c, "chat-user-message", []string{fid})
		if err != nil {
			return false, err
		}
		seq, err := appendMessage(ctx, db, tx, c, "user", "chat-user-message", messageContent("user", "First input", nil), object{}, files, nil, "")
		if err != nil {
			return false, err
		}
		c.lastSeq = seq
		_, err = appendMessage(ctx, db, tx, c, "assistant", "chat-answer", messageContent("assistant", "Visible answer", nil), object{}, nil, nil, "")
		return err == nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	got := view(request(owner, "GET", "/conversationAttention", "", 200))
	if got["unread"] != float64(1) {
		t.Fatalf("attention = %v", got)
	}
	got = view(request(owner, "POST", path+"/markSeen", `{"seq":1}`, 200))
	if got["read"] != false {
		t.Fatalf("partial receipt = %v", got)
	}
	got = view(request(owner, "POST", path+"/markRead", "", 200))
	if got["read"] != true || got["seenSeq"] != float64(2) {
		t.Fatalf("read receipt = %v", got)
	}
	h.GenerateID = func() (string, error) { return "700000000000000003", nil }
	request(owner, "PUT", path+"/shares/"+share, "", 200)
	h.GenerateID = unavailable
	request(owner, "PUT", path+"/shares/"+share, "", 200)
	var shareID string
	if err := db.QueryRowContext(ctx, `SELECT id FROM ag_conversation_shares WHERE conversation_id=? AND user_id=?`, id, share).Scan(&shareID); err != nil || shareID != "700000000000000003" {
		t.Fatalf("share id = %q, %v", shareID, err)
	}
	h.GenerateID = nil
	got = view(request(share, "GET", path, "", 200))
	if obj(got["snapshot"])["cutoffSeq"] != float64(2) {
		t.Fatalf("snapshot = %v", got)
	}
	reqn := request(share, "GET", filePath, "", 200)
	if reqn.Body.String() != "private attachment" {
		t.Fatalf("shared download = %q", reqn.Body.String())
	}
	request(share, "PATCH", path, `{"title":"not allowed"}`, 404)
	execute(`INSERT INTO ag_conversation_messages (id,conversation_id,seq,role,content,search_text,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?)`, "chat-private", id, 3, "assistant", `{"type":"text","content":"Private answer"}`, "Private answer", at, at)
	execute("UPDATE ag_conversations SET last_seq=3 WHERE id=?", id)
	w = request(share, "GET", path+"/messages", "", 200)
	if strings.Contains(w.Body.String(), "Private answer") || !strings.Contains(w.Body.String(), "Visible answer") {
		t.Fatalf("snapshot messages = %s", w.Body.String())
	}
	request(owner, "DELETE", path+"/shares/"+share, "", 204)
	request(share, "GET", filePath, "", 404)
	request(owner, "PATCH", path, `{"archived":true}`, 200)
	if n, err := s.purgeArchived(ctx, 1, time.Now().Add(48*time.Hour)); n != 1 || err != nil {
		t.Fatalf("purge = %d, %v", n, err)
	}
	request(owner, "GET", path, "", 404)
	request(owner, "GET", filePath, "", 404)
	assertDiscarded(attached)
	unsentID := text(uploadFile("unsent.txt", "stale upload")["id"])
	unsentPath := "/chatAttachments/" + unsentID + "/content"
	request(owner, "GET", unsentPath, "", 200)
	unsent, err := findAttachment(ctx, db, unsentID)
	if err != nil {
		t.Fatal(err)
	}
	purgeTime := time.Now()
	execute("UPDATE ag_chat_attachments SET created_at=? WHERE id=?", stamp(purgeTime.Add(-48*time.Hour)), unsentID)
	fresh := "/chatAttachments/" + text(uploadFile("fresh.txt", "fresh upload")["id"])
	if err := s.purgeUnsent(ctx, purgeTime); err != nil {
		t.Fatal(err)
	}
	request(owner, "GET", unsentPath, "", 404)
	assertDiscarded(unsent)
	request(owner, "GET", fresh+"/content", "", 200)
	request(owner, "DELETE", fresh, "", 204)
	runner := view(request(owner, "POST", "/conversations", `{"agentId":"chat-runner"}`, 201))
	rid := text(runner["id"])
	runPath := "/conversations/" + rid
	other := view(request(owner, "POST", "/conversations", `{"agentId":"chat-runner"}`, 201))
	otherID := text(other["id"])
	type page struct {
		Data []object
		Meta map[string]string
	}
	readPage := func(path string) page {
		t.Helper()
		var p page
		if err := json.Unmarshal(request(owner, "GET", path, "", 200).Body.Bytes(), &p); err != nil || len(p.Data) != 1 {
			t.Fatalf("conversation page = %+v, %v", p, err)
		}
		return p
	}
	const listPath = "/conversations?pageSize=1"
	first := readPage(listPath)
	token := first.Meta["nextPageToken"]
	if token == "" {
		t.Fatal("conversation page omitted its cursor")
	}
	second := readPage(listPath + "&pageToken=" + url.QueryEscape(token))
	seen := map[string]bool{text(first.Data[0]["id"]): true, text(second.Data[0]["id"]): true}
	if !seen[rid] || !seen[otherID] {
		t.Fatalf("conversation cursor returned %v", seen)
	}
	request(owner, "DELETE", "/conversations/"+otherID, "", 204)
	const queuedBody = `{"message":{"id":"chat-queued","role":"user","parts":[{"type":"text","text":"Queue a task"}]}}`
	request(owner, "POST", runPath+"/queue", queuedBody, 400)
	h.GenerateID = unavailable
	const runnerInput = `{"message":{"id":"chat-initial","role":"user","parts":[{"type":"text","text":"Run a task"}]}}`
	request(owner, "POST", runPath+"/messages", runnerInput, http.StatusInternalServerError)
	var sequence atomic.Uint64
	h.GenerateID = func() (string, error) { return fmt.Sprint(700000000000000100 + sequence.Add(1)), nil }
	stream := &streamRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
	streamReq := httptest.NewRequest("POST", "/api/agents"+runPath+"/messages", strings.NewReader(runnerInput))
	streamReq.Header.Set("X-Actor", owner)
	streamDone := make(chan struct{})
	go func() { defer close(streamDone); handler.ServeHTTP(stream, streamReq) }()
	select {
	case <-stream.flushed:
	case <-streamDone:
		t.Fatalf("send = %d: %s", stream.Code, stream.Body.String())
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not open")
	}
	var runID string
	if err := db.QueryRowContext(ctx, "SELECT id FROM ag_runs WHERE subject_kind='conversation' AND subject_id=?", rid).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	execute("UPDATE ag_runs SET status='running',runner_id='chat-runtime',accepts_input=TRUE WHERE id=?", runID)
	runToken := "fgr_" + uuid.NewString()
	digest := sha256.Sum256([]byte(runToken))
	execute(`INSERT INTO ag_run_tokens (id,token_hash,run_id,runner_id,agent_id,actor_user_id,expires_at,created_at) VALUES ('chat-run-token',?,?,'chat-runtime','chat-runner',?,?,?)`, hex.EncodeToString(digest[:]), runID, owner, stamp(time.Now().Add(time.Hour)), at)
	var runUpload bytes.Buffer
	runWriter := multipart.NewWriter(&runUpload)
	part, err := runWriter.CreateFormFile("file", "result.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("runner attachment"))
	if err := runWriter.Close(); err != nil {
		t.Fatal(err)
	}
	runReq := httptest.NewRequest("POST", "/api/agents/chatAttachments", &runUpload)
	runReq.Header.Set("Content-Type", runWriter.FormDataContentType())
	runReq.Header.Set("X-Nocobase-Run-Token", runToken)
	runUploaded := httptest.NewRecorder()
	handler.ServeHTTP(runUploaded, runReq)
	if runUploaded.Code != 201 {
		t.Fatalf("runner attachment upload = %d: %s", runUploaded.Code, runUploaded.Body.String())
	}
	runFilePath := "/chatAttachments/" + text(view(runUploaded)["id"]) + "/content"
	readRunAttachment := func(want int) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/agents"+runFilePath, nil)
		req.Header.Set("X-Nocobase-Run-Token", runToken)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("runner attachment download = %d, want %d", w.Code, want)
		}
	}
	readRunAttachment(200)
	queued := view(request(owner, "POST", runPath+"/queue", queuedBody, 200))
	queuedMeta := obj(queued["metadata"])
	queuedID := text(queued["id"])
	if queuedMeta["queue"] != "queued" || queuedMeta["clientId"] != "chat-queued" || !strings.HasPrefix(queuedID, "7000000000000001") {
		t.Fatalf("queue = %v", queued)
	}
	duplicate := request(owner, "POST", runPath+"/queue", queuedBody, http.StatusBadRequest)
	if !strings.Contains(duplicate.Body.String(), "This message was already accepted.") {
		t.Fatalf("unexpected duplicate response: %s", duplicate.Body.String())
	}
	queuedPage := request(owner, "GET", runPath+"/messages?ids=chat-queued", "", 200)
	if !strings.Contains(queuedPage.Body.String(), queuedID) {
		t.Fatalf("client ID did not resolve to %s: %s", queuedID, queuedPage.Body.String())
	}
	request(owner, "POST", runPath+"/messages/chat-queued/withdraw", "", 204)
	execute(`INSERT INTO ag_run_events (id,run_id,seq,at,type,content,created_at) VALUES (?,?,?,?,?,?,?)`, "chat-run-event", runID, 1, at, "text", "Runner output", at)
	execute("UPDATE ag_runs SET status='completed', finished_at=? WHERE id=?", at, runID)
	readRunAttachment(401)
	select {
	case <-streamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not finish")
	}
	if stream.Code != 200 || !strings.Contains(stream.Body.String(), "Runner output") || !strings.Contains(stream.Body.String(), runFilePath) || !strings.Contains(stream.Body.String(), "[DONE]") {
		t.Fatalf("SSE reply = %d: %s", stream.Code, stream.Body.String())
	}
	var projectedID string
	if err := db.QueryRowContext(ctx, `SELECT id FROM ag_conversation_messages WHERE run_id=? AND run_event_seq=1`, runID).Scan(&projectedID); err != nil || !strings.HasPrefix(projectedID, "7000000000000001") {
		t.Fatalf("projected runner message id = %q, %v", projectedID, err)
	}
	w = request(owner, "GET", runPath+"/messages", "", 200)
	if !strings.Contains(w.Body.String(), "withdrawn") || !strings.Contains(w.Body.String(), "Runner output") {
		t.Fatalf("withdrawal = %s", w.Body.String())
	}
	request(owner, "DELETE", runPath, "", 204)
}

func TestNativeTurnPersistence(t *testing.T) {
	ctx := context.Background()
	db := chatDatabase(t)
	at := now()
	id := "native-persistence"
	if _, err := db.ExecContext(ctx, `INSERT INTO ag_conversations (id,user_id,mode,title_source,category,source,last_message_at,created_at,updated_at,model_service,model) VALUES (?,?,'online','auto','chat','panel',?,?,?,?,?)`, id, "chat-person", at, at, at, "test-model-service", "test-model"); err != nil {
		t.Fatal(err)
	}
	s := &service{h: &host.Host{DB: db}, active: map[string]*turn{}}
	var input sendInput
	input.Message.ID = "native-input"
	input.Message.Role = "user"
	input.Message.Parts = []textPart{{Type: "text", Text: "Start"}}
	admit := func() (conversation, error) {
		return transact(ctx, db, func(tx *sql.Tx) (conversation, error) {
			c, err := lockOwned(ctx, tx, id, "chat-person")
			if err != nil {
				return c, err
			}
			c, _, err = s.admitNative(ctx, tx, c, input, models.Selection{ProviderID: "test-model-service", ModelID: "test-model"}, "Start")
			return c, err
		})
	}
	generatorErr := errors.New("ID source unavailable")
	const executionID, answerID, usageID = "700000000000000011", "700000000000000012", "700000000000000013"
	ids := []string{executionID}
	s.h.GenerateID = func() (string, error) {
		if len(ids) == 0 {
			return "", generatorErr
		}
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}
	if _, err := admit(); !errors.Is(err, generatorErr) {
		t.Fatalf("admission error = %v", err)
	}
	var runCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ag_runs WHERE subject_id=?`, id).Scan(&runCount); err != nil || runCount != 0 {
		t.Fatalf("failed admission left %d runs: %v", runCount, err)
	}
	ids = []string{executionID, answerID}
	c, err := admit()
	if err != nil {
		t.Fatal(err)
	}
	result := nativeResult{text: "Saved reply", status: "completed", parts: []object{{"type": "text", "text": "Saved reply"}}, usage: models.Usage{InputTokens: 7, OutputTokens: 3}}
	if err := s.persistNative(ctx, c, result); !errors.Is(err, generatorErr) {
		t.Fatalf("usage generation error = %v", err)
	}
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM ag_runs WHERE id=?`, executionID).Scan(&status); err != nil || status != "running" {
		t.Fatalf("failed usage write changed run status to %q: %v", status, err)
	}
	var messages int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ag_conversation_messages WHERE conversation_id=? AND role='assistant'`, id).Scan(&messages); err != nil || messages != 0 {
		t.Fatalf("failed usage write saved %d assistant messages: %v", messages, err)
	}
	ids = []string{usageID}
	if err := s.persistNative(ctx, c, result); err != nil {
		t.Fatal(err)
	}
	var tokens int
	if err := db.QueryRowContext(ctx, `SELECT r.status,u.input_tokens FROM ag_runs r JOIN ag_run_usage u ON r.id=u.run_id WHERE r.id=? AND u.id=?`, executionID, usageID).Scan(&status, &tokens); err != nil || status != "completed" || tokens != 7 {
		t.Fatalf("run = %q, %d, %v", status, tokens, err)
	}
	if reply, err := findMessage(ctx, db, id, answerID); err != nil || reply.search != "Saved reply" {
		t.Fatalf("assistant message = %q, %v", reply.search, err)
	}
	s.h.GenerateID = nil
	input.Message.ID = "native-approval-input"
	c, err = transact(ctx, db, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, id, "chat-person")
		if err != nil {
			return c, err
		}
		c, _, err = s.admitNative(ctx, tx, c, input, models.Selection{ProviderID: "test-model-service", ModelID: "test-model"}, "Review")
		return c, err
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, call := onlineMetadata(c)
	pending := object{"id": "approval-fixture", "toolCallId": "call-fixture", "name": "fixture", "arguments": "{}"}
	part := object{"type": "dynamic-tool", "toolName": "fixture", "toolCallId": "call-fixture", "state": "approval-requested", "approval": object{"id": "approval-fixture"}, "input": object{}}
	if err := s.persistNative(ctx, c, nativeResult{status: "completed", pending: []object{pending}, parts: []object{part}}); err != nil {
		t.Fatal(err)
	}
	waiting, err := owned(ctx, db, id, "chat-person")
	if err != nil {
		t.Fatal(err)
	}
	if waiting.needs.String != "confirm" || !waiting.needsSeq.Valid {
		t.Fatalf("pending attention = %v, %v", waiting.needs, waiting.needsSeq)
	}
	if err := s.stopNative(ctx, waiting); err != nil {
		t.Fatal(err)
	}
	approvalMessage, err := findMessage(ctx, db, id, text(call["messageId"]))
	if err != nil {
		t.Fatal(err)
	}
	parts, _ := obj(jsonObject(approvalMessage.content)["original"])["parts"].([]any)
	if len(parts) != 2 || obj(parts[0])["state"] != "output-denied" {
		t.Fatalf("approval status = %v", approvalMessage.content)
	}
	if err := db.QueryRowContext(ctx, "SELECT status FROM ag_runs WHERE id=?", call["runId"]).Scan(&status); err != nil || status != "cancelled" {
		t.Fatalf("stopped run = %q, %v", status, err)
	}
}
