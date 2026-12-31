package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/reporouter"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/submission"
	"nocobase.local/server/internal/tsrepository"
)

const FileExamplePlugin = "@nocobase/app-plugin-file-example"

type fileExposure struct {
	Name, Collection, Connection string
	reporouter.FileExposure
	Policy     json.RawMessage
	repo       *collection.Collection
	create     *reporouter.WriteRule
	definition any
}

type FileRepositories struct {
	Storage *drive.Service
	Resolve func(connection, name string) (*collection.Collection, error)
	routes  map[string]*fileExposure
}

func (b *FileRepositories) declare(exposures []*fileExposure) error {
	if b == nil || b.Storage == nil || b.Resolve == nil || len(exposures) == 0 {
		return errors.New("file repositories require storage and a collection resolver")
	}
	b.routes = make(map[string]*fileExposure)
	for _, e := range exposures {
		if e == nil || e.Name == "" || e.Collection == "" || (e.AccessMode != "" && e.AccessMode != "stream" && e.AccessMode != "redirect") {
			return errors.New("invalid file exposure")
		}
		if err := b.Storage.ValidateExposure(e.Disk, e.AccessPath, e.StoragePrefix); err != nil {
			return err
		}
		repo, err := b.Resolve(e.Connection, e.Collection)
		if err != nil {
			return err
		}
		policy, err := tsrepository.ParsePolicy(e.Policy)
		if err != nil {
			return err
		}
		e.repo, e.create = repo, policy.Create
		fields := make([]map[string]any, 0, len(repo.Fields))
		for _, f := range repo.Fields {
			field := map[string]any{"name": f.Name, "type": f.Type, "autoIncrement": f.Managed}
			if f.CharLength > 0 {
				field["length"] = f.CharLength
			}
			fields = append(fields, field)
		}
		e.definition = map[string]any{"fields": fields, "constraints": []any{map[string]any{"type": "primary", "fields": repo.PrimaryKey}}}
		for _, path := range []string{"/" + e.Name, e.AccessPath + "/:file"} {
			if b.routes[path] != nil {
				return errors.New("duplicate file route")
			}
			b.routes[path] = e
		}
		if err := b.Storage.RegisterUsage(drive.Usage{ID: e.Name, Title: e.Name, Connection: e.Connection, Database: repo.Database(), Collection: repo.Name, Table: repo.Table, DiskName: e.Disk, Download: "public"}); err != nil {
			return err
		}
	}
	return nil
}

func (b *FileRepositories) bind(route declaration, repo *repositoryRoute, options Options) error {
	if route.Scope == "root" {
		if route.Method != "GET" || b.routes[route.Path] == nil {
			return errors.New("undeclared public file route")
		}
		return nil
	}
	if route.Scope != "api" || !route.StandaloneAuth || route.Method != "POST" {
		return errors.New("unprotected file repository")
	}
	if repo == nil {
		name, op := splitFileRoute(route.Path)
		e := b.routes[name]
		if e == nil || !(op == "uploadOne" && e.UploadOne != nil || op == "uploadMany" && e.UploadMany != nil) {
			return errors.New("undeclared file upload")
		}
		return nil
	}
	if route.Path != "/"+repo.Name+"/"+string(repo.Action) || repo.operation() == "" {
		return errors.New("invalid file repository action")
	}
	if e := b.routes["/"+repo.Name]; e != nil && (repo.Collection != e.Collection || repo.Connection != e.Connection || string(repo.Policy) != string(e.Policy)) {
		return errors.New("conflicting file repository binding")
	}
	policy, err := tsrepository.ParsePolicy(repo.Policy)
	if err != nil {
		return err
	}
	digest, err := submission.Digest(repo.Policy)
	if err != nil {
		return err
	}
	exposure := reporouter.Exposure{Name: repo.Name, Collection: repo.Collection, Connection: repo.Connection, Actions: map[repoinput.Action]reporouter.ActionOptions{repo.Action: repo.Options}, Policy: &policy, StaticPolicyDigest: digest}
	return reporouter.Register(http.NewServeMux(), reporouter.Options{Resolve: b.Resolve, Exposures: []reporouter.Exposure{exposure}, Idempotency: &reporouter.Idempotency{Required: true, Principal: func(r *http.Request) (string, error) {
		user, err := options.authenticate(r)
		if err != nil {
			return "", err
		}
		return options.AppName + ":" + user, nil
	}}, Wrap: func(_ reporouter.Target, h http.Handler) http.Handler { repo.handler = h; return h }})
}
func splitFileRoute(path string) (string, string) {
	n := strings.LastIndexByte(path, '/')
	return path[:n], path[n+1:]
}

