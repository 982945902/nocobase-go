package tsroutes

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/templateprint"
)

func TestTemplatePrintSDK(t *testing.T) {
	const reference = "../../../../plugins/app-plugin-template-print/"
	invoice, err := os.ReadFile(reference + "tests/fixtures/invoice.docx")
	if err != nil {
		t.Fatal(err)
	}
	alternate := printAlternateInvoice(t, invoice)
	const operations = `
const data = {
  number: 42, amount: 10001.05, customerName: 'A & B', issuedOn: '2026-01-01T23:00:00Z', quoteTitle: 'A quote', total: '$40',
  details: { present: null },
  lines: [
    {description: 'Design', quantity: 1, unitPrice: '$10', lineTotal: '$10'},
    {description: 'Install', quantity: 2, unitPrice: '$15', lineTotal: '$30'},
  ],
};
async function exercise(template, mode) {
  if (mode === 'inspect') return inspect(template);
  if (mode === 'original' || mode === 'missing') return await render({ template, data });
  let calls = 0;
  const formatters = {
    label: (value, prefix) => prefix + value + '-' + ++calls,
    displayValue: value => value === null ? 'explicit null' : value === undefined ? 'absent value' : typeof value + ' ' + value,
    unbounded: () => Infinity,
  };
  if (mode === 'promise') formatters.label = async () => { throw new Error('rejected'); };
  if (mode === 'object') formatters.label = () => ({});
  if (mode === 'throw') formatters.label = () => { throw new Error('label rejected'); };
  if (mode === 'reserved') formatters.upperCase = () => 'wrong';
  if (mode === 'parallel') {
    const [left, right] = await Promise.all(['red', 'blue'].map(color => render({
      template, data, timezone: color === 'red' ? 'UTC' : 'Asia/Shanghai',
      formatters: { ...formatters, label: value => color + value },
    })));
    return [Array.from(left), Array.from(right)];
  }
  return await render({ template, data, timezone: mode === 'shanghai' ? 'Asia/Shanghai' : 'UTC', formatters });
}
`
	entry := writeRouteFixtureWithModules(t, "../../../../examples/app-plugin-template-print-example/node_modules", `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes, describeRoute } from '@nocobase/app-server/router';
import { inspect, render } from '@nocobase/app-plugin-template-print/server';
`+operations+`
export default defineServerPlugin({ packageName: '@test/print-sdk', baseDir: import.meta.dirname,
  routes: [defineApiRoutes(() => {
    const router = new Hono();
    router.post('/print-sdk/:mode', describeRoute({ security: [] }), async c => {
      try {
        const result = await exercise(new Uint8Array(await c.req.arrayBuffer()), c.req.param('mode'));
        return result instanceof Uint8Array ? c.body(new Uint8Array(result)) : c.json(result);
      } catch (error) {
        return c.json({ message: error.message }, 400);
      }
    });
    return router;
  })],
});`)
	p, err := Prepare(t.Context(), Options{Entry: entry, Compiler: moe.Compiler{}, Templates: map[string][]byte{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Shutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	api := http.NewServeMux()
	if err := p.Register(api, http.NewServeMux()); err != nil {
		t.Fatal(err)
	}
	request := func(mode string, template []byte, status int) []byte {
		t.Helper()
		res := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/print-sdk/"+mode, bytes.NewReader(template))
		api.ServeHTTP(res, req)
		if res.Code != status {
			var failure struct{ Message string }
			_ = json.Unmarshal(res.Body.Bytes(), &failure)
			t.Fatalf("%s: HTTP %d, want %d (%s)", mode, res.Code, status, failure.Message)
		}
		return res.Body.Bytes()
	}
	inspectResult := func(data []byte) templateprint.Inspection {
		t.Helper()
		var result templateprint.Inspection
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	originalInspection := inspectResult(request("inspect", invoice, http.StatusOK))
	if !slices.Contains(originalInspection.Variables, "d.lines[i].description") || !slices.Equal(originalInspection.Loops, []string{"d.lines"}) || len(originalInspection.Errors) != 0 {
		t.Fatalf("unexpected original invoice inspection: %+v", originalInspection)
	}
	alternateInspection := inspectResult(request("inspect", alternate, http.StatusOK))
	if !slices.Contains(alternateInspection.Variables, "d.details.present") || !slices.Contains(alternateInspection.Variables, "d.details.absent") || !slices.Equal(alternateInspection.Loops, originalInspection.Loops) || len(alternateInspection.Errors) != 0 {
		t.Fatalf("unexpected alternate invoice inspection: %+v", alternateInspection)
	}
	for _, tc := range []struct{ mode, message string }{
		{"missing", "Missing formatter: label"}, {"promise", "Formatter must be synchronous: label"},
		{"object", "Expected text or a number from formatter: label"}, {"throw", "label rejected"},
		{"reserved", "Reserved formatter name: upperCase"},
	} {
		var failure struct{ Message string }
		if err := json.Unmarshal(request(tc.mode, alternate, http.StatusBadRequest), &failure); err != nil || !strings.Contains(failure.Message, tc.message) {
			t.Errorf("%s: got %q (%v), want %q", tc.mode, failure.Message, err, tc.message)
		}
	}
	var parallel [2][]byte
	if err := json.Unmarshal(request("parallel", alternate, http.StatusOK), &parallel); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"red42 / red42", "blue42 / blue42"} {
		text := printInvoiceText(t, parallel[i])
		if !strings.Contains(text, want) || !strings.Contains(text, []string{"2026-01-01 23:00", "2026-01-02 07:00"}[i]) {
			t.Errorf("parallel render %d lost its formatter or timezone", i)
		}
	}
	cases := []struct {
		mode     string
		template []byte
		want     []string
	}{
		{"original", invoice, []string{"42", "A & B", "Design", "Install", "2026-01-01T23:00:00Z"}},
		{"shanghai", alternate, []string{"invoice-42-1 / again-42-2", "2026-01-02 07:00", "$10,001.05 / 壹万零壹元零伍分", "explicit null / absent value / Infinity / number Infinity"}},
		{"utc", alternate, []string{"invoice-42-1 / again-42-2", "2026-01-01 23:00", "explicit null / absent value / Infinity / number Infinity"}},
	}
	got := make(map[string]string, len(cases))
	for _, tc := range cases {
		got[tc.mode] = printInvoiceText(t, request(tc.mode, tc.template, http.StatusOK))
		for _, text := range tc.want {
			if !strings.Contains(got[tc.mode], text) {
				t.Errorf("%s: document is missing %q", tc.mode, text)
			}
		}
	}
	t.Run("original SDK", func(t *testing.T) {
		node, err := exec.LookPath("node")
		if err != nil {
			t.Skip("Node is needed only for the original SDK comparison")
		}
		if _, err := os.Stat(reference + "dist/server/render.js"); os.IsNotExist(err) {
			t.Skip("original template-print SDK JavaScript is unavailable")
		}
		const nodeProgram = `
import { readFileSync } from 'node:fs';
import { inspect } from '` + reference + `dist/server/inspect.js';
import { render } from '` + reference + `dist/server/render.js';
` + operations + `
const template = readFileSync(process.argv[2]);
const result = await exercise(template, process.argv[1].slice(5));
process.stdout.write(Buffer.isBuffer(result) ? result : JSON.stringify(result));`
		run := func(mode, fixture string) []byte {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), node, "--input-type=module", "-e", nodeProgram, "mode="+mode, fixture)
			output, err := cmd.Output()
			if err != nil {
				t.Fatalf("original SDK %s: %v", mode, err)
			}
			return output
		}
		for _, tc := range cases {
			fixture := filepath.Join(t.TempDir(), "invoice.docx")
			if err := os.WriteFile(fixture, tc.template, 0600); err != nil {
				t.Fatal(err)
			}
			inspection := alternateInspection
			if tc.mode == "original" {
				inspection = originalInspection
			}
			if want := inspectResult(run("inspect", fixture)); !reflect.DeepEqual(inspection, want) {
				t.Errorf("%s inspection differs from original SDK: %+v", tc.mode, want)
			}
			if want := printInvoiceText(t, run(tc.mode, fixture)); got[tc.mode] != want {
				t.Errorf("%s rendered Word text differs from original SDK", tc.mode)
			}
		}
	})
}

func printOpenInvoice(t *testing.T, document []byte) *zip.Reader {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(document), int64(len(document)))
	if err != nil {
		t.Fatal(err)
	}
	return z
}

