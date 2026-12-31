package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

const DefaultMaxFileSizeMb int64 = 20
const maxFileSizeMb = (math.MaxInt64 - 1) >> 20

var diskNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
var ossRegionPattern = regexp.MustCompile(`^oss-[a-z0-9-]+$`)

type Service struct {
	config      config.Config
	db          *sql.DB
	defaultDisk string
	disks       map[string]diskEntry
	projection  storageProjection
	initialize  sync.Once
	storedErr   error
	mu          sync.RWMutex
	checks      map[string]CheckResult
	running     map[string]*checkRun
	usages      []Usage
}

type diskEntry struct {
	description DiskDescription
	disk        *Disk
}

// New builds Drive from deployment configuration. Mount applies any saved disk entries
// from the host's configuration store before serving requests.
func New(cfg config.Config, db *sql.DB) *Service {
	s := &Service{config: cfg, db: db, checks: make(map[string]CheckResult), running: make(map[string]*checkRun)}
	s.configure(nil)
	return s
}

func (s *Service) DefaultDisk() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.defaultDisk
}

// Use selects an explicitly named disk, or the default disk for an empty name.
func (s *Service) Use(name string) (*Disk, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if name == "" {
		name = s.defaultDisk
	}
	entry, found := s.disks[name]
	if !found {
		return nil, ErrDiskNotFound
	}
	if entry.disk == nil {
		return nil, ErrDiskUnavailable
	}
	return entry.disk, nil
}

// BackupDisk describes the storage that a backup can capture or reference.
type BackupDisk struct {
	Name, Driver, Root, Bucket string
}

// BackupDisks returns the active storage locations, including persisted settings.
func (s *Service) BackupDisks() ([]BackupDisk, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]BackupDisk, 0, len(s.disks))
	for _, name := range diskNames(s.disks) {
		entry := s.disks[name]
		disk := BackupDisk{Name: name, Driver: entry.description.Driver}
		if entry.description.Location.Bucket != nil {
			disk.Bucket = *entry.description.Location.Bucket
		}
		if entry.disk != nil {
			disk.Root = entry.disk.location
			if entry.disk.storedLocation != "" {
				root, err := entry.disk.root(false)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return nil, err
				}
				if root != nil {
					root.Close()
				}
			}
		}
		result = append(result, disk)
	}
	return result, nil
}

func (s *Service) UploadLimit(name string) (int64, error) {
	disk, err := s.Use(name)
	if err != nil {
		return 0, err
	}
	return disk.MaxFileSizeMb(), nil
}

// Prepare creates configured local directories without opening object storage connections.
func (s *Service) Prepare() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, name := range diskNames(s.disks) {
		entry := s.disks[name]
		if entry.disk == nil || entry.disk.cloud != nil {
			continue
		}
		root, err := entry.disk.root(true)
		if err != nil {
			return fmt.Errorf("prepare Drive disk %q: %w", name, err)
		}
		if err := root.Close(); err != nil {
			return err
		}
	}
	return nil
}

// Initialize snapshots the persisted Drive settings. Call it before publishing
// client upload limits or using the service from a plugin's boot hook.
func (s *Service) Initialize(ctx context.Context) error {
	s.initialize.Do(func() { s.storedErr = s.loadStored(ctx) })
	return s.storedErr
}

// UploadLimits is the client-safe projection of the active Drive settings.
type UploadLimits struct {
	Default string               `json:"default"`
	Disks   map[string]DiskLimit `json:"disks"`
}

type DiskLimit struct {
	MaxFileSizeMb int64 `json:"maxFileSizeMb"`
}

// PublicUploadLimits returns nil when the configured default disk cannot serve uploads.
func (s *Service) PublicUploadLimits() *UploadLimits {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.disks[s.defaultDisk].disk == nil {
		return nil
	}
	result := &UploadLimits{Default: s.defaultDisk, Disks: make(map[string]DiskLimit, len(s.disks))}
	for name, entry := range s.disks {
		if entry.disk != nil {
			result.Disks[name] = DiskLimit{MaxFileSizeMb: entry.disk.MaxFileSizeMb()}
		}
	}
	return result
}