type fileSession struct {
	id         string
	storage    *drive.Service
	e          *fileExposure
	repository *repositoryRoute
	form       *drive.StagedForm
	upload     *reporouter.UploadAction
	one        bool
	stored     map[string]drive.FileRecord
	attempted  bool
	found      *drive.FileRecord
	download   *os.File
	signed     string
}

func (b *FileRepositories) session(route declaration, repo *repositoryRoute) (*fileSession, map[string]any, error) {
	session := &fileSession{id: strconv.FormatUint(fileID.Add(1), 10), storage: b.Storage, repository: repo}
	info := map[string]any{"id": session.id}
	if route.Scope == "root" {
		session.e = b.routes[route.Path]
	} else {
		name, op := splitFileRoute(route.Path)
		session.e = b.routes[name]
		if repo == nil {
			session.one = op == "uploadOne"
			session.upload = session.e.UploadMany
			if session.one {
				session.upload = session.e.UploadOne
			}
			info["upload"] = true
		}
	}
	if e := session.e; e != nil {
		disk, err := b.Storage.Use(e.Disk)
		if err != nil {
			return nil, nil, err
		}
		info["disk"], info["limit"], info["remote"] = e.Disk, disk.MaxFileSizeMb(), disk.Remote()
		info["collection"], info["definition"] = e.Collection, e.definition
		if e.Connection != "" {
			info["connection"] = e.Connection
		}
	}
	return session, info, nil
}

type fileStep struct {
	Op, Collection, Connection, Disk, Key, RecordID string
	Handle, MaxFiles                                int
	MaxFileBytes, MaxBytes, Size                    int64
	Values                                          []struct {
		ID, Disk, Key, Filename, Ext, MimeType, CreatedAt, UpdatedAt string
		Size                                                         int64
	}
}

func (s *fileSession) discard(ctx context.Context, key string) error {
	record, ok := s.stored[key]
	if !ok {
		return nil
	}
	if s.attempted {
		claimed, err := reporouter.FileObjectClaimed(ctx, s.e.repo, record.Disk, key)
		if err != nil {
			return err
		}
		if claimed {
			delete(s.stored, key)
			return nil
		}
	}
	if err := s.storage.DiscardUploads([]drive.FileRecord{record}); err != nil {
		return err
	}
	delete(s.stored, key)
	return nil
}
func (s *fileSession) close(ctx context.Context) error {
	var err error
	if s.download != nil {
		err = s.download.Close()
	}
	if s.form != nil {
		err = errors.Join(err, s.form.Close())
	}
	if len(s.stored) != 0 {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		for key := range s.stored {
			err = errors.Join(err, s.discard(cleanup, key))
		}
	}
	return err
}

var invalidFileOperation = errors.New("invalid file repository operation")

