package distribution

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
)

const distPath = "/api/agents/dist"
const runnerProduct = "nocobase-runner"

var (
	productName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	targetName   = regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+$`)
	exactVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	npmName      = regexp.MustCompile(`^(?:@[a-z0-9~\-][a-z0-9._~\-]*/)?[a-z0-9~\-][a-z0-9._~\-]*$`)
	checksum     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type npmSource struct {
	Package string `json:"package"`
	Version string `json:"version"`
}

func (s npmSource) valid() bool {
	return len(s.Package) <= 214 && npmName.MatchString(s.Package) && len(s.Version) <= 64 && exactVersion.MatchString(s.Version)
}

type assetStore struct {
	channel string
	dirs    []string
	pins    map[string]string
	npm     map[string]npmSource
}

func assetsOf(h *host.Host) assetStore {
	cfg := h.Config
	channel, _ := cfg.Setting("agents.dist.channel").Value.(string)
	if channel == "" {
		channel = "stable"
	}
	dirs := []string{filepath.Join(cfg.Paths.Storage, "runners/dist"), filepath.Join(cfg.Paths.Code, "runners"), filepath.Join(cfg.Paths.Root, "runners"), filepath.Join(cfg.Paths.Root, "dist/runners")}
	explicit, _ := cfg.Setting("agents.dist.dir").Value.(string)
	if explicit != "" {
		if !filepath.IsAbs(explicit) {
			explicit = filepath.Join(cfg.Paths.Root, explicit)
		}
		dirs = []string{explicit}
	}
	s := assetStore{channel: channel, dirs: dirs, pins: map[string]string{}, npm: map[string]npmSource{}}
	decodeValue(cfg.Setting("agents.dist.versions").Value, &s.pins)
	decodeValue(cfg.Setting("agents.dist.npm").Value, &s.npm)
	if _, present := s.npm[runnerProduct]; !present {
		for _, dir := range []string{filepath.Join(cfg.Paths.Code, "runners"), filepath.Join(cfg.Paths.Root, "runners"), filepath.Join(cfg.Paths.Root, "dist/runners")} {
			var pinned npmSource
			if readJSON(filepath.Join(dir, "runner-npm.json"), &pinned) == nil && pinned.valid() {
				if s.npm == nil {
					s.npm = make(map[string]npmSource)
				}
				s.npm[runnerProduct] = pinned
				break
			}
		}
	}
	return s
}

func decodeValue(src any, dst any) {
	if src != nil {
		if b, err := json.Marshal(src); err == nil {
			_ = json.Unmarshal(b, dst)
		}
	}
}
func readJSON(file string, value any) error {
	body, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, value)
}

type storedFile struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}
type storedVersion struct {
	Targets map[string]storedFile `json:"targets"`
}
type productManifest struct {
	Schema       int                      `json:"schema"`
	Product      string                   `json:"product"`
	Versions     map[string]storedVersion `json:"versions"`
	dir, current string
}

func (s assetStore) loadProduct(dir, product string) *productManifest {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	body, err := root.ReadFile("manifest.json")
	if err != nil {
		return nil
	}
	var m productManifest
	if json.Unmarshal(body, &m) != nil || m.Schema != 1 || m.Product != product {
		return nil
	}
	for version, stored := range m.Versions {
		if !exactVersion.MatchString(version) || len(version) > 64 {
			delete(m.Versions, version)
			continue
		}
		for target, f := range stored.Targets {
			if (target != "universal" && !targetName.MatchString(target)) || !checksum.MatchString(f.SHA256) || f.Size < 0 || path.Base(f.File) == "." || strings.ContainsAny(f.File, "\\\r\n") {
				delete(stored.Targets, target)
				continue
			}
			info, err := root.Stat(filepath.FromSlash(f.File))
			if err != nil || !info.Mode().IsRegular() || info.Size() != f.Size {
				delete(stored.Targets, target)
			}
		}
		if len(stored.Targets) == 0 {
			delete(m.Versions, version)
			continue
		}
		if m.current == "" || compareVersions(version, m.current) > 0 || (compareVersions(version, m.current) == 0 && version > m.current) {
			m.current = version
		}
	}
	if pin, ok := s.pins[product]; ok {
		m.current = pin
	}
	if _, ok := m.Versions[m.current]; !ok {
		return nil
	}
	m.dir = dir
	return &m
}

func validChannel(channel string) bool {
	return channel != "." && filepath.IsLocal(channel) && !strings.ContainsAny(channel, "/\\\r\n\x00")
}

func (s assetStore) product(product string) *productManifest {
	if !productName.MatchString(product) || !validChannel(s.channel) {
		return nil
	}
	for _, base := range s.dirs {
		if m := s.loadProduct(filepath.Join(base, s.channel, product), product); m != nil {
			return m
		}
	}
	return nil
}

func (s assetStore) manifest() map[string]any {
	products := map[string]any{}
	if validChannel(s.channel) {
		for _, base := range s.dirs {
			entries, err := os.ReadDir(filepath.Join(base, s.channel))
			if err != nil {
				continue
			}
			for _, entry := range entries {
				name := entry.Name()
				if _, ok := products[name]; ok || !productName.MatchString(name) {
					continue
				}
				if m := s.loadProduct(filepath.Join(base, s.channel, name), name); m != nil {
					products[name] = map[string]any{"version": m.current, "targets": sortedTargets(m.Versions[m.current].Targets)}
				}
			}
		}
	}
	return map[string]any{"channel": s.channel, "products": products}
}

func sortedTargets(files map[string]storedFile) []string {
	targets := make([]string, 0, len(files))
	for target := range files {
		targets = append(targets, target)
	}
	slices.Sort(targets)
	return targets
}

type resolution struct {
	Kind      string `json:"kind,omitempty"`
	Product   string `json:"product"`
	Version   string `json:"version"`
	Target    string `json:"target,omitempty"`
	URL       string `json:"url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Size      *int64 `json:"size,omitempty"`
	Channel   string `json:"channel"`
	Package   string `json:"package,omitempty"`
	Universal bool   `json:"universal,omitempty"`
}

