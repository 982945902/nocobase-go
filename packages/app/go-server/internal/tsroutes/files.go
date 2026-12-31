package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"

	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/script"
)

const FilesPlugin = "@nocobase/app-plugin-file"
const checkDiskPath = "/file/disks/:disk/check"

func validateFileRoutes(spec manifest, options Options) error {
	if !options.InspectSubscriptions && (options.Files == nil || options.Authorization == nil || options.Authorization.Permissions == nil || !options.Authorization.Files) {
		return errors.New("file storage requires a trusted drive")
	}
	routes := map[string]string{"/file/storage": "GET", checkDiskPath: "POST"}
	for _, r := range spec.Routes {
		if r.Scope != "api" || !r.Auth || !r.Authz || r.StandaloneAuth || routes[r.Path] != r.Method {
			return errors.New("invalid file storage route")
		}
		delete(routes, r.Path)
	}
	if len(routes) != 0 {
		return errors.New("missing file storage route")
	}
	return nil
}

func auditDiskCheck(next http.Handler) http.Handler {
	capture := false
	return audit.DescribeAudit(audit.RouteOptions{Action: "file:checkDisk", Resource: "file", CaptureBody: &capture, OperationName: "Check a disk", OperationNameI18n: &audit.Translation{Namespace: FilesPlugin, Key: "audit.operations.checkDisk"}, Target: func(r *http.Request) audit.Targets {
		return audit.Targets{Targets: []audit.Target{{Collection: "drive.disks", Key: r.PathValue("disk")}}}
	}}, next.ServeHTTP)
}

type fileKey struct{}
type fileWork struct {
	id                                string
	Step, Key, Collection, Connection string
}
type fileRequest struct {
	disk          string
	probe         *drive.Probe
	pending       []fileWork
	stopped, late bool
}

var fileID atomic.Uint64

func (s *serviceRuntime) fileCall(ctx context.Context, method string, data json.RawMessage) (json.RawMessage, error) {
	storage := s.options.Files
	phase, _ := ctx.Value(startupPhaseKey{}).(*startupPhase)
	if phase != nil && phase.command == "routes" && method == "file.usages" {
		defs, selected := storage.ScriptUsages()
		return json.Marshal(map[string]any{"usages": defs, "selected": selected})
	}
	req, _ := ctx.Value(fileKey{}).(*fileRequest)
	permissions, _ := ctx.Value(permissionsKey{}).(*authorization.Permissions)
	if req == nil || req.stopped || permissions == nil {
		return nil, errors.New("storage request unavailable")
	}
	var task fileWork
	if method == "file.groups" && req.disk == "" && permissions.Can(ctx, authorization.ActionAccess("fileStorage", "read")) {
		var in struct{ Collection, Connection string }
		if json.Unmarshal(data, &in) != nil || in.Collection == "" {
			return nil, errors.New("invalid file aggregate")
		}
		task.Collection, task.Connection = in.Collection, in.Connection
	} else if req.disk != "" && permissions.Can(ctx, authorization.ActionAccess("fileStorage", "check")) {
		var in struct{ Name, Step, Key string }
		if json.Unmarshal(data, &in) != nil {
			return nil, errors.New("invalid file probe")
		}
		if method == "file.open" && in.Name == req.disk && req.probe == nil {
			probe, err := storage.NewProbe(req.disk)
			if err != nil {
				return nil, errors.New("disk unavailable")
			}
			req.probe = probe
			return json.RawMessage("null"), nil
		}
		if method != "file.probe" || req.probe == nil || in.Step == "" || len(req.pending) != 0 {
			return nil, errors.New("invalid file probe step")
		}
		task.Step, task.Key = in.Step, in.Key
	} else {
		return nil, errors.New("storage access denied")
	}
	task.id = strconv.FormatUint(fileID.Add(1), 10)
	req.pending = append(req.pending, task)
	return json.Marshal(task.id)
}

type diskFlight struct {
	done   chan struct{}
	output json.RawMessage
	err    error
}

func (s *serviceRuntime) serveFiles(ctx context.Context, invoke invokeScript, payload json.RawMessage, disk string) (out json.RawMessage, err error) {
	req := &fileRequest{disk: disk}
	ctx = context.WithValue(ctx, fileKey{}, req)
	permissions, _ := ctx.Value(permissionsKey{}).(*authorization.Permissions)
	// A second authorized caller cannot resume the first request's suspended Promise.
	// Join the flight outside the VM; keep its slot until any late write is removed.
	if disk != "" && permissions != nil && permissions.Can(ctx, authorization.ActionAccess("fileStorage", "check")) {
		flight := &diskFlight{done: make(chan struct{})}
		if other, joined := s.diskChecks.LoadOrStore(disk, flight); joined {
			active := other.(*diskFlight)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-active.done:
				return active.output, active.err
			}
		}
		defer func() {
			flight.output, flight.err = out, err
			close(flight.done)
			finish := func() {
				if req.probe != nil {
					if failure := req.probe.Close(); failure != nil && s.options.Logger != nil {
						s.options.Logger.Warn("Disk probe cleanup failed")
					}
				}
				s.diskChecks.Delete(disk)
			}
			if req.probe != nil && (req.stopped || req.late || err != nil) {
				go finish()
			} else {
				finish()
			}
		}()
	}
	defer func() {
		if len(req.pending) == 0 || errors.Is(err, script.ErrClosed) || errors.Is(err, script.ErrPoisoned) {
			return
		}
		req.stopped = true
		replies := make([]map[string]any, len(req.pending))
		for i, item := range req.pending {
			replies[i] = map[string]any{"id": item.id, "cancel": true}
		}
		data, _ := json.Marshal(map[string]any{"fileResults": replies})
		_, _ = invoke(context.WithoutCancel(ctx), data)
	}()
	out, err = invoke(ctx, payload)
	for turn := 0; err == nil && len(req.pending) > 0; turn++ {
		if turn >= 6 {
			return nil, errors.New("too many disk operations")
		}
		replies := make([]map[string]any, len(req.pending))
		for i, item := range req.pending {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			reply := map[string]any{"id": item.id}
			replies[i] = reply
			if item.Step == "" {
				groups, failure := s.options.Files.UsageGroups(ctx, item.Collection, item.Connection)
				if failure != nil {
					reply["error"] = "AGGREGATE_FAILED"
				} else {
					reply["value"] = groups
				}
			} else {
				value, failure := req.probe.Do(ctx, item.Step, item.Key)
				if failure != nil {
					code := drive.ProbeErrorName(failure)
					if code == "" {
						code = "UNKNOWN"
					}
					if errors.Is(failure, context.DeadlineExceeded) {
						req.late = true
						code = "TimeoutError"
					}
					reply["error"] = code
				} else {
					reply["value"] = value
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, e := json.Marshal(map[string]any{"fileResults": replies})
		if e != nil {
			return nil, e
		}
		req.pending = nil
		out, err = invoke(ctx, data)
	}
	return out, err
}
