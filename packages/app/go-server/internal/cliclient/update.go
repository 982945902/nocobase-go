package cliclient

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const distBase = "/api/agents/dist"
const updateLimit = 512 << 20

var cliVersionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
var cliDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var cliBrandName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// ValidReleaseVersion reports whether a version can name a downloadable native release.
func ValidReleaseVersion(version string) bool {
	return len(version) <= 64 && cliVersionPattern.MatchString(version)
}

func compareCLI(a, b string) int {
	first, second := cliVersionPattern.FindStringSubmatch(a), cliVersionPattern.FindStringSubmatch(b)
	if first == nil {
		return -1
	}
	if second == nil {
		return 1
	}
	number := func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	}
	for i := 1; i <= 3; i++ {
		if cmp := number(first[i], second[i]); cmp != 0 {
			return cmp
		}
	}
	if first[4] == second[4] {
		return 0
	}
	if first[4] == "" {
		return 1
	}
	if second[4] == "" {
		return -1
	}
	left, right := strings.Split(first[4], "."), strings.Split(second[4], ".")
	isNumber := func(s string) bool { return strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0 }
	for i := range min(len(left), len(right)) {
		a, b := left[i], right[i]
		an, bn := isNumber(a), isNumber(b)
		var cmp int
		switch {
		case an && bn:
			cmp = number(a, b)
		case an:
			cmp = -1
		case bn:
			cmp = 1
		default:
			cmp = strings.Compare(a, b)
		}
		if cmp != 0 {
			return cmp
		}
	}
	return len(left) - len(right)
}

type cliInstallation struct {
	prefix, current, root, version, mode, binLink string
}

func installationAt(root string) (cliInstallation, error) {
	versions := filepath.Dir(root)
	if filepath.Base(versions) != "versions" || !cliVersionPattern.MatchString(filepath.Base(root)) {
		return cliInstallation{}, errors.New("this CLI was not installed by the install script")
	}
	prefix := filepath.Dir(versions)
	if err := safeLocalType(root, true); err != nil {
		return cliInstallation{}, err
	}
	current := filepath.Join(prefix, "current")
	actual, err := os.Readlink(current)
	if err != nil {
		return cliInstallation{}, errors.New("the CLI installation does not have a current version link")
	}
	if !filepath.IsAbs(actual) {
		actual = filepath.Join(prefix, actual)
	}
	actual = filepath.Clean(actual)
	if filepath.Dir(actual) != versions || !cliVersionPattern.MatchString(filepath.Base(actual)) {
		return cliInstallation{}, errors.New("invalid CLI current version link")
	}
	var info struct {
		Mode    string `json:"mode"`
		BinLink string `json:"binLink"`
	}
	metadata := filepath.Join(prefix, "install.json")
	if err := safeLocalType(metadata, false); err != nil {
		return cliInstallation{}, err
	}
	if raw, err := os.ReadFile(metadata); err == nil {
		if err := json.Unmarshal(raw, &info); err != nil {
			return cliInstallation{}, err
		}
	}
	return cliInstallation{prefix, current, root, filepath.Base(actual), info.Mode, info.BinLink}, nil
}

type cliResolution struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    *int64 `json:"size"`
	Product string `json:"product"`
	Kind    string `json:"kind"`
}

