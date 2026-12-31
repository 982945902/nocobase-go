//go:build !unix

package logging

import "os"

func openJournal(root *os.Root, filename string, flags int) (*os.File, error) {
	return root.OpenFile(filename, flags, 0o600)
}
