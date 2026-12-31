package apidocs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

type document struct {
	json []byte
	page []byte
}

type jsonObject map[string]json.RawMessage

func parseDocument(body []byte) (jsonObject, string, error) {
	var fields jsonObject
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, "", fmt.Errorf("decode OpenAPI document: %w", err)
	}
	var version string
	if err := json.Unmarshal(fields["openapi"], &version); err != nil || !strings.HasPrefix(version, "3.") {
		return nil, "", errors.New("expected an OpenAPI 3 document")
	}
	var info struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(fields["info"], &info); err != nil || info.Title == "" {
		return nil, "", errors.New("missing OpenAPI document title")
	}
	return fields, info.Title, nil
}

func Export(options Options) ([]byte, error) {
	doc, err := loadForServing(options)
	return doc.json, err
}

func loadForServing(options Options) (document, error) {
	body, err := os.ReadFile(options.DocumentPath)
	if err != nil {
		return document{}, err
	}
	fields, title, err := parseDocument(body)
	if err != nil {
		return document{}, err
	}
	basePath := "/" + strings.Trim(strings.TrimSpace(options.PublicBasePath), "/")
	servers, _ := json.Marshal([]map[string]string{{"url": basePath}})
	fields["servers"] = servers
	if options.SessionCookieName != "" {
		if err := setCookieName(fields, options.SessionCookieName); err != nil {
			return document{}, err
		}
	}
	body, err = json.Marshal(fields)
	if err != nil {
		return document{}, err
	}
	return document{json: body, page: []byte(page(title))}, nil
}

// Update the build-time cookie name when the application supplies the actual
// public cookie name. The other security schemes and settings come from stock.
func setCookieName(fields jsonObject, name string) error {
	var components, schemes, cookie jsonObject
	for _, entry := range []struct {
		parent *jsonObject
		key    string
		child  *jsonObject
	}{
		{&fields, "components", &components},
		{&components, "securitySchemes", &schemes},
		{&schemes, "cookieAuth", &cookie},
	} {
		raw, exists := (*entry.parent)[entry.key]
		if !exists {
			return nil
		}
		if err := json.Unmarshal(raw, entry.child); err != nil {
			return fmt.Errorf("decode %s: %w", entry.key, err)
		}
		if *entry.child == nil {
			return nil
		}
	}
	cookie["name"], _ = json.Marshal(name)
	schemes["cookieAuth"], _ = json.Marshal(cookie)
	components["securitySchemes"], _ = json.Marshal(schemes)
	fields["components"], _ = json.Marshal(components)
	return nil
}
