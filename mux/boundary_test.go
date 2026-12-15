package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBoundaryReload(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "boundary")
	if err := os.WriteFile(p, []byte(`{"read":100,"write":100}`), 0o644); err != nil {
		t.Fatal(err)
	}
	b := newBoundaryStore(p, 1)
	r, w := b.get()
	if r != 100 || w != 100 {
		t.Fatalf("got %d/%d", r, w)
	}
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(p, []byte(`{"read":200,"write":210}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r, w = b.get()
	if r != 200 || w != 210 {
		t.Fatalf("got %d/%d after reload", r, w)
	}
	// Invalid (write before read) must not replace the last good values.
	if err := os.WriteFile(p, []byte(`{"read":300,"write":299}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r, w = b.get()
	if r != 200 || w != 210 {
		t.Fatalf("invalid boundary replaced values: %d/%d", r, w)
	}
}
