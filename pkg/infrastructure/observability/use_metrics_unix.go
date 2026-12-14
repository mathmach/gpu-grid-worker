//go:build !windows

package observability

import (
	"errors"
	"strings"
	"syscall"
)

func readDiskUSEBytes(path string) (uint64, uint64, error) {
	clean := strings.TrimSpace(path)
	if clean == "" {
		return 0, 0, errors.New("empty disk probe path")
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(clean, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, st.Bavail * bsize, nil
}
