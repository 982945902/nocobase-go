package apphost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Options struct {
	Artifacts  ArtifactStore
	Executable string
	Backends   map[string]ServiceBackend
}

type Host struct {
	cfg        Config
	artifacts  ArtifactStore
	executable string
	backends   map[string]ServiceBackend
	ctx        context.Context
	cancel     context.CancelFunc
	startCtx   context.Context
	stopStarts context.CancelFunc
	gate       chan struct{}
	mu         sync.Mutex
	apps       map[string]*slot
	revisions  map[string]scopeState
	operations map[operationKey]*deploymentWork
	pending    int
	closed     bool
	started    bool
	instance   string
}

type slot struct {
	def       Definition
	spec      Deployment
	runtime   *liveRuntime
	start     *activation
	last      time.Time
	failure   error
	failedAt  time.Time
	dormant   bool
	revision  int64
	cacheHit  *bool
	pinConfig bool
}

type activation struct {
	done chan struct{}
	err  error
}
type scopeState struct {
	Revision int64
	Digest   string
}

func New(cfg Config, opts Options) (*Host, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if opts.Artifacts == nil {
		if cfg.Artifact.Driver != "fs" {
			return nil, fmt.Errorf("artifact driver %q requires an ArtifactStore", cfg.Artifact.Driver)
		}
		opts.Artifacts = fileArtifacts(cfg.Artifact.Location)
	}
	ctx, cancel := context.WithCancel(context.Background())
	startCtx, stopStarts := context.WithCancel(ctx)
	return &Host{
		cfg: cfg, artifacts: opts.Artifacts, executable: opts.Executable, backends: opts.Backends,
		ctx: ctx, cancel: cancel, startCtx: startCtx, stopStarts: stopStarts, gate: make(chan struct{}, 1),
		apps: map[string]*slot{}, revisions: map[string]scopeState{}, operations: map[operationKey]*deploymentWork{},
		instance: fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano()),
	}, nil
}

func (h *Host) Start(ctx context.Context) error {
	release, err := h.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	h.mu.Lock()
	started := h.started
	h.mu.Unlock()
	if started {
		return nil
	}
	if h.cfg.Mode == "standalone" {
		if _, err := h.rescan(ctx); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.started = true
	h.mu.Unlock()
	if h.cfg.EvictionInterval > 0 {
		go h.evictLoop()
	}
	return nil
}

func (h *Host) lock(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-h.ctx.Done():
		return nil, errDraining
	case h.gate <- struct{}{}:
	}
	release := func() { <-h.gate }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		release()
		return nil, errDraining
	}
	return release, nil
}

func (h *Host) Drain() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.stopStarts()
}

func (h *Host) Close() error {
	h.Drain()
	h.gate <- struct{}{}
	defer func() { <-h.gate }()
	h.mu.Lock()
	slots := make([]*slot, 0, len(h.apps))
	for _, s := range h.apps {
		slots = append(slots, s)
	}
	h.apps = map[string]*slot{}
	h.mu.Unlock()
	var group sync.WaitGroup
	var result error
	failures := make(chan error, len(slots))
	for _, s := range slots {
		if h.cfg.Mode == "managed" {
			result = errors.Join(result, h.recordLifecycle(s))
		}
		if s.runtime != nil {
			group.Go(func() { failures <- s.runtime.close(true) })
		}
	}
	group.Wait()
	close(failures)
	h.cancel()
	for err := range failures {
		result = errors.Join(result, err)
	}
	return result
}

