package installer

import "golang.org/x/sys/unix"

func commandGroupAlive(group int) (bool, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", group)
	if err != nil {
		return false, err
	}
	const zombie = 5 // SZOMB in Darwin's sys/proc.h.
	for _, process := range processes {
		if process.Proc.P_stat != zombie {
			return true, nil
		}
	}
	return false, nil
}
