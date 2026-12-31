// Package snapshot defines the build-time format consumed by stockdb.
package snapshot

const Version = 1

type Snapshot struct {
	Version        int          `json:"version"`
	AppVersion     string       `json:"appVersion"`
	Schema         []Object     `json:"schema"`
	Migrations     []Migration  `json:"migrations"`
	Collections    []Collection `json:"collections"`
	ConfigRevision int64        `json:"configRevision"`
}

type Object struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Table string `json:"table"`
	SQL   string `json:"sql"`
}

type Migration struct {
	ID       int64  `json:"id"`
	Package  string `json:"package"`
	Name     string `json:"name"`
	Batch    int    `json:"batch"`
	Checksum string `json:"checksum"`
}

type Collection struct {
	Name     string `json:"name"`
	Document string `json:"document"`
	Revision int64  `json:"revision"`
}
