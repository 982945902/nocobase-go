package appearance

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

const PackageName = "@nocobase/app-plugin-config"
const UploadLimit = multipartLimit

type Binding struct {
	service
	settings map[string]any
}

func NewBinding(db *sql.DB, cfg config.Config) *Binding {
	runtime := maps.Clone(cfg.StoreRuntime())
	if runtime == nil {
		runtime = map[string]any{}
	}
	if runtime["node"] == nil {
		runtime["node"] = map[string]any{"id": rand.Text()}
	}
	disk := cfg.DefaultLocalDisk()
	sections := map[string][]string{}
	for _, f := range fields {
		if f.offered(cfg) {
			section, path, _ := strings.Cut(f.path, ".")
			sections[section] = append(sections[section], path)
		}
	}
	return &Binding{service: service{db: db, cfg: cfg, disk: disk}, settings: map[string]any{"config": runtime, "enabled": cfg.StoreEnabled(), "uploads": disk != "", "sections": sections, "database": map[string]any{"default": cfg.Database.Name}}}
}
func (b *Binding) Settings() map[string]any { return b.settings }

func (b *Binding) Snapshot(ctx context.Context) (any, error) {
	stored, err := snapshot(ctx, b.db, b.cfg)
	if err != nil {
		return nil, err
	}
	return b.project(stored), nil
}

func (b *Binding) project(stored config.StoreSnapshot) any {
	v := b.view(stored, false)
	type setting struct {
		item
		StoreWritable bool `json:"storeWritable"`
		Stored        bool `json:"stored"`
	}
	items := make([]setting, len(v.Items))
	for i, it := range v.Items {
		_, found := stored.Entries[it.Path]
		items[i] = setting{it, it.ReadonlyReason == "" || it.ReadonlyReason == "shadowedByEnv", found}
	}
	return map[string]any{"revision": v.Revision, "items": items, "locales": v.Locales}
}

type change struct {
	Op, Path string
	Value    any
}

func (b *Binding) Update(ctx context.Context, actor string, payload json.RawMessage) (any, error) {
	var in struct {
		Changes                 []change
		ExpectedRevision, Actor string
	}
	if json.Unmarshal(payload, &in) != nil || actor == "" || actor != in.Actor || len(in.Changes) == 0 || len(in.Changes) > len(fields) {
		return nil, errors.New("invalid configuration update")
	}
	values := make(map[string]any, len(in.Changes))
	for _, c := range in.Changes {
		if c.Op != "set" && c.Op != "unset" || (c.Op == "unset") != (c.Value == nil) {
			return nil, errors.New("invalid configuration change")
		}
		switch c.Value.(type) {
		case string, bool, nil:
		default:
			return nil, errors.New("invalid configuration value")
		}
		for _, f := range fields {
			if c.Path == f.path {
				values[f.name] = c.Value
				break
			}
		}
	}
	if len(values) != len(in.Changes) {
		return nil, errors.New("invalid configuration paths")
	}
	var effect, hint string
	changed := []string{}
	prepare := func(before config.StoreSnapshot) (map[string]json.RawMessage, error) {
		writes, takesEffect, message, err := b.prepare(before, values)
		effect, hint = takesEffect, message
		for path := range writes {
			changed = append(changed, path)
		}
		return writes, err
	}
	var stored config.StoreSnapshot
	var err error
	if b.cfg.StoreEnabled() {
		stored, err = config.UpdateStore(ctx, b.db, storePaths, in.ExpectedRevision, actor, prepare)
	} else {
		_, err = prepare(config.StoreSnapshot{})
	}
	if err != nil {
		if problem := apierror.Recognize(err); problem != nil && problem.Payload("").Domain == "config" {
			return apierror.Body{Error: problem.Payload("")}, nil
		}
		return nil, err
	}
	return map[string]any{"snapshot": b.project(stored), "changed": changed, "takesEffect": effect, "hint": hint}, nil
}

func (b *Binding) Put(key string, data []byte) error {
	name, ok := strings.CutPrefix(key, assetDirectory+"/")
	if !ok || !b.cfg.StoreEnabled() || b.disk == "" || !assetName.MatchString(name) || len(data) > assetLimit || !matchesSignature(data, filepath.Ext(name)) {
		return errors.New("invalid appearance asset")
	}
	return b.saveAsset(name, data)
}
func (b *Binding) Read(name string) ([]byte, error) {
	if !assetName.MatchString(name) || b.disk == "" {
		return nil, os.ErrNotExist
	}
	disk, err := os.OpenRoot(b.disk)
	if err != nil {
		return nil, err
	}
	defer disk.Close()
	file, err := disk.Open(filepath.Join(assetDirectory, name))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > assetLimit {
		return nil, os.ErrNotExist
	}
	data := make([]byte, int(info.Size()))
	_, err = io.ReadFull(file, data)
	return data, err
}
