package idgenerator

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Persist the end of each block before issuing IDs. A restarted worker skips
// the unused tail of its previous block, even if the second hasn't changed.
func (g *Generator) reserve(base int64) (int64, int64, error) {
	const block = 64
	dir := filepath.Join(g.storage, "snowflake")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return 0, 0, err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return 0, 0, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return 0, 0, err
	}
	path := filepath.Join(dir, strconv.FormatInt(g.workerID, 10))
	var first int64
	data, err := os.ReadFile(path)
	if err == nil {
		previous, err := strconv.ParseInt(string(data), 10, 64)
		if err != nil || previous < 0 || previous > maxSafeInteger || previous/sequenceCount%(maxWorkerID+1) != g.workerID {
			return 0, 0, errors.New("invalid Snowflake reservation")
		}
		if previous > base+maxSequence {
			return 0, 0, fmt.Errorf("Snowflake clock moved backwards by %d second(s).", (previous-base)/idsPerSecond)
		}
		if previous >= base {
			first = previous - base + 1
			if first > maxSequence {
				return 0, 0, errSequence
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, 0, err
	}
	last := min(first+block-1, maxSequence)
	tmp, err := os.CreateTemp(dir, ".reservation-")
	if err != nil {
		return 0, 0, err
	}
	if _, err = tmp.WriteString(strconv.FormatInt(base+last, 10)); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return 0, 0, err
	}
	return first, last, lock.Sync()
}