func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.serveManagement(w, r) {
		return
	}
	h.mu.Lock()
	closed := h.closed
	s := h.match(r)
	h.mu.Unlock()
	if closed {
		unavailable(w, "host is draining")
		return
	}
	if s == nil {
		writeError(w, 404, "Not found")
		return
	}
	// Static assets belong to the revision and do not require a running app.
	h.mu.Lock()
	d := s.def
	state := s.spec.DesiredState
	dormant := s.dormant
	h.mu.Unlock()
	inside := strings.TrimPrefix(r.URL.Path, d.BasePath)
	if d.Backend != ExternalService && (inside == "/assets" || strings.HasPrefix(inside, "/assets/")) {
		if !d.Enabled || state == "stopped" {
			writeError(w, 404, "Not found")
			return
		}
		if dormant {
			release, err := h.lock(r.Context())
			if err != nil {
				unavailable(w, err.Error())
				return
			}
			h.mu.Lock()
			current := h.apps[d.ID] == s
			h.mu.Unlock()
			if !current {
				release()
				unavailable(w, "application is changing")
				return
			}
			err = h.prepareSlot(r.Context(), s)
			release()
			if err != nil {
				unavailable(w, err.Error())
				return
			}
			h.mu.Lock()
			d = s.def
			h.mu.Unlock()
		}
		h.mu.Lock()
		if h.apps[d.ID] == s {
			s.last = time.Now()
		}
		h.mu.Unlock()
		serveAsset(w, r, d.ClientDir, strings.TrimPrefix(inside, "/assets/"))
		return
	}
	limit := h.cfg.ActivationWait
	navigation := (r.Method == "GET" || r.Method == "HEAD") && strings.Contains(r.Header.Get("Accept"), "text/html") && (r.Header.Get("Sec-Fetch-Mode") == "" || r.Header.Get("Sec-Fetch-Mode") == "navigate")
	if navigation {
		limit = h.cfg.ActivationHold
	}
	ctx, cancel := context.WithTimeout(r.Context(), milliseconds(limit))
	defer cancel()
	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			unavailable(w, "host is draining")
			return
		}
		s = h.match(r)
		if s == nil {
			h.mu.Unlock()
			writeError(w, 404, "Not found")
			return
		}
		if !s.def.Enabled || s.spec.DesiredState == "stopped" {
			h.mu.Unlock()
			unavailable(w, errStopped.Error())
			return
		}
		runtime := s.runtime
		if runtime != nil && runtime.healthy() {
			runtime.requests.Add(1)
			runtime.inFlight++
			h.mu.Unlock()
			ctx, release := requestContext(r.Context(), runtime.ctx)
			defer release()
			observed := &observedResponse{ResponseWriter: w}
			defer func() {
				h.mu.Lock()
				runtime.inFlight--
				if observed.status != 401 && observed.status != 403 {
					s.last = time.Now()
				}
				h.mu.Unlock()
				runtime.requests.Done()
			}()
			runtime.handler.ServeHTTP(observed, r.WithContext(ctx))
			return
		}
		activation, err := h.scheduleStart(s)
		h.mu.Unlock()
		if err != nil {
			unavailable(w, err.Error())
			return
		}
		select {
		case <-ctx.Done():
			if r.Context().Err() != nil {
				return
			}
			if navigation {
				w.Header().Set("Retry-After", "2")
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(503)
				fmt.Fprint(w, `<!doctype html><html><head><meta http-equiv="refresh" content="2"><title>Application is starting</title></head><body>Application is starting</body></html>`)
			} else {
				unavailable(w, "application is starting")
			}
			return
		case <-activation.done:
			if activation.err != nil && !errors.Is(activation.err, errNotFound) {
				unavailable(w, activation.err.Error())
				return
			}
		}
	}
}

// Caller holds mu. Route selection prefers hostnames, then the longest mount.
func (h *Host) match(r *http.Request) *slot {
	host := hostName(r.Host)
	var selected *slot
	for _, s := range h.apps {
		if s.def.Hostname != "" {
			if s.def.Hostname == host {
				return s
			}
			continue
		}
		base := s.def.BasePath
		if (r.URL.Path == base || strings.HasPrefix(r.URL.Path, base+"/")) && (selected == nil || len(selected.def.BasePath) < len(base)) {
			selected = s
		}
	}
	return selected
}

func (h *Host) scheduleStart(s *slot) (*activation, error) {
	if s.start != nil {
		return s.start, nil
	}
	if s.failure != nil && time.Since(s.failedAt) < 2*time.Second {
		return nil, s.failure
	}
	if h.pending >= h.cfg.MemoryBudget.MaxPendingStarts {
		return nil, errCapacity
	}
	h.pending++
	work := &activation{done: make(chan struct{})}
	s.start = work
	go func() {
		release, err := h.lock(h.startCtx)
		if err == nil {
			h.mu.Lock()
			valid := h.apps[s.def.ID] == s
			h.mu.Unlock()
			if valid {
				err = h.activate(h.startCtx, s)
			} else {
				err = errNotFound
			}
			release()
		}
		h.mu.Lock()
		h.pending--
		s.start = nil
		work.err = err
		close(work.done)
		h.mu.Unlock()
	}()
	return work, nil
}

