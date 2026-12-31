package knowledge

import (
	"archive/zip"
	"context"
	"encoding/csv"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type localExtractor struct{}

const maxExtracted = 1_000_000

func (localExtractor) Extract(ctx context.Context, ext string, in io.Reader) (string, error) {
	switch ext {
	case "txt", "md", "json":
		data, err := io.ReadAll(io.LimitReader(in, 4*maxExtracted+1))
		if err != nil {
			return "", err
		}
		if len(data) > 4*maxExtracted {
			return "", fmt.Errorf("the extracted text exceeds its budget")
		}
		return strings.TrimPrefix(strings.ToValidUTF8(string(data), "�"), "\ufeff"), nil
	case "csv":
		input := &io.LimitedReader{R: in, N: 4*maxExtracted + 1}
		rows := csv.NewReader(input)
		rows.FieldsPerRecord = -1
		rows.LazyQuotes = true
		data, err := rows.ReadAll()
		if err != nil {
			return "", err
		}
		if input.N == 0 {
			return "", fmt.Errorf("the CSV input exceeds its budget")
		}
		if len(data) > 0 && len(data[0]) > 0 {
			data[0][0] = strings.TrimPrefix(data[0][0], "\ufeff")
		}
		return rowsMarkdown(data)
	case "docx", "pptx", "xlsx", "xlsm":
		input, ok := in.(interface {
			io.ReaderAt
			io.Seeker
		})
		if !ok {
			return "", fmt.Errorf("office extraction requires a seekable file")
		}
		size, err := input.Seek(0, io.SeekEnd)
		if err != nil {
			return "", err
		}
		zr, err := zip.NewReader(input, size)
		if err != nil {
			return "", err
		}
		return office(ctx, ext, zr)
	case "pdf":
		return extractPDF(ctx, in)
	case "doc", "xls":
		return extractLegacyOffice(ctx, ext, in)
	default:
		return "", ErrUnsupportedFile
	}
}

func extractPDF(ctx context.Context, in io.Reader) (string, error) {
	text, err := extractCommand(ctx, in, "pdftotext", "-enc", "UTF-8", "-", "-")
	if err != nil {
		return "", err
	}
	pages := strings.Split(strings.TrimSuffix(text, "\f"), "\f")
	for i := range pages {
		pages[i] = strings.TrimSpace(pages[i])
		if len(pages) > 1 {
			pages[i] = fmt.Sprintf("## Page %d\n\n%s", i+1, pages[i])
		}
	}
	return strings.Join(pages, "\n\n"), nil
}

func extractLegacyOffice(ctx context.Context, ext string, in io.Reader) (string, error) {
	binary := "antiword"
	if ext == "xls" {
		binary = "xls2csv"
	}
	command, err := exec.LookPath(binary)
	if err != nil {
		return "", fmt.Errorf("%s is required to extract %s files", binary, ext)
	}
	dir, err := os.MkdirTemp("", "knowledge-extract-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	name := filepath.Join(dir, "input."+ext)
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(f, in)
	closeErr := f.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	text, err := extractCommand(ctx, nil, command, name)
	if err != nil || ext == "doc" {
		return text, err
	}
	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	rows, err := reader.ReadAll()
	if err != nil {
		return "", err
	}
	return rowsMarkdown(rows)
}

type extractionOutput struct{ strings.Builder }

func (out *extractionOutput) Write(data []byte) (int, error) {
	if len(data) > 4*maxExtracted-out.Len() {
		return 0, fmt.Errorf("the extracted text exceeds its budget")
	}
	return out.Builder.Write(data)
}

func extractCommand(ctx context.Context, in io.Reader, binary string, args ...string) (string, error) {
	command, err := exec.LookPath(binary)
	if err != nil {
		return "", fmt.Errorf("%s is required to extract this file", binary)
	}
	cmd := exec.CommandContext(ctx, command, args...)
	var out extractionOutput
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, &out, io.Discard
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s could not extract this file: %w", filepath.Base(binary), err)
	}
	return strings.ToValidUTF8(out.String(), "�"), nil
}

func rowsMarkdown(rows [][]string) (string, error) {
	width := 0
	out := rows[:0]
	for _, row := range rows {
		for i, v := range row {
			row[i] = strings.TrimSpace(strings.NewReplacer("|", "\\|", "\r\n", " ", "\n", " ").Replace(v))
		}
		for len(row) > 0 && row[len(row)-1] == "" {
			row = row[:len(row)-1]
		}
		if len(row) > 0 {
			out = append(out, row)
			width = max(width, len(row))
		}
	}
	if len(out) == 0 {
		return "", nil
	}
	if width > 16_384 {
		return "", fmt.Errorf("the spreadsheet has too many columns")
	}
	var b strings.Builder
	line := func(row []string) {
		b.WriteString("| ")
		for i := range width {
			if i > 0 {
				b.WriteString(" | ")
			}
			if i < len(row) {
				b.WriteString(row[i])
			}
		}
		b.WriteString(" |")
	}
	table := func() { line(out[0]); b.WriteString("\n|" + strings.Repeat(" --- |", width)) }
	table()
	for i, row := range out[1:] {
		if i > 0 && i%50 == 0 {
			b.WriteString("\n\n")
			table()
		}
		b.WriteByte('\n')
		line(row)
		if b.Len() > 4*maxExtracted {
			return "", fmt.Errorf("the extracted text exceeds its budget")
		}
	}
	return b.String(), nil
}

func office(ctx context.Context, ext string, zr *zip.Reader) (string, error) {
	entries := map[string]*zip.File{}
	for _, f := range zr.File {
		entries[f.Name] = f
	}
	var parts []string
	switch ext {
	case "docx":
		f := entries["word/document.xml"]
		if f == nil {
			return "", fmt.Errorf("the document has no body")
		}
		paragraphs, err := officeParagraphs(ctx, f, true)
		if err != nil {
			return "", err
		}
		parts = paragraphs
	case "pptx":
		slides := []struct {
			number int
			file   *zip.File
		}{}
		for name, f := range entries {
			if !strings.HasPrefix(name, "ppt/slides/slide") || !strings.HasSuffix(name, ".xml") {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "ppt/slides/slide"), ".xml"))
			if err == nil {
				slides = append(slides, struct {
					number int
					file   *zip.File
				}{n, f})
			}
		}
		sort.Slice(slides, func(i, j int) bool { return slides[i].number < slides[j].number })
		if len(slides) == 0 {
			return "", fmt.Errorf("the presentation has no slides")
		}
		total := 0
		for i, slide := range slides {
			paragraphs, err := officeParagraphs(ctx, slide.file, false)
			if err != nil {
				return "", err
			}
			if text := strings.Join(paragraphs, "\n\n"); text != "" {
				total += len(text) + 32
				if total > 4*maxExtracted {
					return "", fmt.Errorf("the extracted text exceeds its budget")
				}
				parts = append(parts, fmt.Sprintf("## Slide %d\n\n%s", i+1, text))
			}
		}
	default:
		return spreadsheet(ctx, entries)
	}
	return strings.Join(parts, "\n\n"), nil
}