func printAlternateInvoice(t *testing.T, invoice []byte) []byte {
	t.Helper()
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for _, part := range printOpenInvoice(t, invoice).File {
		if part.Name != "word/document.xml" {
			if err := writer.Copy(part); err != nil {
				t.Fatal(err)
			}
			continue
		}
		file, err := part.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(file)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		text = strings.Replace(text, "{d.number}", "{d.number:label('invoice-')} / {d.number:label('again-')}", 1)
		text = strings.Replace(text, "{d.total}", "{d.amount:currency('USD','en-US')} / {d.amount:rmbUpper()}", 1)
		text = strings.Replace(text, "{d.issuedOn}", "{d.issuedOn:date('YYYY-MM-DD HH:mm')}", 1)
		text = strings.Replace(text, "{d.quoteTitle}", "{d.details.present:displayValue()} / {d.details.absent:displayValue()} / {d.number:unbounded()} / {d.number:unbounded():displayValue()}", 1)
		doc, err := writer.Create(part.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(doc, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func printInvoiceText(t *testing.T, document []byte) string {
	t.Helper()
	file, err := printOpenInvoice(t, document).Open("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := xml.NewDecoder(file)
	var text strings.Builder
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return text.String()
		}
		if err != nil {
			t.Fatal(err)
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "t" && start.Name.Space == "http://schemas.openxmlformats.org/wordprocessingml/2006/main" {
			var value string
			if err := decoder.DecodeElement(&value, &start); err != nil {
				t.Fatal(err)
			}
			text.WriteString(value)
		}
	}
}
