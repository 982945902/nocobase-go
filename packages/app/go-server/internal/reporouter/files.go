package reporouter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/repoinput"
)

type FileExposure struct {
	Disk, AccessPath, AccessMode string
	StoragePrefix                *string
	UploadOne, UploadMany        *UploadAction
}

type UploadAction struct {
	MaxSize  int64
	MaxFiles int
}

func (f *FileExposure) DownloadPattern() string { return "GET " + f.AccessPath + "/{file}" }

func (f *FileExposure) UploadActions() iter.Seq2[string, *UploadAction] {
	return func(yield func(string, *UploadAction) bool) {
		if f.UploadOne != nil && !yield("uploadOne", f.UploadOne) {
			return
		}
		if f.UploadMany != nil {
			yield("uploadMany", f.UploadMany)
		}
	}
}

type fileBinding struct {
	*FileExposure
	storage     *drive.Service
	path        string
	accessPaths []string
}

var fileColumns = []string{"id", "disk", "key", "filename", "ext", "mimeType", "size", "createdAt", "updatedAt"}
var publicFilename = regexp.MustCompile(`^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:\.([a-z0-9]{1,32}))?$`)

func (e *endpoint) bindFile(options Options, f *FileExposure, existing []endpoint) error {
	if options.Files == nil || f.Disk == "" {
		return errors.New("file storage and disk are required")
	}
	if f.AccessMode != "" && f.AccessMode != "stream" && f.AccessMode != "redirect" {
		return errors.New("invalid download mode")
	}
	if err := options.Files.ValidateExposure(f.Disk, f.AccessPath, f.StoragePrefix); err != nil {
		return err
	}
	for _, prev := range existing {
		a, b := f.AccessPath+"/", prev.file.AccessPath+"/"
		if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
			return fmt.Errorf("conflicting file access paths %s and %s", a, b)
		}
	}
	for name, upload := range f.UploadActions() {
		if upload.MaxSize < 0 || upload.MaxSize > 9007199254740991 || upload.MaxFiles < 0 || int64(upload.MaxFiles) > 9007199254740991 || name == "uploadOne" && upload.MaxFiles != 0 {
			return errors.New("invalid upload limits")
		}
	}
	if len(e.repository.PrimaryKey) != 1 || e.repository.PrimaryKey[0] != "id" {
		return errors.New("id must be the sole primary key")
	}
	for _, name := range fileColumns {
		field := e.repository.Fields[name]
		var valid bool
		switch name {
		case "createdAt", "updatedAt":
			valid = field.Type == "datetime" || field.Type == "datetimeTz"
		case "size":
			valid = field.Type == "bigInt" || field.Type == "integer"
		default:
			valid = field.Type == "string" || field.Type == "text" || field.Type == "char"
			if name == "id" {
				valid = (valid || field.Type == "uuid") && !field.Managed && (field.CharLength == 0 || field.CharLength >= 36)
			}
		}
		if !valid {
			return fmt.Errorf("invalid file column %s", name)
		}
	}
	e.file = &fileBinding{FileExposure: f, storage: options.Files, path: strings.TrimSuffix(options.PublicBasePath, "/") + f.AccessPath + "/"}
	return nil
}

func (e endpoint) mountFiles(mux *http.ServeMux, options Options) error {
	f := e.file
	if err := f.storage.RegisterUsage(drive.Usage{ID: e.target.Repository, Title: e.target.Repository, Connection: e.target.Connection, Database: e.repository.Database(), Collection: e.repository.Name, Table: e.repository.Table, DiskName: f.Disk, Download: "public"}); err != nil {
		return err
	}
	mux.Handle(f.DownloadPattern(), apierror.HandlerFunc(e.download))
	for action, limit := range f.UploadActions() {
		upload := e
		upload.target.Action = repoinput.Action(action)
		var handler http.Handler = apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error { return upload.upload(w, r, limit) })
		if options.Wrap != nil {
			handler = options.Wrap(upload.target, handler)
		}
		mux.Handle("POST "+upload.path(), handler)
	}
	return nil
}

func (f *fileBinding) decorate(data any) error {
	switch records := data.(type) {
	case []object:
		for _, record := range records {
			if err := f.decorateRecord(record); err != nil {
				return err
			}
		}
	case object:
		return f.decorateRecord(records)
	}
	return nil
}

