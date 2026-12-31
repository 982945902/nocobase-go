package drive

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const (
	checkTimeout = 15 * time.Second
	checkContent = "nocobase-ok\n"
)

type CheckStep struct {
	Step      string  `json:"step"`
	Status    string  `json:"status"`
	Detail    *string `json:"detail"`
	Reason    *string `json:"reason"`
	ErrorName *string `json:"errorName"`
}

type CheckResult struct {
	Disk      string      `json:"disk"`
	OK        bool        `json:"ok"`
	CheckedAt string      `json:"checkedAt"`
	Steps     []CheckStep `json:"steps"`
}

type checkRun struct {
	done   chan struct{}
	result CheckResult
}

// Check runs one diagnostic per disk at a time. Canceling a caller only stops
// that caller from waiting and lets the shared run finish and remove its probe.
func (s *Service) Check(ctx context.Context, name string) (CheckResult, error) {
	s.mu.Lock()
	entry, found := s.disks[name]
	if !found {
		s.mu.Unlock()
		return CheckResult{}, ErrDiskNotFound
	}
	run := s.running[name]
	if run == nil {
		run = &checkRun{done: make(chan struct{})}
		s.running[name] = run
		go s.runCheck(entry, run)
	}
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return CheckResult{}, ctx.Err()
	case <-run.done:
		result := run.result
		result.Steps = slices.Clone(result.Steps)
		for i := range result.Steps {
			step := &result.Steps[i]
			step.Detail, step.Reason, step.ErrorName = cloneString(step.Detail), cloneString(step.Reason), cloneString(step.ErrorName)
		}
		return result, nil
	}
}

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	return nullable(*value)
}

func (s *Service) runCheck(entry diskEntry, run *checkRun) {
	name := entry.description.Name
	result, cleanup := checkDisk(entry)
	s.mu.Lock()
	run.result, s.checks[name] = result, result
	if cleanup == nil {
		delete(s.running, name)
	}
	close(run.done)
	s.mu.Unlock()
	if cleanup != nil {
		cleanup()
		s.mu.Lock()
		delete(s.running, name)
		s.mu.Unlock()
	}
}

func checkDisk(entry diskEntry) (CheckResult, func()) {
	result := CheckResult{Disk: entry.description.Name, OK: true, Steps: make([]CheckStep, 0, 4)}
	step := func(name, status, detail, reason string, err error) {
		result.Steps = append(result.Steps, CheckStep{name, status, nullable(detail), nullable(reason), nullable(checkErrorName(err))})
		result.OK = result.OK && status == "passed"
	}
	finish := func() CheckResult {
		result.CheckedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		return result
	}
	if !entry.description.Complete {
		step("write", "failed", strings.Join(entry.description.Problems, ","), "CONFIG_INCOMPLETE", nil)
		for _, name := range []string{"read", "url", "delete"} {
			step(name, "skipped", "", "", nil)
		}
		return finish(), nil
	}
	var late []<-chan error
	limited := func(operation func(context.Context) error) error {
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		defer cancel()
		completed := make(chan error, 1)
		go func() { completed <- operation(ctx) }()
		select {
		case err := <-completed:
			return err
		case <-ctx.Done():
			late = append(late, completed)
			return ctx.Err()
		}
	}
	disk := entry.disk
	key := "nocobase-check/" + uuid.NewString() + ".txt"
	if err := limited(func(ctx context.Context) error { return disk.Put(ctx, key, strings.NewReader(checkContent)) }); err != nil {
		step("write", "failed", key, "WRITE_FAILED", err)
		step("read", "skipped", "", "", nil)
		step("url", "skipped", "", "", nil)
	} else {
		step("write", "passed", key, "", nil)
		mismatch := errors.New("probe contents differ")
		err := limited(func(ctx context.Context) error {
			file, err := disk.OpenContext(ctx, key)
			if err != nil {
				return err
			}
			defer file.Close()
			content, err := io.ReadAll(io.LimitReader(file, int64(len(checkContent)+1)))
			if err != nil {
				return err
			}
			if string(content) != checkContent {
				return mismatch
			}
			return nil
		})
		switch {
		case err == nil:
			step("read", "passed", strconv.Itoa(len(checkContent)), "", nil)
		case errors.Is(err, mismatch):
			step("read", "failed", "", "CONTENT_MISMATCH", nil)
		default:
			step("read", "failed", "", "READ_FAILED", err)
		}
		if entry.description.URLs == "application" {
			step("url", "passed", "APPLICATION", "", nil)
		} else if err := limited(func(ctx context.Context) error {
			if entry.description.URLs == "signed" {
				_, err := disk.SignedURL(ctx, key, "", time.Minute)
				return err
			}
			_, err := disk.url(ctx, key)
			return err
		}); err != nil {
			step("url", "failed", "", "URL_FAILED", err)
		} else {
			step("url", "passed", strings.ToUpper(entry.description.URLs), "", nil)
		}
	}
	if err := limited(func(ctx context.Context) error { return disk.DeleteContext(ctx, key) }); err != nil {
		step("delete", "failed", key, "DELETE_FAILED", err)
	} else {
		step("delete", "passed", "", "", nil)
	}
	if len(late) == 0 {
		return finish(), nil
	}
	return finish(), func() {
		for _, pending := range late {
			<-pending
		}
		_ = disk.Delete(key)
	}
}

func checkErrorName(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "TimeoutError"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.EACCES:
			return "EACCES"
		case syscall.EPERM:
			return "EPERM"
		case syscall.ENOENT:
			return "ENOENT"
		case syscall.ENOSPC:
			return "ENOSPC"
		case syscall.EROFS:
			return "EROFS"
		case syscall.EISDIR:
			return "EISDIR"
		case syscall.ENOTDIR:
			return "ENOTDIR"
		case syscall.EEXIST:
			return "EEXIST"
		case syscall.EBUSY:
			return "EBUSY"
		case syscall.EMFILE:
			return "EMFILE"
		case syscall.ETIMEDOUT:
			return "ETIMEDOUT"
		}
	}
	if errors.Is(err, ErrURLUnavailable) {
		return "E_CANNOT_GENERATE_URL"
	}
	if errors.Is(err, ErrInvalidKey) {
		return "E_INVALID_KEY"
	}
	return ""
}
