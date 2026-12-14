//go:build windows

package observability

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows"
)

func readDiskUSEBytes(path string) (uint64, uint64, error) {
	clean := strings.TrimSpace(path)
	if clean == "" {
		return 0, 0, errors.New("empty disk probe path")
	}
	ptr, err := windows.UTF16PtrFromString(clean)
	if err != nil {
		return 0, 0, err
	}
	var freeToCaller uint64
	var totalBytes uint64
	var totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeToCaller, &totalBytes, &totalFree); err != nil {
		return 0, 0, err
	}
	return totalBytes, freeToCaller, nil
}