func (s assetStore) resolve(product, target string, acceptNPM bool) (resolution, error) {
	if !productName.MatchString(product) {
		return resolution{}, agentError(apierror.NotFoundStatus, "PRODUCT_NOT_FOUND", "Product not found.")
	}
	if !targetName.MatchString(target) {
		return resolution{}, agentError(apierror.NotFoundStatus, "PLATFORM_UNSUPPORTED", target+" is not a platform name such as darwin-arm64 or linux-x64.")
	}
	m := s.product(product)
	if m == nil {
		if npm := s.npm[product]; acceptNPM && npm.valid() {
			return resolution{Kind: "npm", Product: product, Version: npm.Version, Package: npm.Package, Channel: s.channel}, nil
		}
		return resolution{}, agentError(apierror.NotFoundStatus, "NOT_FOUND", fmt.Sprintf("This application serves no %s on the %s channel. Build it with nocobase cli build.", product, s.channel))
	}
	files := m.Versions[m.current].Targets
	f, ok := files[target]
	universal := !ok
	if universal {
		f, ok = files["universal"]
	}
	if !ok {
		targets := sortedTargets(files)
		return resolution{}, apierror.New(apierror.Options{Status: apierror.NotFoundStatus, Reason: "PLATFORM_UNSUPPORTED", Domain: "agents", Message: fmt.Sprintf("%s %s is not built for %s; it is for %s.", product, m.current, target, strings.Join(targets, ", ")), Metadata: map[string]any{"targets": targets}})
	}
	return resolution{Product: product, Version: m.current, Target: target, URL: distPath + "/products/" + product + "/versions/" + url.PathEscape(m.current) + "/files/" + url.PathEscape(path.Base(f.File)), SHA256: f.SHA256, Size: &f.Size, Channel: s.channel, Universal: universal}, nil
}

func (s assetStore) open(product, version, name string) (*os.File, storedFile, string, error) {
	notFound := agentError(apierror.NotFoundStatus, "DIST_FILE_NOT_FOUND", "File not found.")
	m := s.product(product)
	if m == nil {
		return nil, storedFile{}, "", notFound
	}
	targets := m.Versions[version].Targets
	for _, target := range sortedTargets(targets) {
		f := targets[target]
		if path.Base(f.File) != name {
			continue
		}
		root, err := os.OpenRoot(m.dir)
		if err != nil {
			break
		}
		file, err := root.Open(filepath.FromSlash(f.File))
		root.Close()
		if err != nil {
			break
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != f.Size {
			file.Close()
			break
		}
		return file, f, target, nil
	}
	return nil, storedFile{}, "", notFound
}

func (r resolution) env() string {
	if r.Kind == "npm" {
		return fmt.Sprintf("kind=npm\nproduct=%s\nversion=%s\npackage=%s\nchannel=%s\n", r.Product, r.Version, r.Package, r.Channel)
	}
	result := fmt.Sprintf("product=%s\nversion=%s\ntarget=%s\nurl=%s\nsha256=%s\nsize=%d\nchannel=%s\n", r.Product, r.Version, r.Target, r.URL, r.SHA256, *r.Size, r.Channel)
	if r.Universal {
		result += "universal=true\n"
	}
	return result
}

// Upgrade returns the upgrade fields used in a runner heartbeat.
func Upgrade(h *host.Host, product, target, version string, features []string) map[string]any {
	if product == "" {
		return nil
	}
	r, err := assetsOf(h).resolve(product, target, slices.Contains(features, "npm"))
	if err != nil || compareVersions(r.Version, version) <= 0 {
		return nil
	}
	if r.Kind == "npm" {
		return map[string]any{"npmUpgrade": map[string]any{"latestVersion": r.Version, "package": r.Package, "channel": r.Channel, "reason": fmt.Sprintf("The application runs %s %s: install %s@%s from npm.", product, r.Version, r.Package, r.Version)}}
	}
	return map[string]any{"upgrade": map[string]any{"minVersion": "0.0.0", "latestVersion": r.Version, "downloadUrl": r.URL, "sha256": r.SHA256, "channel": r.Channel, "reason": fmt.Sprintf("The application serves %s %s on the %s channel.", product, r.Version, r.Channel)}}
}

func compareVersions(a, b string) int {
	a, _, _ = strings.Cut(a, "+")
	b, _, _ = strings.Cut(b, "+")
	a, ap, _ := strings.Cut(a, "-")
	b, bp, _ := strings.Cut(b, "-")
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(left), len(right)) {
		var x, y int
		if i < len(left) {
			x, _ = strconv.Atoi(left[i])
		}
		if i < len(right) {
			y, _ = strconv.Atoi(right[i])
		}
		if d := cmp.Compare(x, y); d != 0 {
			return d
		}
	}
	if ap == "" || bp == "" {
		return cmp.Compare(len(bp), len(ap))
	}
	left, right = strings.Split(ap, "."), strings.Split(bp, ".")
	for i := range min(len(left), len(right)) {
		x, y := left[i], right[i]
		if x == y {
			continue
		}
		xi, xe := strconv.Atoi(x)
		yi, ye := strconv.Atoi(y)
		switch {
		case xe == nil && ye == nil:
			if d := cmp.Compare(xi, yi); d != 0 {
				return d
			}
		case xe == nil:
			return -1
		case ye == nil:
			return 1
		default:
			return strings.Compare(x, y)
		}
	}
	return cmp.Compare(len(left), len(right))
}
