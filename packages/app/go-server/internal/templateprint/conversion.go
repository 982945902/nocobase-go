package templateprint

import (
	"archive/zip"
	"bytes"
	"errors"
)

// Conversion retains only parts from a registered template and the corresponding
// interpreter outputs. The ZIP supplied by a plugin is never sent to LibreOffice.
type Conversion struct {
	source  *zip.Reader
	parts   map[string][]byte
	pending map[string][]string
}

func NewConversion(template []byte) (*Conversion, error) {
	doc, err := openDocument(template)
	if err != nil {
		return nil, err
	}
	c := &Conversion{source: doc, parts: make(map[string][]byte, len(doc.File)), pending: map[string][]string{}}
	for _, file := range doc.File {
		if _, ok := c.parts[file.Name]; ok {
			return nil, errors.New("duplicate template part")
		}
		part, err := readPart(file)
		if err != nil {
			return nil, err
		}
		c.parts[file.Name] = part
		if textPart.MatchString(file.Name) {
			key := string(part)
			c.pending[key] = append(c.pending[key], file.Name)
		}
	}
	return c, nil
}

func (c *Conversion) Record(source string, xml []byte) {
	names := c.pending[source]
	if len(names) == 0 {
		return
	}
	c.parts[names[0]] = xml
	if len(names) == 1 {
		delete(c.pending, source)
	} else {
		c.pending[source] = names[1:]
	}
}

func (c *Conversion) Document(candidate []byte) ([]byte, error) {
	denied := errors.New("unverified document conversion")
	if len(c.pending) != 0 {
		return nil, denied
	}
	doc, err := openDocument(candidate)
	if err != nil || len(doc.File) != len(c.parts) {
		return nil, denied
	}
	seen := make(map[string]bool, len(doc.File))
	for _, file := range doc.File {
		expected, ok := c.parts[file.Name]
		if !ok || seen[file.Name] || file.UncompressedSize64 != uint64(len(expected)) {
			return nil, denied
		}
		actual, err := readPart(file)
		if err != nil || !bytes.Equal(actual, expected) {
			return nil, denied
		}
		seen[file.Name] = true
	}
	var buffer bytes.Buffer
	out := zip.NewWriter(&buffer)
	for _, file := range c.source.File {
		if !textPart.MatchString(file.Name) {
			if err := out.Copy(file); err != nil {
				return nil, err
			}
			continue
		}
		w, err := out.Create(file.Name)
		if err != nil {
			return nil, err
		}
		if _, err = w.Write(c.parts[file.Name]); err != nil {
			return nil, err
		}
	}
	if err := out.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}