func fileSize(value any) (int64, error) {
	var size int64
	var err error
	switch v := value.(type) {
	case int64:
		size = v
	case json.Number:
		size, err = v.Int64()
	case string:
		size, err = strconv.ParseInt(v, 10, 64)
	default:
		size = -1
	}
	if err != nil || size < 0 || size > 9007199254740991 {
		return 0, apierror.New(apierror.Options{Status: apierror.Internal, Domain: "file", Reason: "INVALID_FILE_METADATA", Message: "File size must be a non-negative safe integer."})
	}
	return size, nil
}

func normalizeFileSize(record object) error {
	if value, ok := record["size"]; ok {
		size, err := fileSize(value)
		if err != nil {
			return err
		}
		record["size"] = size
	}
	return nil
}

func (f *fileBinding) decorateRecord(record object) error {
	if err := normalizeFileSize(record); err != nil {
		return err
	}
	f.addContentURL(record)
	return nil
}

func (f *fileBinding) addContentURL(record object) {
	id, hasID := record["id"].(string)
	ext, hasExt := record["ext"].(string)
	if hasID && hasExt {
		path := f.path + url.PathEscape(id)
		if ext != "" {
			path += "." + url.PathEscape(ext)
		}
		record["contentUrl"] = path
	}
}

func (e endpoint) upload(w http.ResponseWriter, r *http.Request, limit *UploadAction) error {
	resolved, err := e.resolvePolicy(r)
	if err != nil {
		return err
	}
	rule := resolved.Policy.Create
	if rule == nil || rule.Deny {
		return routeError(403, "WRITE_FORBIDDEN", "create is forbidden by Policy.")
	}
	one := e.target.Action == "uploadOne"
	maxFiles := limit.MaxFiles
	if one {
		maxFiles = 1
	}
	files, err := e.file.storage.UploadMultipart(w, r, drive.UploadOptions{Disk: e.file.Disk, StoragePrefix: e.file.StoragePrefix, MaxFileBytes: limit.MaxSize, Multiple: !one}, maxFiles)
	if err != nil {
		return err
	}
	result, err := e.insertFiles(r.Context(), rule, files, one)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(http.StatusCreated)
	return json.NewEncoder(w).Encode(object{"data": result})
}

func (e endpoint) insertFiles(ctx context.Context, rule *WriteRule, files []drive.FileRecord, one bool) (data object, err error) {
	var attempted bool
	defer func() {
		if err == nil {
			return
		}
		if attempted {
			verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			unclaimed := files[:0]
			for _, file := range files {
				exists, checkErr := FileObjectClaimed(verify, e.repository, file.Disk, file.Key)
				if checkErr != nil {
					err = apierror.New(apierror.Options{Status: apierror.Internal, Domain: "file", Reason: "FILE_COMMIT_UNCERTAIN", Message: "Could not verify database commit; uploaded objects were retained for reconciliation.", Cause: errors.Join(err, checkErr)})
					return
				}
				if !exists {
					unclaimed = append(unclaimed, file)
				}
			}
			files = unclaimed
		}
		if cleanup := e.file.storage.DiscardUploads(files); cleanup != nil {
			err = cleanup
		}
	}()
	data, attempted, err = insertFileRows(ctx, e.repository, rule, files, one)
	if err != nil {
		return nil, err
	}
	if one {
		e.file.addContentURL(obj(data["record"]))
	} else {
		for _, record := range data["records"].([]object) {
			e.file.addContentURL(record)
		}
	}
	return data, nil
}

// InsertFileRows persists upload results already validated by the host. The caller
// owns object cleanup and must verify ownership before discarding files on failure.
func InsertFileRows(ctx context.Context, repository *collection.Collection, rule *WriteRule, files []drive.FileRecord, one bool) (map[string]any, error) {
	data, _, err := insertFileRows(ctx, repository, rule, files, one)
	return data, err
}

