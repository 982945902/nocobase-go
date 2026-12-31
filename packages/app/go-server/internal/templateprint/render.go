package templateprint

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Formatter synchronously converts a marker value to a string or number.
// Missing values are passed as nil. Arguments are the literals in the marker.
type Formatter func(value any, args ...string) (any, error)

// RenderOptions supplies an application-owned DOCX template and its data root.
// Timezone is an IANA name and defaults to UTC. Formatters are local to one call.
type RenderOptions struct {
	Template   []byte
	Data       any
	Timezone   string
	Formatters map[string]Formatter
}

// Render produces a DOCX archive of the same document with the data applied.
func Render(options RenderOptions) ([]byte, error) {
	doc, err := openDocument(options.Template)
	if err != nil {
		return nil, err
	}
	formatters, err := createFormatters(options)
	if err != nil {
		return nil, err
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for _, file := range doc.File {
		if !textPart.MatchString(file.Name) {
			if err := writer.Copy(file); err != nil {
				return nil, err
			}
			continue
		}
		if err := renderFile(writer, file, options.Data, formatters); err != nil {
			return nil, fmt.Errorf("%s: %w", file.Name, err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func renderFile(writer *zip.Writer, file *zip.File, data any, formatters map[string]Formatter) error {
	source, err := readPart(file)
	if err != nil {
		return err
	}
	rendered, err := renderPart(source, data, formatters)
	if err != nil {
		return err
	}
	if bytes.Equal(source, rendered) {
		return writer.Copy(file)
	}
	header := file.FileHeader
	part, err := writer.CreateHeader(&header)
	if err != nil {
		return err
	}
	_, err = part.Write(rendered)
	return err
}

func RenderXML(xml string, options RenderOptions) ([]byte, error) {
	formatters, err := createFormatters(options)
	if err != nil {
		return nil, err
	}
	return renderPart([]byte(xml), options.Data, formatters)
}

func renderPart(source []byte, data any, formatters map[string]Formatter) ([]byte, error) {
	paragraphs, err := readParagraphs(source, true)
	if err != nil {
		return nil, err
	}
	markers := collectMarkers(source, paragraphs)
	if len(markers) == 0 {
		return source, nil
	}
	sections, err := collectLoops(markers)
	if err != nil {
		return nil, err
	}
	blocks, err := collectBlocks(source, markers, formatters)
	if err != nil {
		return nil, err
	}
	sections = append(sections, blocks...)
	sort.SliceStable(sections, func(i, j int) bool {
		if sections[i].body.start == sections[j].body.start {
			return sections[i].boundaryEnd > sections[j].boundaryEnd
		}
		return sections[i].body.start < sections[j].body.start
	})
	root, err := plan(span{0, len(source)}, markers, sections, formatters)
	if err != nil {
		return nil, err
	}
	state := renderState{source: source, data: data, formatters: formatters, rows: map[string]loopRow{}}
	state.output.Grow(len(source))
	if err := state.write(root); err != nil {
		return nil, err
	}
	return state.output.Bytes(), nil
}

type marker struct {
	spans          []textSpan
	paragraph      *element
	path           []pathStep
	calls          []call
	prefix, suffix bool
}

func collectMarkers(source []byte, paragraphs []*paragraph) []*marker {
	var markers []*marker
	for _, p := range paragraphs {
		text := p.text()
		for _, index := range renderMarker.FindAllStringIndex(text, -1) {
			steps, calls := parseExpression(text[index[0]:index[1]])
			markers = append(markers, &marker{
				spans: p.sourceSpans(source, index[0], index[1]), paragraph: p.node, path: steps, calls: calls,
				prefix: index[0] != 0, suffix: index[1] != len(text),
			})
		}
	}
	sort.Slice(markers, func(i, j int) bool { return markers[i].spans[0].start < markers[j].spans[0].start })
	return markers
}

type repetition struct {
	body        span
	boundaryEnd int
	path        []pathStep
	iterator    byte
	filters     []string
	hasFields   bool
	key         string
	condition   *conditionalBlock
}

func appendStep(key *strings.Builder, step pathStep) {
	if !step.indexed {
		key.WriteByte('.')
		key.WriteString(step.key)
		return
	}
	key.WriteByte('[')
	if step.iterator == 0 {
		key.WriteString(strconv.Itoa(step.position))
	} else {
		key.WriteByte(step.iterator)
	}
	key.WriteByte(']')
}

func collectLoops(markers []*marker) ([]*repetition, error) {
	type candidate struct {
		first     *element
		filters   []string
		hasFields bool
	}
	pending := map[string]candidate{}
	boundaries := map[string]int{}
	var loops []*repetition
	for _, marker := range markers {
		var key strings.Builder
		for index, step := range marker.path {
			appendStep(&key, step)
			if step.iterator == 0 {
				continue
			}
			name := key.String()
			if marker.paragraph.start < boundaries[name] {
				break
			}
			candidate := pending[name]
			if !step.next {
				if candidate.first == nil {
					candidate.first = marker.paragraph
				}
				if !slices.Contains(candidate.filters, step.filter) {
					candidate.filters = append(candidate.filters, step.filter)
				}
				candidate.hasFields = candidate.hasFields || !marker.path[len(marker.path)-1].indexed
				pending[name] = candidate
				continue
			}
			if candidate.first == nil {
				if boundaries[name] != 0 || step.iterator != 'i' {
					break
				}
				return nil, fmt.Errorf("missing current-row marker for %s", name)
			}
			if candidate.first == marker.paragraph {
				return nil, fmt.Errorf("repetition markers for %s must delimit separate blocks", name)
			}
			from, to := siblings(candidate.first, marker.paragraph)
			if from == nil || to == nil {
				return nil, fmt.Errorf("invalid repetition boundary for %s", name)
			}
			loops = append(loops, &repetition{
				body: span{from.start, to.start}, boundaryEnd: to.end, path: marker.path[:index],
				iterator: step.iterator, filters: candidate.filters, key: name, hasFields: candidate.hasFields,
			})
			boundaries[name] = to.end
			delete(pending, name)
			break
		}
	}
	return loops, nil
}

func siblings(left, right *element) (*element, *element) {
	for a := left; a != nil; a = a.parent {
		for b := right; b != nil; b = b.parent {
			if a != b && a.parent == b.parent {
				return a, b
			}
		}
	}
	return nil, nil
}

type region struct {
	span
	changes []change
}

type change struct {
	marker *marker
	loop   *repetition
	body   *region
}

func plan(bounds span, markers []*marker, loops []*repetition, formatters map[string]Formatter) (*region, error) {
	result := &region{span: bounds}
	current := bounds.start
	for len(markers) > 0 || len(loops) > 0 {
		if len(loops) != 0 && (len(markers) == 0 || loops[0].body.start <= markers[0].spans[0].start) {
			loop := loops[0]
			if loop.body.start < current || loop.boundaryEnd > bounds.end {
				return nil, errors.New("overlapping template block boundaries")
			}
			innerEnd := sort.Search(len(loops), func(i int) bool { return loops[i].body.start >= loop.body.end })
			bodyEnd := sort.Search(len(markers), func(i int) bool { return markers[i].spans[0].start >= loop.body.end })
			body, err := plan(loop.body, markers[:bodyEnd], loops[1:innerEnd], formatters)
			if err != nil {
				return nil, err
			}
			result.changes = append(result.changes, change{loop: loop, body: body})
			current = loop.boundaryEnd
			markers = markers[sort.Search(len(markers), func(i int) bool { return markers[i].spans[0].start >= current }):]
			loops = loops[sort.Search(len(loops), func(i int) bool { return loops[i].body.start >= current }):]
			continue
		}
		marker := markers[0]
		end := marker.spans[len(marker.spans)-1].end
		if marker.spans[0].start < current || end > bounds.end {
			return nil, errors.New("marker crosses a template block boundary")
		}
		if err := validateCalls(marker.calls, formatters); err != nil {
			return nil, err
		}
		result.changes = append(result.changes, change{marker: marker})
		current = end
		markers = markers[1:]
	}
	return result, nil
}

type renderState struct {
	source     []byte
	data       any
	formatters map[string]Formatter
	rows       map[string]loopRow
	output     bytes.Buffer
}

type loopRow struct {
	value any
	index int
}

func (r *renderState) resolve(path []pathStep) (any, int) {
	var key strings.Builder
	value := r.data
	rowIndex := 0
	for _, step := range path {
		appendStep(&key, step)
		switch {
		case !step.indexed:
			value = property(value, step.key)
		case step.iterator == 0:
			value = indexedValue(value, step, step.position)
		default:
			if step.next {
				return nil, rowIndex
			}
			if row, ok := r.rows[key.String()]; ok {
				value, rowIndex = row.value, row.index
				if step.filter != "" && !matchFilter(value, step.filter) {
					value = nil
				}
			} else {
				value = indexedValue(value, step, 0)
			}
		}
	}
	return value, rowIndex
}

func (r *renderState) write(region *region) error {
	cursor := region.start
	for _, change := range region.changes {
		if change.loop != nil {
			loop := change.loop
			r.output.Write(r.source[cursor:loop.body.start])
			if loop.condition != nil {
				include, err := r.include(loop.condition)
				if err != nil {
					return err
				}
				if include {
					if err := r.write(change.body); err != nil {
						return err
					}
				} else {
					r.output.Write(loop.condition.bridge)
				}
				cursor = loop.boundaryEnd
				continue
			}
			collection, _ := r.resolve(loop.path)
			if rows := array(collection); loop.hasFields && rows.IsValid() {
				printed := 0
				for index := range rows.Len() {
					row := rows.Index(index).Interface()
					if slices.ContainsFunc(loop.filters, func(filter string) bool { return filter == "" || matchFilter(row, filter) }) {
						r.rows[loop.key] = loopRow{value: row, index: printed}
						printed++
						if err := r.write(change.body); err != nil {
							return err
						}
						if loop.iterator != 'i' {
							break
						}
					}
				}
				delete(r.rows, loop.key)
			}
			cursor = loop.boundaryEnd
			continue
		}
		marker := change.marker
		var output string
		var lineBreaks bool
		if marker.path != nil && !marker.path[len(marker.path)-1].indexed {
			value, breaks, err := r.evaluate(marker.path, marker.calls)
			if err != nil {
				return err
			}
			output, lineBreaks = stringValue(value), breaks
		}
		for i, span := range marker.spans {
			r.output.Write(r.source[cursor:span.start])
			if i == 0 {
				escaped := escapeValue(output, span.cdata)
				if lineBreaks && !span.cdata && word(span.node.name, "t") {
					escaped = wordBreaks.Replace(escaped)
				}
				r.output.WriteString(escaped)
			}
			cursor = span.end
		}
	}
	r.output.Write(r.source[cursor:region.end])
	return nil
}

func validateCalls(calls []call, formatters map[string]Formatter) error {
	for _, call := range calls {
		if formatters[call.name] == nil && !slices.Contains(conditionalNames, call.name) {
			return fmt.Errorf("Missing formatter: %s", call.name)
		}
	}
	return nil
}

func (r *renderState) evaluate(path []pathStep, calls []call) (any, bool, error) {
	value, rowIndex := r.resolve(path)
	lineBreaks := false
	currencyCode := "EUR"
	var condition conditionalValue
	for _, call := range calls {
		var err error
		args := r.arguments(path, call.args)
		switch call.name {
		case "count":
			start, _ := strconv.Atoi(arg(args, 0, "1"))
			value = start + rowIndex
		case "convCRLF":
			lineBreaks = true
		case "convCurr":
			currencyCode = arg(args, 0, "EUR")
			value, err = r.formatters[call.name](value, args...)
		case "formatC":
			value, err = r.formatters[call.name](value, arg(args, 0, ""), currencyCode)
			currencyCode = "EUR"
		default:
			if slices.Contains(conditionalNames, call.name) {
				condition.value = value
				condition = applyCondition(call.name, condition, args)
				value = condition.value
			} else {
				value, err = r.formatters[call.name](value, args...)
			}
		}
		if err != nil {
			return nil, false, fmt.Errorf("formatter %s: %w", call.name, err)
		}
		if condition.stop {
			break
		}
	}
	if condition.active {
		condition.value = value
		return condition, lineBreaks, nil
	}
	return value, lineBreaks, nil
}

func (r *renderState) arguments(path []pathStep, args []string) []string {
	var result []string
	for i, arg := range args {
		if !strings.HasPrefix(arg, ".") {
			continue
		}
		field := strings.TrimLeft(arg, ".")
		levels := len(arg) - len(field)
		steps, _ := parseExpression("{d." + field + "}")
		if len(steps) == 0 || levels > len(path) {
			continue
		}
		if result == nil {
			result = slices.Clone(args)
		}
		parent, _ := r.resolve(path[:len(path)-levels])
		for _, step := range steps {
			if step.indexed {
				parent = indexedValue(parent, step, step.position)
			} else {
				parent = property(parent, step.key)
			}
		}
		result[i] = engineString(parent)
	}
	if result == nil {
		return args
	}
	return result
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
var wordBreaks = strings.NewReplacer("\r\n", "</w:t><w:br/><w:t>", "\n", "</w:t><w:br/><w:t>", "\r", "</w:t><w:br/><w:t>")

func escapeValue(value string, cdata bool) string {
	if cdata {
		return strings.ReplaceAll(value, "]]>", "]]]]><![CDATA[>")
	}
	return xmlEscaper.Replace(value)
}
