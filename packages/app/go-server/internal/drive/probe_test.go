package drive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const (
	probeTestKey      = "nocobase-check/466a7d0d-9141-4f7a-b241-0350b8243cca.txt"
	probeTestOtherKey = "nocobase-check/e629ded9-7731-423d-a786-5847ee08abb1.txt"
)

func TestProbeLocalSteps(t *testing.T) {
	service, root, other := probeTestService(t)
	probe := openTestProbe(t, service)
	ctx := t.Context()
	file := filepath.Join(root, probeTestKey)

	if _, err := service.NewProbe(""); !errors.Is(err, ErrDiskNotFound) {
		t.Fatalf("empty disk name: %v", err)
	}
	if _, err := service.NewProbe("incomplete"); !errors.Is(err, ErrDiskUnavailable) {
		t.Fatalf("incomplete disk: %v", err)
	}
	for _, key := range []string{probeTestKey + "/x", "./" + probeTestKey, "../" + probeTestKey,
		"nocobase-check/466a7d0d-9141-4f7a-b241-0350b8243cca", "nocobase-check/not-a-uuid.txt"} {
		if _, err := probe.Do(ctx, "put", key); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("accepted key %q: %v", key, err)
		}
	}
	if _, err := probe.Do(ctx, "exists", probeTestKey); err == nil {
		t.Fatal("accepted unsupported step")
	}
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if _, err := probe.Do(expired, "put", probeTestKey); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("put with expired caller deadline: %v", err)
	}
	if got, err := probe.Do(ctx, "put", probeTestKey); got != "" || err != nil {
		t.Fatalf("put: %q, %v", got, err)
	}
	if actual, err := os.ReadFile(file); string(actual) != "nocobase-ok\n" || err != nil {
		t.Fatalf("disk object: %q, %v", actual, err)
	}
	if _, err := os.Stat(filepath.Join(other, probeTestKey)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("probe touched default disk: %v", err)
	}
	if _, err := probe.Do(ctx, "put", probeTestOtherKey); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("accepted second probe key: %v", err)
	}
	if got, err := probe.Do(ctx, "get", probeTestKey); got != "nocobase-ok\n" || err != nil {
		t.Fatalf("get: %q, %v", got, err)
	}
	if err := os.WriteFile(file, []byte("nocobase-ok\nsecret trailer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := probe.Do(ctx, "get", probeTestKey); got != "" || err != nil {
		t.Fatalf("mismatch: got %q, %v", got, err)
	}
	if got, err := probe.Do(ctx, "getUrl", probeTestKey); got != "" || err != nil {
		t.Fatalf("getUrl: %q, %v", got, err)
	}
	if got, err := probe.Do(ctx, "getSignedUrl", probeTestKey); got != "" || !errors.Is(err, ErrURLUnavailable) {
		t.Fatalf("getSignedUrl on filesystem: %q, %v", got, err)
	}
	for range 2 {
		if got, err := probe.Do(ctx, "delete", probeTestKey); got != "" || err != nil {
			t.Fatalf("delete: %q, %v", got, err)
		}
	}
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("delete left probe object: %v", err)
	}
}

func TestProbePreservesExistingObjects(t *testing.T) {
	service, root, _ := probeTestService(t)
	if err := os.Mkdir(filepath.Join(root, "nocobase-check"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, probeTestKey)
	if err := os.WriteFile(file, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := openTestProbe(t, service)
	ctx := t.Context()
	if _, err := probe.Do(ctx, "put", probeTestKey); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("put collision: %v", err)
	}
	if got, err := probe.Do(ctx, "get", probeTestKey); got != "" || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("get after collision: %q, %v", got, err)
	}
	if _, err := probe.Do(ctx, "delete", probeTestKey); err != nil {
		t.Fatal(err)
	}
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); string(got) != "existing" || err != nil {
		t.Fatalf("existing object: %q, %v", got, err)
	}

	replacement := openTestProbe(t, service)
	if _, err := replacement.Do(ctx, "put", probeTestOtherKey); err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(root, probeTestOtherKey)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replacement.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); string(got) != "replacement" || err != nil {
		t.Fatalf("replacement object: %q, %v", got, err)
	}
}

