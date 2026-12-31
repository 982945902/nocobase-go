package templateprint

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConvertPDFLibreOffice(t *testing.T) {
	if _, err := libreOfficePath(); errors.Is(err, ErrConverterUnavailable) {
		t.Skip("LibreOffice is unavailable")
	} else if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(t.TempDir(), "converter workspace #1")
	if err := os.Mkdir(temp, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp)
	t.Setenv("TEMP", temp)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pdf, err := ConvertPDF(ctx, renderedInvoice(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) || !bytes.HasSuffix(bytes.TrimSpace(pdf), []byte("%%EOF")) {
		t.Fatal("expected complete PDF bytes")
	}
	entries, err := os.ReadDir(temp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("conversion left files in its temp directory: %v", entries)
	}
}

func TestConvertPDFUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := libreOfficePath(); err == nil {
		t.Skip("LibreOffice is installed outside PATH")
	}
	if _, err := ConvertPDF(t.Context(), renderedInvoice(t)); !errors.Is(err, ErrConverterUnavailable) {
		t.Fatalf("expected ErrConverterUnavailable, got %v", err)
	}
}

func TestConvertPDFCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ConvertPDF(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}
}

func TestConvertPDFInputLimit(t *testing.T) {
	if _, err := ConvertPDF(t.Context(), make([]byte, maxDOCXConversionBytes+1)); err == nil || errors.Is(err, ErrConverterUnavailable) {
		t.Fatalf("expected oversized input to be rejected before invoking LibreOffice, got %v", err)
	}
}

func TestConvertPDFOutputLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "document.pdf")
	if err := os.WriteFile(path, []byte("%PDF-1.7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxPDFConversionBytes+1); err != nil {
		t.Fatal(err)
	}
	if pdf, err := readConvertedPDF(path); pdf != nil || err == nil {
		t.Fatal("expected oversized output to be rejected")
	}
}

func renderedInvoice(t *testing.T) []byte {
	t.Helper()
	template, err := os.ReadFile("../../../../examples/app-plugin-template-print-example/templates/invoice.docx")
	if err != nil {
		t.Fatal(err)
	}
	document, err := Render(RenderOptions{Template: template, Data: map[string]any{
		"number":       "INV-PDF-1",
		"customerName": "PDF conversion check",
		"total":        "$3.50",
		"lines":        []map[string]any{{"description": "Line item", "quantity": 1, "unitPrice": "$3.50", "lineTotal": "$3.50"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return document
}
