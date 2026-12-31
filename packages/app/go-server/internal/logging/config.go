package logging

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"regexp"
	"time"

	"nocobase.local/server/internal/config"
)

// Options supplies application identity, the default journal directory and process-owned streams.
// The provider does not close ConsoleWriter or ErrorWriter.
type Options struct {
	Config        Config
	AppID         string
	Directory     string
	ConsoleWriter io.Writer
	ErrorWriter   io.Writer
}

type Config struct {
	LoggerConfig
	Default      string                 `json:"default"`
	Pretty       *bool                  `json:"pretty"`
	Console      ConsoleConfig          `json:"console"`
	File         FileConfig             `json:"file"`
	Loggers      map[string]NamedConfig `json:"loggers"`
	CustomLevels map[string]int         `json:"customLevels"`
}

type LoggerConfig struct {
	Enabled   *bool           `json:"enabled"`
	Level     string          `json:"level"`
	Base      map[string]any  `json:"base"`
	Redact    json.RawMessage `json:"redact"`
	Transport json.RawMessage `json:"transport"`
}

type NamedConfig struct {
	LoggerConfig
	File NamedFileConfig `json:"file"`
}

type NamedFileConfig struct {
	Enabled   *bool  `json:"enabled"`
	Directory string `json:"directory"`
	Name      string `json:"name"`
}

type FileConfig struct {
	NamedFileConfig
	RetentionOnly  bool     `json:"retentionOnly"`
	RetentionDays  *float64 `json:"retentionDays"`
	MaxSizeMB      *float64 `json:"maxSizeMB"`
	MaxTotalSizeMB *float64 `json:"maxTotalSizeMB"`
	MaxFileSizeMB  *float64 `json:"maxFileSizeMB"`
}

type ConsoleConfig struct {
	Enabled *bool  `json:"enabled"`
	Pretty  *bool  `json:"pretty"`
	Color   *bool  `json:"color"`
	Stream  string `json:"stream"`
}

// FromConfig enables logging when the Go application has a logging configuration section.
func FromConfig(cfg config.Config) (*Provider, error) {
	value := cfg.Setting("logging").Value
	if value == nil {
		return nil, nil
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, fmt.Errorf("logging configuration must be a mapping")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("invalid logging configuration")
	}
	var settings Config
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("invalid logging configuration fields")
	}
	if settings.Console.Pretty == nil && settings.Pretty == nil {
		settings.Console.Pretty = new(cfg.NodeEnv() != "production")
	}
	return New(Options{Config: settings, AppID: cfg.App.Name, Directory: filepath.Join(cfg.Paths.Storage, "logs")})
}

const (
	LevelTrace    = slog.Level(-8)
	LevelFatal    = slog.Level(12)
	defaultLogger = "system"
)

type levelSpec struct {
	name   string
	value  slog.Level
	weight int
}

var builtInLevels = []levelSpec{
	{"trace", LevelTrace, 10}, {"debug", slog.LevelDebug, 20}, {"info", slog.LevelInfo, 30},
	{"warn", slog.LevelWarn, 40}, {"error", slog.LevelError, 50}, {"fatal", LevelFatal, 60},
}

var fileName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func get[T any](value *T, fallback T) T {
	if value != nil {
		return *value
	}
	return fallback
}

func filePolicy(c FileConfig) (journalPolicy, error) {
	totalMB := get(c.MaxSizeMB, get(c.MaxTotalSizeMB, 500))
	partMB := get(c.MaxFileSizeMB, min(10, totalMB/2))
	days := get(c.RetentionDays, 7)
	const mb = 1024 * 1024
	if !(days > 0 && days < float64(math.MaxInt64)/float64(24*time.Hour)) {
		return journalPolicy{}, fmt.Errorf("logging.file.retentionDays must be positive and within range")
	}
	if !(totalMB > 0 && totalMB < float64(math.MaxInt64)/mb) {
		return journalPolicy{}, fmt.Errorf("logging.file.maxTotalSizeMB must be positive and within range")
	}
	if !(partMB > 0 && partMB <= totalMB) {
		return journalPolicy{}, fmt.Errorf("logging.file.maxFileSizeMB must be positive and must not exceed maxTotalSizeMB")
	}
	return journalPolicy{maxPart: int64(math.Ceil(partMB * mb)), maxTotal: int64(math.Ceil(totalMB * mb)), retention: time.Duration(days * float64(24*time.Hour)), retentionOnly: c.RetentionOnly}, nil
}
