package templateprint

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

const documentXML = `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>%s</w:body></w:document>`

func testDOCX(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, text := range entries {
		f, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func replaceInvoiceMarker(t *testing.T, marker string) []byte {
	t.Helper()
	invoice, err := os.ReadFile("../../../../plugins/app-plugin-template-print/tests/fixtures/invoice.docx")
	if err != nil {
		t.Fatal(err)
	}
	files, err := openDocument(invoice)
	if err != nil {
		t.Fatal(err)
	}
	parts := make(map[string]string, len(files.File))
	for _, file := range files.File {
		body, err := readPart(file)
		if err != nil {
			t.Fatal(err)
		}
		parts[file.Name] = string(body)
	}
	parts["word/document.xml"] = strings.Replace(parts["word/document.xml"], "{d.number}", marker, 1)
	return testDOCX(t, parts)
}

func partFromDOCX(t *testing.T, doc []byte, part string) string {
	t.Helper()
	archive, err := openDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range archive.File {
		if file.Name == part {
			body, err := readPart(file)
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}
	}
	t.Fatalf("missing part %s", part)
	return ""
}

func requireContains(t *testing.T, text string, wanted ...string) {
	t.Helper()
	for _, part := range wanted {
		if !strings.Contains(text, part) {
			t.Errorf("missing %q in %q", part, text)
		}
	}
}

func TestInspectOriginalInvoice(t *testing.T) {
	template := replaceInvoiceMarker(t, "{d.or</w:t></w:r><w:r><w:t>der.id:label()} {d.bad[} {d.x:date(} {d.open")
	result, err := Inspect(template)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Errors) != 3 || result.Errors[0] != (TemplateError{"word/document.xml", 2, "{d.bad[}", "Invalid data path or formatter syntax"}) || result.Errors[2].Message != "Missing closing brace" {
		t.Fatalf("unexpected diagnostics: %+v", result.Errors)
	}
	if strings.Join(result.Loops, ",") != "d.lines" || !strings.Contains(strings.Join(result.Variables, ","), "d.order.id,d.customerName") {
		t.Fatalf("unexpected inspection: %+v", result)
	}
}

func TestRenderOriginalInvoice(t *testing.T) {
	template := replaceInvoiceMarker(t, "{d.num</w:t></w:r><w:r><w:t>ber:label(' X, ')} {d.amount:currency('USD','en-US')} {d.amount:rmbUpper()} {d.when:date('YYYY-MM-DD HH:mm:ss')}")
	data := map[string]any{"number": 42, "amount": 10001.05, "when": "2026-01-01T23:00:00Z", "customerName": "A & B", "lines": []map[string]any{{"description": "First"}, {"description": "Second"}, {"description": "Third"}}}
	var group sync.WaitGroup
	cases := []struct {
		prefix, timezone, date string
		doc                    []byte
		err                    error
	}{
		{prefix: "red", timezone: "Asia/Shanghai", date: "2026-01-02 07:00:00"},
		{prefix: "blue", date: "2026-01-01 23:00:00"},
	}
	for i := range cases {
		group.Go(func() {
			tc := &cases[i]
			tc.doc, tc.err = Render(RenderOptions{Template: template, Data: data, Timezone: tc.timezone, Formatters: map[string]Formatter{
				"label": func(value any, args ...string) (any, error) {
					return fmt.Sprintf("%s%v%s", tc.prefix, value, args[0]), nil
				},
			}})
		})
	}
	group.Wait()
	for _, tc := range cases {
		if tc.err != nil {
			t.Fatal(tc.err)
		}
		output := partFromDOCX(t, tc.doc, "word/document.xml")
		requireContains(t, output, tc.prefix+"42 X, ", "$10,001.05", "壹万零壹元零伍分", "A &amp; B", tc.date)
		if strings.Contains(output, "{d.") || strings.Count(output, "<w:tr>") != 4 || strings.Index(output, "First") >= strings.Index(output, "Second") || strings.Index(output, "Second") >= strings.Index(output, "Third") {
			t.Errorf("unexpected rendered rows: %s", output)
		}
	}
	if _, err := Render(RenderOptions{Template: template, Data: data}); err == nil || !strings.Contains(err.Error(), "Missing formatter") {
		t.Fatalf("missing formatter error: %v", err)
	}
}

func TestRenderPartsAndRootArrays(t *testing.T) {
	const p = `<w:p><w:r><w:t>%s</w:t></w:r></w:p>`
	paragraph := func(text string) string { return fmt.Sprintf(p, text) }
	body := paragraph("Header") + paragraph("{d[i].name}: {d[i].items[0].name} ({d[i].name:count()})") + paragraph("{d[i+1].name}") +
		paragraph("{d[i,qty&gt;1].name}") + paragraph("{d[i+1,qty&gt;1].name}") + paragraph("Tail")
	template := testDOCX(t, map[string]string{
		"[Content_Types].xml": "<Types/>", "word/document.xml": fmt.Sprintf(documentXML, body),
		"word/header1.xml":   fmt.Sprintf(documentXML, paragraph("{d[0].name:upperCase()}")),
		"word/footer.xml":    fmt.Sprintf(documentXML, paragraph("{d[1].name}")),
		"word/footnotes.xml": fmt.Sprintf(documentXML, paragraph("{d[0].qty:date()}")),
		"word/endnotes.xml":  fmt.Sprintf(documentXML, paragraph("{d[0].name}")),
		"word/comments.xml":  fmt.Sprintf(documentXML, paragraph("{d[0].name}")), "word/media/image.bin": "\x00\xFF image",
	})
	data := []map[string]any{{"name": "A <中>", "qty": json.Number("0"), "items": []map[string]string{{"name": "Nested"}}}, {"name": "B", "qty": 2}}
	result, err := Render(RenderOptions{Template: template, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	output := partFromDOCX(t, result, "word/document.xml")
	requireContains(t, output, "A &lt;中&gt;: Nested (1)", "B:  (2)", "<w:t>B</w:t>", "Tail")
	if strings.Count(output, "<w:p>") != 5 {
		t.Fatalf("unexpected sequence: %s", output)
	}
	for part, expected := range map[string]string{"header1": "A &lt;中&gt;", "footer": "B", "footnotes": "1970-01-01", "endnotes": "A &lt;中&gt;", "comments": "{d[0].name}"} {
		requireContains(t, partFromDOCX(t, result, "word/"+part+".xml"), expected)
	}
	if got := partFromDOCX(t, result, "word/media/image.bin"); got != "\x00\xFF image" {
		t.Fatalf("changed media: %q", got)
	}
	empty, err := Render(RenderOptions{Template: template, Data: []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if got := partFromDOCX(t, empty, "word/document.xml"); strings.Count(got, "<w:p>") != 2 {
		t.Fatalf("unexpected empty rows: %s", got)
	}
	inspection, err := Inspect(template)
	if err != nil || len(inspection.Errors) != 2 {
		t.Fatalf("filtered loops should be reported by inspection: %+v %v", inspection, err)
	}
}

func TestNestedLoopsAndConditionalBlocks(t *testing.T) {
	const p = `<w:p><w:r><w:t>%s</w:t></w:r></w:p>`
	paragraph := func(text string) string { return fmt.Sprintf(p, text) }
	row := func(text string) string { return "<w:tr><w:tc>" + text + "</w:tc></w:tr>" }
	table := func(text string) string { return "<w:tbl>" + text + "</w:tbl>" }
	rows := table(row(paragraph("{d.groups[i].name}")+table(row(paragraph("{d.groups[i].lines[i].name}"))+row(paragraph("{d.groups[i].lines[i+1].name}")))) + row(paragraph("{d.groups[i+1].name}")))
	body := rows + paragraph("start {d.show:showBegin()}plain {d.label} {d.show:showEnd()}finish") +
		paragraph("before {d.show:hideBegin()}part one") + paragraph("part two") + paragraph("part three {d.show:hideEnd()} after") +
		paragraph("<![CDATA[{d.literal}]]>") +
		paragraph("{d.label:ifEQ(example):and(.amount):ifGT(2):show(good):elseShow(bad):upperCase()} vs {d.label:ifEQ(other):show(bad)}")
	template := testDOCX(t, map[string]string{"[Content_Types].xml": "<Types/>", "word/document.xml": fmt.Sprintf(documentXML, body)})
	data := map[string]any{
		"groups": []map[string]any{
			{"name": "First", "lines": []map[string]string{{"name": "Child A"}, {"name": "Child B"}}},
			{"name": "Second", "lines": []map[string]string{{"name": "Child C"}}},
		},
		"show": true, "label": "example", "literal": "]]><&", "amount": 3,
	}
	result, err := Render(RenderOptions{Template: template, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	text := partFromDOCX(t, result, "word/document.xml")
	requireContains(t, text, "First", "Second", "Child A", "Child B", "Child C", "start plain example finish", "before </w:t>", "<w:t> after", "<![CDATA[]]]]><![CDATA[><&]]>", "good vs example")
	if strings.Contains(text, "part ") || strings.Count(text, "<w:tr>") != 5 {
		t.Fatalf("unexpected block output: %s", text)
	}
	if inspection, err := Inspect(result); err != nil || len(inspection.Errors) != 0 || len(inspection.Variables) != 0 {
		t.Fatalf("invalid rendered XML or unresolved markers: %+v %v", inspection, err)
	}
}

func TestFormattersAndErrors(t *testing.T) {
	template := replaceInvoiceMarker(t, "{d.number:upperCase():prepend('Invoice ')} A{d.missing:currency()}B{d.nil:rmbUpper()}C{d.empty:date()}D {d.zero:rmbUpper()} {d.large:rmbUpper()} {d.negative:rmbUpper()} {d.rounded:rmbUpper()} {d.worth:currency()} {d.worth:currency('EUR','de-DE')} {d.false}")
	data := map[string]any{"number": "straße", "nil": nil, "empty": "", "zero": 0, "large": 100000001, "negative": -10.12, "rounded": 1.005, "worth": 1234.56, "false": false}
	result, err := Render(RenderOptions{Template: template, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	requireContains(t, partFromDOCX(t, result, "word/document.xml"), "Invoice STRASSE ABCD 零元整 壹亿零壹元整 负壹拾元壹角贰分 壹元零壹分 ¥1,234.56 1.234,56\u00a0€ false")
	for _, tc := range []struct {
		name string
		fn   Formatter
		want string
	}{
		{"upperCase", func(any, ...string) (any, error) { return "custom", nil }, "Reserved formatter name"},
		{"custom!", func(any, ...string) (any, error) { return 1, nil }, "Invalid formatter name"},
		{"custom", func(any, ...string) (any, error) { return true, nil }, "Expected text or a number"},
	} {
		_, err := Render(RenderOptions{Template: replaceInvoiceMarker(t, "{d.number:"+tc.name+"()}"), Data: data, Formatters: map[string]Formatter{tc.name: tc.fn}})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("formatter %s: %v", tc.name, err)
		}
	}
	if _, err := Inspect([]byte("not a DOCX")); err == nil {
		t.Fatal("expected an invalid archive error")
	}
	if _, err := Render(RenderOptions{Template: testDOCX(t, map[string]string{"[Content_Types].xml": "<Types/>"})}); err == nil {
		t.Fatal("expected a missing document error")
	}
}
