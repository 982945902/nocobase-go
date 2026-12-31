package collectioncli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"nocobase.local/server/internal/sqlmetadata"
)

const manifestFile = "_manifest.json"

var artifactFiles = []string{"collection.json", "metadata.json", "schema.json"}

type difference struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

func (c connection) generate(ctx context.Context, item *entry, check bool) error {
	if err := protectOutput(item.Directory, c.store.directory); err != nil {
		return err
	}
	tables, err := sqlmetadata.ListTables(ctx, c.db, c.dialect, c.schema)
	if err != nil {
		return errors.New("Could not list physical Collections.")
	}
	type target struct {
		physical sqlmetadata.TableRef
		naming   naming
	}
	targets := make(map[string]target)
	for _, table := range tables {
		if strings.HasPrefix(table.TableName, "__nocobase_") || c.internal[table.TableName] {
			continue
		}
		name, n, err := c.identity(table.TableName)
		if err != nil {
			return err
		}
		if _, exists := targets[name]; exists {
			return fmt.Errorf("Collection %q maps to more than one physical table.", name)
		}
		targets[name] = target{table, n}
	}
	names := sortedKeys(targets)
	if err := validateNames(names); err != nil {
		return err
	}
	expected := make(map[string][]byte, len(names)*3+1)
	for _, name := range names {
		target := targets[name]
		table, err := sqlmetadata.Inspect(ctx, c.db, c.dialect, target.physical.Schema, target.physical.TableName)
		if errors.Is(err, sqlmetadata.ErrTableNotFound) {
			return fmt.Errorf("Collection %q disappeared while its artifact was being generated.", name)
		}
		if err != nil {
			return fmt.Errorf("Could not inspect Collection %q.", name)
		}
		metadata := c.store.docs[name].values
		collection, warnings, err := c.resolve(ctx, name, target.naming, &table, metadata)
		if err != nil {
			return err
		}
		slices.SortStableFunc(warnings, func(a, b object) int { return strings.Compare(warningKey(a), warningKey(b)) })
		physical, err := canonicalPhysical(&table, c.dialect)
		if err != nil {
			return err
		}
		for i, payload := range []object{{"collection": collection, "warnings": warnings}, {"document": metadata}, {"physical": physical}} {
			payload["name"], payload["formatVersion"] = name, 1
			body, err := stableJSON(payload)
			if err != nil {
				return errors.New("Could not serialize Collection artifact.")
			}
			expected[name+"/"+artifactFiles[i]] = body
		}
	}
	head, err := c.head(ctx)
	if err != nil {
		return err
	}
	management := "managed"
	if c.external {
		management = "external"
	}
	item.Manifest = object{"collections": names, "dialect": c.dialect, "migrationHead": head, "schemaManagement": management}
	if c.store.directory != "" {
		for _, name := range sortedKeys(c.store.docs) {
			if _, exists := targets[name]; !exists {
				item.UnusedMetadata = append(item.UnusedMetadata, name)
			}
		}
	}
	expected[manifestFile], err = stableJSON(objectWith(item.Manifest, object{"generated": true, "formatVersion": 1, "connection": c.name}))
	if err != nil {
		return errors.New("Could not serialize Collection artifact manifest.")
	}
	return updateArtifacts(item, names, expected, check)
}

func protectOutput(directory, metadata string) error {
	// Never follow a collections symlink, even when reading a snapshot.
	for _, path := range []string{directory, filepath.Dir(directory)} {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Refusing to use symbolic link %s as a generated collections directory.", path)
		}
	}
	if metadata != "" {
		realOutput, err := canonicalPath(directory)
		if err != nil {
			return err
		}
		realMetadata, err := canonicalPath(metadata)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(realOutput, realMetadata)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("Refusing to write generated Collection artifacts over metadata in %s.", metadata)
		}
	}
	return nil
}

func warningKey(warning object) string {
	var path string
	switch v := warning["path"].(type) {
	case []string:
		path = strings.Join(v, ".")
	case []any:
		parts := make([]string, len(v))
		for i, value := range v {
			parts[i] = fmt.Sprint(value)
		}
		path = strings.Join(parts, ".")
	}
	return strings.Join([]string{text(warning["code"]), path, text(warning["aspect"]), text(warning["message"])}, "\x00")
}

func stableJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func canonicalPhysical(table *sqlmetadata.Table, dialect string) (object, error) {
	buffer, err := json.Marshal(table)
	if err != nil {
		return nil, err
	}
	physical, err := decodeObject(buffer)
	if err != nil {
		return nil, err
	}
	if dialect == "postgres" {
		if physical["hasInheritedChildren"] == false {
			delete(physical, "hasInheritedChildren")
		}
		for i, column := range table.Columns {
			encoded := record(physical["columns"].([]any)[i])
			encoded["nativeTypeSchema"] = postgresTypeSchema(column)
			delete(encoded, "maxByteLength")
			if column.IntegerBits != nil {
				encoded["unsigned"] = false
			}
			if column.Default != nil && column.Default.Value == nil && strings.EqualFold(column.Default.Expression, "null") {
				record(encoded["default"])["value"] = nil
			}
		}
		delete(record(physical["primaryKey"]), "valid")
		for _, element := range physical["uniqueConstraints"].([]any) {
			delete(record(element), "valid")
		}
		for _, element := range physical["indexes"].([]any) {
			index := record(element)
			delete(index, "backsConstraints")
			delete(index, "partial")
			for _, part := range index["keys"].([]any) {
				key := record(part)
				if key["columnEquality"] == true {
					delete(key, "columnEquality")
				}
			}
		}
	}
	return physical, nil
}

func validateNames(names []string) error {
	groups := make(map[string][]string, len(names))
	for _, name := range names {
		if err := validateName(name); err != nil {
			return err
		}
		key := strings.ToLower(name)
		groups[key] = append(groups[key], name)
	}
	conflicts := []string{}
	for _, key := range sortedKeys(groups) {
		if group := groups[key]; len(group) > 1 {
			conflicts = append(conflicts, strings.Join(group, " / "))
		}
	}
	if len(conflicts) != 0 {
		return fmt.Errorf("Collection names differ only by case and would share one directory on a case-insensitive file system: %s.", strings.Join(conflicts, "; "))
	}
	return nil
}