func (s *Service) loadStored(ctx context.Context) error {
	if s.db == nil || !s.config.StoreEnabled() {
		return nil
	}
	pathColumn := "path"
	valueColumn := "CAST(value AS TEXT)"
	if database.IsMySQL(s.db) {
		pathColumn = "CAST(path AS BINARY)"
		valueColumn = "value"
	}
	query := `SELECT path, CASE WHEN sealed_value IS NULL THEN ` + valueColumn + ` END,
		sealed_value FROM config_entries
		WHERE ` + pathColumn + ` = 'drive.default' OR ` + pathColumn + ` LIKE 'drive.disks.%'`
	if database.IsOracle(s.db) {
		query = `SELECT "path", CASE WHEN "sealed_value" IS NULL THEN "value" END,
			"sealed_value" FROM "config_entries" WHERE "path" = 'drive.default' OR "path" LIKE 'drive.disks.%'`
	}
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	stored := make(map[string]any)
	var keyring secrets.Keyring
	for rows.Next() {
		var key string
		var value, sealed sql.NullString
		if err := rows.Scan(&key, &value, &sealed); err != nil {
			return err
		}
		if s.config.Setting(key).Locked {
			continue
		}
		if sealed.Valid {
			stored[key] = sealedCredential{}
			if !isCloudCredentialPath(key) {
				continue
			}
			if !keyring.Ready() {
				keyring, _ = secrets.New(s.config.SecretKeys, config.EntrySealingPurpose)
			}
			plaintext, err := keyring.Open(sealed.String, key)
			if err == nil {
				var decoded string
				if json.Unmarshal([]byte(plaintext), &decoded) == nil && nonEmpty(decoded) != "" {
					stored[key] = decoded
				}
			}
			continue
		}
		if !value.Valid {
			continue
		}
		var decoded any
		if err := json.Unmarshal([]byte(value.String), &decoded); err != nil {
			return err
		}
		stored[key] = decoded
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.configure(stored)
	return nil
}

type sealedCredential struct{}

func isCloudCredentialPath(key string) bool {
	diskPath, ok := strings.CutPrefix(key, "drive.disks.")
	if !ok {
		return false
	}
	name, field, ok := strings.Cut(diskPath, ".")
	if !ok || name == "local" || !diskNamePattern.MatchString(name) {
		return false
	}
	switch field {
	case "credentials.accessKeyId", "credentials.accessKeySecret", "credentials.secretAccessKey":
		return true
	default:
		return false
	}
}

func asObject(v any) map[string]any {
	value, _ := v.(map[string]any)
	return value
}

func nonEmpty(value any) string {
	text, _ := value.(string)
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return text
}

func integer(value any, fallback int64) int64 {
	switch n := value.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		if n == math.Trunc(n) && n >= 0 && n < math.MaxInt64 {
			return int64(n)
		}
	}
	return fallback
}

