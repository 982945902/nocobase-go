package tsroutes

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"testing"

	"nocobase.local/server/internal/moe"
)

func formRoutes(t *testing.T, routes string) *http.ServeMux {
	t.Helper()
	entry := writeRouteFixture(t, `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
export default defineServerPlugin({baseDir: import.meta.dirname, packageName: '@test/forms', routes: [
  defineApiRoutes(() => {
    const router = new Hono();
    `+routes+`
    return router;
  }),
]});`)
	api := http.NewServeMux()
	if err := Register(t.Context(), api, http.NewServeMux(), Options{Entry: entry, Compiler: moe.Compiler{}}); err != nil {
		t.Fatal(err)
	}
	return api
}

func postForm(api *http.ServeMux, path, contentType string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	return w
}

func TestHonoMultipartUploads(t *testing.T) {
	api := formRoutes(t, `
    router.post('/upload', async c => {
      const raw = c.req.raw;
      if (raw.bodyUsed) throw Error('unread request was disturbed');
      const cloned = await raw.clone().formData();
      const fields = await c.req.parseBody({all: true, dot: true});
      const cached = await c.req.formData();
      const file = fields.upload;
      let rejected = false;
      try { await raw.blob(); } catch (error) { rejected = error instanceof TypeError; }
      if (!raw.bodyUsed || !rejected || file !== cached.get('upload') || !(cached instanceof FormData) ||
          !(file instanceof File) || !(file instanceof Blob) || file.name !== '二进制.bin' || file.size !== 8 ||
          fields.tag.join('|') !== '中文|second' || fields.profile.city !== '杭州' ||
          cloned.getAll('tag').join('|') !== '中文|second' || cloned.get('upload').name !== file.name) {
        throw Error('multipart fields, file, or request cache mismatch');
      }
      return new Response(file, {status: 201});
    });
    router.post('/malformed', async c => {
      try { await c.req.parseBody(); } catch (error) {
        if (error instanceof TypeError && c.req.raw.bodyUsed) return c.text('invalid form', 422);
        throw error;
      }
      throw Error('invalid form was accepted');
    });`)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.SetBoundary("Upload-Boundary"); err != nil {
		t.Fatal(err)
	}
	for _, field := range [][2]string{{"tag", "中文"}, {"profile.city", "杭州"}, {"tag", "second"}} {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			t.Fatal(err)
		}
	}
	file, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition":       {`form-data; name="upload"; filename="二进制.bin"`},
		"Content-Type":              {"application/octet-stream"},
		"Content-Transfer-Encoding": {"quoted-printable"},
	})
	if err != nil {
		t.Fatal(err)
	}
	binary := []byte("\x00\xff=41\x80\nX")
	if _, err := file.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	w := postForm(api, "/api/upload", writer.FormDataContentType(), body.Bytes())
	if w.Code != http.StatusCreated || !bytes.Equal(w.Body.Bytes(), binary) || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("multipart upload: got %d, %q, %v", w.Code, w.Body.Bytes(), w.Header())
	}

	for _, tc := range []struct {
		name, contentType string
		body              []byte
	}{
		{"missing boundary", "multipart/form-data", body.Bytes()},
		{"wrong boundary", "multipart/form-data; boundary=other", body.Bytes()},
		{"invalid boundary", `multipart/form-data; boundary="@invalid"`, body.Bytes()},
		{"truncated closing boundary", writer.FormDataContentType(), body.Bytes()[:body.Len()-len("\r\n--Upload-Boundary--\r\n")]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := postForm(api, "/api/malformed", tc.contentType, tc.body)
			if w.Code != http.StatusUnprocessableEntity || w.Body.String() != "invalid form" {
				t.Errorf("invalid multipart: got %d, %q", w.Code, w.Body.String())
			}
		})
	}
}