func validateName(name string) error {
	var reason string
	switch {
	case name == "":
		reason = "it is empty"
	case name == "." || name == "..":
		reason = "it is a relative path segment"
	case strings.ContainsAny(name, `/\`):
		reason = "it contains a path separator"
	case strings.HasPrefix(name, "."):
		reason = "it starts with a dot"
	case strings.HasPrefix(name, "_"):
		reason = "the underscore prefix is reserved for connection-level files"
	case strings.TrimSpace(name) != name:
		reason = "it has surrounding whitespace"
	case strings.HasSuffix(name, "."):
		reason = "it ends with a dot"
	case strings.ContainsFunc(name, func(r rune) bool { return r <= unicode.MaxASCII && unicode.IsControl(r) }):
		reason = "it contains control characters"
	case strings.ContainsAny(name, `<>:"|?*`):
		reason = "it contains a character Windows forbids in file names"
	case reservedName(name):
		reason = "it is a reserved device name on Windows"
	}
	if reason != "" {
		return fmt.Errorf("Collection name %q cannot be used as an artifact directory: %s.", name, reason)
	}
	return nil
}

func reservedName(name string) bool {
	stem, _, _ := strings.Cut(strings.ToLower(name), ".")
	if slices.Contains([]string{"con", "prn", "aux", "nul"}, stem) {
		return true
	}
	return len(stem) > 3 && (strings.HasPrefix(stem, "com") || strings.HasPrefix(stem, "lpt")) && slices.Contains([]string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³"}, stem[3:])
}

type diskState struct {
	exists      bool
	files       map[string][]byte
	collections []string
	unexpected  []string
}

func readArtifacts(directory string) (diskState, error) {
	disk := diskState{files: map[string][]byte{}}
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return disk, nil
	}
	if err != nil {
		return disk, err
	}
	disk.exists = true
	read := func(path string) error {
		content, err := os.ReadFile(filepath.Join(directory, filepath.FromSlash(path)))
		if err != nil {
			return err
		}
		disk.files[path] = content
		return nil
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if name == manifestFile && entry.Type().IsRegular() {
			if err := read(name); err != nil {
				return disk, err
			}
			continue
		}
		if !entry.IsDir() || strings.HasPrefix(name, "_") {
			disk.unexpected = append(disk.unexpected, name)
			continue
		}
		disk.collections = append(disk.collections, name)
		children, err := os.ReadDir(filepath.Join(directory, name))
		if err != nil {
			return disk, err
		}
		for _, child := range children {
			if strings.HasPrefix(child.Name(), ".") {
				continue
			}
			path := name + "/" + child.Name()
			if child.Type().IsRegular() && slices.Contains(artifactFiles, child.Name()) {
				if err := read(path); err != nil {
					return disk, err
				}
			} else {
				disk.unexpected = append(disk.unexpected, path)
			}
		}
	}
	slices.Sort(disk.unexpected)
	return disk, nil
}

func updateArtifacts(item *entry, names []string, expected map[string][]byte, check bool) error {
	disk, err := readArtifacts(item.Directory)
	if err != nil {
		return err
	}
	differences := []difference{}
	for relative, content := range expected {
		current, exists := disk.files[relative]
		if !exists {
			differences = append(differences, difference{relative, "missing"})
		} else if !bytes.Equal(current, content) {
			differences = append(differences, difference{relative, "stale"})
		}
	}
	for relative := range disk.files {
		if _, exists := expected[relative]; !exists {
			differences = append(differences, difference{relative, "unexpected"})
		}
	}
	for _, relative := range disk.unexpected {
		differences = append(differences, difference{relative, "unexpected"})
	}
	slices.SortFunc(differences, func(a, b difference) int { return strings.Compare(a.Path, b.Path) })
	changed, touched := map[string]bool{}, map[string]bool{}
	for _, diff := range differences {
		name, _, _ := strings.Cut(diff.Path, "/")
		touched[name] = true
		if diff.Kind != "unexpected" {
			changed[name] = true
		}
	}
	unchanged := 0
	for _, name := range names {
		if !touched[name] {
			unchanged++
		}
	}
	item.Unchanged = &unchanged
	if check {
		if len(differences) > 0 {
			item.Status = "stale"
		}
		item.Differences, item.DirectoryExists = &differences, &disk.exists
		return nil
	}
	if len(disk.unexpected) > 0 {
		return fmt.Errorf("Unexpected entries in %s; remove them or move them out of the collections directory: %s.", item.Directory, strings.Join(disk.unexpected, ", "))
	}
	written, deleted := []string{}, []string{}
	item.Written, item.Deleted = &written, &deleted
	if err := os.MkdirAll(item.Directory, 0o755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(item.Directory, ".staging-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	// Materialize every replacement before touching any existing artifact.
	for _, name := range names {
		if !changed[name] {
			continue
		}
		if err := os.Mkdir(filepath.Join(staging, name), 0o755); err != nil {
			return err
		}
		for _, kind := range artifactFiles {
			rel := name + "/" + kind
			if err := os.WriteFile(filepath.Join(staging, rel), expected[rel], 0o644); err != nil {
				return err
			}
			written = append(written, rel)
		}
	}
	if changed[manifestFile] {
		if err := os.WriteFile(filepath.Join(staging, manifestFile), expected[manifestFile], 0o644); err != nil {
			return err
		}
	}
	// Replace only owned files. This also keeps dot-prefixed files in existing collection directories.
	for _, name := range names {
		if !changed[name] {
			continue
		}
		target := filepath.Join(item.Directory, name)
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
		for _, kind := range artifactFiles {
			if err := os.Rename(filepath.Join(staging, name, kind), filepath.Join(target, kind)); err != nil {
				return err
			}
		}
	}
	for _, name := range disk.collections {
		if slices.Contains(names, name) {
			continue
		}
		for _, kind := range artifactFiles {
			rel := name + "/" + kind
			if _, exists := disk.files[rel]; !exists {
				continue
			}
			if err := os.Remove(filepath.Join(item.Directory, rel)); err != nil {
				return err
			}
			deleted = append(deleted, rel)
		}
		target := filepath.Join(item.Directory, name)
		children, err := os.ReadDir(target)
		if err != nil {
			return err
		}
		if len(children) == 0 {
			if err := os.Remove(target); err != nil {
				return err
			}
		}
	}
	if changed[manifestFile] {
		if err := os.Rename(filepath.Join(staging, manifestFile), filepath.Join(item.Directory, manifestFile)); err != nil {
			return err
		}
		written = append(written, manifestFile)
	}
	slices.Sort(written)
	slices.Sort(deleted)
	return nil
}

func outstanding(item entry) []issue {
	if item.Issues == nil {
		return nil
	}
	var result []issue
	for _, issue := range *item.Issues {
		if item.Repaired == nil || !slices.Contains(*item.Repaired, issue.Name) {
			result = append(result, issue)
		}
	}
	return result
}

func (o options) reportEntries(out *strings.Builder, entries []entry) {
	if len(entries) == 0 {
		fmt.Fprintln(out, "No database is configured.")
		return
	}
	for _, item := range entries {
		fmt.Fprintf(out, "[%s] collections: %s", item.Connection, item.Status)
		if item.Error != "" {
			fmt.Fprintf(out, ": %s", item.Error)
		}
		fmt.Fprintln(out)
		if o.command == "doctor" {
			if item.Checked == nil {
				continue
			}
			fmt.Fprintf(out, "Checked: %d metadata records\n", *item.Checked)
			repaired := item.Repaired != nil && len(*item.Repaired) > 0
			if repaired {
				fmt.Fprintf(out, "Deleted: %s\n", strings.Join(*item.Repaired, ", "))
			}
			issues := outstanding(item)
			if len(issues) == 0 {
				if repaired {
					fmt.Fprintln(out, "No issue remains.")
				} else {
					fmt.Fprintln(out, "Metadata agrees with the schema.")
				}
			}
			for _, issue := range issues {
				fmt.Fprintf(out, "  %s %s: %s\n", issue.Code, issue.Name, issue.Message)
				if issue.Orphaned {
					fmt.Fprintln(out, "    Its table is gone; --fix deletes this record.")
				}
			}
			continue
		}
		if item.Manifest != nil {
			head, names := text(item.Manifest["migrationHead"]), strings.Join(item.Manifest["collections"].([]string), ", ")
			if head == "" {
				head = "none"
			}
			if names == "" {
				names = "none"
			}
			fmt.Fprintf(out, "  Schema management: %s; migration head: %s\n  Collections: %s\n", item.Manifest["schemaManagement"], head, names)
		}
		if item.Written != nil && len(*item.Written) > 0 {
			fmt.Fprintf(out, "  Written: %s\n", strings.Join(*item.Written, ", "))
		}
		if item.Deleted != nil && len(*item.Deleted) > 0 {
			fmt.Fprintf(out, "  Deleted: %s\n", strings.Join(*item.Deleted, ", "))
		}
		if item.Unchanged != nil && *item.Unchanged > 0 {
			fmt.Fprintf(out, "  Unchanged: %d\n", *item.Unchanged)
		}
		if len(item.UnusedMetadata) > 0 {
			fmt.Fprintf(out, "  Metadata for Collections the database does not have: %s. Fix or remove them in the connection's metadata directory.\n", strings.Join(item.UnusedMetadata, ", "))
		}
		if item.Differences == nil {
			continue
		}
		if len(*item.Differences) == 0 {
			fmt.Fprintln(out, "  Up to date.")
		} else if !*item.DirectoryExists {
			fmt.Fprintf(out, "  Not generated yet: %d files to write. Run without --check to write them.\n", len(*item.Differences))
		} else {
			for _, diff := range *item.Differences {
				fmt.Fprintf(out, "  %s: %s\n", diff.Kind, diff.Path)
			}
		}
	}
}
