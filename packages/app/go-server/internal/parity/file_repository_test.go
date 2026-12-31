package parity

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresFileRepositoryParity(t *testing.T) {
	requirePairedPlugin(t, os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST"), "@nocobase/app-plugin-file-example")
	config := func(root string) record {
		return record{"drive": record{"default": "local", "disks": record{"local": record{"driver": "fs", "visibility": "private", "location": root, "maxFileSizeMb": 1}}}}
	}
	left, right := t.TempDir(), t.TempDir()
	original, candidate, password, _ := postgresPairSettings(t, config(left), config(right), "")
	var want, got record
	if t.Run("original", func(t *testing.T) { want = exerciseFileRepository(t, original, password, left) }) && t.Run("moe", func(t *testing.T) { got = exerciseFileRepository(t, candidate, password, right) }) {
		explorerDiff(t, "attachments", want, got)
	}
}

func exerciseFileRepository(t *testing.T, app testApp, password, root string) record {
	anon := newTestApp(t, app.url)
	results := record{}
	const uploads = "attachments/uploadOne"
	results["anonymous"] = mutationRequest(t, anon, "anonymous upload", "POST", uploads, record{}, "", "", 401)
	mutationRequest(t, app, "sign in", "POST", "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
	results["media"] = mutationRequest(t, app, "upload JSON", "POST", uploads, record{}, "", "", 415)
	request := func(client testApp, method, path, media, accept string, body io.Reader, status int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, client.url+path, body)
		if err != nil {
			t.Fatal("file request")
		}
		req.Header.Set("Origin", client.url)
		req.Header.Set("X-Request-Id", mutationRequestID)
		if media != "" {
			req.Header.Set("Content-Type", media)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		res, err := client.client.Do(req)
		if err != nil {
			t.Fatal("file request failed")
		}
		if res.StatusCode != status {
			res.Body.Close()
			t.Fatalf("%s %s: got %d, want %d", method, path, res.StatusCode, status)
		}
		return res
	}
	decode := func(res *http.Response) record {
		t.Helper()
		defer res.Body.Close()
		var envelope record
		d := json.NewDecoder(res.Body)
		if d.Decode(&envelope) != nil || d.Decode(new(any)) != io.EOF || envelope == nil {
			t.Fatal("expected file response envelope")
		}
		return envelope
	}
	const api = "/main/api/"
	results["broken"] = decode(request(app, "POST", api+uploads, "multipart/form-data; boundary=broken", "", strings.NewReader("broken"), 400))
	upload := func(path string, status int, chunked bool, names []string, contents ...[]byte) record {
		t.Helper()
		var buf bytes.Buffer
		form := multipart.NewWriter(&buf)
		for i, name := range names {
			part, err := form.CreateFormFile(name, "sample.BIN")
			if err != nil {
				t.Fatal("multipart field")
			}
			if _, err := part.Write(contents[i]); err != nil {
				t.Fatal("multipart data")
			}
		}
		if form.Close() != nil {
			t.Fatal("close multipart")
		}
		var body io.Reader = &buf
		if chunked {
			body = struct{ io.Reader }{body}
		}
		return decode(request(app, "POST", api+path, form.FormDataContentType(), "", body, status))
	}
	tiny := []byte{0, 1, 255, 9}
	limit := bytes.Repeat([]byte{0x71}, 1<<20+1)
	results["wrongField"] = upload(uploads, 400, false, []string{"other"}, tiny)
	results["repeated"] = upload(uploads, 400, false, []string{"file", "file"}, tiny, tiny)
	results["oversize"] = upload(uploads, 413, true, []string{"file"}, limit)
	results["countBefore"] = mutationRequest(t, app, "before", "POST", "attachments/count", record{}, "", "", 200)
	if results["countBefore"].(record)["data"] != float64(0) {
		t.Fatal("failed upload created a row")
	}
	check := func(label, repo, access string, row record, body []byte) {
		t.Helper()
		id := mutationString(t, row, "id")
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.Version() != 4 || parsed.String() != id {
			t.Fatal("invalid file id")
		}
		name := id + ".bin"
		path := "/main/uploads/" + access + "/" + name
		if row["disk"] != "local" || row["key"] != "objects/"+name || row["contentUrl"] != path || row["size"] != float64(len(body)) || row["filename"] != "sample.BIN" || row["mimeType"] != "application/octet-stream" {
			t.Fatal("invalid upload metadata")
		}
		raw, err := os.ReadFile(filepath.Join(root, "objects", name))
		if err != nil || !bytes.Equal(raw, body) {
			t.Fatal("stored object differs")
		}
		filter := record{"filter": record{"id": id}}
		found := mutationRequest(t, app, "find file", "POST", repo+"/findOne", filter, "", "", 200)
		if repo == "orderAttachments" {
			if _, present := row["orderId"]; present {
				t.Fatal("upload unexpectedly returned order relation")
			}
			row["orderId"] = nil
			defer delete(row, "orderId")
		}
		if !reflect.DeepEqual(found["data"], row) {
			explorerDiff(t, label+".findOne", row, found["data"])
			t.Fatal("file read differs from upload")
		}
		payload, _ := json.Marshal(filter)
		stream := request(app, "POST", api+repo+"/findMany", "application/json", "application/x-ndjson", bytes.NewReader(payload), 200)
		defer stream.Body.Close()
		dec := json.NewDecoder(stream.Body)
		var frame, end record
		if !strings.HasPrefix(stream.Header.Get("Content-Type"), "application/x-ndjson") || dec.Decode(&frame) != nil || frame["type"] != "record" || !reflect.DeepEqual(frame["data"], row) || dec.Decode(&end) != nil || !reflect.DeepEqual(end, record{"type": "end"}) || dec.Decode(new(any)) != io.EOF {
			t.Fatal("file stream differs from upload")
		}
		res := request(anon, "GET", path, "", "", nil, 200)
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || !bytes.Equal(data, body) {
			t.Fatal("download differs")
		}
		headers := record{}
		for _, header := range []string{"Content-Length", "Content-Type", "Content-Disposition", "Cache-Control", "X-Content-Type-Options", "Content-Security-Policy"} {
			if res.Header.Get(header) == "" {
				t.Fatalf("missing %s", header)
			}
			headers[header] = res.Header.Get(header)
		}
		results[label+"Headers"] = headers
		for _, bad := range []string{path + ".txt", "/main/uploads/profile-avatars/" + name} {
			missing := request(anon, "GET", bad, "", "", nil, 404)
			missing.Body.Close()
		}
		created := mutationString(t, row, "createdAt")
		if _, err := time.Parse("2006-01-02T15:04:05.000", created); err != nil || row["updatedAt"] != created {
			t.Fatal("expected equal millisecond datetime values for the uploaded object")
		}
		delete(row, "createdAt")
		delete(row, "updatedAt")
		delete(row, "id")
		delete(row, "key")
		delete(row, "contentUrl")
	}
	one := upload(uploads, 201, true, []string{"file"}, limit[:1<<20])
	check("single", "attachments", "attachments", mutationObject(t, mutationObject(t, one, "data"), "record"), limit[:1<<20])
	results["one"] = one
	batch := upload("orderAttachments/uploadMany", 201, false, []string{"file", "file"}, tiny, []byte("two"))
	rows, ok := mutationObject(t, batch, "data")["records"].([]any)
	if !ok || len(rows) != 2 {
		t.Fatal("batch upload result")
	}
	check("first", "orderAttachments", "order-attachments", rows[0].(record), tiny)
	check("second", "orderAttachments", "order-attachments", rows[1].(record), []byte("two"))
	results["batch"] = batch
	return results
}
