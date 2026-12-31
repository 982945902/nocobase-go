package application

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresFilePlugin(t *testing.T) {
	const (
		origin = "http://localhost:13000"
		api    = "/main/api/"
		public = "/main/uploads/attachments/"
	)
	diskRoot := t.TempDir()
	cfg, password := stagePostgresPlugins(t, fmt.Sprintf(`{"drive":{"default":"local","disks":{"local":{"driver":"fs","location":%q,"visibility":"private"}}}}`, diskRoot), "app-plugin-file-example")
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pluginDir := filepath.Join(cfg.Paths.Code, "runtime", "plugins", "@nocobase", "app-plugin-file-example")
	_, err := os.Stat(filepath.Join(pluginDir, "routes.js"))
	check(err)
	if _, err := os.Stat(filepath.Join(pluginDir, "repository.js")); !os.IsNotExist(err) {
		t.Fatalf("unexpected file repository fallback: %v", err)
	}
	app, err := Start(ctx, cfg)
	check(err)
	defer func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	send := pluginRequests(t, &app)
	request := func(cookies pluginSession, method, path, contentType, accept string, body io.Reader, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, origin+path, body).WithContext(ctx)
		if len(cookies) != 0 {
			r.Header.Set("Origin", origin)
			for _, cookie := range cookies {
				r.AddCookie(cookie)
			}
		}
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		if strings.HasSuffix(path, "/updateOne") || strings.HasSuffix(path, "/deleteOne") {
			r.Header.Set("Idempotency-Key", strconv.FormatInt(time.Now().UnixMilli(), 10)+"."+uuid.NewString())
		}
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	type record struct {
		ID, Disk, Key, Filename, Ext, MimeType, ContentURL string
		Size                                               int
	}
	type uploadResponse struct {
		Data struct {
			Record  record
			Records []record
		}
	}
	type filePart struct {
		field, filename, mimeType, content string
	}
	upload := func(cookies pluginSession, route string, want int, reason string, parts ...filePart) uploadResponse {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for _, part := range parts {
			if part.filename == "" {
				check(form.WriteField(part.field, part.content))
				continue
			}
			header := textproto.MIMEHeader{}
			header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, part.field, part.filename))
			header.Set("Content-Type", part.mimeType)
			writer, err := form.CreatePart(header)
			check(err)
			_, err = io.WriteString(writer, part.content)
			check(err)
		}
		check(form.Close())
		w := request(cookies, http.MethodPost, api+route, form.FormDataContentType(), "", &body, want)
		var result uploadResponse
		if want == http.StatusCreated {
			check(json.Unmarshal(w.Body.Bytes(), &result))
		}
		if reason != "" {
			var failure struct{ Error struct{ Reason string } }
			check(json.Unmarshal(w.Body.Bytes(), &failure))
			if failure.Error.Reason != reason {
				t.Fatalf("%s: got error %q, want %q: %s", route, failure.Error.Reason, reason, w.Body)
			}
		}
		return result
	}

	// The anonymous request has both the wrong media type and an invalid body.
	unread := strings.NewReader("must not be read")
	request(nil, http.MethodPost, api+"attachments/uploadOne", "multipart/form-data; boundary=example", "", unread, 401)
	if unread.Len() != len("must not be read") {
		t.Fatal("multipart body read before authentication")
	}
	request(nil, http.MethodPost, api+"attachments/uploadOne", "text/plain", "", strings.NewReader("broken"), 401)
	send(nil, "POST", "attachments/findMany", `{}`, 401, nil)
	signIn := func() pluginSession {
		t.Helper()
		return send(nil, "POST", "auth/sign-in/username", fmt.Sprintf(`{"username":"testroot","password":%q}`, password), 200, nil)
	}
	owner := signIn()
	request(owner, http.MethodPost, api+"attachments/uploadOne", "text/plain", "", strings.NewReader("broken"), 415)
	request(owner, http.MethodPost, api+"attachments/uploadMany", "multipart/form-data; boundary=broken", "", strings.NewReader("broken"), 400)
	first := filePart{"file", "readme.TXT", "text/plain", "hello files\n"}
	second := filePart{"file", "payload.bin", "application/octet-stream", "\x00\x01\xff"}
	upload(owner, "attachments/uploadOne", 400, "INVALID_FILE", filePart{"other", first.filename, first.mimeType, first.content})
	upload(owner, "attachments/uploadOne", 400, "INVALID_FILE", first, second)
	upload(owner, "attachments/uploadMany", 400, "INVALID_FILES", first, filePart{"file", "", "", "text instead of a file"})

	post := func(route, body string, out any) {
		t.Helper()
		w := request(owner, "POST", api+route, "application/json", "", strings.NewReader(body), 200)
		if out != nil {
			check(json.Unmarshal(w.Body.Bytes(), out))
		}
	}
	count := func(collection, filter string, want int) {
		t.Helper()
		var envelope struct{ Data *int }
		post(collection+"/count", filter, &envelope)
		if envelope.Data == nil || *envelope.Data != want {
			t.Fatalf("%s count with %s: got %+v, want %d", collection, filter, envelope.Data, want)
		}
	}
	assertNoObjects := func() {
		t.Helper()
		check(filepath.WalkDir(diskRoot, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == filepath.Join(diskRoot, ".nocobase-backup") && entry.IsDir() {
				return filepath.SkipDir
			}
			if !entry.IsDir() {
				return fmt.Errorf("unexpected object on disk: %s", path)
			}
			return nil
		}))
	}
	count("attachments", `{}`, 0)
	assertNoObjects()

	// A sequence increment survives rollback and proves PostgreSQL processed both rows.
	// The trigger only observes these two filenames in the disposable staged database.
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := app.db.ExecContext(ctx, query, args...)
		check(err)
	}
	exec(`CREATE SEQUENCE file_acceptance_inserts`)
	exec(`CREATE FUNCTION file_acceptance_reject_second() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF NEW.filename IN ('rollback-first.txt', 'rollback-second.txt') THEN
			PERFORM nextval('file_acceptance_inserts');
		END IF;
		IF NEW.filename = 'rollback-second.txt' THEN
			RAISE EXCEPTION 'second upload rejected by acceptance test';
		END IF;
		RETURN NEW;
	END;
	$$`)
	exec(`CREATE TRIGGER file_acceptance_reject_second AFTER INSERT ON attachments
		FOR EACH ROW EXECUTE FUNCTION file_acceptance_reject_second()`)
	upload(owner, "attachments/uploadMany", 500, "",
		filePart{"file", "rollback-first.txt", "text/plain", "first rollback object"},
		filePart{"file", "rollback-second.txt", "text/plain", "second rollback object"},
	)
	var attempts int
	check(app.db.QueryRowContext(ctx, `SELECT last_value FROM file_acceptance_inserts`).Scan(&attempts))
	if attempts != 2 {
		t.Fatalf("PostgreSQL processed %d of the 2 rollback rows", attempts)
	}
	count("attachments", `{}`, 0)
	assertNoObjects()
	exec(`DROP TRIGGER file_acceptance_reject_second ON attachments`)
	exec(`DROP FUNCTION file_acceptance_reject_second()`)
	exec(`DROP SEQUENCE file_acceptance_inserts`)

	assertUpload := func(r record, part filePart, ext, access string) {
		t.Helper()
		_, err := uuid.Parse(r.ID)
		check(err)
		basename := r.ID + "." + ext
		want := record{
			ID: r.ID, Disk: "local", Key: "objects/" + basename, Filename: part.filename,
			Ext: ext, MimeType: part.mimeType, ContentURL: access + basename, Size: len(part.content),
		}
		if r != want {
			t.Fatalf("uploaded record: got %+v, want %+v", r, want)
		}
	}
	assertDownload := func(r record, part filePart) {
		t.Helper()
		w := request(nil, http.MethodGet, r.ContentURL, "", "", nil, 200)
		if got := w.Body.String(); got != part.content {
			t.Fatalf("download %s: got %q, want %q", r.ContentURL, got, part.content)
		}
		for name, want := range map[string]string{
			"Content-Type":            part.mimeType,
			"Content-Length":          strconv.Itoa(len(part.content)),
			"Content-Disposition":     "attachment; filename*=UTF-8''" + part.filename,
			"Cache-Control":           "private, no-store",
			"X-Content-Type-Options":  "nosniff",
			"Content-Security-Policy": "sandbox; default-src 'none'",
		} {
			if got := w.Header().Get(name); got != want {
				t.Errorf("download %s header %s: got %q, want %q", r.ContentURL, name, got, want)
			}
		}
	}
	batch := upload(owner, "attachments/uploadMany", 201, "", first, second).Data.Records
	if len(batch) != 2 || batch[0].ID == batch[1].ID {
		t.Fatalf("uploadMany records: %+v", batch)
	}
	readme, payload := batch[0], batch[1]
	assertUpload(readme, first, "txt", public)
	assertUpload(payload, second, "bin", public)
	assertDownload(readme, first)
	assertDownload(payload, second)
	request(nil, http.MethodGet, api+"uploads/attachments/"+readme.ID+".txt", "", "", nil, 404)
	request(nil, http.MethodGet, public+readme.ID+".jpg", "", "", nil, 404)
	request(nil, http.MethodGet, "/main/uploads/profile-avatars/"+readme.ID+".txt", "", "", nil, 404)
	send(owner, "POST", "attachments/createOne", `{"values":{"key":"private.txt"}}`, 404, nil)

	// A real object outside the upload prefix must stay inaccessible even if an
	// existing metadata row points to it and the URL uses the matching UUID.
	check(os.WriteFile(filepath.Join(diskRoot, "private.txt"), []byte("private bytes"), 0600))
	exec(`UPDATE attachments SET key = $1 WHERE id::text = $2`, "private.txt", readme.ID)
	request(nil, http.MethodGet, readme.ContentURL, "", "", nil, 404)
	exec(`UPDATE attachments SET key = $1 WHERE id::text = $2`, readme.Key, readme.ID)
	assertDownload(readme, first)

	byID := func(id string) string { return fmt.Sprintf(`{"filter":{"id":%q}}`, id) }
	find := func(collection, id string, want *record) {
		t.Helper()
		var envelope struct{ Data *record }
		post(collection+"/findOne", byID(id), &envelope)
		if (envelope.Data == nil) != (want == nil) || (want != nil && *envelope.Data != *want) {
			t.Fatalf("%s findOne %s: got %+v, want %+v", collection, id, envelope.Data, want)
		}
	}
	exists := func(id string, want bool) {
		t.Helper()
		var envelope struct{ Data *bool }
		post("attachments/exists", byID(id), &envelope)
		if envelope.Data == nil || *envelope.Data != want {
			t.Fatalf("attachments exists %s: got %+v, want %t", id, envelope.Data, want)
		}
	}
	count("attachments", `{}`, 2)
	exists(readme.ID, true)
	find("attachments", readme.ID, &readme)
	var listed struct{ Data []record }
	post("attachments/findMany", `{}`, &listed)
	if len(listed.Data) != 2 || !(listed.Data[0] == readme && listed.Data[1] == payload || listed.Data[0] == payload && listed.Data[1] == readme) {
		t.Fatalf("attachments findMany: %+v", listed.Data)
	}
	var projection struct{ Data map[string]string }
	post("attachments/findOne", fmt.Sprintf(`{"filter":{"id":%q},"select":{"kind":"select","version":1,"root":{"kind":"selection","fields":["filename"]}}}`, readme.ID), &projection)
	if len(projection.Data) != 1 || projection.Data["filename"] != first.filename {
		t.Fatalf("attachments filename projection: %+v", projection.Data)
	}
	projection.Data = nil
	post("attachments/findOne", fmt.Sprintf(`{"filter":{"id":%q},"select":{"kind":"select","version":1,"root":{"kind":"selection","fields":["id","ext"]}}}`, readme.ID), &projection)
	if len(projection.Data) != 3 || projection.Data["id"] != readme.ID || projection.Data["ext"] != "txt" || projection.Data["contentUrl"] != readme.ContentURL {
		t.Fatalf("attachments URL projection: %+v", projection.Data)
	}
	stream := request(owner, http.MethodPost, api+"attachments/findMany", "application/json", "application/x-ndjson", strings.NewReader(byID(readme.ID)), 200)
	if got := stream.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/x-ndjson") {
		t.Fatalf("attachments NDJSON content type: %q", got)
	}
	scanner := bufio.NewScanner(stream.Body)
	var frame struct {
		Type string
		Data record
	}
	if !scanner.Scan() {
		t.Fatal("attachments NDJSON missing record frame")
	}
	check(json.Unmarshal(scanner.Bytes(), &frame))
	if frame.Type != "record" || frame.Data != readme {
		t.Fatalf("attachments NDJSON record: %+v", frame)
	}
	if !scanner.Scan() || scanner.Text() != `{"type":"end"}` || scanner.Scan() {
		t.Fatalf("attachments NDJSON end: %q", scanner.Text())
	}
	check(scanner.Err())

	assertUsage := func(id, collection string, files, size int) {
		t.Helper()
		type totals struct {
			Files, Bytes int
		}
		var envelope struct {
			Data struct {
				DefaultDisk string
				Usages      []struct {
					ID, Collection, Disk, Download string
					Stats                          *struct {
						totals
						Disks []struct {
							Disk string
							totals
						}
					}
				}
			}
		}
		send(owner, "GET", "file/storage", "", 200, &envelope)
		if envelope.Data.DefaultDisk != "local" {
			t.Fatalf("storage default disk: %q", envelope.Data.DefaultDisk)
		}
		for _, usage := range envelope.Data.Usages {
			if usage.ID != id {
				continue
			}
			want := totals{Files: files, Bytes: size}
			if usage.Collection != collection || usage.Disk != "local" || usage.Download != "public" || usage.Stats == nil || usage.Stats.totals != want {
				t.Fatalf("storage usage %s: %+v, stats %+v, want %+v", id, usage, usage.Stats, want)
			}
			disks := usage.Stats.Disks
			if len(disks) != 1 || disks[0].Disk != "local" || disks[0].totals != want {
				t.Fatalf("storage usage %s by disk: %+v, want local %+v", id, disks, want)
			}
			return
		}
		t.Fatalf("storage usage %s missing: %+v", id, envelope.Data.Usages)
	}
	assertUsage("attachments", "attachments", 2, readme.Size+payload.Size)
	var deleted struct {
		Data struct {
			Deleted bool
			Record  record
		}
	}
	post("attachments/deleteOne", fmt.Sprintf(`{"filter":{"id":%q},"select":{"kind":"select","version":1,"root":{"kind":"selection","fields":["id","disk","key","filename","mimeType","size","ext"]}}}`, readme.ID), &deleted)
	if !deleted.Data.Deleted || deleted.Data.Record != readme {
		t.Fatalf("delete metadata: %+v", deleted.Data)
	}
	count("attachments", `{}`, 1)
	find("attachments", readme.ID, nil)
	exists(readme.ID, false)
	request(nil, http.MethodGet, readme.ContentURL, "", "", nil, 404)
	retained, err := os.ReadFile(filepath.Join(diskRoot, filepath.FromSlash(readme.Key)))
	check(err)
	if string(retained) != first.content {
		t.Fatalf("metadata delete changed stored object: %q", retained)
	}
	assertUsage("attachments", "attachments", 1, payload.Size)

	assertSeed := func(collection, id, field, value string) {
		t.Helper()
		var envelope struct{ Data map[string]any }
		post(collection+"/findOne", byID(id), &envelope)
		if envelope.Data["id"] != id || envelope.Data[field] != value {
			t.Fatalf("seed %s %s: %+v", collection, id, envelope.Data)
		}
	}
	const profileID, orderID = "profile-ada", "order-so-2401"
	assertSeed("fileExampleProfiles", profileID, "name", "Ada Chen")
	assertSeed("fileExampleOrders", orderID, "number", "SO-2026-2401")
	avatarFile := filePart{"file", "ada.png", "image/png", "avatar bytes"}
	avatar := upload(owner, "profileAvatars/uploadOne", 201, "", avatarFile).Data.Record
	assertUpload(avatar, avatarFile, "png", "/main/uploads/profile-avatars/")
	assertDownload(avatar, avatarFile)
	orderFiles := upload(owner, "orderAttachments/uploadMany", 201, "", first, second).Data.Records
	if len(orderFiles) != 2 || orderFiles[0].ID == orderFiles[1].ID {
		t.Fatalf("order attachment uploadMany: %+v", orderFiles)
	}
	orderFirst, orderSecond := orderFiles[0], orderFiles[1]
	assertUpload(orderFirst, first, "txt", "/main/uploads/order-attachments/")
	assertUpload(orderSecond, second, "bin", "/main/uploads/order-attachments/")
	assertUsage("profileAvatars", "fileExampleProfileAvatars", 1, avatar.Size)
	assertUsage("orderAttachments", "fileExampleOrderAttachments", 2, orderFirst.Size+orderSecond.Size)
	updateRelation := func(collection, id, relation, action string, value any) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"filter": map[string]string{"id": id},
			"values": map[string]any{relation: map[string]any{action: value}},
		})
		check(err)
		post(collection+"/updateOne", string(body), nil)
	}
	assertOwner := func(collection, id, field string, want any) {
		t.Helper()
		var envelope struct{ Data map[string]any }
		post(collection+"/findOne", byID(id), &envelope)
		got, present := envelope.Data[field]
		if envelope.Data["id"] != id || !present || got != want {
			t.Fatalf("%s %s owner %s: got %+v, want %v", collection, id, field, envelope.Data, want)
		}
	}
	avatarID := map[string]string{"id": avatar.ID}
	orderIDs := []map[string]string{{"id": orderFirst.ID}, {"id": orderSecond.ID}}
	assertOwner("profileAvatars", avatar.ID, "profileId", nil)
	assertOwner("orderAttachments", orderFirst.ID, "orderId", nil)
	assertOwner("orderAttachments", orderSecond.ID, "orderId", nil)
	updateRelation("fileExampleProfiles", profileID, "avatar", "connect", avatarID)
	updateRelation("fileExampleOrders", orderID, "attachments", "connect", orderIDs)
	assertOwner("profileAvatars", avatar.ID, "profileId", profileID)
	assertOwner("orderAttachments", orderFirst.ID, "orderId", orderID)
	assertOwner("orderAttachments", orderSecond.ID, "orderId", orderID)

	check(app.Close())
	app, err = Start(ctx, cfg)
	check(err)
	owner = signIn()
	find("attachments", payload.ID, &payload)
	assertDownload(payload, second)
	find("attachments", readme.ID, nil)
	request(nil, http.MethodGet, readme.ContentURL, "", "", nil, 404)
	assertUsage("attachments", "attachments", 1, payload.Size)
	assertSeed("fileExampleProfiles", profileID, "name", "Ada Chen")
	assertSeed("fileExampleOrders", orderID, "number", "SO-2026-2401")
	assertOwner("profileAvatars", avatar.ID, "profileId", profileID)
	assertOwner("orderAttachments", orderFirst.ID, "orderId", orderID)
	assertOwner("orderAttachments", orderSecond.ID, "orderId", orderID)
	assertDownload(avatar, avatarFile)
	assertDownload(orderFirst, first)

	updateRelation("fileExampleProfiles", profileID, "avatar", "disconnect", true)
	updateRelation("fileExampleOrders", orderID, "attachments", "disconnect", orderIDs[:1])
	assertOwner("profileAvatars", avatar.ID, "profileId", nil)
	assertOwner("orderAttachments", orderFirst.ID, "orderId", nil)
	assertOwner("orderAttachments", orderSecond.ID, "orderId", orderID)
	orderFilter := fmt.Sprintf(`{"filter":{"orderId":%q}}`, orderID)
	count("orderAttachments", orderFilter, 1)
	updateRelation("fileExampleOrders", orderID, "attachments", "disconnect", orderIDs[1:])
	assertOwner("orderAttachments", orderSecond.ID, "orderId", nil)
	count("orderAttachments", orderFilter, 0)

	large := filePart{"file", "large.bin", "application/octet-stream", strings.Repeat("x", 20<<20)}
	stored := upload(owner, "attachments/uploadOne", 201, "", large).Data.Record
	assertDownload(stored, large)
	large.content += "x"
	upload(owner, "attachments/uploadOne", 413, "FILE_TOO_LARGE", large)
	count("attachments", `{}`, 2)
	assertDownload(avatar, avatarFile)
	assertDownload(orderFirst, first)
}
