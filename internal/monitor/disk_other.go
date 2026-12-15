//go:build !linux && !darwin

package monitor

import "errors"

type rawDiskStat struct {
	fsid  string
	total uint64
	free  uint64
	used  uint64
}

func statDiskPath(_ string) (*rawDiskStat, error) {
	return nil, errors.New("statfs unsupported on this platform")
}
