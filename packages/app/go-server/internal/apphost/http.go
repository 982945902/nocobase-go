package apphost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

func (h *Host) serveManagement(w http.ResponseWriter, r *http.Request) bool {
	p := r.URL.Path
	if r.Method == "GET" {
		if p == "/__live" {
			writeJSON(w, 200, map[string]string{"status": "ok"})
			return true
		}
		if p == "/__ready" || h.cfg.Mode == "managed" && p == "/__health" {
			if h.Status(StatusQuery{}).Ready {
				writeJSON(w, 200, map[string]string{"status": "ready"})
			} else {
				writeJSON(w, 503, map[string]string{"status": "not-ready"})
			}
			return true
		}
	}
	if h.cfg.Mode == "managed" {
		return false
	}
	if (p == "/" || p == "/__health" || p == "/__apps") && r.Method == "GET" {
		defs, active := h.listing()
		switch p {
		case "/":
			writeJSON(w, 200, map[string]any{"message": "Go HTTP app host", "mode": h.cfg.Mode, "packages": map[string]string{"appHost": "@nocobase/app-host", "appRevisionsDir": h.cfg.RevisionsDir, "appVolumesDir": h.cfg.VolumesDir}})
		case "/__health":
			writeJSON(w, 200, map[string]any{"mode": h.cfg.Mode, "management": h.Status(StatusQuery{}), "active": active, "definitions": defs})
		case "/__apps":
			writeJSON(w, 200, map[string]any{"active": active, "definitions": defs})
		}
		return true
	}
	if !strings.HasPrefix(p, "/__apps/") {
		return false
	}
	route := strings.Split(strings.TrimPrefix(p, "/__apps/"), "/")
	if len(route) > 2 || !appIDPattern.MatchString(route[0]) {
		writeError(w, 404, "Not found")
		return true
	}
	id := route[0]
	if len(route) == 1 && (id == "rescan" || id == "evict-idle") {
		if !requireMethod(w, r, "POST") {
			return true
		}
		if id == "rescan" {
			status, err := h.Rescan(r.Context())
			defs, active := h.listing()
			writeResult(w, map[string]any{"added": status.Added, "updated": status.Updated, "removed": status.Removed, "active": active, "definitions": defs}, err)
		} else {
			release, err := h.lock(r.Context())
			if err != nil {
				writeResult(w, nil, err)
				return true
			}
			defer release()
			writeJSON(w, 200, map[string]any{"evicted": h.evictIdle(time.Now())})
		}
		return true
	}
	if len(route) == 1 {
		if r.Method == "GET" {
			status := h.appStatus(id)
			if status.Definition.ID == "" {
				writeResult(w, nil, errNotFound)
			} else {
				writeJSON(w, 200, status)
			}
		} else if r.Method == "DELETE" {
			release, err := h.lock(r.Context())
			if err != nil {
				writeResult(w, nil, err)
				return true
			}
			defer release()
			err = h.evict(id)
			if errors.Is(err, errNotFound) {
				writeJSON(w, 404, map[string]bool{"evicted": false})
			} else {
				writeResult(w, map[string]bool{"evicted": true}, err)
			}
		} else {
			requireMethod(w, r, "GET, DELETE")
		}
		return true
	}
	if !requireMethod(w, r, "POST") {
		return true
	}
	switch route[1] {
	case "deploy":
		var body struct {
			Artifact Artifact `json:"artifact"`
		}
		if err := decodeBody(w, r, &body); err != nil {
			writeError(w, 400, err.Error())
			return true
		}
		if body.Artifact.AppID != id {
			writeError(w, 400, "Deploy requires an artifact reference matching the app ID")
			return true
		}
		if err := body.Artifact.validate(); err != nil {
			writeError(w, 400, err.Error())
			return true
		}
		app, err := h.Deploy(r.Context(), body.Artifact)
		writeResult(w, map[string]any{"deployment": app}, err)
	case "activate":
		app, err := h.activateApp(r.Context(), id)
		writeResult(w, map[string]any{"app": app.App}, err)
	case "reload":
		app, err := h.Restart(r.Context(), id)
		writeResult(w, map[string]any{"app": app.App}, err)
	case "evict":
		release, err := h.lock(r.Context())
		if err != nil {
			writeResult(w, nil, err)
			return true
		}
		defer release()
		err = h.evict(id)
		if errors.Is(err, errNotFound) {
			writeJSON(w, 200, map[string]bool{"evicted": false})
		} else {
			writeResult(w, map[string]bool{"evicted": true}, err)
		}
	default:
		writeError(w, 404, "Not found")
	}
	return true
}

func (h *Host) evict(id string) error {
	s := h.lookup(id)
	if s == nil {
		return errNotFound
	}
	h.mu.Lock()
	running := s.runtime != nil
	h.mu.Unlock()
	if !running {
		return errNotFound
	}
	return h.stop(s, false)
}

