package main

// Single-instance lock: sentry prevents strfry's plugin timeout/respawn
// from briefly running two wardens against the same LMDB feed. The lock
// is held for the process lifetime; the kernel releases it on exit.

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func acquireInstanceLock(path string, wait time.Duration) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir lock dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("another warden holds %s", path)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
