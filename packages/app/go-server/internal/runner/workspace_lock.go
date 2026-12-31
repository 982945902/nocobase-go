package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

func takeLock(path string) (*os.File, error) { return lockFile(path, false) }

func (s Store) workspaceLock(rel string) string {
	return filepath.Join(s.Home, "locks", workspaceName("workspace", rel)+".lock")
}

// Serialize checkout setup, not plugin execution. A reset must also exclude every active user.
func (w *workspace) acquireWorkspace(ctx context.Context, root *os.Root, rel string, o offer) error {
	file := w.store.workspaceLock(rel)
	if !o.Run.Lease.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, o.Run.Lease)
		defer cancel()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		gate, err := takeLock(file + ".setup")
		if err == nil {
			w.setup = gate
			break
		}
		if !errors.Is(err, errLocked) || o.Workspace.Clean {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if o.Workspace.Clean {
		exclusive, err := takeLock(file)
		if err != nil {
			return err
		}
		if err = errors.Join(root.RemoveAll(rel), exclusive.Close()); err != nil {
			return err
		}
	}
	lock, err := lockFile(file, true)
	if err != nil {
		return err
	}
	w.lock = lock
	return nil
}

func (w *workspace) finishSetup() {
	if w.setup != nil {
		w.setup.Close()
		w.setup = nil
	}
}
