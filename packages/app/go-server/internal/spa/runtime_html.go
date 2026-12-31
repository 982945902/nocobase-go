package spa

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

const runtimeConfigID = "nocobase-runtime-config"
const defaultLocale = "en-US"

var (
	relativeURLPattern = regexp.MustCompile(`(?i)\s(?:src|href|content)\s*=\s*["']\./`)
	runtimePattern     = regexp.MustCompile(`(?is)<script\b[^>]*\sid=(?:"` + runtimeConfigID + `"|'` + runtimeConfigID + `')[^>]*>.*?</script>\s*`)
	modulePattern      = regexp.MustCompile(`(?i)<script\b[^>]*\stype=(?:"module"|'module')[^>]*>`)
	titlePattern       = regexp.MustCompile(`(?i)<title>[^<]*</title>`)
	linkPattern        = regexp.MustCompile(`(?i)[ \t]*<link\b[^>]*>\s*`)
	relPattern         = regexp.MustCompile("(?i)\\srel\\s*=\\s*(?:\"([^\"]*)\"|'([^']*)'|([^\\s\"'=<>`]+))")
	headPattern        = regexp.MustCompile(`(?i)<head\b[^>]*>`)
	shareMetaPattern   = regexp.MustCompile(`(?i)<meta\b[^>]*\s(?:property|name)=["'](?:og|twitter):image["'][^>]*>`)
	metaContentPattern = regexp.MustCompile(`(?i)\scontent=(?:"[^"]*"|'[^']*')`)
	localePattern      = regexp.MustCompile(`(?i)^(?:[a-z]{2,3}|[a-z]{5,8})(?:-[a-z]{4})?(?:-(?:[a-z]{2}|[0-9]{3}))?((?:-(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3}))*)((?:-[0-9a-wy-z](?:-[a-z0-9]{2,8})+)*)(?:-x(?:-[a-z0-9]{1,8})+)?$`)

	textEscaper      = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	attributeEscaper = strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;")
	jsonEscaper      = strings.NewReplacer("<", `\u003C`, ">", `\u003E`, "&", `\u0026`, "\u2028", `\u2028`, "\u2029", `\u2029`)
)

type runtimeConfig struct {
	Version int             `json:"version"`
	Config  map[string]any  `json:"config"`
	Public  *map[string]any `json:"public,omitempty"`
}

type pageRenderer struct {
	basePath string
	block    string
	title    string
	favicon  string
	share    string
	locale   string
}

func newPageRenderer(basePath string, config, public map[string]any) (pageRenderer, error) {
	if config == nil {
		config = map[string]any{}
	}
	payload := runtimeConfig{Version: 1, Config: config}
	if public != nil {
		payload.Public = &public
	}
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return pageRenderer{}, err
	}

	// Read branding from the serialized shape so typed maps and structs behave like browser config objects.
	var browser runtimeConfig
	decoder := json.NewDecoder(&data)
	decoder.UseNumber()
	encoded := strings.TrimSuffix(data.String(), "\n")
	if err := decoder.Decode(&browser); err != nil {
		return pageRenderer{}, err
	}
	localeConfig := browser.Config
	if browser.Public != nil {
		localeConfig = *browser.Public
	}
	app := section(browser.Config, "app")
	origin := publicOrigin(app["publicOrigin"])
	logo := app["logo"]
	share := brandURL(logo, false, origin, basePath)
	if variants, ok := logo.(map[string]any); ok {
		for _, key := range [...]string{"mark", "light", "dark", "markDark"} {
			share = brandURL(variants[key], false, origin, basePath)
			if share != "" {
				break
			}
		}
	}
	// Escape HTML characters and separators even when JSON marshaling preserved them in a raw value.
	block := `<script id="` + runtimeConfigID + `" type="application/json">` + jsonEscaper.Replace(encoded) + "</script>\n"
	return pageRenderer{
		basePath: basePath,
		block:    block,
		title:    strings.TrimSpace(stringValue(app["title"])),
		favicon:  brandURL(app["favicon"], true, origin, basePath),
		share:    share,
		locale:   htmlLocale(section(localeConfig, "i18n")["defaultLocale"]),
	}, nil
}

