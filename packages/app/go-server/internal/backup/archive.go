package backup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxMetadata = 16 << 20

var extensions = map[string]string{"sqlite": "sqlite", "postgres": "pgdump", "mysql": "sql", "kingbase": "sysdump"}

func safePath(path string) bool {
	if len(path) > 4096 || !utf8.ValidString(path) || strings.ContainsAny(path, "\\:") || strings.ContainsFunc(path, func(r rune) bool { return r < 32 || r == 127 }) {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
func validName(name string) bool { return safePath(name) && !strings.ContainsRune(name, '/') }
func shaString(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 64 && err == nil && s == strings.ToLower(s)
}
func internalPath(part string) bool {
	return part == ".nocobase-backup" || strings.HasPrefix(part, ".nocobase-backup-upload-") || strings.HasPrefix(part, ".nocobase-restore-")
}
func safeDrivePath(key string) bool {
	if !safePath(key) || strings.ContainsFunc(key, unicode.IsControl) {
		return false
	}
	for part := range strings.SplitSeq(key, "/") {
		if internalPath(part) {
			return false
		}
	}
	return true
}

func beneath(parent, path string) bool { return parent == path || strings.HasPrefix(path, parent+"/") }
func relativeBelow(root, file string) (string, bool) {
	rel, err := filepath.Rel(root, file)
	return filepath.ToSlash(rel), err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
func canonical(file string) (string, error) {
	file, err := filepath.Abs(file)
	if err != nil {
		return "", err
	}
	actual, err := filepath.EvalSymlinks(file)
	if !errors.Is(err, os.ErrNotExist) {
		return actual, err
	}
	if _, statErr := os.Lstat(file); !errors.Is(statErr, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(file)
	if parent == file {
		return "", err
	}
	actual, err = canonical(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(actual, filepath.Base(file)), nil
}

type cancelReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func digest(ctx context.Context, file string) (string, int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, cancelReader{ctx, f})
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func describe(ctx context.Context, root, name string) (Entry, error) {
	hash, n, err := digest(ctx, filepath.Join(root, filepath.FromSlash(name)))
	return Entry{Path: name, Size: n, SHA256: hash}, err
}

func jsonLine(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func migrationSummary(history []Migration) Migrations {
	if history == nil {
		history = []Migration{}
	}
	var buf bytes.Buffer
	_ = jsonLine(&buf, history)
	data := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	// JSON.stringify emits these Unicode separators literally.
	data = jsJSONSeparators(data)
	hash := sha256.Sum256(data)
	result := Migrations{History: history, SHA256: hex.EncodeToString(hash[:])}
	if len(history) != 0 {
		result.Last = &history[len(history)-1]
	}
	return result
}
func jsJSONSeparators(data []byte) []byte {
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' || i+1 >= len(data) {
			continue
		}
		if len(data)-i >= 6 && (string(data[i:i+6]) == `\u2028` || string(data[i:i+6]) == `\u2029`) {
			data[i], data[i+1], data[i+2] = 0xe2, 0x80, 0xa8+(data[i+5]-'8')
			data = append(data[:i+3], data[i+6:]...)
			i += 2
		} else {
			i++
		}
	}
	return data
}

func archiveWrite(ctx context.Context, root string, f *os.File, manifest *Manifest, entries []Entry) (err error) {
	index, err := os.OpenFile(filepath.Join(root, "index.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	h := sha256.New()
	w := bufio.NewWriter(io.MultiWriter(index, h))
	for _, entry := range entries {
		if err := jsonLine(w, entry); err != nil {
			index.Close()
			return err
		}
	}
	if err := errors.Join(w.Flush(), index.Close()); err != nil {
		return err
	}
	manifest.IndexSHA256 = hex.EncodeToString(h.Sum(nil))
	meta, err := os.OpenFile(filepath.Join(root, "manifest.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := errors.Join(jsonLine(meta, manifest), meta.Close()); err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	defer func() { err = errors.Join(err, tw.Close(), gz.Close()) }()
	for _, entry := range entries {
		if err := tarFile(ctx, tw, root, entry.Path); err != nil {
			return err
		}
	}
	for _, name := range []string{"index.jsonl", "manifest.json"} {
		if err := tarFile(ctx, tw, root, name); err != nil {
			return err
		}
	}
	return nil
}

func tarFile(ctx context.Context, tw *tar.Writer, root, name string) error {
	f, err := os.Open(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: info.Size(), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
		return err
	}
	_, err = io.Copy(tw, cancelReader{ctx, f})
	return err
}

type openedArchive struct {
	root, sha string
	manifest  Manifest
	entries   map[string]Entry
}

func openArchive(ctx context.Context, file, root, expected string) (openedArchive, error) {
	invalid := func(err error) (openedArchive, error) {
		return openedArchive{}, failure("BACKUP_INVALID_ARCHIVE", "The backup archive is corrupt or has an invalid format.", err)
	}
	if expected != "" && !shaString(strings.ToLower(expected)) {
		return invalid(errors.New("invalid SHA-256"))
	}
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return openedArchive{}, failure("BACKUP_FILE_MISSING", "The backup file could not be found.", err)
	}
	if err != nil {
		return invalid(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return invalid(err)
	}
	h := sha256.New()
	compressed := bufio.NewReader(io.TeeReader(cancelReader{ctx, f}, h))
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return invalid(err)
	}
	defer gz.Close()
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	if err := os.Mkdir(root, 0700); err != nil {
		return invalid(err)
	}
	entries := make(map[string]Entry)
	for {
		if err := ctx.Err(); err != nil {
			return invalid(err)
		}
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return invalid(err)
		}
		name := header.Name
		_, duplicate := entries[name]
		if header.Typeflag != tar.TypeReg || duplicate || !allowedEntry(name) || header.Size < 0 {
			return openedArchive{}, failure("BACKUP_UNSAFE_PATH", "The archive contains an unsupported, duplicate, or unsafe entry.", nil)
		}
		if name == "manifest.json" && header.Size > maxMetadata {
			return invalid(errors.New("manifest exceeds size limit"))
		}
		entry, err := extractEntry(ctx, tr, root, name, header.Size)
		if err != nil {
			return invalid(err)
		}
		entries[name] = entry
	}
	// Verify the gzip checksum and reject data appended after the tar stream.
	var padding [4096]byte
	for {
		n, err := gz.Read(padding[:])
		for _, b := range padding[:n] {
			if b != 0 {
				return invalid(errors.New("unexpected data after tar archive"))
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return invalid(err)
		}
	}
	// The original backup command can use BSD tar, which pads the gzip
	// stream with NUL bytes to the next 20-block record boundary.
	const bsdTarRecord = 20 * 512
	var trailing int
	for {
		n, err := compressed.Read(padding[:])
		trailing += n
		if trailing > 0 && (trailing >= bsdTarRecord || info.Size()%bsdTarRecord != 0) {
			return invalid(errors.New("unexpected data after gzip member"))
		}
		for _, b := range padding[:n] {
			if b != 0 {
				return invalid(errors.New("unexpected data after gzip member"))
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return invalid(err)
		}
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if expected != "" && !strings.EqualFold(actual, expected) {
		return openedArchive{}, failure("BACKUP_DIGEST_MISMATCH", "The backup archive SHA-256 differs from the expected digest.", nil)
	}
	meta, err := os.Open(filepath.Join(root, "manifest.json"))
	if err != nil {
		return invalid(err)
	}
	defer meta.Close()
	var manifest Manifest
	if err := decodeStrict(meta, &manifest); err != nil {
		return invalid(err)
	}
	if err := validateManifest(manifest); err != nil {
		return invalid(err)
	}
	if err := verifyIndex(ctx, root, manifest, entries); err != nil {
		return openedArchive{}, err
	}
	return openedArchive{root, actual, manifest, entries}, nil
}

func allowedEntry(name string) bool {
	if name == "manifest.json" || name == "index.jsonl" {
		return true
	}
	if !safePath(name) {
		return false
	}
	category, rest, ok := strings.Cut(name, "/")
	if !ok {
		return false
	}
	switch category {
	case "db":
		return validName(rest)
	case "files":
		disk, key, ok := strings.Cut(rest, "/")
		return ok && validName(disk) && safeDrivePath(key)
	default:
		return false
	}
}

func extractEntry(ctx context.Context, tr io.Reader, root, name string, limit int64) (Entry, error) {
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return Entry{}, err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return Entry{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), cancelReader{ctx, tr})
	err = errors.Join(err, f.Close())
	if err == nil && n != limit {
		err = io.ErrUnexpectedEOF
	}
	return Entry{Path: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, err
}

func decodeStrict(r io.Reader, dest any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dest); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("extra JSON value")
	}
	return nil
}

func validateManifest(m Manifest) error {
	invalid := errors.New("invalid manifest")
	if m.FormatVersion != 1 || m.App.Name == "" || m.App.Version == "" || m.CreatedAt.IsZero() || m.Connections == nil || m.Disks == nil || m.Secrets.Fingerprints == nil || m.Limitations == nil || len(m.Limitations) != 0 || !shaString(m.IndexSHA256) {
		return invalid
	}
	keys := make(map[string]bool)
	for _, key := range m.Secrets.Fingerprints {
		if key.Version == "" || keys[key.Version] || !shaString(key.Fingerprint) {
			return invalid
		}
		keys[key.Version] = true
	}
	connections := make(map[string]bool)
	for _, item := range m.Connections {
		extension := extensions[item.Dialect]
		if !validName(item.Name) || connections[item.Name] || extension == "" {
			return invalid
		}
		connections[item.Name] = true
		switch item.Mode {
		case "excluded":
			if (item.Reason != "excluded" && item.Reason != "unselected" && item.Reason != "external") || item.Entry != nil || item.Server != nil || item.Snapshot != nil || item.Migrations != nil {
				return invalid
			}
		case "dump":
			if item.Reason != "" || item.Entry == nil || item.Path != "db/"+item.Name+"."+extension || item.Size < 0 || !shaString(item.SHA256) || item.Server == nil || item.Server.Version == "" || item.Server.MajorVersion <= 0 || item.Server.Charset == "" || (item.Server.Type != item.Dialect && !(item.Dialect == "mysql" && item.Server.Type == "mariadb")) || item.Snapshot == nil || item.Snapshot.Time.IsZero() || item.Migrations == nil || item.Migrations.History == nil {
				return invalid
			}
			casing := item.Server.LowerCaseTableNames
			if item.Dialect == "mysql" && casing == nil || casing != nil && (*casing < 0 || *casing > 2) {
				return invalid
			}
			if !reflect.DeepEqual(migrationSummary(item.Migrations.History), *item.Migrations) {
				return invalid
			}
			for _, migration := range item.Migrations.History {
				if migration.PackageName == "" || migration.Name == "" || migration.Checksum == "" {
					return invalid
				}
			}
		default:
			return invalid
		}
	}
	disks := make(map[string]bool)
	for _, item := range m.Disks {
		if !validName(item.Name) || disks[item.Name] || (item.Driver != "fs" && item.Driver != "s3" && item.Driver != "oss") {
			return invalid
		}
		disks[item.Name] = true
		switch item.Mode {
		case "excluded":
			if (item.Reason != "excluded" && item.Reason != "unselected") || item.FileInventory != nil || item.Bucket != "" || item.Prefix != "" {
				return invalid
			}
		case "reference":
			if item.Driver == "fs" || item.Reason != "" || item.FileInventory != nil || item.Bucket == "" {
				return invalid
			}
		case "files":
			if item.Driver != "fs" || item.Reason != "" || item.FileInventory == nil || item.Count < 0 || item.Size < 0 || item.SkippedPaths == nil || item.Bucket != "" || item.Prefix != "" {
				return invalid
			}
			for _, key := range item.SkippedPaths {
				if !safePath(key) {
					return invalid
				}
			}
		default:
			return invalid
		}
	}
	return nil
}

func verifyIndex(ctx context.Context, root string, m Manifest, paths map[string]Entry) error {
	invalid := failure("BACKUP_INVALID_INDEX", "The archive inventory does not match the manifest.", nil)
	mismatch := failure("BACKUP_DIGEST_MISMATCH", "An archive entry failed its size or SHA-256 check.", nil)
	if index, ok := paths["index.jsonl"]; !ok {
		return invalid
	} else if index.SHA256 != m.IndexSHA256 {
		return mismatch
	}
	delete(paths, "manifest.json")
	delete(paths, "index.jsonl")
	databases := make(map[string]Entry)
	for _, c := range m.Connections {
		if c.Mode == "dump" {
			databases[c.Path] = *c.Entry
		}
	}
	type diskCount struct {
		expected *FileInventory
		count    int
		size     int64
	}
	disks := make(map[string]*diskCount)
	for _, disk := range m.Disks {
		if disk.Mode == "files" {
			disks[disk.Name] = &diskCount{expected: disk.FileInventory}
		}
	}
	f, err := os.Open(filepath.Join(root, "index.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()
	scan := bufio.NewScanner(cancelReader{ctx, f})
	listed := make(map[string]bool, len(paths))
	for scan.Scan() {
		var item Entry
		if err := decodeStrict(bytes.NewReader(scan.Bytes()), &item); err != nil {
			return invalid
		}
		actual, ok := paths[item.Path]
		if !ok || listed[item.Path] {
			return invalid
		}
		listed[item.Path] = true
		if actual != item {
			return mismatch
		}
		category, rest, _ := strings.Cut(item.Path, "/")
		if category == "db" {
			if databases[item.Path] != item {
				return invalid
			}
			delete(databases, item.Path)
			continue
		}
		name, key, _ := strings.Cut(rest, "/")
		disk := disks[name]
		if disk == nil || item.Size > math.MaxInt64-disk.size {
			return invalid
		}
		for _, skip := range disk.expected.SkippedPaths {
			if beneath(skip, key) {
				return invalid
			}
		}
		disk.count++
		disk.size += item.Size
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if len(listed) != len(paths) || len(databases) != 0 {
		return invalid
	}
	for _, disk := range disks {
		if disk.count != disk.expected.Count || disk.size != disk.expected.Size {
			return invalid
		}
	}
	return nil
}
