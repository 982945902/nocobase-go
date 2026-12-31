//go:build unix

package audit

import (
	"io/fs"
	"os"
	"syscall"
)

func privateAuditFile(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1 && info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0
}

func privateAuditHandle(*os.File) bool { return true }
