package notification

import (
	"net/url"
	"strings"
	"unicode"
)

func (s *Service) RenderOptions(target map[string]string) map[string]string {
	options := map[string]string{"locale": s.options.DefaultLocale}
	var address string
	switch target["type"] {
	case "url":
		address = target["url"]
	case "route":
		cfg := s.options.AccountMailConfig
		path := target["path"]
		if cfg == nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
			return options
		}
		origin, err := url.Parse(cfg.App.PublicOrigin)
		if err != nil || origin.Host == "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || (origin.Path != "" && origin.Path != "/") {
			return options
		}
		base := cfg.App.PublicBasePath
		if strings.ContainsAny(cfg.App.PublicOrigin, "?#@\\") || strings.ContainsAny(base, "?#\\") || strings.IndexFunc(base, unicode.IsSpace) >= 0 {
			return options
		}
		base = strings.Trim(base, "/")
		if base != "" {
			base = "/" + base
		}
		address = strings.TrimSuffix(origin.String(), "/") + base + path
	default:
		return options
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.User != nil || strings.IndexFunc(address, unicode.IsSpace) >= 0 || strings.Contains(address, `\`) || strings.Contains(u.Path, `\`) {
		return options
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.IndexFunc(address, unicode.IsControl) >= 0 {
		return options
	}
	for component := range strings.SplitSeq(u.Path, "/") {
		if component == ".." {
			return options
		}
	}
	options["targetUrl"] = u.String()
	return options
}