func TestHonoFormBodyAPIs(t *testing.T) {
	api := formRoutes(t, `
    router.post('/url-form', async c => {
      if (globalThis.fetch || globalThis.setTimeout || globalThis.setInterval || globalThis.setImmediate ||
          globalThis.process || AbortSignal.timeout) throw Error('unsafe host API');
      const direct = await c.req.raw.clone().formData();
      const parsed = await c.req.parseBody({all: true});
      const form = await c.req.formData();
      if (!c.req.raw.bodyUsed || direct.getAll('name').join('|') !== '北 京|東京' ||
          parsed.name.join('|') !== '北 京|東京' || form.get('?first') !== 'yes' ||
          form.get('invalid') !== '%\u0060F' || form.get('cross') !== '中' ||
          Array.from(form.keys()).join('|') !== '?first|name|name|empty|invalid|cross') {
        throw Error('URL-encoded fields mismatch');
      }
      return c.text('url form');
    });
    router.post('/body-apis', async c => {
      const blob = await c.req.blob();
      if (await c.req.blob() !== blob || await c.req.text() !== '入站' || !c.req.raw.bodyUsed ||
          blob.type !== 'text/plain' || blob.size !== 6 || await blob.slice(3).text() !== '站') {
        throw Error('request Blob cache mismatch');
      }
      const source = new Uint8Array([42, 255, 7]);
      const file = new File([source.subarray(1)], '文件.bin', {type: 'APPLICATION/X-SAMPLE', lastModified: 23});
      source[1] = 0;
      const fileCopy = await file.bytes();
      fileCopy[0] = 0;
      const form = new FormData();
      form.append('label', 'one');
      form.append('upload', file);
      form.append('label', 'two');
      form.append('remove', 'x');
      form.delete('remove');
      const changed = new FormData();
      changed.append('x', 'old');
      changed.append('y', 'middle');
      changed.append('x', 'last');
      changed.set('x', 'new');
      if (file.lastModified !== 23 || form.get('upload') !== file || changed.getAll('x').join() !== 'new' ||
          Array.from(changed.values()).join('|') !== 'new|middle' || form.has('remove')) throw Error('FormData mutation mismatch');
      const request = new Request(c.req.url, {method: 'POST', body: form});
      const copied = await request.formData();
      const response = new Response(copied);
      const decoded = await response.formData();
      const returned = decoded.get('upload');
      if (!request.bodyUsed || !response.bodyUsed || !/^multipart\/form-data; boundary=/.test(response.headers.get('content-type')) ||
          returned.name !== '文件.bin' || returned.type !== 'application/x-sample' || copied.getAll('label').join('|') !== 'one|two' ||
          Array.from(decoded.keys()).join('|') !== 'label|upload|label' || file.size !== 2) throw Error('multipart round trip mismatch');
      const explicit = new Request(c.req.url, {method: 'POST', body: returned, headers: {'Content-Type': 'application/custom'}});
      const outgoing = await explicit.blob();
      const fallback = new Response(outgoing);
      const copiedBlob = await fallback.blob();
      if (!explicit.bodyUsed || !fallback.bodyUsed || copiedBlob.type !== 'application/custom' || copiedBlob.size !== 2) {
        throw Error('Blob body or explicit Content-Type mismatch');
      }
      return new Response(copiedBlob);
    });`)

	urlBody := []byte("?first=yes&name=%E5%8C%97+%E4%BA%AC&name=%E6%9D%B1%E4%BA%AC&empty&invalid=%`F&cross=%E4\xb8\xad")
	w := postForm(api, "/api/url-form", "application/x-www-form-urlencoded; charset=UTF-8", urlBody)
	if w.Code != http.StatusOK || w.Body.String() != "url form" {
		t.Fatalf("URL-encoded form: got %d, %q", w.Code, w.Body.String())
	}

	w = postForm(api, "/api/body-apis", "text/plain", []byte("入站"))
	if w.Code != http.StatusOK || w.Body.String() != "\xff\x07" || w.Header().Get("Content-Type") != "application/custom" {
		t.Fatalf("Blob and FormData bodies: got %d, %q, %v", w.Code, w.Body.String(), w.Header())
	}
}

func TestHonoMultipartRequestLimit(t *testing.T) {
	api := formRoutes(t, `
    router.post('/limit', async c => c.text(String((await c.req.parseBody()).upload.size)));`)
	const start = "--limit\r\nContent-Disposition: form-data; name=\"upload\"; filename=\"file\"\r\n\r\n"
	const end = "\r\n--limit--\r\n"
	const maxSize = 1 << 20
	const payloadSize = maxSize - len(start) - len(end)
	body := []byte(start + strings.Repeat("a", payloadSize) + end)
	w := postForm(api, "/api/limit", "multipart/form-data; boundary=limit", body)
	if w.Code != http.StatusOK || w.Body.String() != strconv.Itoa(payloadSize) {
		t.Errorf("request at limit: got %d, %q", w.Code, w.Body.String())
	}
	w = postForm(api, "/api/limit", "multipart/form-data; boundary=limit", append(body, 'x'))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("request over limit: got %d, %q", w.Code, w.Body.String())
	}
}