func xmlEntry(f *zip.File) (*xml.Decoder, io.Closer, error) {
	if f.UncompressedSize64 > 16*maxExtracted {
		return nil, nil, fmt.Errorf("office document XML exceeds its budget")
	}
	stream, err := f.Open()
	if err != nil {
		return nil, nil, err
	}
	return xml.NewDecoder(io.LimitReader(stream, 16*maxExtracted+1)), stream, nil
}

func officeParagraphs(ctx context.Context, file *zip.File, headings bool) ([]string, error) {
	d, stream, err := xmlEntry(file)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	out := []string{}
	var para strings.Builder
	inText := false
	heading := 0
	size := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "p":
				para.Reset()
				heading = 0
			case "pStyle":
				if headings {
					for _, a := range t.Attr {
						value := strings.ToLower(a.Value)
						if strings.HasPrefix(value, "heading") {
							heading, _ = strconv.Atoi(strings.TrimPrefix(value, "heading"))
						}
					}
				}
			case "t":
				inText = true
			case "tab":
				para.WriteByte('\t')
			case "br":
				para.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				para.Write(t)
			}
		case xml.EndElement:
			if t.Name.Local == "t" {
				inText = false
			}
			if t.Name.Local == "p" {
				text := strings.TrimSpace(para.String())
				if text != "" {
					if heading > 0 && heading <= 6 {
						text = strings.Repeat("#", heading) + " " + text
					}
					size += len(text) + 2
					if size > 4*maxExtracted {
						return nil, fmt.Errorf("the extracted text exceeds its budget")
					}
					out = append(out, text)
				}
			}
		}
	}
	return out, nil
}

