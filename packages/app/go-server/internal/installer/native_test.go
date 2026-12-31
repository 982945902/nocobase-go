package installer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestNativeStopSignalsOnlyItsChild(t *testing.T) {
	l := layout{t.TempDir()}
	if err := initNative(l); err != nil {
		t.Fatal(err)
	}
	unrelated := exec.Command("/bin/sleep", "30")
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = unrelated.Process.Kill()
		_ = unrelated.Wait()
	}()
	if err := writeJSON(nativePath(l, "process.json"), Process{Name: "app", PID: unrelated.Process.Pid, Status: "online"}); err != nil {
		t.Fatal(err)
	}
	lock, err := nativeLock(l)
	if err != nil || lock == nil {
		t.Fatalf("opening native lock: %v", err)
	}
	child, err := os.StartProcess("/bin/sleep", []string{"sleep", "30"}, &os.ProcAttr{Files: []*os.File{nil, nil, nil, lock}})
	_ = lock.Close()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	ticker := time.NewTicker(nativePollInterval)
	defer ticker.Stop()
	done := make(chan error, 1)
	go func() {
		_, _, err := monitorNative(ctx, l, child, ticker.C)
		done <- err
	}()
	defer cancel()
	if held, err := nativeLock(l); err != nil || held != nil {
		if held != nil {
			_ = held.Close()
		}
		t.Errorf("native lock was not kept by the app: %v", err)
	}
	if err = (native{}).stop(ctx, l, "app"); err != nil {
		t.Error(err)
	}
	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	var status syscall.WaitStatus
	pid, err := syscall.Wait4(unrelated.Process.Pid, &status, syscall.WNOHANG, nil)
	if pid > 0 {
		_ = unrelated.Process.Release()
	}
	if pid != 0 || err != nil {
		t.Fatalf("unrelated PID from process metadata was affected: pid=%d status=%v err=%v", pid, status, err)
	}
}

func TestNativeStopRequiresLockRelease(t *testing.T) {
	l := layout{t.TempDir()}
	if err := initNative(l); err != nil {
		t.Fatal(err)
	}
	lock, err := nativeLock(l)
	if err != nil || lock == nil {
		t.Fatalf("opening native lock: %v", err)
	}
	defer lock.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var unconfirmed *stopUnconfirmed
	if err = (native{}).stop(ctx, l, "app"); !errors.As(err, &unconfirmed) {
		t.Fatalf("stop returned %v with the service lock held", err)
	}
}
