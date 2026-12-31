// Package backup captures and restores NocoBase application archives.
package backup

import (
	"context"
	"fmt"
	"time"
)

type Error struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
	cause   error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.cause }

func problem(code, message string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(message, args...)}
}

func failure(code, message string, cause error) *Error {
	return &Error{Code: code, Message: message, cause: cause}
}

type Migration struct {
	PackageName string `json:"packageName"`
	Name        string `json:"name"`
	Checksum    string `json:"checksum"`
}

type Fingerprint struct {
	Version     string `json:"version"`
	Fingerprint string `json:"fingerprint"`
}

type FileReference struct {
	Disk string `json:"disk"`
	Key  string `json:"key"`
}

type FileReferenceSource struct{ Schema, Table, KeyColumn, Disk, DiskColumn, KeyPrefix string }

type Connection struct {
	Name, Dialect, Filename, Host, Database, Username, Password, Schema string
	Port                                                                int
	TLSMode, TLSCAFile, SocketPath                                      string
	AllowPublicKeyRetrieval                                             bool
	SchemaManagement                                                    string
	MigrationTable, MigrationSchema                                     string
	MigrationCatalog                                                    func(context.Context) ([]Migration, error)
	FileReferences                                                      []FileReferenceSource
}

type Disk struct {
	Name, Driver, Root, Bucket, Prefix string
	ExcludePaths                       []string
}

type Tools struct {
	PgDump, PgRestore, Psql                string
	MysqlDump, Mysql, MariadbDump, Mariadb string
}

type Target struct {
	AppName, AppVersion string
	Connections         []Connection
	Disks               []Disk
	KeyFingerprints     []Fingerprint
	SkipPaths           []string
	Tools               Tools
	WithStoppedApp      func(context.Context, func() error) error
	withStoppedFiles    func(context.Context, func() error) error
	WithRunningApp      func(context.Context, func() error) error
	WithDeferredDeletes func(context.Context, []string, func() error, func(string) string) error
	RemoteFileExists    func(context.Context, FileReference) (bool, error)
	// Refresh resolves configuration that depends on persisted application data after the guard is held.
	Refresh func(context.Context, *Target) error
}

type CreateOptions struct {
	Output, TmpDir                                                     string
	Offline, FilesOnly                                                 bool
	IncludeConnections, ExcludeConnections, IncludeDisks, ExcludeDisks []string
}

type VerifyOptions struct {
	Target         *Target
	Tools          Tools
	SHA256, TmpDir string
}

type RestoreOptions struct {
	Connections             []string
	AllowPartial, FilesOnly bool
	SHA256, TmpDir          string
}

type Server struct {
	Type                string `json:"type"`
	Version             string `json:"version"`
	MajorVersion        int    `json:"majorVersion"`
	Charset             string `json:"charset"`
	Schema              string `json:"schema,omitempty"`
	LowerCaseTableNames *int   `json:"lowerCaseTableNames,omitempty"`
}

type Snapshot struct {
	Time time.Time `json:"time"`
	LSN  string    `json:"lsn,omitempty"`
}

type Migrations struct {
	History []Migration `json:"history"`
	Last    *Migration  `json:"last"`
	SHA256  string      `json:"sha256"`
}

type Entry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type ConnectionManifest struct {
	Name    string `json:"name"`
	Dialect string `json:"dialect"`
	Mode    string `json:"mode"`
	Reason  string `json:"reason,omitempty"`
	*Entry
	Server     *Server     `json:"server,omitempty"`
	Snapshot   *Snapshot   `json:"snapshot,omitempty"`
	Migrations *Migrations `json:"migrations,omitempty"`
}

// FileInventory is embedded only for captured filesystem disks.
type FileInventory struct {
	Count        int      `json:"count"`
	Size         int64    `json:"size"`
	SkippedPaths []string `json:"skippedPaths"`
}

type DiskManifest struct {
	Name   string `json:"name"`
	Driver string `json:"driver"`
	Mode   string `json:"mode"`
	Reason string `json:"reason,omitempty"`
	Bucket string `json:"bucket,omitempty"`
	Prefix string `json:"prefix,omitempty"`
	*FileInventory
}

type Identity struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type Secrets struct {
	Fingerprints []Fingerprint `json:"fingerprints"`
}

type Manifest struct {
	FormatVersion int                  `json:"formatVersion"`
	App           Identity             `json:"app"`
	CreatedAt     time.Time            `json:"createdAt"`
	Online        bool                 `json:"online"`
	Connections   []ConnectionManifest `json:"connections"`
	Disks         []DiskManifest       `json:"disks"`
	Secrets       Secrets              `json:"secrets"`
	IndexSHA256   string               `json:"indexSha256"`
	Limitations   []struct{}           `json:"limitations"`
}

type CreateResult struct {
	File     string   `json:"file"`
	SHA256   string   `json:"sha256"`
	Size     int64    `json:"size"`
	Manifest Manifest `json:"manifest"`
}

type VerifyResult struct {
	OK       bool      `json:"ok"`
	Problems []*Error  `json:"problems"`
	Manifest *Manifest `json:"manifest,omitempty"`
	SHA256   string    `json:"sha256,omitempty"`
}

type RestoreItem struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Problem *Error `json:"problem,omitempty"`
}

type RestoreResult struct {
	Connections  []RestoreItem   `json:"connections"`
	Disks        []RestoreItem   `json:"disks"`
	MissingFiles []FileReference `json:"missingFiles"`
}
