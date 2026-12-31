package cliclient

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/windows"
)

func openRegular(path string) (*os.File, error) {
	if err := safeLocalType(path, false); err != nil {
		return nil, err
	}
	return os.Open(path)
}

func takeLocalLock(path string) (func(), error) {
	if err := safeLocalType(path, false); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	lock := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, lock); err != nil {
		file.Close()
		return nil, fmt.Errorf("another process holds %s: %w", path, err)
	}
	if err := file.Truncate(0); err != nil {
		file.Close()
		return nil, err
	}
	if _, err := file.WriteString(strconv.Itoa(os.Getpid())); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Truncate(0); file.Close() }, nil
}

func processAlive(pid int) bool {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(process)
	var status uint32
	return windows.GetExitCodeProcess(process, &status) == nil && status == 259
}

func configureAgentProcess(command *exec.Cmd) {
	command.Cancel = func() error {
		return exec.Command("taskkill", "/pid", strconv.Itoa(command.Process.Pid), "/t", "/f").Run()
	}
}
