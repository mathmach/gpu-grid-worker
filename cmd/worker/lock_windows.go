//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func acquireDataDirLock(dataDir string) (func(), error) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create worker lock dir: %w", err)
	}
	lockPath := filepath.Join(dir, "worker.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open worker lock file: %w", err)
	}
	var ol windows.Overlapped
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol); err != nil {
		if cErr := f.Close(); cErr != nil {
			return nil, err
		}
		return nil, fmt.Errorf("worker lock already held in %s: %w", dir, err)
	}
	return func() {
		var uol windows.Overlapped
		if uErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &uol); uErr != nil {
			if cErr := f.Close(); cErr != nil {
				return
			}
			return
		}
		if cErr := f.Close(); cErr != nil {
			return
		}
	}, nil
}
