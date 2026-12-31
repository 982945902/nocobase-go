package application

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"nocobase.local/server/internal/apierror"
)

func TestPostgresTemplatePrintPlugin(t *testing.T) {
	ctx := t.Context()
	converter, _ := exec.LookPath("soffice")
	if converter == "" {
		converter, _ = exec.LookPath("libreoffice")
	}
	cfg, _ := stagePostgresPlugins(t, `{}`, "app-plugin-authorization-example", "app-plugin-template-print-example")
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()

	signIn := func(username, address string) pluginSession {
		t.Helper()
		const demoPassword = "AuthzExample123!"
		request := pluginRequestsFrom(t, &app, address)
		var login struct{ User struct{ ID string } }
		session := request(nil, http.MethodPost, "auth/sign-in/username", fmt.Sprintf(`{"username":%q,"password":%q}`, username, demoPassword), http.StatusOK, &login)
		if len(session) == 0 || login.User.ID == "" {
			t.Fatalf("sign-in for %s did not return a session and user ID", username)
		}
		return session
	}
	const managerAddress = "192.0.2.21:1234"
	const deliveryAddress = "192.0.2.22:1234"
	manager := signIn("sales_manager", managerAddress)
	delivery := signIn("sales_delivery", deliveryAddress)
	managerRequest := pluginRequestsFrom(t, &app, managerAddress)
	deliveryRequest := pluginRequestsFrom(t, &app, deliveryAddress)
	anonymousRequest := pluginRequestsFrom(t, &app, "192.0.2.23:1234")

	const prefix = "templatePrintExample/"
	const printInvoice = "invoices/print-invoice-1/print"
	assertError := func(route string, status int, wantStatus apierror.Status, reason, domain string) apierror.Payload {
		t.Helper()
		var body apierror.Body
		managerRequest(manager, http.MethodGet, prefix+route, "", status, &body)
		if got := body.Error; got.Status != wantStatus || got.Reason != reason || got.Domain != domain {
			t.Fatalf("GET %s returned error %+v, want %s %s in %s", route, got, wantStatus, reason, domain)
		}
		return body.Error
	}
	for _, route := range []string{
		"invoices", printInvoice, "invoices?pageSize=101", printInvoice + "?format=xlsx", "invoices/not%20valid/print",
	} {
		var anonymous, forbidden apierror.Body
		anonymousRequest(nil, http.MethodGet, prefix+route, "", http.StatusUnauthorized, &anonymous)
		deliveryRequest(delivery, http.MethodGet, prefix+route, "", http.StatusForbidden, &forbidden)
		if anonymous.Error.Status != apierror.Unauthenticated || forbidden.Error.Status != apierror.PermissionDenied {
			t.Fatalf("GET %s returned anonymous status %q and forbidden status %q", route, anonymous.Error.Status, forbidden.Error.Status)
		}
	}
	for _, route := range []string{"invoices?pageSize=101", printInvoice + "?format=xlsx", "invoices/not%20valid/print"} {
		assertError(route, http.StatusBadRequest, apierror.InvalidArgument, "INVALID_INPUT", apierror.AppDomain)
	}

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := app.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO template_print_example_invoices (id, number, customer_name, issued_on, source_quote_id, total_cents)
		VALUES ('private-invoice', 'INV-PRIVATE', 'Private customer', '2026-09-22', 'quote-4', 9000)`)

	type invoice struct {
		ID, Number, CustomerName, IssuedOn, SourceQuoteID, SourceQuoteTitle string
		TotalCents                                                          int
	}
	type pagination struct{ Page, PageSize, Total int }
	assertList := func(query string, wantMeta pagination, want ...invoice) {
		t.Helper()
		var body struct {
			Data []invoice
			Meta pagination
		}
		managerRequest(manager, http.MethodGet, prefix+"invoices"+query, "", http.StatusOK, &body)
		if body.Meta != wantMeta || body.Data == nil || !slices.Equal(body.Data, want) {
			t.Fatalf("GET invoices%s returned %+v, want meta %+v and invoices %+v", query, body, wantMeta, want)
		}
	}
	first := invoice{
		ID: "print-invoice-1", Number: "INV-2026-003", CustomerName: "Hill Studio", IssuedOn: "2026-09-22",
		SourceQuoteID: "quote-3", SourceQuoteTitle: "Hill project quote", TotalCents: 175000,
	}
	second := invoice{
		ID: "print-invoice-2", Number: "INV-2026-004", CustomerName: "Hill Studio", IssuedOn: "2026-09-24",
		SourceQuoteID: "quote-7", SourceQuoteTitle: "Hill handover quote", TotalCents: 86000,
	}
	assertList("", pagination{Page: 1, PageSize: 20, Total: 2}, first, second)
	assertList("?page=1&pageSize=1", pagination{Page: 1, PageSize: 1, Total: 2}, first)
	assertList("?page=2&pageSize=1", pagination{Page: 2, PageSize: 1, Total: 2}, second)
	assertList("?page=3&pageSize=1", pagination{Page: 3, PageSize: 1, Total: 2})

	hidden := assertError("invoices/private-invoice/print", http.StatusNotFound, apierror.NotFoundStatus, "INVOICE_NOT_FOUND", "templatePrintExample")
	missing := assertError("invoices/missing-invoice/print", http.StatusNotFound, apierror.NotFoundStatus, "INVOICE_NOT_FOUND", "templatePrintExample")
	if hidden.Message != "Invoice private-invoice was not found." || missing.Message != "Invoice missing-invoice was not found." {
		t.Fatalf("unexpected not-found messages for hidden and missing invoices: %q, %q", hidden.Message, missing.Message)
	}

	download := func(route string) *httptest.ResponseRecorder {
		t.Helper()
		const origin = "http://localhost:13000"
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, origin+"/main/api/"+prefix+route, nil)
		request.RemoteAddr = managerAddress
		request.Header.Set("Origin", origin)
		for _, cookie := range manager {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		app.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", route, response.Code, response.Body.String())
		}
		return response
	}
	docx := func(route string) string {
		t.Helper()
		response := download(route)
		headers := response.Header()
		const docxType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		if got := headers.Get("Content-Type"); got != docxType {
			t.Fatalf("DOCX Content-Type = %q, want %q", got, docxType)
		}
		if got := headers.Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("DOCX Cache-Control = %q, want private, no-store", got)
		}
		disposition := headers.Get("Content-Disposition")
		kind, params, err := mime.ParseMediaType(disposition)
		if err != nil || kind != "attachment" || params["filename"] != "invoice-INV-2026-003.docx" ||
			!strings.Contains(disposition, "filename*=UTF-8''invoice-INV-2026-003.docx") {
			t.Fatalf("unexpected DOCX Content-Disposition: %q (%v)", disposition, err)
		}

		archive, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
		if err != nil {
			t.Fatalf("opening DOCX archive: %v", err)
		}
		for _, part := range []string{"[Content_Types].xml", "_rels/.rels", "word/document.xml"} {
			if !slices.ContainsFunc(archive.File, func(file *zip.File) bool { return file.Name == part }) {
				t.Fatalf("DOCX archive is missing %s", part)
			}
		}
		document, err := archive.Open("word/document.xml")
		if err != nil {
			t.Fatal(err)
		}
		defer document.Close()
		raw, err := io.ReadAll(document)
		if err != nil {
			t.Fatal(err)
		}
		var word struct {
			XMLName xml.Name `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main document"`
		}
		if err := xml.Unmarshal(raw, &word); err != nil {
			t.Fatalf("invalid DOCX document XML: %v", err)
		}
		return string(raw)
	}
	contents := docx(printInvoice)
	for _, text := range []string{"INV-2026-003", "Hill Studio", "Hill project quote", "$1,750.00", "Design and planning", "Installation support"} {
		if !strings.Contains(contents, text) {
			t.Errorf("rendered DOCX is missing %q", text)
		}
	}
	if strings.Contains(contents, "{d.") {
		t.Error("rendered DOCX contains unfilled template fields")
	}
	if _, err := os.Stat("/Applications/LibreOffice.app/Contents/MacOS/soffice"); os.IsNotExist(err) {
		assertError(printInvoice+"?format=pdf", http.StatusServiceUnavailable, apierror.Unavailable, "PDF_CONVERTER_UNAVAILABLE", "templatePrintExample")
	}
	if converter != "" {
		t.Run("LibreOffice", func(t *testing.T) {
			t.Setenv("PATH", filepath.Dir(converter))
			pdf := download(printInvoice + "?format=pdf")
			kind, params, err := mime.ParseMediaType(pdf.Header().Get("Content-Disposition"))
			if err != nil || kind != "attachment" || params["filename"] != "invoice-INV-2026-003.pdf" || pdf.Header().Get("Content-Type") != "application/pdf" || !bytes.HasPrefix(pdf.Body.Bytes(), []byte("%PDF-")) || !bytes.HasSuffix(bytes.TrimSpace(pdf.Body.Bytes()), []byte("%%EOF")) {
				t.Fatal("invalid converted invoice download")
			}
		})
	}

	assertLimit := func(route string) {
		t.Helper()
		assertError(route, http.StatusBadRequest, apierror.FailedPrecondition, "OUTPUT_LIMIT_EXCEEDED", "templatePrintExample")
	}
	// The seeded invoice already has 2 lines. Check the 50th line and the first over-limit line.
	exec(`INSERT INTO template_print_example_invoice_lines (id, invoice_id, description, quantity, unit_price_cents)
		SELECT 'zz-line-limit-' || lpad(n::text, 2, '0'), 'print-invoice-1', 'Fixture line ' || n, 1, 100
		FROM generate_series(1, 48) AS series(n)`)
	if contents := docx(printInvoice + "?format=docx"); !strings.Contains(contents, "Fixture line 48") {
		t.Error("the 50-line invoice omitted the last fixture line")
	}
	exec(`INSERT INTO template_print_example_invoice_lines (id, invoice_id, description, quantity, unit_price_cents)
		VALUES ('zz-line-limit-49', 'print-invoice-1', 'Fixture line 49', 1, 100)`)
	assertLimit(printInvoice)
	exec(`DELETE FROM template_print_example_invoice_lines WHERE invoice_id = 'print-invoice-1' AND id LIKE 'zz-line-limit-%'`)

	// The manager can see 2 seeded invoices, plus the invoices linked to the same visible quote.
	insertInvoices := `INSERT INTO template_print_example_invoices (id, number, customer_name, issued_on, source_quote_id, total_cents)
		SELECT 'invoice-limit-' || n, 'INV-LIMIT-' || n, 'Hill Studio', '2026-09-22', 'quote-3', 100
		FROM generate_series(?::int, ?::int) AS series(n)`
	exec(insertInvoices, 1, 98)
	assertList("?pageSize=1", pagination{Page: 1, PageSize: 1, Total: 100}, first)
	exec(insertInvoices, 99, 99)
	assertLimit("invoices?pageSize=1")
	assertLimit(printInvoice)
	exec(`DELETE FROM template_print_example_invoices WHERE id LIKE 'invoice-limit-%'`)

	// Clone a readable quote without linking extra invoices to isolate the visible quote limit.
	var quotes struct{ Meta struct{ Total int } }
	managerRequest(manager, http.MethodGet, "authorizationExample/sales/quotes?pageSize=1", "", http.StatusOK, &quotes)
	if quotes.Meta.Total < 1 || quotes.Meta.Total >= 100 {
		t.Fatalf("unexpected seeded visible quote count: %d", quotes.Meta.Total)
	}
	insertQuotes := `INSERT INTO authorization_example_quotes (id, project_id, prepared_by_id, prepared_by_name, title, notes, amount, status)
		SELECT 'quote-limit-' || n, project_id, prepared_by_id, prepared_by_name, title, notes, amount, status
		FROM authorization_example_quotes CROSS JOIN generate_series(?::int, ?::int) AS series(n)
		WHERE id = 'quote-3'`
	last := 100 - quotes.Meta.Total
	exec(insertQuotes, 1, last)
	assertList("?pageSize=1", pagination{Page: 1, PageSize: 1, Total: 2}, first)
	exec(insertQuotes, last+1, last+1)
	assertLimit("invoices?pageSize=1")
	assertLimit(printInvoice)
}
