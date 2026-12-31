package installer

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
)

func commandGroupAlive(group int) (bool, error) {
	proc, err := os.Open("/proc")
	if err != nil {
		return false, err
	}
	defer proc.Close()
	groupID := strconv.Itoa(group)
	for {
		entries, err := proc.ReadDir(64)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, err
		}
		for _, entry := range entries {
			if !isDigits(entry.Name()) {
				continue
			}
			data, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				return false, err
			}
			stat := string(data)
			// The process name is parenthesized and may itself contain spaces or parentheses.
			nameEnd := strings.LastIndexByte(stat, ')')
			if nameEnd < 0 || len(stat) < nameEnd+3 {
				continue
			}
			state, rest, _ := strings.Cut(stat[nameEnd+2:], " ")
			_, rest, _ = strings.Cut(rest, " ")
			id, _, _ := strings.Cut(rest, " ")
			if id == groupID && state != "Z" && state != "X" {
				return true, nil
			}
		}
	}
}