func (s *Service) configure(stored map[string]any) {
	cfg := s.config
	drive := asObject(cfg.Setting("drive").Value)
	defaultDisk := nonEmpty(drive["default"])
	disks := make(map[string]map[string]any)
	for name, def := range asObject(drive["disks"]) {
		disks[name] = make(map[string]any)
		for key, val := range asObject(def) {
			disks[name][key] = val
		}
	}
	if drive == nil && cfg.DefaultLocalDisk() != "" {
		disks["local"] = map[string]any{"driver": "fs", "location": cfg.DefaultLocalDisk(), "visibility": "private"}
	}
	defaultSource := ""
	if defaultDisk != "" {
		defaultSource = cfg.Setting("drive.default").Source
	}
	if name := nonEmpty(stored["drive.default"]); name != "" {
		defaultDisk, defaultSource = name, "store"
	}
	if defaultDisk == "" {
		defaultDisk = "local"
	}
	storedDisks := make(map[string]bool)
	applied := make(map[string]bool, len(stored))
	for key, value := range stored {
		rest, ok := strings.CutPrefix(key, "drive.disks.")
		if !ok {
			continue
		}
		name, field, ok := strings.Cut(rest, ".")
		if !ok || name == "local" || !diskNamePattern.MatchString(name) {
			continue
		}
		switch field {
		case "credentials.accessKeyId", "credentials.accessKeySecret", "credentials.secretAccessKey":
			if nonEmpty(value) == "" {
				if _, sealed := value.(sealedCredential); !sealed {
					continue
				}
			}
		case "driver", "location", "visibility", "url", "maxFileSizeMb", "bucket", "region", "endpoint", "domain", "timeout", "credentials.provider", "credentials.roleName", "supportsACL", "forcePathStyle", "cdnUrl", "encryption", "internal":
			if _, sealed := value.(sealedCredential); sealed {
				continue
			}
		default:
			continue
		}
		if disks[name] == nil {
			disks[name] = make(map[string]any)
		}
		disks[name][field] = value
		storedDisks[name], applied[key] = true, true
	}
	entries := make(map[string]diskEntry, len(disks))
	projection := storageProjection{
		disks:   make(map[string]map[string]any, len(disks)),
		sources: make(map[string]string),
	}
	if defaultSource != "" {
		projection.sources["drive.default"] = defaultSource
	}
	for name, disk := range disks {
		prefix := "drive.disks." + name + "."
		fieldSource := func(field string) string {
			if applied[prefix+field] {
				return "store"
			}
			if disk[field] != nil {
				return cfg.Setting(prefix + field).Source
			}
			return ""
		}
		source := func(keys ...string) string {
			result := "default"
			for _, key := range keys {
				switch fieldSource(key) {
				case "":
				case "defaults", "runtime":
					result = "code"
				default:
					return "config"
				}
			}
			return result
		}
		entry := describeDisk(cfg.Paths, name, defaultDisk, disk, source, storedDisks[name])
		entries[name] = entry
		projection.addDisk(name, prefix, disk, entry.description.Location, fieldSource)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultDisk, s.disks, s.projection = defaultDisk, entries, projection
}

type DiskLocation struct {
	Path         *string `json:"path"`
	OutsideApp   bool    `json:"outsideApp"`
	Bucket       *string `json:"bucket"`
	Region       *string `json:"region"`
	EndpointHost *string `json:"endpointHost"`
}

type DiskSources struct {
	Driver        string `json:"driver"`
	Location      string `json:"location"`
	Visibility    string `json:"visibility"`
	MaxFileSizeMb string `json:"maxFileSizeMb"`
	URLs          string `json:"urls"`
}

type DiskDescription struct {
	Name          string       `json:"name"`
	Driver        string       `json:"driver"`
	Location      DiskLocation `json:"location"`
	Visibility    *string      `json:"visibility"`
	MaxFileSizeMb int64        `json:"maxFileSizeMb"`
	URLs          string       `json:"urls"`
	IsDefault     bool         `json:"isDefault"`
	Complete      bool         `json:"complete"`
	Problems      []string     `json:"problems"`
	Sources       DiskSources  `json:"sources"`
	LastCheck     *CheckResult `json:"lastCheck"`
}

func nullable(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func diskNames(entries map[string]diskEntry) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func describeDisk(paths config.Paths, name, defaultDisk string, entry map[string]any, source func(...string) string, stored bool) diskEntry {
	driver := nonEmpty(entry["driver"])
	limit := integer(entry["maxFileSizeMb"], DefaultMaxFileSizeMb)
	visibility := nonEmpty(entry["visibility"])
	if visibility != "public" && visibility != "private" {
		visibility = ""
	}
	view := DiskDescription{
		Name: name, Driver: driver, Visibility: nullable(visibility), MaxFileSizeMb: limit, IsDefault: name == defaultDisk,
		Problems: []string{}, Sources: DiskSources{source("driver"), source("location", "bucket", "region", "endpoint", "domain"), source("visibility"), source("maxFileSizeMb"), source("visibility")},
	}
	if limit < 1 || limit > maxFileSizeMb {
		view.MaxFileSizeMb = DefaultMaxFileSizeMb
		view.Problems = append(view.Problems, "SETTINGS_INVALID")
	}
	if driver == "fs" {
		view.URLs = "application"
		view.Sources.URLs = source("visibility", "url")
		publicURL := nonEmpty(entry["url"])
		if visibility == "public" && publicURL != "" {
			view.URLs = "public"
		}
		location := nonEmpty(entry["location"])
		disk := &Disk{name: name, visibility: "private", publicURL: publicURL, maxFileSizeMb: view.MaxFileSizeMb}
		if visibility != "" {
			disk.visibility = visibility
		}
		if location == "" {
			view.Problems = append(view.Problems, "LOCATION_MISSING")
		} else if stored {
			rel, err := storedLocation(location)
			if err != nil {
				view.Problems = append(view.Problems, "SETTINGS_INVALID")
			} else {
				disk.storageRoot, disk.storedLocation = paths.Storage, filepath.FromSlash(rel)
				disk.location = filepath.Join(paths.Storage, "uploads", disk.storedLocation)
			}
		} else {
			disk.location = resolveLocation(paths.Root, location)
		}
		if disk.location != "" {
			// The built app's code root is separate from its deployment and data directories.
			appRoot := paths.Code
			if appRoot == "" {
				appRoot = paths.Root
			}
			view.Location = describeLocalLocation(appRoot, disk.location)
		}
		view.Complete = len(view.Problems) == 0
		if view.Complete {
			return diskEntry{view, disk}
		}
		return diskEntry{description: view}
	}
	view.URLs = "signed"
	if visibility == "public" {
		view.URLs = "public"
	}
	if driver != "oss" && driver != "s3" {
		view.Driver, view.URLs = "custom", "application"
		view.Problems = append(view.Problems, "NOT_LOADED")
		return diskEntry{description: view}
	}
	bucket, region := nonEmpty(entry["bucket"]), nonEmpty(entry["region"])
	view.Location.Bucket, view.Location.Region = nullable(bucket), nullable(region)
	if bucket == "" {
		view.Problems = append(view.Problems, "BUCKET_MISSING")
	}
	if region == "" {
		view.Problems = append(view.Problems, "REGION_MISSING")
	}
	if driver == "oss" {
		domain := nonEmpty(entry["domain"])
		view.Location.EndpointHost = endpointHost(domain)
		view.Problems = append(view.Problems, ossProblems(entry, region, domain)...)
	} else {
		endpoint, cdn := nonEmpty(entry["endpoint"]), nonEmpty(entry["cdnUrl"])
		view.Location.EndpointHost = endpointHost(endpoint)
		if base, ok := parsePublicURL(endpoint); endpoint != "" && (!ok || base.Host == "" || base.RawQuery != "") {
			view.Problems = append(view.Problems, "SETTINGS_INVALID")
		} else if base, ok := parsePublicURL(cdn); cdn != "" && (!ok || base.Host == "" || base.RawQuery != "") {
			view.Problems = append(view.Problems, "SETTINGS_INVALID")
		}
	}
	secretField := "secretAccessKey"
	if driver == "oss" {
		secretField = "accessKeySecret"
	}
	if unavailableCloudCredential(entry, secretField) {
		view.Problems = append(view.Problems, "CREDENTIALS_INVALID")
	}
	view.Complete = len(view.Problems) == 0
	if !view.Complete {
		return diskEntry{description: view}
	}
	if visibility == "" {
		visibility = "private"
	}
	disk := &Disk{name: name, visibility: visibility, maxFileSizeMb: view.MaxFileSizeMb}
	if driver == "oss" {
		disk.cloud = newOSSBackend(entry, bucket, region, visibility, nil)
	} else {
		disk.cloud = newS3Backend(entry, bucket, region, visibility)
	}
	return diskEntry{view, disk}
}

func ossProblems(entry map[string]any, region, domain string) []string {
	var result []string
	if region != "" && !ossRegionPattern.MatchString(region) {
		result = append(result, "REGION_INVALID")
	}
	if problem := ossCredentialProblem(entry); problem != "" {
		result = append(result, problem)
	}
	timeout := integer(entry["timeout"], -1)
	u, valid := parsePublicURL(domain)
	if (entry["timeout"] != nil && (timeout < 1 || timeout > math.MaxInt32)) ||
		(domain != "" && (!valid || u.Scheme != "https" || (u.Path != "" && u.Path != "/") || u.RawQuery != "")) {
		result = append(result, "SETTINGS_INVALID")
	}
	return result
}

func ossCredentialProblem(entry map[string]any) string {
	credentials := asObject(entry["credentials"])
	provider, hasProvider := credentials["provider"]
	role, hasRole := credentials["roleName"]
	if value, ok := entry["credentials.provider"]; ok {
		provider, hasProvider = value, true
	}
	if value, ok := entry["credentials.roleName"]; ok {
		role, hasRole = value, true
	}
	key, hasKey := credentials["accessKeyId"]
	secret, hasSecret := credentials["accessKeySecret"]
	if value, ok := entry["credentials.accessKeyId"]; ok {
		key, hasKey = value, true
	}
	if value, ok := entry["credentials.accessKeySecret"]; ok {
		secret, hasSecret = value, true
	}
	_, sealedKey := key.(sealedCredential)
	_, sealedSecret := secret.(sealedCredential)
	if hasProvider {
		if provider != "aliyun-ecs-ram-role" || hasKey || hasSecret || (hasRole && nonEmpty(role) == "") {
			return "CREDENTIALS_INVALID"
		}
	} else if hasRole {
		return "CREDENTIALS_INVALID"
	} else if (!sealedKey && nonEmpty(key) == "") || (!sealedSecret && nonEmpty(secret) == "") {
		return "CREDENTIALS_MISSING"
	}
	return ""
}

func unavailableCloudCredential(entry map[string]any, secretField string) bool {
	_, unavailableKey := cloudCredential(entry, "accessKeyId").(sealedCredential)
	_, unavailableSecret := cloudCredential(entry, secretField).(sealedCredential)
	return unavailableKey || unavailableSecret
}

func endpointHost(value string) *string {
	if u, err := url.Parse(value); err == nil {
		return nullable(u.Host)
	}
	return nil
}

func resolveLocation(root, location string) string {
	if filepath.IsAbs(location) {
		return filepath.Clean(location)
	}
	return filepath.Join(root, location)
}

func describeLocalLocation(appRoot, location string) DiskLocation {
	relative, err := filepath.Rel(appRoot, location)
	if err != nil || !filepath.IsLocal(relative) {
		return DiskLocation{OutsideApp: true}
	}
	// Keep the configured spelling, but verify that existing symlinks do not lead outside the app.
	realRoot, err := resolveExistingAncestors(appRoot)
	if err != nil {
		return DiskLocation{OutsideApp: true}
	}
	realLocation, err := resolveExistingAncestors(location)
	if err != nil {
		return DiskLocation{OutsideApp: true}
	}
	if realRelative, err := filepath.Rel(realRoot, realLocation); err != nil || !filepath.IsLocal(realRelative) {
		return DiskLocation{OutsideApp: true}
	}
	return DiskLocation{Path: nullable(filepath.ToSlash(relative) + "/")}
}

// Paths may be described before Prepare creates their directories. Resolve every existing ancestor and fail on a broken link.
func resolveExistingAncestors(name string) (string, error) {
	if _, err := os.Lstat(name); err == nil {
		return filepath.EvalSymlinks(name)
	} else if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(name) == name {
		return "", err
	}
	resolved, err := resolveExistingAncestors(filepath.Dir(name))
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(name)), nil
}

func storedLocation(value string) (string, error) {
	const invalid = "use storage/uploads or a directory below it without traversal or external links"
	rel, ok := strings.CutPrefix(value, "storage/uploads")
	if !ok || (rel != "" && !strings.HasPrefix(rel, "/")) || strings.ContainsAny(rel, "\\\x00:") {
		return "", errors.New(invalid)
	}
	for part := range strings.SplitSeq(rel, "/") {
		if part == ".." || (part != "." && (strings.HasSuffix(part, ".") || strings.HasSuffix(part, " "))) {
			return "", errors.New(invalid)
		}
	}
	return path.Clean(strings.TrimLeft(rel, "/")), nil
}