func decodeCLIData(value any, out any) error {
	if data := valueAt(value, "data"); data != nil {
		value = data
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (c *client) updateCommand(args []string) int {
	flags, words, f := parseLocal(args, "", "check")
	if f == nil && len(words) > 0 {
		f = usage("Unexpected argument %s.", words[0])
	}
	if f != nil {
		return c.showError("update", f)
	}
	s, f := c.currentSession()
	if f != nil {
		return c.showError("update", f)
	}
	if s == nil {
		return c.showError("update", fail("INVALID_USAGE", "Sign in first: `"+c.Bin+" login --server <url>`.", exitAuth))
	}
	if s.kind == "run" {
		return c.showError("update", usage("This %s belongs to an agent's run; the runner keeps it up to date.", c.Bin))
	}
	check := flags.get("check") != "" || c.flags.dry
	result, text, f := c.updateCLI(s, check)
	if f != nil {
		return c.showError("update", f)
	}
	if !check && (result["updated"] == true || result["renamed"] != nil) {
		for _, label := range c.restartACPInstalledServices() {
			text += "\nRestarted " + label + "."
		}
	}
	return c.showResult("update", result, text, false)
}

func (c *client) distributionProduct() string {
	if c.Product != "" {
		return c.Product
	}
	return c.Bin
}

func (c *client) resolveCLI(s *session, product string) (cliResolution, *failure) {
	if !cliBrandName.MatchString(product) {
		return cliResolution{}, usage("Invalid CLI distribution product.")
	}
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	route := serverPath(s.server, distBase+"/products/"+product+"/targets/"+runtime.GOOS+"-"+arch)
	value, f := c.sessionRequest(s, http.MethodGet, route, nil, true)
	if f != nil {
		return cliResolution{}, f
	}
	var latest cliResolution
	if decodeCLIData(value, &latest) != nil || !ValidReleaseVersion(latest.Version) || (latest.Product != "" && latest.Product != product) {
		return cliResolution{}, fail("INVALID_RESPONSE", "Invalid CLI release resolution.", exitGeneral)
	}
	return latest, nil
}

func (c *client) startCLIUpdateHint(s *session) func() {
	if c.Home == "" || c.flags.quiet || s.kind == "run" {
		return func() {}
	}
	install, err := installationAt(c.packageRoot())
	if err != nil || install.mode != "cli" {
		return func() {}
	}
	probe := *c
	result := make(chan string, 1)
	go func() { result <- probe.cliUpdateHint(s, install.version) }()
	return func() {
		if line := <-result; line != "" {
			fmt.Fprintln(c.Err, line)
		}
	}
}

func (c *client) cliUpdateHint(s *session, running string) string {
	var cache struct {
		Server    string  `json:"server"`
		CheckedAt int64   `json:"checkedAt"`
		Latest    *string `json:"latest"`
	}
	now := time.Now()
	file := filepath.Join(c.Home, "cache", "update.json")
	if safeLocalType(file, false) != nil {
		return ""
	}
	if raw, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(raw, &cache)
	}
	if cache.Server != s.server.String() || cache.CheckedAt > now.UnixMilli() || now.UnixMilli()-cache.CheckedAt >= (12*time.Hour).Milliseconds() {
		cache.Server, cache.CheckedAt, cache.Latest = s.server.String(), now.UnixMilli(), nil
		ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
		defer cancel()
		c.ctx = ctx
		if latest, f := c.resolveCLI(s, c.distributionProduct()); f == nil {
			cache.Latest = &latest.Version
		}
		_ = writeAtomic(file, cache)
	}
	if cache.Latest != nil && compareCLI(*cache.Latest, running) > 0 {
		return fmt.Sprintf("A newer %s (%s) is available; run `%s update`.", c.Bin, *cache.Latest, c.Bin)
	}
	return ""
}

func (c *client) updateCLI(s *session, check bool) (map[string]any, string, *failure) {
	install, err := installationAt(c.packageRoot())
	if err != nil {
		return nil, "", usage("%s: %v.", c.Bin, err)
	}
	if install.mode != "cli" {
		return nil, "", usage("This %s was installed for a runner, which keeps it up to date itself.", c.Bin)
	}
	product := c.distributionProduct()
	latest, f := c.resolveCLI(s, product)
	if f != nil {
		return nil, "", f
	}
	result := map[string]any{"current": install.version, "latest": latest.Version, "updated": false}
	brand := c.servedCLIBrand(s, product)
	if brand != nil && brand.Bin != c.Bin {
		result["renamed"] = map[string]string{"from": c.Bin, "to": brand.Bin}
	}
	newer := compareCLI(latest.Version, install.version) > 0
	if !newer && brand == nil {
		return result, fmt.Sprintf("%s %s is up to date (%s serves %s).", c.Bin, install.version, s.server, latest.Version), nil
	}
	if check {
		var lines []string
		if newer {
			lines = append(lines, fmt.Sprintf("%s %s is available (this is %s). Run `%s update`.", c.Bin, latest.Version, install.version, c.Bin))
		}
		if brand != nil {
			lines = append(lines, fmt.Sprintf("%s now serves this CLI as %s. Run `%s update` to switch.", brand.DisplayName, brand.Bin, c.Bin))
		}
		return result, strings.Join(lines, "\n"), nil
	}
	if newer && (latest.Kind == "npm" || !cliDigestPattern.MatchString(latest.SHA256) || latest.URL == "") {
		return nil, "", fail("INVALID_RESPONSE", "The server did not offer a verified native CLI archive.", exitGeneral)
	}
	release, err := takeLocalLock(filepath.Join(install.prefix, ".update.lock"))
	if err != nil {
		return nil, "", fail("UPDATE_BUSY", err.Error(), exitConflict)
	}
	defer release()
	install, err = installationAt(install.root)
	if err != nil {
		return nil, "", fail("UPDATE_FAILED", err.Error(), exitGeneral)
	}
	result["current"] = install.version
	if brand != nil {
		if _, _, err := install.commandLink(brand.Bin); err != nil {
			return nil, "", usage("%s", err)
		}
	}
	version := install.version
	var text []string
	if newer && compareCLI(latest.Version, install.version) > 0 {
		if f := c.applyCLIArchive(s, install, latest); f != nil {
			return nil, "", f
		}
		result["previous"], result["updated"] = install.version, true
		version = latest.Version
		text = append(text, fmt.Sprintf("Updated %s %s → %s; %s stays in %s.", c.Bin, install.version, version, install.version, filepath.Join(install.prefix, "versions")))
	}
	versionRoot := filepath.Join(install.prefix, "versions", version)
	updated := *c
	updated.PackageRoot, updated.Version = versionRoot, version
	if brand != nil {
		if err := install.writeBrand(versionRoot, c.cliPackagedCommand(), brand); err != nil {
			if result["updated"] != true {
				return nil, "", fail("UPDATE_FAILED", err.Error(), exitGeneral)
			}
			delete(result, "renamed")
			c.warn("Could not switch the CLI brand: " + err.Error())
			updated.warnings = c.warnings
		} else {
			updated.Bin, updated.EnvPrefix, updated.DisplayName = brand.Bin, brand.EnvPrefix, brand.DisplayName
			text = append(text, fmt.Sprintf("%s now runs as %s.", brand.DisplayName, brand.Bin))
		}
	}
	if sync := updated.syncCLIInstalledSkills(versionRoot); sync != nil {
		result["skills"] = sync
		c.warnings = updated.warnings
	}
	if len(text) == 0 {
		text = append(text, fmt.Sprintf("%s %s is up to date.", c.Bin, install.version))
	}
	return result, strings.Join(text, "\n"), nil
}

func (c *client) cliPackagedCommand() string {
	if c.SourceBin != "" {
		return c.SourceBin
	}
	return c.Bin
}

func (c *client) applyCLIArchive(s *session, install cliInstallation, latest cliResolution) *failure {
	invalid := func(err error) *failure { return fail("UPDATE_FAILED", err.Error(), exitGeneral) }
	target, err := url.Parse(latest.URL)
	if err != nil {
		return invalid(errors.New("invalid CLI download URL"))
	}
	base := strings.TrimRight(s.server.Path, "/") + distBase + "/"
	if !target.IsAbs() {
		if target.Host != "" || target.User != nil || target.Fragment != "" {
			return invalid(errors.New("invalid CLI download route"))
		}
		if strings.HasPrefix(target.Path, distBase+"/") && !strings.HasPrefix(target.Path, base) {
			parsed := s.server.JoinPath(target.EscapedPath())
			parsed.RawQuery = target.RawQuery
			target = parsed
		} else {
			target = s.server.ResolveReference(target)
		}
	}
	if !sameOrigin(s.server, target) || target.User != nil || target.Fragment != "" || !strings.HasPrefix(path.Clean(target.Path), base) {
		return invalid(errors.New("CLI download route is outside its application distribution"))
	}
	if latest.Size != nil && (*latest.Size < 0 || *latest.Size > updateLimit) {
		return invalid(errors.New("CLI archive exceeds download limit"))
	}
	response, close, f := c.send(http.MethodGet, target, s.headers(), nil, 0, 3*time.Minute, true, nil)
	if f != nil {
		return f
	}
	defer close()
	if response.StatusCode != http.StatusOK {
		_, f := c.readResponse(response, false)
		if f != nil {
			return f
		}
		return invalid(errors.New("the server refused the CLI archive"))
	}
	if response.ContentLength > updateLimit {
		return invalid(errors.New("CLI archive exceeds download limit"))
	}
	versions := filepath.Join(install.prefix, "versions")
	work, err := os.MkdirTemp(versions, ".cli-update-")
	if err != nil {
		return invalid(err)
	}
	defer os.RemoveAll(work)
	download, err := os.Create(filepath.Join(work, "archive.tar"))
	if err != nil {
		return invalid(err)
	}
	defer download.Close()
	hash := sha256.New()
	count, err := io.Copy(io.MultiWriter(download, hash), io.LimitReader(response.Body, updateLimit+1))
	if err != nil {
		return invalid(err)
	}
	if count > updateLimit || (latest.Size != nil && count != *latest.Size) || fmt.Sprintf("%x", hash.Sum(nil)) != latest.SHA256 {
		return invalid(errors.New("CLI archive size or checksum mismatch"))
	}
	if _, err := download.Seek(0, io.SeekStart); err != nil {
		return invalid(err)
	}
	staged := filepath.Join(work, "staged")
	if err := os.Mkdir(staged, 0755); err != nil {
		return invalid(err)
	}
	command := c.cliPackagedCommand()
	if err := extractCLIArchive(download, staged, cliExecutableName(command)); err != nil {
		return invalid(err)
	}
	if err := linkCLIAlias(staged, command, c.Bin); err != nil {
		return invalid(err)
	}
	if err := preserveCLIAliases(install, staged, command); err != nil {
		return invalid(err)
	}
	dest := filepath.Join(versions, latest.Version)
	backup := filepath.Join(work, "previous")
	existing := false
	if _, err := os.Lstat(dest); err == nil {
		if err := safeLocalType(dest, true); err != nil {
			return invalid(err)
		}
		if err := os.Rename(dest, backup); err != nil {
			return invalid(err)
		}
		existing = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return invalid(err)
	}
	if err := os.Rename(staged, dest); err != nil {
		if existing {
			err = errors.Join(err, os.Rename(backup, dest))
		}
		return invalid(err)
	}
	link := filepath.Join(work, "current")
	err = os.Symlink(filepath.Join("versions", latest.Version), link)
	if err == nil {
		err = os.Rename(link, install.current)
	}
	if err != nil {
		restore := os.Rename(dest, staged)
		if existing && restore == nil {
			restore = os.Rename(backup, dest)
		}
		return invalid(errors.Join(err, restore))
	}
	return nil
}

func extractCLIArchive(input io.Reader, dir, command string) error {
	var top string
	seen := map[string]bool{}
	err := readLocalArchive(input, 2*updateLimit, func(header *tar.Header, source io.Reader) error {
		clean := strings.TrimPrefix(path.Clean(header.Name), "./")
		if clean == "." && header.Typeflag == tar.TypeDir {
			return nil
		}
		first, rest, nested := strings.Cut(clean, "/")
		if top == "" {
			top = first
		}
		if first != top {
			return errors.New("CLI archive has more than one package root")
		}
		if !nested && header.Typeflag == tar.TypeDir {
			return nil
		}
		if !nested {
			return errors.New("CLI archive entry has no package root")
		}
		if seen[rest] {
			return fmt.Errorf("duplicate CLI archive entry %s", rest)
		}
		seen[rest] = true
		output := filepath.Join(dir, filepath.FromSlash(rest))
		if header.Typeflag == tar.TypeDir {
			return os.MkdirAll(output, 0755)
		}
		if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
			return err
		}
		mode := os.FileMode(0644)
		if rest == "bin/"+command {
			mode = 0755
		}
		file, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, source)
		return errors.Join(err, file.Close())
	})
	if err != nil {
		return err
	}
	executable := filepath.Join(dir, "bin", command)
	info, err := buildinfo.ReadFile(executable)
	if err != nil || info.Path != "nocobase.local/server/cmd/nocobase" {
		return errors.New("archive does not contain the native application CLI")
	}
	for _, setting := range info.Settings {
		if (setting.Key == "GOOS" && setting.Value != runtime.GOOS) || (setting.Key == "GOARCH" && setting.Value != runtime.GOARCH) {
			return errors.New("CLI archive is for another platform")
		}
	}
	return nil
}