func (p pageRenderer) render(html string) string {
	if p.title != "" {
		if title := titlePattern.FindStringIndex(html); title != nil {
			html = html[:title[0]] + "<title>" + textEscaper.Replace(p.title) + "</title>" + html[title[1]:]
		}
	}
	if p.favicon != "" {
		html = replaceIcons(html, p.favicon)
	}
	if p.share != "" {
		html = shareMetaPattern.ReplaceAllStringFunc(html, func(tag string) string {
			if content := metaContentPattern.FindStringIndex(tag); content != nil {
				return tag[:content[0]+1] + `content="` + attributeEscaper.Replace(p.share) + `"` + tag[content[1]:]
			}
			return tag
		})
	}
	prefix := attributeEscaper.Replace(p.basePath) + "/"
	html = relativeURLPattern.ReplaceAllStringFunc(html, func(attribute string) string {
		return attribute[:len(attribute)-2] + prefix
	})
	html = strings.Replace(html, `<html lang="en-US">`, `<html lang="`+p.locale+`">`, 1)
	html = runtimePattern.ReplaceAllString(html, "")
	if module := modulePattern.FindStringIndex(html); module != nil {
		return html[:module[0]] + p.block + html[module[0]:]
	}
	return html + "\n" + p.block
}

func replaceIcons(html, href string) string {
	icon := `<link rel="icon" href="` + attributeEscaper.Replace(href) + `" />`
	replaced := false
	result := linkPattern.ReplaceAllStringFunc(html, func(tag string) string {
		match := relPattern.FindStringSubmatch(tag)
		if match == nil {
			return tag
		}
		rel := match[1] + match[2] + match[3]
		for token := range strings.FieldsSeq(rel) {
			if strings.EqualFold(token, "icon") {
				if replaced {
					return ""
				}
				replaced = true
				return icon + "\n"
			}
		}
		return tag
	})
	if replaced {
		return result
	}
	if head := headPattern.FindStringIndex(html); head != nil {
		return html[:head[1]] + "\n" + icon + html[head[1]:]
	}
	return html
}

func brandURL(value any, inlineImage bool, origin, basePath string) string {
	address := strings.TrimSpace(stringValue(value))
	if strings.HasPrefix(address, "/") && !strings.HasPrefix(address, "//") && !strings.Contains(address, `\`) {
		if origin != "" {
			return origin + basePath + address
		}
		return "." + address // rewritten together with the build's relative URLs
	}
	lower := strings.ToLower(address)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") || (inlineImage && strings.HasPrefix(lower, "data:image/")) {
		return address
	}
	return ""
}

func publicOrigin(value any) string {
	address := strings.TrimSpace(stringValue(value))
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return strings.TrimRight(address, "/")
}

func section(config map[string]any, name string) map[string]any {
	value, _ := config[name].(map[string]any)
	return value
}

func stringValue(value any) string {
	str, _ := value.(string)
	return str
}

func htmlLocale(value any) string {
	locale := strings.TrimSpace(stringValue(value))
	if strings.IndexFunc(locale, func(r rune) bool { return r > 127 }) >= 0 {
		return defaultLocale
	}
	match := localePattern.FindStringSubmatch(strings.ToLower(locale))
	if match == nil {
		return defaultLocale
	}
	seen := make(map[string]struct{})
	for variant := range strings.SplitSeq(strings.TrimPrefix(match[1], "-"), "-") {
		if _, duplicate := seen[variant]; duplicate {
			return defaultLocale
		}
		seen[variant] = struct{}{}
	}
	for extension := range strings.SplitSeq(strings.TrimPrefix(match[2], "-"), "-") {
		if len(extension) == 1 {
			if _, duplicate := seen[extension]; duplicate {
				return defaultLocale
			}
			seen[extension] = struct{}{}
		}
	}
	return locale
}
