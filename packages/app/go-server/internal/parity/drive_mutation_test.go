package parity

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresDriveMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" {
		t.Skip("requires original and native PostgreSQL profiles")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-agents")
	original, candidate, password := postgresMutationPair(t)
	var want, got map[string]record
	originalPassed := t.Run("original", func(t *testing.T) { want = exerciseDriveMutations(t, original, password) })
	candidatePassed := t.Run("native", func(t *testing.T) { got = exerciseDriveMutations(t, candidate, password) })
	if originalPassed && candidatePassed {
		for step, originalBody := range want {
			candidateBody := got[step]
			if reflect.DeepEqual(originalBody, candidateBody) {
				continue
			}
			originalError := mutationObject(t, originalBody, "error")
			candidateError := mutationObject(t, candidateBody, "error")
			var fields []string
			for _, field := range []string{"code", "status", "reason", "domain", "message", "localizedMessage", "requestId", "details", "violations"} {
				if !reflect.DeepEqual(originalError[field], candidateError[field]) {
					fields = append(fields, field)
				}
			}
			t.Errorf("%s: structured refusal differs from original (different known fields: %v)", step, fields)
		}
	}
}

func exerciseDriveMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	mutationRequest(t, admin, "administrator sign-in", http.MethodPost, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
	person := func(name, email string) testApp {
		t.Helper()
		key := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
		mutationRequest(t, admin, "create attachment test user", http.MethodPost, "users", record{"name": name, "email": email, "password": password}, key, "", 201)
		client := newTestApp(t, admin.url)
		mutationRequest(t, client, "attachment test user sign-in", http.MethodPost, "auth/sign-in/email", record{"email": email, "password": password}, "", "", 200)
		return client
	}
	owner := person("Attachment Owner", "drive-owner@example.test")
	peer := person("Attachment Peer", "drive-peer@example.test")

	const attachments = "agents/chatAttachments"
	problems := map[string]record{}
	checkError := func(step string, body record, status int) {
		t.Helper()
		problem := mutationObject(t, body, "error")
		if problem["code"] != float64(status) || problem["requestId"] != mutationRequestID {
			t.Fatalf("%s: expected a structured error for HTTP %d", step, status)
		}
		for _, field := range []string{"status", "reason", "domain", "message"} {
			mutationString(t, problem, field)
		}
		problems[step] = body
	}
	refuse := func(step string, actor testApp, method, path string, status int) {
		t.Helper()
		checkError(step, mutationRequest(t, actor, step, method, path, nil, "", "", status), status)
	}
	upload := func(sentName, filename, ext, contentType string, previewable bool, data []byte) string {
		t.Helper()
		res := multipartFieldsRequest(t, owner, attachments, sentName, contentType, data, nil)
		defer res.Body.Close()
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("upload: HTTP %d, want %d", res.StatusCode, http.StatusCreated)
		}
		mediaType, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			t.Fatal("upload did not return JSON metadata")
		}
		var body record
		decoder := json.NewDecoder(res.Body)
		if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
			t.Fatal("could not decode attachment metadata")
		}
		item := mutationObject(t, body, "data")
		id := mutationString(t, item, "id")
		if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
			t.Fatal("upload did not return a canonical UUID")
		}
		contentURL := "/main/api/" + attachments + "/" + id + "/content"
		want := record{
			"id": id, "filename": filename, "ext": ext, "mimeType": contentType,
			"size": float64(len(data)), "contentUrl": contentURL,
			"downloadUrl": contentURL + "?download=true", "previewable": previewable,
		}
		if !reflect.DeepEqual(body, record{"data": want}) {
			t.Error("upload metadata differs from the expected attachment record")
		}
		return id
	}
	const filename = "café.SVG"
	const contentType = "image/svg+xml"
	contents := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>\n")
	id := upload("\uFEFF cafe\u0301.SVG \uFEFF", filename, "svg", contentType, false, contents)
	filePath := attachments + "/" + id
	contentPath := filePath + "/content"

	assertDownload := func(step, path, filename, contentType, disposition string, want []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, owner.url+"/main/api/"+path, nil)
		if err != nil {
			t.Fatalf("%s: could not create content request", step)
		}
		req.Header.Set("Origin", owner.url)
		req.Header.Set("X-Request-Id", mutationRequestID)
		res, err := owner.client.Do(req)
		if err != nil {
			t.Fatalf("%s: content request failed", step)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: HTTP %d, want %d", step, res.StatusCode, http.StatusOK)
		}
		kind, params, err := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
		if err != nil || kind != disposition || params["filename"] != filename {
			t.Errorf("%s: unexpected content disposition or filename", step)
		}
		for name, value := range map[string]string{
			"Content-Type": contentType, "Cache-Control": "private, no-store",
			"X-Content-Type-Options": "nosniff", "Content-Security-Policy": "sandbox; default-src 'none'",
		} {
			if res.Header.Get(name) != value {
				t.Errorf("%s: unexpected %s", step, name)
			}
		}
		data, err := io.ReadAll(res.Body)
		if err != nil || !bytes.Equal(data, want) || res.ContentLength != int64(len(want)) {
			t.Fatalf("%s: content bytes or size differ from upload", step)
		}
	}
	assertDownload("owner read", contentPath, filename, contentType, "attachment", contents)
	refuse("nonowner read", peer, http.MethodGet, contentPath, 404)
	refuse("nonowner delete", peer, http.MethodDelete, filePath, 404)
	refuse("malformed ID read", owner, http.MethodGet, attachments+"/not-a-uuid/content", 404)
	refuse("malformed ID delete", owner, http.MethodDelete, attachments+"/not-a-uuid", 404)
	assertDownload("owner read after refused deletes", contentPath+"?download=true", filename, contentType, "attachment", contents)

	mutationRequest(t, owner, "owner delete", http.MethodDelete, filePath, nil, "", "", 204)
	refuse("read after owner delete", owner, http.MethodGet, contentPath, 404)
	refuse("delete twice", owner, http.MethodDelete, filePath, 404)
	if !reflect.DeepEqual(problems["nonowner read"], problems["read after owner delete"]) ||
		!reflect.DeepEqual(problems["nonowner delete"], problems["delete twice"]) {
		t.Error("a different refusal reveals that another user's file exists")
	}

	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jCFsAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal("could not decode PNG fixture")
	}
	imageID := upload("pixel.PNG", "pixel.PNG", "png", "image/png", true, png)
	imagePath := attachments + "/" + imageID
	assertDownload("image preview", imagePath+"/content", "pixel.PNG", "image/png", "inline", png)
	assertDownload("forced image download", imagePath+"/content?download=true", "pixel.PNG", "image/png", "attachment", png)
	mutationRequest(t, owner, "delete previewable image", http.MethodDelete, imagePath, nil, "", "", 204)
	refuse("read deleted image", owner, http.MethodGet, imagePath+"/content", 404)
	return problems
}

func multipartFieldsRequest(t *testing.T, client testApp, path, filename, contentType string, data []byte, fields map[string]string) *http.Response {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for name, value := range fields {
		if err := form.WriteField(name, value); err != nil {
			t.Fatal("could not write multipart field")
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	header.Set("Content-Type", contentType)
	part, err := form.CreatePart(header)
	if err != nil {
		t.Fatal("could not create file part")
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal("could not write file part")
	}
	if err := form.Close(); err != nil {
		t.Fatal("could not close multipart body")
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, client.url+"/main/api/"+path, &body)
	if err != nil {
		t.Fatal("could not create upload request")
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Origin", client.url)
	req.Header.Set("X-Request-Id", mutationRequestID)
	res, err := client.client.Do(req)
	if err != nil {
		t.Fatal("upload request failed")
	}
	return res
}