func (h *Host) activateApp(ctx context.Context, id string) (AppStatus, error) {
	release, err := h.lock(ctx)
	if err != nil {
		return AppStatus{}, err
	}
	defer release()
	s := h.lookup(id)
	if s == nil {
		return AppStatus{}, errNotFound
	}
	if err := h.activate(ctx, s); err != nil {
		return AppStatus{}, err
	}
	return h.appStatus(id), nil
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, 405, "Method not allowed")
	return false
}

func decodeBody(w http.ResponseWriter, r *http.Request, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("request must contain one JSON value")
	}
	return nil
}

func writeResult(w http.ResponseWriter, result any, err error) {
	if err == nil {
		writeJSON(w, 200, result)
		return
	}
	code := 400
	switch {
	case errors.Is(err, errNotFound), errors.Is(err, fs.ErrNotExist):
		code = 404
	case errors.Is(err, errDraining), errors.Is(err, errCapacity), errors.Is(err, errStopped):
		code = 503
	case errors.Is(err, context.DeadlineExceeded):
		code = 504
	}
	writeError(w, code, err.Error())
}

type controlRequest struct {
	Method  string          `json:"method"`
	Payload json.RawMessage `json:"payload"`
}

func (h *Host) ControlHTTP(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Mode != "managed" || r.URL.Path != "/" {
		writeError(w, 404, "Not found")
		return
	}
	if !requireMethod(w, r, "POST") {
		return
	}
	var request controlRequest
	if err := decodeBody(w, r, &request); err != nil {
		writeResult(w, nil, err)
		return
	}
	result, err := h.control(r.Context(), request)
	writeResult(w, result, err)
}