func (s *fileSession) perform(w http.ResponseWriter, r *http.Request, in fileStep) (any, error) {
	ctx := r.Context()
	e := s.e
	if e == nil || s.repository != nil {
		return nil, invalidFileOperation
	}
	if s.upload == nil {
		return s.readObject(r, in)
	}
	if e.create == nil || e.create.Deny {
		return nil, invalidFileOperation
	}
	switch in.Op {
	case "form":
		if s.form != nil {
			return nil, invalidFileOperation
		}
		maxFiles := s.upload.MaxFiles
		if s.one {
			maxFiles = 1
		} else if maxFiles == 0 {
			maxFiles = drive.DefaultUploadManyMaxFiles
		}
		maxBytes := s.upload.MaxSize
		if maxBytes == 0 {
			mb, err := s.storage.UploadLimitMB(e.Disk)
			if err != nil {
				return nil, err
			}
			maxBytes = mb << 20
		}
		if in.MaxFiles != maxFiles || in.MaxFileBytes != maxBytes || in.MaxBytes != int64(maxFiles)*(maxBytes+16<<10) {
			return nil, invalidFileOperation
		}
		form, err := s.storage.StageMultipart(w, r, drive.UploadOptions{Disk: e.Disk, StoragePrefix: e.StoragePrefix, MaxFileBytes: s.upload.MaxSize, Multiple: !s.one}, maxFiles)
		if err != nil {
			return nil, err
		}
		s.form = form
		s.stored = make(map[string]drive.FileRecord)
		return form.Parts(), nil
	case "put":
		if s.form == nil || s.attempted {
			return nil, invalidFileOperation
		}
		record, err := s.form.Put(ctx, in.Handle, in.Key)
		if err != nil {
			return nil, err
		}
		s.stored[in.Key] = record
		if record.Size != in.Size {
			return nil, invalidFileOperation
		}
		return map[string]any{"contentLength": record.Size, "contentType": record.MIMEType}, nil
	case "insert":
		if in.Connection != e.Connection || in.Collection != e.Collection || s.attempted || len(in.Values) == 0 || len(in.Values) != len(s.stored) || s.one && len(in.Values) != 1 {
			return nil, invalidFileOperation
		}
		records := make([]drive.FileRecord, len(in.Values))
		seen := map[string]bool{}
		for i, v := range in.Values {
			rec, ok := s.stored[v.Key]
			if !ok || seen[v.Key] || rec.ID != v.ID || rec.Disk != v.Disk || rec.Filename != v.Filename || rec.Ext != v.Ext || rec.MIMEType != v.MimeType || rec.Size != v.Size {
				return nil, invalidFileOperation
			}
			stamp, err := time.Parse(time.RFC3339Nano, strings.TrimSuffix(v.CreatedAt, "Z")+"Z")
			if err != nil || strings.TrimSuffix(v.UpdatedAt, "Z") != strings.TrimSuffix(v.CreatedAt, "Z") {
				return nil, invalidFileOperation
			}
			rec.CreatedAt, rec.UpdatedAt = stamp, stamp
			seen[v.Key] = true
			records[i] = rec
		}
		s.attempted = true
		data, err := reporouter.InsertFileRows(ctx, e.repo, e.create, records, s.one)
		if err == nil {
			clear(s.stored)
		}
		return data, err
	case "claimed":
		if !s.attempted || in.Connection != e.Connection || in.Collection != e.Collection || in.Disk != e.Disk || s.stored[in.Key].ID == "" {
			return nil, invalidFileOperation
		}
		claimed, err := reporouter.FileObjectClaimed(ctx, e.repo, e.Disk, in.Key)
		if err == nil && claimed {
			delete(s.stored, in.Key)
		}
		return claimed, err
	case "delete":
		return nil, s.discard(ctx, in.Key)
	}
	return nil, invalidFileOperation
}

