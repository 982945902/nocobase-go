package drive

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"nocobase.local/server/internal/database"
)

var tableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type TranslatedTitle struct {
	Key          string `json:"key"`
	Namespace    string `json:"ns,omitempty"`
	DefaultValue string `json:"defaultValue,omitempty"`
}

// Usage describes a plugin-owned file collection. Table is its physical name;
// Database can override the stock database for a separately connected collection.
type Usage struct {
	ID                                    string
	Title                                 any // string or TranslatedTitle
	Plugin, Collection, Table, Connection string
	Database                              *sql.DB
	DiskName, DiskConfigPath              string
	ConfiguredDisk                        func() string
	Download                              string // authenticated or public
}

// RegisterUsage adds a collection to the storage overview. A repeated registration
// updates the existing usage if it still identifies the same collection.
func (s *Service) RegisterUsage(usage Usage) error {
	validTitle := false
	switch title := usage.Title.(type) {
	case string:
		validTitle = title != ""
	case TranslatedTitle:
		validTitle = title.Key != ""
	}
	if strings.TrimSpace(usage.ID) == "" || strings.TrimSpace(usage.Collection) == "" || !validTitle ||
		!tableName.MatchString(usage.Table) || (usage.Download != "public" && usage.Download != "authenticated") ||
		(usage.DiskName != "" && usage.DiskConfigPath != "") {
		return fmt.Errorf("invalid file usage %q", usage.ID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, current := range s.usages {
		if current.ID != usage.ID {
			continue
		}
		if current.Collection != usage.Collection || current.Connection != usage.Connection {
			return fmt.Errorf("file usage %q is already registered for another collection", usage.ID)
		}
		s.usages[i] = usage
		return nil
	}
	s.usages = append(s.usages, usage)
	return nil
}

type UsageStats struct {
	Files int64       `json:"files"`
	Bytes int64       `json:"bytes"`
	Disks []DiskStats `json:"disks"`
}

type DiskStats struct {
	Disk  string `json:"disk"`
	Files int64  `json:"files"`
	Bytes int64  `json:"bytes"`
}

type usageDescription struct {
	ID             string      `json:"id"`
	Title          any         `json:"title"`
	Plugin         *string     `json:"plugin"`
	Collection     string      `json:"collection"`
	Connection     *string     `json:"connection"`
	Disk           string      `json:"disk"`
	DiskSource     string      `json:"diskSource"`
	ConfigPath     *string     `json:"configPath"`
	FollowsDefault bool        `json:"followsDefault"`
	Download       string      `json:"download"`
	Stats          *UsageStats `json:"stats"`
}

type StorageView struct {
	DefaultDisk string             `json:"defaultDisk"`
	CanCheck    bool               `json:"canCheck"`
	Disks       []DiskDescription  `json:"disks"`
	Usages      []usageDescription `json:"usages"`
}

func (s *Service) storage(ctx context.Context, canCheck bool) StorageView {
	s.mu.RLock()
	defaultDisk := s.defaultDisk
	view := StorageView{DefaultDisk: defaultDisk, CanCheck: canCheck, Disks: make([]DiskDescription, 0, len(s.disks)), Usages: make([]usageDescription, len(s.usages))}
	for _, name := range diskNames(s.disks) {
		disk := s.disks[name].description
		if result, ok := s.checks[name]; ok {
			disk.LastCheck = &result
		}
		view.Disks = append(view.Disks, disk)
	}
	usages := slices.Clone(s.usages)
	s.mu.RUnlock()

	var pending sync.WaitGroup
	for i, usage := range usages {
		item := &view.Usages[i]
		*item = usageDescription{ID: usage.ID, Title: usage.Title, Plugin: nullable(usage.Plugin), Collection: usage.Collection, Connection: nullable(usage.Connection), Download: usage.Download,
			Disk: defaultDisk, DiskSource: "default", FollowsDefault: true}
		switch {
		case usage.DiskName != "":
			item.Disk, item.DiskSource, item.FollowsDefault = usage.DiskName, "name", false
		case usage.DiskConfigPath != "":
			item.DiskSource, item.ConfigPath = "config", nullable(usage.DiskConfigPath)
			if configured := s.configuredUsageDisk(usage); configured != "" {
				item.Disk, item.FollowsDefault = configured, false
			}
		}
		db := usage.Database
		if db == nil && usage.Connection == "" {
			db = s.db
		}
		if db == nil {
			continue
		}
		pending.Add(1)
		go func() {
			defer pending.Done()
			stats, err := queryUsage(ctx, db, usage.Table, item.Disk)
			if err != nil {
				slog.WarnContext(ctx, "File storage could not count files", "usage", usage.ID, "error", err)
				return
			}
			item.Stats = stats
		}()
	}
	pending.Wait()
	return view
}

// ScriptUsages returns the declarations and disk selections needed by FileUsageRegistry.
func (s *Service) ScriptUsages() (definitions []map[string]any, selected map[string]string) {
	s.mu.RLock()
	usages := slices.Clone(s.usages)
	disks := s.disks // configure replaces the map as a unit.
	s.mu.RUnlock()

	definitions = make([]map[string]any, 0, len(usages))
	selected = make(map[string]string)
	for _, usage := range usages {
		definition := map[string]any{
			"id":         usage.ID,
			"title":      usage.Title,
			"collection": usage.Collection,
			"download":   usage.Download,
		}
		if usage.Plugin != "" {
			definition["plugin"] = usage.Plugin
		}
		if usage.Connection != "" {
			definition["connection"] = usage.Connection
		}
		switch {
		case usage.DiskName != "":
			definition["disk"] = map[string]any{"name": usage.DiskName}
		case usage.DiskConfigPath != "":
			definition["disk"] = map[string]any{"config": usage.DiskConfigPath}
			name := s.configuredUsageDisk(usage)
			if _, exists := disks[name]; exists {
				selected[usage.DiskConfigPath] = name
			}
		default:
			definition["disk"] = map[string]any{"default": true}
		}
		definitions = append(definitions, definition)
	}
	return definitions, selected
}

func (s *Service) configuredUsageDisk(usage Usage) string {
	if usage.ConfiguredDisk != nil {
		return nonEmpty(usage.ConfiguredDisk())
	}
	return nonEmpty(s.config.Setting(usage.DiskConfigPath).Value)
}

// UsageGroups counts and sums a registered collection's files by recorded disk.
func (s *Service) UsageGroups(ctx context.Context, collection, connection string) ([]DiskStats, error) {
	s.mu.RLock()
	index := slices.IndexFunc(s.usages, func(usage Usage) bool {
		return usage.Collection == collection && usage.Connection == connection
	})
	if index < 0 {
		s.mu.RUnlock()
		return nil, fmt.Errorf("file usage collection %q on connection %q is not registered", collection, connection)
	}
	usage := s.usages[index]
	s.mu.RUnlock()

	db := usage.Database
	if db == nil && usage.Connection == "" {
		db = s.db
	}
	if db == nil {
		return nil, fmt.Errorf("no database for file usage collection %q on connection %q", collection, connection)
	}
	stats, err := queryUsage(ctx, db, usage.Table, "")
	if err != nil {
		return nil, err
	}
	return stats.Disks, nil
}

func queryUsage(ctx context.Context, db *sql.DB, table, disk string) (*UsageStats, error) {
	// The physical table name is an identifier validated at registration.
	query := `SELECT "disk", COUNT(*), SUM("size") FROM "` + table + `" GROUP BY "disk"`
	if database.IsMySQL(db) {
		query = "SELECT `disk`, COUNT(*), SUM(`size`) FROM `" + table + "` GROUP BY `disk`"
	} else if database.IsMSSQL(db) {
		query = `SELECT [disk], COUNT_BIG(*), SUM(CAST([size] AS DECIMAL(38,0))) FROM [` + table + `] GROUP BY [disk]`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := &UsageStats{Disks: []DiskStats{}}
	for rows.Next() {
		var diskName sql.NullString
		var size sql.NullInt64
		var group DiskStats
		if err := rows.Scan(&diskName, &group.Files, &size); err != nil {
			return nil, err
		}
		group.Disk, group.Bytes = diskName.String, size.Int64
		if !diskName.Valid {
			group.Disk = "null"
		}
		if group.Bytes < 0 {
			return nil, fmt.Errorf("invalid size aggregate in %s", table)
		}
		result.Disks = append(result.Disks, group)
		if group.Disk == disk {
			result.Files += group.Files
			result.Bytes += group.Bytes
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(result.Disks) > 1 {
		order := collate.New(language.English)
		slices.SortStableFunc(result.Disks, func(a, b DiskStats) int {
			return order.CompareString(a.Disk, b.Disk)
		})
	}
	return result, nil
}

// RegisterAgentsUsage reports the stock Agents chat attachment collection.
func (s *Service) RegisterAgentsUsage() error {
	return s.RegisterUsage(Usage{ID: "agents.chatAttachments", Title: TranslatedTitle{Key: "fileUsage", Namespace: "@nocobase/app-plugin-agents", DefaultValue: "Chat attachments"},
		Plugin: "@nocobase/app-plugin-agents", Collection: "agChatAttachments", Table: "ag_chat_attachments", Download: "authenticated"})
}

// RegisterExtensionUsages reports file collections declared by enabled extensions.
func (s *Service) RegisterExtensionUsages() error {
	if s.config.HasPlugin("approvals") {
		const plugin = "@nocobase/app-plugin-approvals"
		if err := s.RegisterUsage(Usage{
			ID:         "approvalFlows.attachments",
			Title:      TranslatedTitle{Key: "fileUsage", Namespace: plugin, DefaultValue: "Approval attachments"},
			Plugin:     plugin,
			Collection: "approvalFlowAttachments",
			Table:      "approval_flow_attachments",
			Download:   "authenticated",
		}); err != nil {
			return err
		}
	}
	return nil
}
