//go:build linux || darwin

package monitor

import (
	"fmt"
	"syscall"
)

type rawDiskStat struct {
	fsid  string
	total uint64
	free  uint64
	used  uint64
}

func statDiskPath(path string) (*rawDiskStat, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return nil, err
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	freeAvail := st.Bavail * bsize
	freeTotal := st.Bfree * bsize
	var used uint64
	if total >= freeTotal {
		used = total - freeTotal
	}
	return &rawDiskStat{
		fsid:  fmt.Sprintf("%v:%d", st.Fsid, total),
		total: total,
		free:  freeAvail,
		used:  used,
	}, nil
}