func (s *fileSession) readObject(r *http.Request, in fileStep) (any, error) {
	ctx := r.Context()
	e := s.e
	name := r.PathValue("file")
	if in.Op == "find" {
		id, _, _ := strings.Cut(name, ".")
		if in.Connection != e.Connection || in.Collection != e.Collection || id != in.RecordID || s.found != nil {
			return nil, invalidFileOperation
		}
		rec, err := reporouter.FileRecordByID(ctx, e.repo, id)
		if err != nil || rec == nil {
			return nil, err
		}
		s.found = rec
		return rec, nil
	}
	record := s.found
	if record == nil || record.Disk != e.Disk || e.StoragePrefix == nil || in.Key != record.Key {
		return nil, invalidFileOperation
	}
	filename := record.ID
	if record.Ext != "" {
		filename += "." + record.Ext
	}
	key := filename
	if *e.StoragePrefix != "" {
		key = *e.StoragePrefix + "/" + key
	}
	if name != filename || key != in.Key {
		return nil, invalidFileOperation
	}
	disk, err := s.storage.Use(e.Disk)
	if err != nil {
		return nil, err
	}
	switch in.Op {
	case "exists":
		return disk.Exists(ctx, key)
	case "open":
		if s.download != nil {
			return nil, invalidFileOperation
		}
		s.download, err = disk.OpenContext(ctx, key)
		if err != nil {
			return nil, err
		}
		info, err := s.download.Stat()
		if err != nil {
			return nil, err
		}
		if info.Size() != record.Size {
			return nil, invalidFileOperation
		}
		return nil, nil
	case "sign":
		if e.AccessMode != "redirect" || !disk.Remote() {
			return nil, invalidFileOperation
		}
		s.signed, err = disk.SignedURL(ctx, key, drive.AttachmentDisposition(record.Filename), 0)
		return s.signed, err
	}
	return nil, invalidFileOperation
}

func (s *fileSession) writeDownload(w http.ResponseWriter, r *http.Request, reply response) error {
	rec := s.found
	if rec == nil || s.download == nil || reply.Status != 200 || len(reply.Headers["content-length"]) != 1 || reply.Headers["content-length"][0] != strconv.FormatInt(rec.Size, 10) {
		return invalidFileOperation
	}
	for key, want := range map[string]string{"content-disposition": drive.AttachmentDisposition(rec.Filename), "cache-control": "private, no-store", "content-type": drive.ValidMIME(rec.MIMEType), "x-content-type-options": "nosniff", "content-security-policy": "sandbox; default-src 'none'"} {
		if values := reply.Headers[key]; len(values) != 1 || values[0] != want {
			return invalidFileOperation
		}
		w.Header().Set(key, want)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(rec.Size, 10))
	w.WriteHeader(200)
	if r.Method != http.MethodHead {
		_, err := io.CopyN(w, s.download, rec.Size)
		return err
	}
	return nil
}

type fileResponse struct {
	Steps    []fileStep `json:"fileSteps"`
	Response *response
}
type fileResult struct {
	Value any    `json:"value"`
	Error string `json:"error,omitempty"`
}

