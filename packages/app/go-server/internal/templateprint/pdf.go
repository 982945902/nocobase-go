package templateprint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	maxDOCXConversionBytes = 32 << 20
	maxPDFConversionBytes  = 64 << 20
)

// ErrConverterUnavailable indicates that LibreOffice could not be found on the host.
var ErrConverterUnavailable = errors.New("LibreOffice PDF converter is unavailable")

// ConvertPDF converts a trusted, application-rendered DOCX to PDF using LibreOffice.
func ConvertPDF(ctx context.Context, document []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(document) == 0 || len(document) > maxDOCXConversionBytes {
		return nil, fmt.Errorf("DOCX input must contain between 1 and %d bytes", maxDOCXConversionBytes)
	}
	converter, err := libreOfficePath()
	if err != nil {
		return nil, err
	}
	tempDir, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, fmt.Errorf("resolve PDF conversion temp directory: %w", err)
	}
	workspace, err := os.MkdirTemp(tempDir, "nocobase-pdf-")
	if err != nil {
		return nil, fmt.Errorf("create PDF conversion workspace: %w", err)
	}
	defer os.RemoveAll(workspace)

	input := filepath.Join(workspace, "document.docx")
	if err := os.WriteFile(input, document, 0600); err != nil {
		return nil, fmt.Errorf("write DOCX for PDF conversion: %w", err)
	}
	profilePath := filepath.ToSlash(filepath.Join(workspace, "profile"))
	if !strings.HasPrefix(profilePath, "/") {
		profilePath = "/" + profilePath
	}
	profile := url.URL{Scheme: "file", Path: profilePath}
	command := newConverterCommand(ctx, converter,
		"-env:UserInstallation="+profile.String(),
		"--headless", "--convert-to", "pdf:writer_pdf_Export", "--outdir", workspace, input,
	)
	command.Dir = workspace
	command.Env = append(command.Environ(), "TMPDIR="+workspace, "TMP="+workspace, "TEMP="+workspace)
	err = command.Run()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrConverterUnavailable
	}
	if err != nil {
		return nil, fmt.Errorf("convert DOCX to PDF with LibreOffice: %w", err)
	}
	return readConvertedPDF(filepath.Join(workspace, "document.pdf"))
}

func libreOfficePath() (string, error) {
	for _, name := range []string{"soffice", "libreoffice"} {
		if converter, err := exec.LookPath(name); err == nil {
			return filepath.Abs(converter)
		}
	}
	if runtime.GOOS == "darwin" {
		if converter, err := exec.LookPath("/Applications/LibreOffice.app/Contents/MacOS/soffice"); err == nil {
			return converter, nil
		}
	}
	return "", ErrConverterUnavailable
}

func readConvertedPDF(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open LibreOffice PDF output: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat LibreOffice PDF output: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() < int64(len("%PDF-")) || info.Size() > maxPDFConversionBytes {
		return nil, fmt.Errorf("LibreOffice PDF output must be a regular file between %d and %d bytes", len("%PDF-"), maxPDFConversionBytes)
	}
	pdf := make([]byte, info.Size())
	if _, err := io.ReadFull(file, pdf); err != nil {
		return nil, fmt.Errorf("read LibreOffice PDF output: %w", err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return nil, errors.New("LibreOffice output lacks a PDF header")
	}
	return pdf, nil
}
