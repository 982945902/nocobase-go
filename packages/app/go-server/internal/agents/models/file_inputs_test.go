package models

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProviderFilePayloads(t *testing.T) {
	request := StreamRequest{Messages: []Message{{Role: "user", Content: "Review these files.", Files: []FilePart{
		{Name: "notes.md", MediaType: "application/octet-stream", Data: []byte("Release notes")},
		{Name: "diagram.png", MediaType: "image/png", Data: []byte{1, 2, 3}},
		{Name: "document.pdf", MediaType: pdfMediaType, Data: []byte{4, 5, 6}},
		{Name: "sheet.xlsx", MediaType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", Data: []byte("UNREADABLE_BYTES")},
	}}}}
	fixtures := []struct {
		provider string
		base     string
		model    string
		want     []string
		reject   []string
	}{
		{"openai", "https://api.openai.com/v1", "configured", []string{`"type":"input_image"`, `data:image/png;base64,AQID`, `"type":"input_file"`, `data:application/pdf;base64,BAUG`}, nil},
		{"anthropic", "https://api.anthropic.com/v1", "configured", []string{`"type":"image"`, `"media_type":"image/png"`, `"data":"AQID"`, `"type":"document"`, `"media_type":"application/pdf"`, `"data":"BAUG"`}, nil},
		{"google", "https://generativelanguage.googleapis.com/v1beta", "configured", []string{`"inlineData"`, `"mimeType":"image/png"`, `"data":"AQID"`, `"mimeType":"application/pdf"`, `"data":"BAUG"`}, nil},
		{"openai-compatible", "https://provider.example.invalid/v1", "configured", []string{`"type":"image_url"`, `data:image/png;base64,AQID`, `"type":"file"`, `data:application/pdf;base64,BAUG`}, nil},
		{"ollama", "https://ollama.com/api", "configured", []string{`"images":["AQID"]`}, []string{`BAUG`}},
		{"alibaba", "https://dashscope.aliyuncs.com/compatible-mode/v1", "configured", []string{`"type":"image_url"`, `data:image/png;base64,AQID`}, []string{`BAUG`}},
		{"moonshotai", "https://api.moonshot.ai/v1", "configured", []string{`"type":"image_url"`, `data:image/png;base64,AQID`}, []string{`BAUG`}},
		{"deepseek", "https://api.deepseek.com", "deepseek-flash", []string{`"type":"image_url"`, `data:image/png;base64,AQID`}, []string{`BAUG`}},
		{"deepseek", "https://api.deepseek.com/v1", "deepseek-flash", []string{"Image input is not configured"}, []string{`AQID`, `BAUG`}},
		{"deepseek", "https://provider.example.invalid/v1", "deepseek-flash", []string{"Image input is not configured"}, []string{`AQID`, `BAUG`}},
		{"deepseek", "https://api.deepseek.com", "different-model", []string{"Image input is not configured"}, []string{`AQID`, `BAUG`}},
		{"cohere", "https://api.cohere.com/v2", "configured", []string{"Image input is not configured"}, []string{`AQID`, `BAUG`}},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.provider+"/"+fixture.base+"/"+fixture.model, func(t *testing.T) {
			c := connection{provider: providerOf(fixture.provider), baseURL: fixture.base}
			_, payload, err := c.chatPayload(fixture.model, request, true)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			for _, expected := range append([]string{"Review these files.", "Release notes", "Attachment not parsed", "sheet.xlsx"}, fixture.want...) {
				if !strings.Contains(text, expected) {
					t.Errorf("missing %q in provider payload", expected)
				}
			}
			for _, forbidden := range append([]string{"UNREADABLE_BYTES", "VU5SRUFEQUJMRV9CWVRFUw=="}, fixture.reject...) {
				if strings.Contains(text, forbidden) {
					t.Errorf("unexpected %q in provider payload", forbidden)
				}
			}
		})
	}
}

func TestInvalidAttachmentStopsPayloadConstruction(t *testing.T) {
	c := connection{provider: providerOf("openai")}
	cases := []struct {
		name, role string
		files      []FilePart
	}{
		{"non-user file", "assistant", []FilePart{{MediaType: "text/plain", Data: []byte("an assistant file")}}},
		{"too many files", "user", make([]FilePart, 101)},
		{"invalid UTF-8", "user", []FilePart{{MediaType: "text/plain", Data: []byte{0xff}}}},
		{"document exceeds character budget", "user", []FilePart{{MediaType: "text/plain", Data: []byte(strings.Repeat("z", 100_001))}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, payload, err := c.chatPayload("configured", StreamRequest{Messages: []Message{{Role: tc.role, Files: tc.files}}}, true)
			if err == nil || payload != nil {
				t.Fatal("invalid input constructed a provider request")
			}
		})
	}
}