func (s *fileSession) resume(ctx context.Context, invoke invokeScript, args map[string]any) (json.RawMessage, error) {
	args["id"] = s.id
	data, err := json.Marshal(map[string]any{"fileResume": args})
	if err != nil {
		return nil, err
	}
	return invoke(ctx, data)
}
func (s *fileSession) serve(w http.ResponseWriter, r *http.Request, invoke invokeScript, input json.RawMessage, route declaration) (err error) {
	ctx := r.Context()
	defer func() { err = errors.Join(err, s.close(ctx)) }()
	pending := false
	defer func() {
		if pending && !errors.Is(err, script.ErrClosed) && !errors.Is(err, script.ErrPoisoned) {
			_, failure := s.resume(context.WithoutCancel(ctx), invoke, map[string]any{"close": true})
			err = errors.Join(err, failure)
		}
	}()
	data, err := invoke(ctx, input)
	for turn := 0; err == nil; turn++ {
		var out fileResponse
		if err = json.Unmarshal(data, &out); err != nil {
			return err
		}
		pending = len(out.Steps) > 0
		if !pending {
			if err := ctx.Err(); err != nil {
				return err
			}
			if reply := out.Response; reply != nil {
				if reply.Attachment == "download" {
					return s.writeDownload(w, r, *reply)
				}
				if reply.Status == 302 && (s.signed == "" || len(reply.Headers["location"]) != 1 || reply.Headers["location"][0] != s.signed) {
					return invalidFileOperation
				}
			}
			return writeRouteOutput(w, r, nil, nil, FileExamplePlugin, route, nil, data)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.repository != nil {
			if len(out.Steps) != 1 || out.Steps[0].Op != "query" || s.repository.handler == nil {
				return invalidFileOperation
			}
			writer := &fileQueryWriter{ResponseWriter: w, session: s, invoke: invoke, request: r, route: route, status: 200}
			s.repository.handler.ServeHTTP(writer, r)
			pending = !writer.resumed || writer.streaming
			return writer.err
		}
		if turn > 3*drive.DefaultUploadManyMaxFiles+6 || len(out.Steps) > drive.DefaultUploadManyMaxFiles {
			return invalidFileOperation
		}
		replies := make([]fileResult, len(out.Steps))
		for i, op := range out.Steps {
			v, failure := s.perform(w, r, op)
			if failure != nil {
				code := "FILE_OPERATION_FAILED"
				var public *apierror.Error
				if errors.As(failure, &public) {
					code = public.Payload("").Reason
					if code == "INVALID_FILE" && op.Op == "form" {
						code = "TOO_MANY_FILES"
					}
				} else if errors.Is(failure, fs.ErrNotExist) {
					code = "ENOENT"
				}
				replies[i].Error = code
			} else {
				replies[i].Value = v
			}
		}
		data, err = s.resume(ctx, invoke, map[string]any{"replies": replies})
	}
	return routeExecutionError(r, err)
}

// reporouter writes a single JSON envelope or one complete NDJSON frame per Write.
type fileQueryWriter struct {
	http.ResponseWriter
	session            *fileSession
	invoke             invokeScript
	request            *http.Request
	route              declaration
	status             int
	resumed, streaming bool
	err                error
}

func (w *fileQueryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *fileQueryWriter) WriteHeader(status int) {
	w.status = status
	if status >= 300 {
		w.ResponseWriter.WriteHeader(status)
	}
}
func (w *fileQueryWriter) Write(data []byte) (int, error) {
	if w.status >= 300 {
		return w.ResponseWriter.Write(data)
	}
	if w.err != nil {
		return 0, w.err
	}
	if err := w.forward(data); err != nil {
		w.err = err
		return 0, err
	}
	return len(data), nil
}
func (w *fileQueryWriter) forward(data []byte) error {
	ctx := w.request.Context()
	if !w.resumed {
		media := w.Header().Get("Content-Type")
		w.streaming = strings.HasPrefix(media, "application/x-ndjson")
		reply := map[string]any{"type": media, "status": w.status}
		if !w.streaming {
			reply["body"] = string(data)
		}
		output, err := w.session.resume(ctx, w.invoke, map[string]any{"replies": []fileResult{{Value: reply}}})
		if err != nil {
			return err
		}
		var out fileResponse
		if err = json.Unmarshal(output, &out); err != nil {
			return err
		}
		if len(out.Steps) != 0 {
			return invalidFileOperation
		}
		w.resumed = true
		if !w.streaming {
			w.Header().Del("Content-Type")
			return writeRouteOutput(w.ResponseWriter, w.request, nil, nil, FileExamplePlugin, w.route, nil, output)
		}
		if out.Response == nil || out.Response.Attachment != "frames" {
			return invalidFileOperation
		}
	}
	if !w.streaming {
		return invalidFileOperation
	}
	output, err := w.session.resume(ctx, w.invoke, map[string]any{"frame": string(data)})
	if err != nil {
		return err
	}
	var result struct{ Frame string }
	if err = json.Unmarshal(output, &result); err != nil {
		return err
	}
	if !strings.HasSuffix(result.Frame, "\n") {
		return invalidFileOperation
	}
	_, err = io.WriteString(w.ResponseWriter, result.Frame)
	return err
}
