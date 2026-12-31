package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const (
	NativeManager = "native"
	PM2Manager    = "pm2"

	nativePollInterval = 100 * time.Millisecond
	nativeStopGrace    = 17 * time.Second
	nativeStopTimeout  = nativeStopGrace + 3*time.Second
	nativeMaxRestarts  = 3
)

type serviceManager interface {
	owned(context.Context, layout, string) (*Process, error)
	start(context.Context, layout, string, Endpoints, time.Duration) error
	stop(context.Context, layout, string) error
}

func (i Installer) manager(name string) serviceManager {
	if name == PM2Manager {
		return pm2{i.PM2Binary}
	}
	return native{}
}

type native struct{}

func nativePath(l layout, file string) string { return l.path(".native", file) }

func initNative(l layout) error {
	if err := os.Mkdir(l.path(".native"), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(nativePath(l, "lock"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

// The lock file stays in place, and the supervisor and app share the same open file description.
// An app that survives a supervisor crash still prevents a second app from starting.
func nativeLock(l layout) (*os.File, error) {
	f, err := os.OpenFile(nativePath(l, "lock"), os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

func nativeStatus(l layout) (*Process, error) {
	var p Process
	b, err := os.ReadFile(nativePath(l, "process.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (native) owned(_ context.Context, l layout, name string) (*Process, error) {
	lock, err := nativeLock(l)
	if err != nil {
		return nil, err
	}
	if lock != nil {
		_ = lock.Close()
	}
	p, err := nativeStatus(l)
	if err != nil {
		return nil, err
	}
	if lock == nil {
		if p == nil || p.Name != name {
			return nil, fmt.Errorf("native service process state is missing or does not match %q", name)
		}
		return p, nil
	}
	if p != nil && p.Name == name && p.Status == "errored" {
		return p, nil
	}
	return nil, nil
}

func (n native) start(ctx context.Context, l layout, name string, ep Endpoints, timeout time.Duration) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = portFree(ep); err != nil {
		return err
	}
	lock, err := nativeLock(l)
	if err != nil {
		return err
	}
	if lock == nil {
		return fmt.Errorf("native service %q already holds the service lock", name)
	}
	defer func() {
		if lock != nil {
			_ = lock.Close()
		}
	}()
	if err = os.Remove(nativePath(l, "stop")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err = writeJSON(nativePath(l, "process.json"), &Process{Name: name, Status: "starting"}); err != nil {
		return err
	}
	out, err := os.OpenFile(l.path("logs", "app.out.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	stderr, err := os.OpenFile(l.path("logs", "app.err.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer stderr.Close()
	cmd := exec.Command(l.path("launcher"), "supervise", "--dir", l.root)
	cmd.Dir, cmd.Stdout, cmd.Stderr = l.root, out, stderr
	cmd.ExtraFiles = []*os.File{lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}
	_ = lock.Close()
	lock = nil
	go func() { _ = cmd.Wait() }()
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), nativeStopTimeout)
			defer cancel()
			err = errors.Join(err, n.stop(cleanup, l, name))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, timeoutOrDefault(timeout))
	defer cancel()
	ticker := time.NewTicker(nativePollInterval)
	defer ticker.Stop()
	for {
		p, err := n.owned(ctx, l, name)
		if err != nil {
			return err
		}
		if p == nil || p.Status == "errored" {
			return fmt.Errorf("native service %q exited during startup; see %s", name, l.path("logs", "app.err.log"))
		}
		if p.Status == "online" && healthy(ctx, ep) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", ep.HealthURL, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (native) stop(ctx context.Context, l layout, name string) error {
	ctx, cancel := context.WithTimeout(ctx, nativeStopTimeout)
	defer cancel()
	lock, err := nativeLock(l)
	if err != nil {
		return err
	}
	if lock != nil {
		return lock.Close()
	}
	// Ask the supervisor to signal its own child. process.json is informational only.
	if err = writeAtomic(nativePath(l, "stop"), nil, 0600); err != nil {
		return err
	}
	ticker := time.NewTicker(nativePollInterval)
	defer ticker.Stop()
	for {
		lock, err = nativeLock(l)
		if err != nil {
			return err
		}
		if lock != nil {
			return lock.Close()
		}
		select {
		case <-ctx.Done():
			return &stopUnconfirmed{command: name, cause: ctx.Err()}
		case <-ticker.C:
		}
	}
}

// Supervise runs in the detached launcher, with an installation lock passed by the installer.
func Supervise(ctx context.Context, root string) error {
	l, err := operationLayout(root)
	if err != nil {
		return err
	}
	lock := os.NewFile(3, "native service lock")
	defer lock.Close()
	inherited, err := lock.Stat()
	if err != nil {
		return fmt.Errorf("native service lock was not passed to the launcher: %w", err)
	}
	expected, err := os.Stat(nativePath(l, "lock"))
	if err != nil {
		return err
	}
	if !os.SameFile(inherited, expected) {
		return fmt.Errorf("native service lock does not belong to %s", l.root)
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	s, err := readState(l)
	if err != nil {
		return err
	}
	if s.ServiceManager != NativeManager {
		return fmt.Errorf("installation %s does not use native supervision", l.root)
	}
	return supervise(ctx, l, s.Name, lock)
}

func supervise(ctx context.Context, l layout, name string, lock *os.File) (err error) {
	p := Process{Name: name, Status: "starting"}
	status := nativePath(l, "process.json")
	defer func() {
		p.PID, p.Status = 0, "stopped"
		if err != nil {
			p.Status = "errored"
		}
		err = errors.Join(err, writeJSON(status, &p))
	}()
	dir, env, err := launchRelease(l)
	if err != nil {
		return err
	}
	p.CWD = dir
	ticker := time.NewTicker(nativePollInterval)
	defer ticker.Stop()
	for !nativeStopping(ctx, l) {
		app := filepath.Join(dir, binary)
		child, err := os.StartProcess(app, []string{app, "--root", dir}, &os.ProcAttr{
			Dir: dir, Env: env, Files: []*os.File{nil, os.Stdout, os.Stderr, lock},
		})
		if err != nil {
			return err
		}
		started := time.Now()
		p.PID, p.Status = child.Pid, "online"
		if err = writeJSON(status, &p); err != nil {
			return errors.Join(err, terminateNative(child, ticker.C))
		}
		stopped, exit, childErr := monitorNative(ctx, l, child, ticker.C)
		if stopped {
			return childErr
		}
		if exit.Signaled() {
			fmt.Fprintf(os.Stderr, "native service %q exited on signal %s\n", name, exit.Signal())
		} else {
			fmt.Fprintf(os.Stderr, "native service %q exited with status %d\n", name, exit.ExitStatus())
		}
		if time.Since(started) >= 30*time.Second {
			p.Restarts = 0
		}
		if p.Restarts >= nativeMaxRestarts {
			return fmt.Errorf("native service %q exhausted its restart attempts", name)
		}
		p.Restarts++
		p.PID, p.Status = 0, "starting"
		if err = writeJSON(status, &p); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	return nil
}

func nativeStopping(ctx context.Context, l layout) bool {
	_, err := os.Lstat(nativePath(l, "stop"))
	return ctx.Err() != nil || !errors.Is(err, fs.ErrNotExist)
}

// The supervisor alone reaps the child. Until then the kernel cannot recycle its PID,
// including when the child exits between a poll and a shutdown signal.
func monitorNative(ctx context.Context, l layout, p *os.Process, tick <-chan time.Time) (bool, syscall.WaitStatus, error) {
	for {
		if nativeStopping(ctx, l) {
			return true, 0, terminateNative(p, tick)
		}
		exited, status, err := waitNative(p, syscall.WNOHANG)
		if err != nil || exited {
			return err != nil, status, err
		}
		select {
		case <-ctx.Done():
		case <-tick:
		}
	}
}

func terminateNative(p *os.Process, tick <-chan time.Time) error {
	if err := p.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	timer := time.NewTimer(nativeStopGrace)
	defer timer.Stop()
	for {
		exited, _, err := waitNative(p, syscall.WNOHANG)
		if exited || err != nil {
			return err
		}
		select {
		case <-tick:
		case <-timer.C:
			if err := p.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				return err
			}
			_, _, err = waitNative(p, 0)
			return err
		}
	}
}

func waitNative(p *os.Process, flags int) (bool, syscall.WaitStatus, error) {
	var status syscall.WaitStatus
	for {
		pid, err := syscall.Wait4(p.Pid, &status, flags, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if pid > 0 || err != nil {
			_ = p.Release()
		}
		return pid > 0, status, err
	}
}
