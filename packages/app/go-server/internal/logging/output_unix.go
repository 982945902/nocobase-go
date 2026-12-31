//go:build unix

package logging

import (
	"os"
	"syscall"
)

func openJournal(root *os.Root, filename string, flags int) (*os.File, error) {
	return root.OpenFile(filename, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
}