func (h *Host) activate(ctx context.Context, s *slot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	if !s.def.Enabled || s.spec.DesiredState == "stopped" {
		h.mu.Unlock()
		return errStopped
	}
	if s.runtime != nil && s.runtime.healthy() {
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()
	if err := h.stop(s, false); err != nil {
		return err
	}
	if err := h.prepareSlot(ctx, s); err != nil {
		return h.activationFailed(s, err)
	}
	if err := h.admit(s); err != nil {
		return h.activationFailed(s, err)
	}
	ctx, cancel := context.WithTimeout(ctx, milliseconds(h.cfg.MemoryBudget.StartupTimeout))
	defer cancel()
	r, err := h.startRuntime(ctx, s.def, s.spec)
	if err != nil {
		return h.activationFailed(s, err)
	}
	h.mu.Lock()
	s.runtime = r
	s.last = time.Now()
	s.failure = nil
	h.mu.Unlock()
	return nil
}

func (h *Host) activationFailed(s *slot, err error) error {
	h.mu.Lock()
	s.failure = err
	s.failedAt = time.Now()
	h.mu.Unlock()
	return err
}

func (h *Host) stop(s *slot, detach bool) error {
	h.mu.Lock()
	runtime := s.runtime
	s.runtime = nil
	h.mu.Unlock()
	if runtime != nil {
		return runtime.close(detach)
	}
	return nil
}

func (h *Host) idleTTL(s *slot) time.Duration {
	if s.def.idle != nil {
		return milliseconds(*s.def.idle)
	}
	return milliseconds(h.cfg.IdleTTL)
}

func (h *Host) admit(target *slot) error {
	if h.cfg.MaxActiveApps == 0 {
		return nil
	}
	h.mu.Lock()
	var prior *slot
	var count int
	now := time.Now()
	for _, s := range h.apps {
		if s.runtime == nil {
			continue
		}
		count++
		if s != target && s.runtime.inFlight == 0 && s.def.Tier != "dedicated" && h.idleTTL(s) != 0 && now.Sub(s.last) >= time.Minute && (prior == nil || s.last.Before(prior.last)) {
			prior = s
		}
	}
	if count < h.cfg.MaxActiveApps {
		h.mu.Unlock()
		return nil
	}
	if prior == nil || !h.cfg.EvictIdleOnCapacity {
		h.mu.Unlock()
		return errCapacity
	}
	runtime := prior.runtime
	prior.runtime = nil
	h.mu.Unlock()
	return runtime.close(false)
}

func (h *Host) evictLoop() {
	tick := time.NewTicker(milliseconds(h.cfg.EvictionInterval))
	defer tick.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case now := <-tick.C:
			release, err := h.lock(h.ctx)
			if err != nil {
				return
			}
			h.evictIdle(now)
			release()
		}
	}
}

func (h *Host) evictIdle(now time.Time) []string {
	var evicted []string
	h.mu.Lock()
	slots := make([]*slot, 0, len(h.apps))
	for _, s := range h.apps {
		slots = append(slots, s)
	}
	h.mu.Unlock()
	for _, s := range slots {
		h.mu.Lock()
		idle := now.Sub(s.last)
		r := s.runtime
		if s.def.Tier == "dedicated" || h.idleTTL(s) == 0 || s.start != nil || r != nil && r.inFlight != 0 {
			h.mu.Unlock()
			continue
		}
		dormant := h.cfg.Mode == "managed" && s.def.Backend != ExternalService && s.def.dormant > 0 && !s.dormant && idle >= milliseconds(s.def.dormant) && s.spec.DesiredState == "running"
		if r != nil && (idle >= h.idleTTL(s) || dormant) {
			s.runtime = nil
			evicted = append(evicted, s.def.ID)
		} else {
			r = nil
		}
		h.mu.Unlock()
		if r != nil {
			if err := r.close(false); err != nil {
				h.activationFailed(s, err)
				continue
			}
		}
		if dormant {
			if err := h.hibernate(s); err != nil {
				h.activationFailed(s, err)
			}
		} else if r != nil && h.cfg.Mode == "managed" {
			if err := h.recordLifecycle(s); err != nil {
				h.activationFailed(s, err)
			}
		}
	}
	sort.Strings(evicted)
	return evicted
}

func serveAsset(w http.ResponseWriter, r *http.Request, dir, name string) {
	if r.Method != "GET" && r.Method != "HEAD" {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, 405, "Method not allowed")
		return
	}
	if !fs.ValidPath(name) || name == "." || strings.Contains(name, "\\") {
		writeError(w, 404, "Not found")
		return
	}
	root, err := os.OpenRoot(filepath.Join(dir, "assets"))
	if err != nil {
		writeError(w, 404, "Not found")
		return
	}
	defer root.Close()
	file, err := root.Open(name)
	if err != nil {
		writeError(w, 404, "Not found")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, 404, "Not found")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

type observedResponse struct {
	http.ResponseWriter
	status int
}

func (w *observedResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *observedResponse) WriteHeader(status int) {
	if status >= 200 || status == 101 {
		if w.status == 0 {
			w.status = status
		}
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *observedResponse) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.ResponseWriter.Write(data)
}
func (w *observedResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}
func (w *observedResponse) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
func unavailable(w http.ResponseWriter, message string) {
	w.Header().Set("Retry-After", "2")
	writeError(w, 503, message)
}
