package apphost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"time"

	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
)

// ServiceBackend integrates a named, scope-aware external deployment backend.
// The returned service must already accept traffic. Shutdown detaches a service
// on host exit and retires it during a stop, eviction or replacement.
type ServiceBackend interface {
	Activate(context.Context, Deployment, Definition) (Service, error)
}

type Service interface {
	http.Handler
	Shutdown(context.Context, bool) error
}

type liveRuntime struct {
	handler  http.Handler
	shutdown func(context.Context, bool) error
	healthy  func() bool
	requests sync.WaitGroup
	inFlight int // under the host mutex
	ctx      context.Context
	cancel   context.CancelFunc
}

func (h *Host) startRuntime(ctx context.Context, d Definition, spec Deployment) (*liveRuntime, error) {
	runtimeCtx, cancelRuntime := context.WithCancel(h.ctx)
	// Application.Start uses its context for both startup and background work.
	// End the startup dependency once it has successfully transferred ownership.
	stopBridge := context.AfterFunc(ctx, cancelRuntime)
	var handler http.Handler
	var shutdown func(context.Context, bool) error
	healthy := func() bool { return true }
	var err error
	switch d.Backend {
	case InProcess, Process:
		var options config.Options
		options, err = prepareNative(d, spec)
		if err == nil {
			if d.Backend == InProcess {
				var app *application.Application
				app, err = startApplication(runtimeCtx, d.ID, options)
				if err == nil {
					handler = app
					shutdown = func(context.Context, bool) error { return app.Close() }
				}
			} else {
				var child *childRuntime
				child, err = h.startChild(runtimeCtx, childInput{d.ID, options}, d.Storage)
				if err == nil {
					handler = child.proxy
					shutdown = func(ctx context.Context, _ bool) error { return child.close(ctx) }
					healthy = child.healthy
				}
			}
		}
	case ExternalService:
		if spec.Scope == nil || h.backends[spec.Scope.Backend] == nil {
			err = fmt.Errorf("external-service backend unavailable")
			break
		}
		var service Service
		service, err = h.backends[spec.Scope.Backend].Activate(runtimeCtx, spec, d)
		if err == nil {
			handler = service
			shutdown = service.Shutdown
		}
	default:
		err = fmt.Errorf("unsupported backend %q", d.Backend)
	}
	stopBridge()
	if err != nil {
		cancelRuntime()
		return nil, err
	}
	runtime := &liveRuntime{handler: handler, shutdown: shutdown, healthy: healthy, ctx: runtimeCtx, cancel: cancelRuntime}
	if err := runtimeCtx.Err(); err != nil {
		return nil, errors.Join(err, runtime.close(false))
	}
	return runtime, nil
}

func startApplication(ctx context.Context, id string, options config.Options) (*application.Application, error) {
	cfg, err := config.Load(options)
	if err != nil {
		return nil, err
	}
	// Hostnames and custom mounts must not change app-scoped runtime identities.
	cfg.App.Name = id
	return application.Start(ctx, cfg)
}

func (r *liveRuntime) close(detach bool) error {
	done := make(chan struct{})
	go func() { r.requests.Wait(); close(done) }()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	r.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.shutdown(ctx, detach)
}

type childInput struct {
	ID      string
	Options config.Options
}

type childRuntime struct {
	cmd     *exec.Cmd
	parent  io.WriteCloser
	done    chan struct{}
	waitErr error
	proxy   *httputil.ReverseProxy
}

func (h *Host) startChild(ctx context.Context, input childInput, storage string) (*childRuntime, error) {
	if h.executable == "" {
		return nil, fmt.Errorf("process backend requires the app-host executable")
	}
	ready, notify, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer ready.Close()
	defer notify.Close()
	cmd := exec.Command(h.executable, "runtime-child")
	cmd.Dir = storage
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	cmd.ExtraFiles = []*os.File{notify}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	parent, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		parent.Close()
		return nil, err
	}
	notify.Close()
	child := &childRuntime{cmd: cmd, parent: parent, done: make(chan struct{})}
	go func() { child.waitErr = cmd.Wait(); close(child.done) }()
	abort := context.AfterFunc(ctx, func() { parent.Close(); ready.Close(); cmd.Process.Kill() })
	defer abort()
	if err := json.NewEncoder(parent).Encode(input); err != nil {
		return nil, errors.Join(err, child.abort())
	}
	var address string
	if err := json.NewDecoder(ready).Decode(&address); err != nil {
		return nil, errors.Join(fmt.Errorf("child failed to start: %w", err), ctx.Err(), child.abort())
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" || port == "0" || port == "" {
		return nil, errors.Join(fmt.Errorf("invalid child listener"), child.abort())
	}
	target := &url.URL{Scheme: "http", Host: address}
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, IdleConnTimeout: 30 * time.Second}
	child.proxy = &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			req.Out.Host = req.In.Host
			req.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, http.StatusBadGateway, "application process unavailable")
		},
	}
	return child, nil
}

func (c *childRuntime) healthy() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *childRuntime) abort() error {
	c.parent.Close()
	c.cmd.Process.Kill()
	<-c.done
	return c.waitErr
}

func (c *childRuntime) close(ctx context.Context) error {
	defer c.proxy.Transport.(*http.Transport).CloseIdleConnections()
	c.parent.Close()
	select {
	case <-c.done:
		return c.waitErr
	case <-ctx.Done():
		return errors.Join(ctx.Err(), c.abort())
	}
}

// RunChild serves a single Go application. The parent owns the input pipe,
// so a parent crash also causes shutdown instead of leaving an orphan runtime.
func RunChild(ctx context.Context, input io.Reader, ready io.WriteCloser) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	decoder := json.NewDecoder(input)
	var args childInput
	if err := decoder.Decode(&args); err != nil {
		return err
	}
	if !appIDPattern.MatchString(args.ID) {
		return fmt.Errorf("invalid application ID")
	}
	go func() { io.Copy(io.Discard, input); cancel() }()
	app, err := startApplication(ctx, args.ID, args.Options)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, app.Close()) }()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := json.NewEncoder(ready).Encode(listener.Addr().String()); err != nil {
		return err
	}
	if err := ready.Close(); err != nil {
		return err
	}
	server := &http.Server{Handler: app, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	select {
	case err := <-result:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := server.Shutdown(shutdown); err != nil {
			return errors.Join(err, server.Close())
		}
		return nil
	}
}

func syncClose(closer io.Closer) func() { return sync.OnceFunc(func() { closer.Close() }) }