func (c *client) syncCLIInstalledSkills(root string) map[string]any {
	if _, err := os.Stat(filepath.Join(c.Home, "skills.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var result []map[string]any
	var warnings []string
	warn := func(err error) { warnings = append(warnings, err.Error()); c.warn(err.Error()) }
	registry, err := c.skillsRegistry()
	if err != nil {
		warn(err)
		return map[string]any{"targets": []any{}, "warnings": warnings}
	}
	if len(registry.Targets) == 0 {
		return nil
	}
	release, err := takeLocalLock(filepath.Join(c.Home, ".skills.lock"))
	if err != nil {
		warn(err)
		return map[string]any{"targets": []any{}, "warnings": warnings}
	}
	defer release()
	registry, err = c.skillsRegistry()
	if err != nil {
		warn(err)
		return map[string]any{"targets": []any{}, "warnings": warnings}
	}
	sources, err := c.skillSources(root)
	if err != nil {
		warn(err)
		return map[string]any{"targets": []any{}, "warnings": warnings}
	}
	for index, record := range registry.Targets {
		item := map[string]any{"skill": record.Skill, "tool": record.Tool, "path": record.Path, "action": "kept"}
		result = append(result, item)
		sourceIndex := -1
		for i, src := range sources {
			if src.name == record.Skill {
				sourceIndex = i
				break
			}
		}
		if sourceIndex < 0 {
			continue
		}
		source := sources[sourceIndex]
		actual, err := skillSnapshot(record.Path, "", nil)
		if err != nil {
			item["action"] = "failed"
			item["error"] = err.Error()
			warn(err)
			continue
		}
		if actual != record.Hash && actual != source.hash {
			warn(fmt.Errorf("kept modified Skill %s", record.Path))
			continue
		}
		if overlapPaths(record.Path, root) || overlapPaths(record.Path, c.Home) {
			warn(fmt.Errorf("kept unsafe Skill destination %s", record.Path))
			continue
		}
		registry.Targets[index].Version, registry.Targets[index].Hash = c.Version, source.hash
		save := func() error { return writeAtomic(filepath.Join(c.Home, "skills.json"), registry) }
		if actual != source.hash {
			err = c.replaceSkill(record.skillTarget, source, true, save)
			item["action"] = "updated"
		} else {
			err = save()
			item["action"] = "unchanged"
		}
		if err != nil {
			registry.Targets[index] = record
			item["action"] = "failed"
			item["error"] = err.Error()
			warn(err)
		}
	}
	if warnings == nil {
		warnings = []string{}
	}
	return map[string]any{"targets": result, "warnings": warnings}
}
