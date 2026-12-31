//go:build unix

package runtimemodules

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func privateCache(directory string) bool {
	if !trustedAncestors(filepath.Dir(directory), make(map[string]bool)) {
		return false
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return false
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || !trustedOwner(info, false) {
		return false
	}
	// An existing writable directory may already contain planted entries.
	if info.Mode().Perm()&0o022 != 0 {
		return false
	}
	return os.Chmod(directory, 0o700) == nil
}

func trustedAncestors(directory string, checked map[string]bool) bool {
	for ancestor := directory; !checked[ancestor]; ancestor = filepath.Dir(ancestor) {
		checked[ancestor] = true
		info, err := os.Lstat(ancestor)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !trustedOwner(info, true) {
			return false
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(ancestor)
			if err != nil || !trustedAncestors(target, checked) {
				return false
			}
			continue
		}
		if !info.IsDir() || (info.Mode().Perm()&0o022 != 0 && info.Mode()&fs.ModeSticky == 0) {
			return false
		}
	}
	return true
}
func trustedOwner(info fs.FileInfo, allowRoot bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (int(stat.Uid) == os.Geteuid() || (allowRoot && stat.Uid == 0))
}
