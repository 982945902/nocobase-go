package templateprint

import "testing"

func TestConversionRequiresRenderedParts(t *testing.T) {
	const input = "<w:p><w:r><w:t>{d.name}</w:t></w:r></w:p>"
	makeDoc := func(xml, rel string) []byte {
		return testDOCX(t, map[string]string{"[Content_Types].xml": "types", "word/document.xml": xml, "_rels/.rels": rel})
	}
	source := makeDoc(input, "original")
	c, err := NewConversion(source)
	if err != nil {
		t.Fatal(err)
	}
	xml, err := RenderXML(input, RenderOptions{Data: map[string]any{"name": "A & B"}})
	if err != nil {
		t.Fatal(err)
	}
	candidate := makeDoc(string(xml), "original")
	c.Record("other", xml)
	if _, err := c.Document(candidate); err == nil {
		t.Fatal("unrelated XML authorized a conversion")
	}
	c.Record(input, xml)
	for _, forged := range [][]byte{source, makeDoc(string(xml), "replacement"), makeDoc("<w:p/>", "original")} {
		if _, err := c.Document(forged); err == nil {
			t.Fatal("unverified document reached converter")
		}
	}
	got, err := c.Document(candidate)
	if err != nil {
		t.Fatal(err)
	}
	requireContains(t, partFromDOCX(t, got, "word/document.xml"), "A &amp; B")
	if partFromDOCX(t, got, "_rels/.rels") != "original" {
		t.Fatal("lost original relationships")
	}
}