type sheetString struct {
	Text string `xml:"t"`
	Runs []struct {
		Text string `xml:"t"`
	} `xml:"r"`
}

func (s sheetString) value() string {
	if len(s.Runs) == 0 {
		return s.Text
	}
	var out strings.Builder
	for _, run := range s.Runs {
		out.WriteString(run.Text)
	}
	return out.String()
}
func decodeEntry(f *zip.File, dest any) error {
	if f == nil {
		return fmt.Errorf("missing office document part")
	}
	decoder, stream, err := xmlEntry(f)
	if err != nil {
		return err
	}
	defer stream.Close()
	return decoder.Decode(dest)
}
func spreadsheet(ctx context.Context, entries map[string]*zip.File) (string, error) {
	var book struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
			ID   string `xml:"id,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := decodeEntry(entries["xl/workbook.xml"], &book); err != nil {
		return "", err
	}
	var rel struct {
		Items []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
			Mode   string `xml:"TargetMode,attr"`
		} `xml:"Relationship"`
	}
	if err := decodeEntry(entries["xl/_rels/workbook.xml.rels"], &rel); err != nil {
		return "", err
	}
	targets := map[string]string{}
	for _, item := range rel.Items {
		if item.Mode == "External" {
			continue
		}
		p := item.Target
		if strings.HasPrefix(p, "/") {
			p = strings.TrimLeft(p, "/")
		} else {
			p = path.Join("xl", p)
		}
		if strings.HasPrefix(p, "xl/") {
			targets[item.ID] = p
		}
	}
	var shared struct {
		Strings []sheetString `xml:"si"`
	}
	if f := entries["xl/sharedStrings.xml"]; f != nil {
		if err := decodeEntry(f, &shared); err != nil {
			return "", err
		}
	}
	var parts []string
	total := 0
	for _, sheet := range book.Sheets {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var sheetData struct {
			Rows []struct {
				Cells []struct {
					Address string      `xml:"r,attr"`
					Type    string      `xml:"t,attr"`
					Value   string      `xml:"v"`
					Inline  sheetString `xml:"is"`
				} `xml:"c"`
			} `xml:"sheetData>row"`
		}
		if err := decodeEntry(entries[targets[sheet.ID]], &sheetData); err != nil {
			return "", err
		}
		rows := make([][]string, 0, len(sheetData.Rows))
		for _, row := range sheetData.Rows {
			values := []string{}
			for _, cell := range row.Cells {
				column := 0
				for _, ch := range cell.Address {
					if ch < 'A' || ch > 'Z' {
						break
					}
					column = column*26 + int(ch-'A') + 1
					if column > 16_384 {
						return "", fmt.Errorf("invalid spreadsheet column")
					}
				}
				if column == 0 {
					column = len(values) + 1
				}
				for len(values) < column {
					values = append(values, "")
				}
				value := cell.Value
				switch cell.Type {
				case "s":
					if at, err := strconv.Atoi(value); err == nil && at >= 0 && at < len(shared.Strings) {
						value = shared.Strings[at].value()
					}
				case "inlineStr":
					value = cell.Inline.value()
				case "b":
					if value == "1" {
						value = "TRUE"
					} else {
						value = "FALSE"
					}
				}
				values[column-1] = value
			}
			rows = append(rows, values)
		}
		md, err := rowsMarkdown(rows)
		if err != nil {
			return "", err
		}
		if md != "" {
			total += len(sheet.Name) + len(md) + 8
			if total > 4*maxExtracted {
				return "", fmt.Errorf("the extracted text exceeds its budget")
			}
			parts = append(parts, "## "+sheet.Name+"\n\n"+md)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}
