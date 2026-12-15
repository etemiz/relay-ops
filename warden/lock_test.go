package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireInstanceLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "warden-db", "warden.lock")
	l1, err := acquireInstanceLock(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquireInstanceLock(path, 0); err == nil {
		t.Fatal("second lock acquisition unexpectedly succeeded")
	}
	l1.Close()

	l2, err := acquireInstanceLock(path, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	l2.Close()
}