func insertFileRows(ctx context.Context, repository *collection.Collection, rule *WriteRule, files []drive.FileRecord, one bool) (object, bool, error) {
	if rule == nil || rule.Deny {
		return nil, false, routeError(403, "WRITE_FORBIDDEN", "create is forbidden by Policy.")
	}
	tx, err := repository.Database().BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	policy := Policy{Read: &ReadRule{Fields: fileColumns}, Create: &WriteRule{Shape: WriteShape{Fields: fileColumns}, Scope: rule.Scope, Defaults: rule.Defaults}}
	var data object
	var records []object
	if !one {
		records = make([]object, 0, len(files))
	}
	for _, file := range files {
		stamp := func(field string, at time.Time) string {
			s := at.UTC().Format("2006-01-02T15:04:05.000")
			if repository.Fields[field].Type == "datetimeTz" {
				s += "Z"
			}
			return s
		}
		values := object{"id": file.ID, "disk": file.Disk, "key": file.Key, "filename": file.Filename, "mimeType": file.MIMEType, "ext": file.Ext, "size": json.Number(strconv.FormatInt(file.Size, 10)), "createdAt": stamp("createdAt", file.CreatedAt), "updatedAt": stamp("updatedAt", file.UpdatedAt)}
		req, scope, err := applyPolicy(repository, policy, repoinput.CreateOne, object{"values": values})
		if err != nil {
			return nil, false, err
		}
		result, err := repository.ExecuteTx(ctx, tx, req, scope)
		if err != nil {
			return nil, false, err
		}
		record := obj(result.Data)
		if record == nil {
			return nil, false, errors.New("file repository did not return a record")
		}
		if err := normalizeFileSize(record); err != nil {
			return nil, false, err
		}
		if one {
			data = mutationData(repoinput.CreateOne, result).(object)
		} else {
			records = append(records, record)
		}
	}
	if !one {
		data = object{"createdCount": len(records), "records": records}
	}
	if err := tx.Commit(); err != nil {
		return nil, true, err
	}
	return data, true, nil
}

// FileObjectClaimed reports whether any row owns the object within the given disk.
func FileObjectClaimed(ctx context.Context, repo *collection.Collection, disk, key string) (bool, error) {
	result, err := repo.Do(ctx, repoinput.Exists, object{"filter": object{"disk": disk, "key": key}})
	if err != nil {
		return false, err
	}
	return result.(bool), nil
}

func findFileRowByID(ctx context.Context, repo *collection.Collection, id string) (object, error) {
	policy := Policy{Read: &ReadRule{Fields: fileColumns}}
	req, _, err := applyPolicy(repo, policy, repoinput.FindOne, object{"filter": object{"id": id}})
	if err != nil {
		return nil, err
	}
	result, err := repo.Execute(ctx, req)
	return obj(result), err
}

// FileRecordByID looks up the stored file metadata. An unknown ID returns nil.
func FileRecordByID(ctx context.Context, repo *collection.Collection, id string) (*drive.FileRecord, error) {
	record, err := findFileRowByID(ctx, repo, id)
	if err != nil || record == nil {
		return nil, err
	}
	size, err := fileSize(record["size"])
	if err != nil {
		return nil, err
	}
	stamp := func(field string) (time.Time, error) {
		layout := "2006-01-02T15:04:05.000"
		if repo.Fields[field].Type == "datetimeTz" {
			layout = time.RFC3339Nano
		}
		at, err := time.Parse(layout, str(record[field]))
		if err != nil {
			return time.Time{}, apierror.New(apierror.Options{Status: apierror.Internal, Domain: "file", Reason: "INVALID_FILE_METADATA", Message: "File timestamps must be valid date-times.", Cause: err})
		}
		return at, nil
	}
	createdAt, err := stamp("createdAt")
	if err != nil {
		return nil, err
	}
	updatedAt, err := stamp("updatedAt")
	if err != nil {
		return nil, err
	}
	return &drive.FileRecord{
		ID: str(record["id"]), Disk: str(record["disk"]), Key: str(record["key"]), Filename: str(record["filename"]),
		Ext: str(record["ext"]), MIMEType: str(record["mimeType"]), Size: size, CreatedAt: createdAt, UpdatedAt: updatedAt,
	}, nil
}

func (e endpoint) download(w http.ResponseWriter, r *http.Request) error {
	match := publicFilename.FindStringSubmatch(r.PathValue("file"))
	if match == nil {
		http.NotFound(w, r)
		return nil
	}
	record, err := findFileRowByID(r.Context(), e.repository, match[1])
	if err != nil {
		return err
	}
	if record == nil || record["ext"] != match[2] || record["disk"] != e.file.Disk {
		http.NotFound(w, r)
		return nil
	}
	size, err := fileSize(record["size"])
	if err != nil {
		return err
	}
	file := drive.FileRecord{ID: match[1], Ext: match[2], Disk: e.file.Disk, Key: str(record["key"]), MIMEType: str(record["mimeType"]), Filename: str(record["filename"]), Size: size}
	return e.file.storage.ServeDownload(w, r, file, drive.DownloadOptions{Disk: e.file.Disk, StoragePrefix: e.file.StoragePrefix, Public: true, Redirect: e.file.AccessMode == "redirect", AccessPaths: e.file.accessPaths})
}