func (h *Host) control(ctx context.Context, r controlRequest) (any, error) {
	payload := r.Payload
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	decode := func(value any) error { return json.Unmarshal(payload, value) }
	switch r.Method {
	case "applyDeploymentSet", "restoreDeploymentSet":
		var set DeploymentSet
		if err := decode(&set); err != nil {
			return nil, err
		}
		return h.ApplySet(ctx, set, r.Method == "restoreDeploymentSet")
	case "applyDeployment", "startDeployment":
		var spec Deployment
		if err := decode(&spec); err != nil {
			return nil, err
		}
		return h.ApplyDeployment(ctx, spec, r.Method == "startDeployment")
	case "getStatus":
		var q StatusQuery
		if err := decode(&q); err != nil {
			return nil, err
		}
		return h.Status(q), nil
	case "stopDeployment", "removeDeployment", "removeDeploymentKeepingBackups", "restartApp", "getAppConfigStatus", "publishAppConfig", "reloadAppConfig":
		var args struct {
			AppID   string         `json:"appId"`
			Purge   *bool          `json:"purgeData"`
			Content *string        `json:"content"`
			Options PublishOptions `json:"options"`
			Scope   *Scope         `json:"scope"`
		}
		if err := decode(&args); err != nil {
			return nil, err
		}
		switch r.Method {
		case "stopDeployment":
			return h.StopDeployment(ctx, args.AppID)
		case "removeDeployment":
			return h.RemoveDeployment(ctx, args.AppID, args.Purge == nil || *args.Purge)
		case "removeDeploymentKeepingBackups":
			return h.removeKeepingBackups(ctx, args.AppID, args.Scope)
		case "getAppConfigStatus":
			return h.ConfigStatus(args.AppID)
		case "publishAppConfig":
			if args.Content == nil {
				return nil, fmt.Errorf("configuration content is required")
			}
			return h.PublishConfig(ctx, args.AppID, *args.Content, args.Options)
		case "reloadAppConfig":
			return h.ReloadConfig(ctx, args.AppID)
		default:
			if _, err := h.Restart(ctx, args.AppID); err != nil {
				return nil, err
			}
			return h.Status(StatusQuery{}), nil
		}
	case "getOperation", "deploymentProgress", "cancelDeployment":
		var args struct {
			OperationID string `json:"operationId"`
			AppID       string `json:"appId"`
			Scope       *Scope `json:"scope"`
			QueuedOnly  bool   `json:"queuedOnly"`
		}
		if err := decode(&args); err != nil {
			return nil, err
		}
		key := operationKey{scopeID(args.Scope), args.OperationID}
		if r.Method == "deploymentProgress" {
			return h.deploymentProgress(key, args.AppID), nil
		}
		if r.Method == "cancelDeployment" {
			return h.cancelDeployment(key, args.AppID, args.QueuedOnly), nil
		}
		op, err := h.readOperation(key.scope, key.id)
		if errors.Is(err, fs.ErrNotExist) || args.AppID != "" && args.AppID != op.AppID {
			return nil, nil
		}
		return op, err
	case "describeHost":
		enabled, err := h.capacityPolicy(nil)
		if err != nil {
			return nil, err
		}
		backends := []backendDescription{describeBackend(InProcess, InProcess)}
		if h.executable != "" {
			backends = append(backends, describeBackend(Process, Process))
		}
		for name := range h.backends {
			backends = append(backends, describeBackend(name, ExternalService))
		}
		sort.Slice(backends, func(i, j int) bool { return backends[i].Name < backends[j].Name })
		return map[string]any{"hostId": h.instance, "mode": h.cfg.Mode, "backends": backends, "runtime": hostRuntime(), "capacityPolicy": map[string]bool{"evictIdleOnCapacity": enabled}, "capabilities": map[string]any{"partialRestore": true, "appRestart": true, "configStatus": true, "configPublish": 2}}, nil
	case "setCapacityPolicy":
		var args struct {
			Enabled *bool `json:"evictIdleOnCapacity"`
		}
		if err := decode(&args); err != nil {
			return nil, err
		}
		if args.Enabled == nil {
			return nil, fmt.Errorf("evictIdleOnCapacity is required")
		}
		release, err := h.lock(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		enabled, err := h.capacityPolicy(args.Enabled)
		return map[string]bool{"evictIdleOnCapacity": enabled}, err
	case "checkScope":
		var scope Scope
		if err := decode(&scope); err != nil {
			return nil, err
		}
		err := h.checkScope(ctx, scope)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		return map[string]bool{"ok": true}, nil
	case "createBackup", "restoreBackup", "deleteBackup":
		return h.controlBackup(ctx, r.Method, payload)
	default:
		return nil, fmt.Errorf("unknown control method %q", r.Method)
	}
}

type backendDescription struct {
	Name         string         `json:"name"`
	Kind         string         `json:"kind"`
	Capabilities map[string]any `json:"capabilities"`
	ConfigSchema map[string]any `json:"configSchema"`
}

func describeBackend(name, kind string) backendDescription {
	external := kind == ExternalService
	return backendDescription{name, kind, map[string]any{
		"onDemand": true, "rollout": "stop-first", "images": external, "backup": !external, "keepBackupsOnPurge": !external,
		"logs": false, "urlModes": []string{"path", "subdomain"}, "liveConfigReload": false,
	}, map[string]any{"type": "object", "additionalProperties": external}}
}

func (h *Host) checkScope(ctx context.Context, scope Scope) error {
	if !validToken(scope.ID) || scope.ID == unscoped {
		return fmt.Errorf("invalid scope ID")
	}
	switch scope.Backend {
	case "", InProcess, Process:
		if len(scope.Secret) > 0 || len(scope.BackendConfig) > 0 {
			return fmt.Errorf("native scopes do not accept backend settings or credentials")
		}
	default:
		backend := h.backends[scope.Backend]
		if backend == nil {
			return fmt.Errorf("unknown backend %q", scope.Backend)
		}
		if checker, ok := backend.(interface {
			CheckScope(context.Context, Scope) error
		}); ok {
			return checker.CheckScope(ctx, scope)
		}
	}
	return nil
}

// ControlListener opens the local, owner-only managed control transport. Keep
// the returned listener open for the host's lifetime; closing releases ownership.
func (h *Host) ControlListener() (net.Listener, error) {
	if h.cfg.Mode != "managed" {
		return nil, fmt.Errorf("control listener requires managed mode")
	}
	if err := os.MkdirAll(h.cfg.ControlDir, 0700); err != nil {
		return nil, err
	}
	dir := filepath.Dir(h.cfg.ControlSocket)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(h.cfg.ControlDir, ".host.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	failed := true
	defer func() {
		if failed {
			lock.Close()
		}
	}()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, fmt.Errorf("managed host storage is already in use: %w", err)
	}
	if info, err := os.Lstat(h.cfg.ControlSocket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to remove non-socket control path")
		}
		conn, dialErr := net.DialTimeout("unix", h.cfg.ControlSocket, 200*time.Millisecond)
		if dialErr == nil {
			conn.Close()
			return nil, fmt.Errorf("control socket is already in use")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
			return nil, dialErr
		}
		if err := os.Remove(h.cfg.ControlSocket); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	listener, err := net.Listen("unix", h.cfg.ControlSocket)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(h.cfg.ControlSocket, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	if err := h.recoverOperations(); err != nil {
		listener.Close()
		return nil, err
	}
	if err := h.restoreCapacityPolicy(); err != nil {
		listener.Close()
		return nil, err
	}
	failed = false
	return &controlListener{Listener: listener, lock: lock}, nil
}

type controlListener struct {
	net.Listener
	lock *os.File
}

func (l *controlListener) Close() error   { return l.Listener.Close() }
func (l *controlListener) Release() error { return l.lock.Close() }

// ReleaseControl releases the storage lock after applications and in-flight
// control operations have finished, independently of closing ingress.
func ReleaseControl(l net.Listener) error {
	if managed, ok := l.(*controlListener); ok {
		return managed.Release()
	}
	return nil
}
