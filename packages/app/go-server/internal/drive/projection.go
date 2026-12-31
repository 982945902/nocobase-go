package drive

import (
	"maps"
	"math"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const scriptStorageRoot = "/__nocobase_app__"

var scriptURLScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)
var scriptURLWhitespace = strings.NewReplacer("\t", "", "\r", "", "\n", "")

// storageProjection contains only scalar values the file plugin can describe.
// Physical driver configuration and credentials stay on the host.
type storageProjection struct {
	disks   map[string]map[string]any
	sources map[string]string
}

// ScriptStorage supplies the file plugin's describeDisks input for the current Drive snapshot.
func (s *Service) ScriptStorage() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	disks := make(map[string]any, len(s.projection.disks))
	loaded := make([]string, 0, len(s.projection.disks))
	for name, fields := range s.projection.disks {
		disks[name] = maps.Clone(fields)
		if s.disks[name].disk != nil {
			loaded = append(loaded, name)
		}
	}
	slices.Sort(loaded)
	provenance := make(map[string]any, len(s.projection.sources))
	for key, source := range s.projection.sources {
		provenance[key] = map[string]any{"source": source}
	}
	defaultDisk := s.defaultDisk
	if !safeStorageLabel(defaultDisk) {
		defaultDisk = ""
	}
	return map[string]any{
		"drive":      map[string]any{"default": defaultDisk, "disks": disks},
		"provenance": provenance,
		"rootDir":    scriptStorageRoot,
		"loaded":     loaded,
	}
}

func (p storageProjection) addDisk(name, prefix string, entry map[string]any, location DiskLocation, source func(string) string) {
	if !safeStorageLabel(name) {
		return
	}
	fields := make(map[string]any)
	p.disks[name] = fields
	for _, field := range []string{"driver", "location", "bucket", "region", "endpoint", "domain", "visibility", "maxFileSizeMb", "url", "timeout"} {
		if origin := source(field); origin != "" {
			p.sources[prefix+field] = origin
		}
	}
	driver := nonEmpty(entry["driver"])
	switch driver {
	case "fs", "s3", "oss":
		fields["driver"] = driver
	}
	if visibility := nonEmpty(entry["visibility"]); visibility == "public" || visibility == "private" {
		fields["visibility"] = visibility
	}
	if size, present := entry["maxFileSizeMb"]; present {
		fields["maxFileSizeMb"] = scriptStorageNumber(size)
	}
	if driver == "fs" {
		if nonEmpty(entry["location"]) != "" {
			// Preserve the inside/outside distinction without passing either machine path.
			fields["location"] = "../outside"
			if location.Path != nil {
				fields["location"] = *location.Path
			}
		}
		if nonEmpty(entry["url"]) != "" {
			fields["url"] = "configured"
		}
		return
	}
	for _, field := range []string{"bucket", "region"} {
		if value := nonEmpty(entry[field]); value != "" {
			if !safeStorageLabel(value) {
				value = "[redacted]"
			}
			fields[field] = value
		}
	}
	switch driver {
	case "s3":
		if endpoint, present := entry["endpoint"]; present {
			fields["endpoint"] = scriptCloudURL(endpoint, false)
		}
	case "oss":
		if domain, present := entry["domain"]; present {
			fields["domain"] = scriptCloudURL(domain, true)
		}
		if timeout, present := entry["timeout"]; present {
			fields["timeout"] = scriptStorageNumber(timeout)
		}
		switch ossCredentialProblem(entry) {
		case "CREDENTIALS_MISSING":
			fields["credentialStatus"] = "missing"
		case "CREDENTIALS_INVALID":
			fields["credentialStatus"] = "invalid"
		default:
			if unavailableCloudCredential(entry, "accessKeySecret") {
				fields["credentialStatus"] = "invalid"
			} else {
				fields["credentialStatus"] = "valid"
			}
		}
	}
}

func safeStorageLabel(label string) bool {
	return !strings.ContainsAny(label, "/\\:?#@\x00\r\n\t")
}

func scriptStorageNumber(value any) any {
	switch value := value.(type) {
	case int, int64:
		return value
	case float64:
		if !math.IsNaN(value) && !math.IsInf(value, 0) {
			return value
		}
	}
	return nil
}

// scriptCloudURL retains the host and the URL shape TS needs to validate an OSS domain.
// Replace nonempty user info, query and fragment with a fixed invalid-domain path.
func scriptCloudURL(value any, domain bool) string {
	raw, ok := value.(string)
	if ok && raw == "" {
		return ""
	}
	raw = scriptURLWhitespace.Replace(strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' }))
	scheme, tail, _ := strings.Cut(raw, ":")
	if !scriptURLScheme.MatchString(scheme) {
		return "invalid"
	}
	tail, fragment, _ := strings.Cut(tail, "#")
	tail, query, _ := strings.Cut(tail, "?")
	scheme = strings.ToLower(scheme)
	switch scheme {
	case "http", "https", "ws", "wss", "ftp":
		// The JavaScript URL parser treats backslashes as separators for these schemes.
		tail = strings.TrimLeft(strings.ReplaceAll(tail, "\\", "/"), "/")
	default:
		var hasAuthority bool
		tail, hasAuthority = strings.CutPrefix(tail, "//")
		if !hasAuthority {
			return "invalid"
		}
		if scheme != "file" {
			scheme = "projected"
		}
	}
	host, urlPath, hasPath := strings.Cut(tail, "/")
	userInfo := ""
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		userInfo, host = host[:at], host[at+1:]
	}
	if !safeScriptURLHost(host) {
		return "invalid"
	}
	projected := scheme + "://" + host
	if !domain {
		return projected
	}
	if (userInfo != "" && userInfo != ":") || query != "" || fragment != "" {
		return projected + "/configured"
	}
	if !hasPath {
		return projected
	}
	segments := strings.Split(urlPath, "/")
	for index, segment := range segments {
		// Keep dot segments so the JavaScript URL parser can normalize the path.
		switch strings.ReplaceAll(strings.ToLower(segment), "%2e", ".") {
		case "":
		case ".":
			segments[index] = "."
		case "..":
			segments[index] = ".."
		default:
			segments[index] = "configured"
		}
	}
	return projected + "/" + strings.Join(segments, "/")
}

func safeScriptURLHost(host string) bool {
	if host == "" || strings.ContainsAny(host, "\\<>^| \x00") {
		return false
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return net.ParseIP(host[1:len(host)-1]) != nil
	}
	if !strings.Contains(host, ":") {
		return true
	}
	host, port, err := net.SplitHostPort(host)
	if err != nil || host == "" || (strings.Contains(host, ":") && net.ParseIP(host) == nil) {
		return false
	}
	if port == "" {
		return true
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}