func TestProbeLocalDirectoryConfinement(t *testing.T) {
	service, root, _ := probeTestService(t)
	directory := filepath.Join(root, "nocobase-check")
	sibling := filepath.Join(root, "other")
	if err := os.Mkdir(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", directory); err != nil {
		t.Fatal(err)
	}
	throughLink := openTestProbe(t, service)
	if _, err := throughLink.Do(t.Context(), "put", probeTestKey); !errors.Is(err, ErrDiskUnavailable) {
		t.Fatalf("put through symlink: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sibling, filepath.Base(probeTestKey))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("probe wrote through a sibling alias: %v", err)
	}
	if err := os.Remove(directory); err != nil {
		t.Fatal(err)
	}
	probe := openTestProbe(t, service)
	if _, err := probe.Do(t.Context(), "put", probeTestKey); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(root, "original")
	if err := os.Rename(directory, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", directory); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(sibling, filepath.Base(probeTestKey))
	if err := os.WriteFile(otherFile, []byte("sibling"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := probe.Do(ctx, "delete", probeTestKey); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled delete: %v", err)
	}
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(original, filepath.Base(probeTestKey))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Close left probe in its original directory: %v", err)
	}
	if got, err := os.ReadFile(otherFile); string(got) != "sibling" || err != nil {
		t.Fatalf("Close changed sibling object: %q, %v", got, err)
	}
	if _, err := probe.Do(t.Context(), "put", probeTestKey); !errors.Is(err, errProbeClosed) {
		t.Fatalf("put after Close: %v", err)
	}
}

func TestProbeCloseRemovesLateWrite(t *testing.T) {
	service, root, _ := probeTestService(t)
	probe := openTestProbe(t, service)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	closed := make(chan error, 1)
	func() {
		// Hold the physical-operation slot to control when a detached write finishes.
		probe.slot <- struct{}{}
		defer func() { <-probe.slot }()
		go func() { closed <- probe.Close() }()
		select {
		case <-probe.closed:
		case <-ctx.Done():
			t.Fatal("Close did not start while the write was in flight")
		}
		if _, err := probe.runStep(ctx, "put", probeTestKey, filepath.Base(probeTestKey)); err != nil {
			t.Fatal(err)
		}
	}()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Close did not finish after the write completed")
	}
	if _, err := os.Stat(filepath.Join(root, probeTestKey)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Close left the late write: %v", err)
	}
}

func TestProbeErrorName(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{errors.New("EACCES"), ""},
		{errors.New("private endpoint or credentials"), ""},
		{context.Canceled, ""},
		{context.DeadlineExceeded, "TimeoutError"},
		{fs.ErrExist, "EEXIST"},
		{syscall.ECONNRESET, "ECONNRESET"},
		{ErrInvalidKey, "E_INVALID_KEY"},
		{ErrURLUnavailable, "E_CANNOT_GENERATE_URL"},
	} {
		err := tc.err
		if err != nil {
			err = fmt.Errorf("private details: %w", err)
		}
		if got := ProbeErrorName(err); got != tc.want {
			t.Errorf("ProbeErrorName(%v) = %q, want %q", err, got, tc.want)
		}
	}
}

func probeTestService(t *testing.T) (*Service, string, string) {
	t.Helper()
	root, other := t.TempDir(), t.TempDir()
	return &Service{defaultDisk: "other", disks: map[string]diskEntry{
		"target": {
			description: DiskDescription{Complete: true},
			disk:        &Disk{location: root, visibility: "public", publicURL: "http://127.0.0.1/storage"},
		},
		"other": {
			description: DiskDescription{Complete: true},
			disk:        &Disk{location: other},
		},
		"incomplete": {},
	}}, root, other
}

func openTestProbe(t *testing.T, service *Service) *Probe {
	t.Helper()
	probe, err := service.NewProbe("target")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := probe.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return probe
}
