// Package templateprint inspects and renders application-owned DOCX templates.
package templateprint

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// TemplateError identifies an invalid marker in a one-based Word paragraph.
type TemplateError struct {
	Part      string `json:"part"`
	Paragraph int    `json:"paragraph"`
	Marker    string `json:"marker"`
	Message   string `json:"message"`
}

// Inspection describes the data paths and repetition roots in a DOCX template.
type Inspection struct {
	Variables []string        `json:"variables"`
	Loops     []string        `json:"loops"`
	Errors    []TemplateError `json:"errors"`
}

var textPart = regexp.MustCompile(`^word/(document|header[0-9]*|footer[0-9]*|footnotes|endnotes)\.xml$`)

func openDocument(template []byte) (*zip.Reader, error) {
	doc, err := zip.NewReader(bytes.NewReader(template), int64(len(template)))
	if err != nil {
		return nil, err
	}
	if docHasFile(doc, "word/document.xml") && docHasFile(doc, "[Content_Types].xml") {
		return doc, nil
	}
	return nil, errors.New("Expected a DOCX template")
}

func docHasFile(doc *zip.Reader, name string) bool {
	for _, file := range doc.File {
		if file.Name == name && !file.FileInfo().IsDir() {
			return true
		}
	}
	return false
}

func readPart(file *zip.File) ([]byte, error) {
	reader, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

type span struct{ start, end int }

type element struct {
	span
	name       xml.Name
	parent     *element
	openEnd    int
	closeStart int
}

type textRun struct {
	span
	text  string
	node  *element
	cdata bool
}

type paragraph struct {
	number int
	node   *element
	runs   []textRun
}

func word(name xml.Name, local string) bool { return name.Space == "w" && name.Local == local }

func readParagraphs(source []byte, render bool) ([]*paragraph, error) {
	decoder := xml.NewDecoder(bytes.NewReader(source))
	var paragraphs []*paragraph
	var node *element
	var active []*paragraph
	var hasRoot bool
	for {
		start := int(decoder.InputOffset())
		token, err := decoder.RawToken()
		end := int(decoder.InputOffset())
		if errors.Is(err, io.EOF) && node == nil && hasRoot {
			return paragraphs, nil
		}
		if err != nil {
			return nil, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if node == nil {
				if hasRoot {
					return nil, errors.New("multiple XML root elements")
				}
				hasRoot = true
			}
			node = &element{span: span{start: start}, name: token.Name, parent: node, openEnd: end}
			if word(token.Name, "p") {
				p := &paragraph{number: len(paragraphs) + 1, node: node}
				paragraphs = append(paragraphs, p)
				active = append(active, p)
			}
		case xml.EndElement:
			if node == nil || node.name != token.Name {
				return nil, fmt.Errorf("unexpected closing element %s", token.Name.Local)
			}
			node.end = end
			node.closeStart = start
			if word(token.Name, "p") {
				active = active[:len(active)-1]
			}
			node = node.parent
		case xml.CharData:
			if node == nil && len(bytes.TrimSpace(token)) != 0 {
				return nil, errors.New("text outside XML root element")
			}
			if len(active) != 0 && node != nil && acceptsText(node.name, render) && len(token) != 0 {
				p := active[len(active)-1]
				cdata := bytes.HasPrefix(source[start:end], []byte("<![CDATA["))
				if cdata {
					start += len("<![CDATA[")
					end -= len("]]>")
				}
				p.runs = append(p.runs, textRun{span: span{start, end}, text: string(token), node: node, cdata: cdata})
			}
		}
	}
}

func acceptsText(name xml.Name, render bool) bool {
	return word(name, "t") || (render && (word(name, "instrText") || word(name, "delText") || word(name, "delInstrText") ||
		(name.Local == "t" && (name.Space == "a" || name.Space == "m"))))
}

func (p *paragraph) text() string {
	var text strings.Builder
	for _, run := range p.runs {
		text.WriteString(run.text)
	}
	return text.String()
}

// sourceSpans maps a marker's decoded text offsets back to the original XML.
// The portions of its runs between these spans keep their original formatting.
type textSpan struct {
	span
	node  *element
	cdata bool
}

func (p *paragraph) sourceSpans(source []byte, start, end int) []textSpan {
	var spans []textSpan
	offset := 0
	for _, run := range p.runs {
		next := offset + len(run.text)
		if start < next && end > offset {
			spans = append(spans, textSpan{
				span:  span{run.sourceOffset(source, max(0, start-offset)), run.sourceOffset(source, min(len(run.text), end-offset))},
				node:  run.node,
				cdata: run.cdata,
			})
		}
		offset = next
		if offset >= end {
			break
		}
	}
	return spans
}

func (r textRun) sourceOffset(source []byte, offset int) int {
	raw := source[r.start:r.end]
	if len(raw) == len(r.text) {
		return r.start + offset
	}
	var pos int
	for decoded := 0; decoded < offset; {
		_, size := utf8.DecodeRuneInString(r.text[decoded:])
		switch {
		case raw[pos] == '&' && !r.cdata:
			pos += bytes.IndexByte(raw[pos:], ';') + 1
		case raw[pos] == '\r' && pos+1 < len(raw) && raw[pos+1] == '\n':
			pos += 2
		default:
			pos += size
		}
		decoded += size
	}
	return r.start + pos
}

// Inspect reads DOCX body, header, footer and note paragraphs for markers.
func Inspect(template []byte) (Inspection, error) {
	result := Inspection{Variables: []string{}, Loops: []string{}, Errors: []TemplateError{}}
	doc, err := openDocument(template)
	if err != nil {
		return result, err
	}
	variables, loops := map[string]bool{}, map[string]bool{}
	for _, file := range doc.File {
		if !textPart.MatchString(file.Name) {
			continue
		}
		source, err := readPart(file)
		if err != nil {
			return result, err
		}
		paragraphs, err := readParagraphs(source, false)
		if err != nil {
			return result, fmt.Errorf("%s: %w", file.Name, err)
		}
		for _, p := range paragraphs {
			for _, marker := range inspectionMarker.FindAllString(p.text(), -1) {
				match := inspectionExpression.FindStringSubmatch(marker)
				if match == nil {
					message := "Invalid data path or formatter syntax"
					if !strings.HasSuffix(marker, "}") {
						message = "Missing closing brace"
					}
					result.Errors = append(result.Errors, TemplateError{file.Name, p.number, marker, message})
					continue
				}
				path := nextIndex.ReplaceAllString(match[1], `[$1]`)
				if !variables[path] {
					variables[path] = true
					result.Variables = append(result.Variables, path)
				}
				for _, index := range loopIndex.FindAllStringIndex(path, -1) {
					loop := path[:index[0]]
					if !loops[loop] {
						loops[loop] = true
						result.Loops = append(result.Loops, loop)
					}
				}
			}
		}
	}
	return result, nil
}
