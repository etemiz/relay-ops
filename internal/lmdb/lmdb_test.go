package lmdb

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
)

func openTestEnv(t *testing.T, name string) *Env {
	t.Helper()
	env, err := Open(filepath.Join(t.TempDir(), name), false, 1<<30, 8)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { env.Close() })
	return env
}

func TestPutGetDel(t *testing.T) {
	env := openTestEnv(t, "rw")
	db, err := env.OpenDB("test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get([]byte("k")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if err := db.Put([]byte("k"), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	got, err := db.Get([]byte("k"))
	if err != nil || string(got) != "v1" {
		t.Fatalf("get: %q %v", got, err)
	}
	if err := db.Put([]byte("k"), []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.Get([]byte("k")); string(got) != "v2" {
		t.Fatalf("overwrite failed: %q", got)
	}
	if err := db.Batch([]Op{{Key: []byte("k")}}); err != nil { // delete
		t.Fatal(err)
	}
	if _, err := db.Get([]byte("k")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after del, got %v", err)
	}
}

func TestReaderCheck(t *testing.T) {
	env := openTestEnv(t, "readers")
	db, _ := env.OpenDB("test")
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	n, err := env.ReaderCheck()
	if err != nil {
		t.Fatalf("reader_check: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 stale readers on clean env, got %d", n)
	}
}

func TestNamedDBs(t *testing.T) {
	env := openTestEnv(t, "named")
	a, _ := env.OpenDB("a")
	b, _ := env.OpenDB("b")
	if err := a.Put([]byte{1}, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := b.Put([]byte{1}, []byte("bee")); err != nil {
		t.Fatal(err)
	}
	if v, _ := a.Get([]byte{1}); string(v) != "one" {
		t.Fatalf("a[1]=%q", v)
	}
	if v, _ := b.Get([]byte{1}); string(v) != "bee" {
		t.Fatalf("b[1]=%q", v)
	}
	na, _ := a.Entries()
	nb, _ := b.Entries()
	if na != 1 || nb != 1 {
		t.Fatalf("entries a=%d b=%d", na, nb)
	}
}

func TestIterFromKey(t *testing.T) {
	env := openTestEnv(t, "iter")
	db, _ := env.OpenDB("it")
	var ops []Op
	for i := 0; i < 10; i++ {
		ops = append(ops, Op{Key: []byte{byte(10 + i)}, Val: []byte{byte(i)}})
	}
	if err := db.Batch(ops); err != nil {
		t.Fatal(err)
	}
	var seen []byte
	err := db.Iter([]byte{14}, func(k, v []byte) bool {
		seen = append(seen, k[0])
		return len(seen) < 3
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(seen, []byte{14, 15, 16}) {
		t.Fatalf("iter from 14: %v", seen)
	}
	// nil from = from beginning
	seen = nil
	_ = db.Iter(nil, func(k, v []byte) bool { seen = append(seen, k[0]); return true })
	if len(seen) != 10 || seen[0] != 10 || seen[9] != 19 {
		t.Fatalf("iter all: %v", seen)
	}
}

func TestIterRaw(t *testing.T) {
	env := openTestEnv(t, "iterraw")
	db, _ := env.OpenDB("it")
	var ops []Op
	for i := 0; i < 5; i++ {
		ops = append(ops, Op{Key: []byte{byte(20 + i)}, Val: []byte{byte(i), 0xff}})
	}
	if err := db.Batch(ops); err != nil {
		t.Fatal(err)
	}
	var seen []byte
	err := db.IterRaw([]byte{21}, func(k, v []byte) bool {
		seen = append(seen, k[0])
		if len(v) != 2 || v[1] != 0xff {
			t.Fatalf("raw value malformed: %v", v)
		}
		return len(seen) < 2
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(seen, []byte{21, 22}) {
		t.Fatalf("iterRaw from 21: %v", seen)
	}
}

func TestClear(t *testing.T) {
	env := openTestEnv(t, "clear")
	db, _ := env.OpenDB("c")
	_ = db.Put([]byte{1}, []byte("x"))
	_ = db.Put([]byte{2}, []byte("x"))
	if err := db.Clear(); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.Entries(); n != 0 {
		t.Fatalf("clear left %d entries", n)
	}
}

func TestReopenPersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "persist")
	env, _ := Open(dir, false, 1<<30, 4)
	db, _ := env.OpenDB("p")
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	env.Close()

	env2, _ := Open(dir, false, 1<<30, 4)
	defer env2.Close()
	db2, err := env2.OpenDB("p")
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := db2.Get([]byte("k")); string(v) != "v" {
		t.Fatalf("persisted value: %q", v)
	}
}

func TestReadOnlyEnv(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ro")
	env, _ := Open(dir, false, 1<<30, 4)
	db, _ := env.OpenDB("yes")
	_ = db.Put([]byte("k"), []byte("v"))
	dbNo, _ := env.OpenDB("other")
	_ = dbNo.Put([]byte("k2"), []byte("v2"))
	env.Close()

	ro, err := Open(dir, true, 1<<30, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	d1, err := ro.OpenDB("yes")
	if err != nil {
		t.Fatalf("existing db on ro env: %v", err)
	}
	if _, err := ro.OpenDB("nope"); !errors.Is(err, ErrNoDB) {
		t.Fatalf("expected ErrNoDB, got %v", err)
	}
	if v, err := d1.Get([]byte("k")); err != nil || string(v) != "v" {
		t.Fatalf("ro get: %q %v", v, err)
	}
	if err := d1.Put([]byte("x"), []byte("y")); err == nil {
		t.Fatal("put on readonly env must fail")
	}
	// multiple reads in fresh txns (the per-event warden pattern)
	for i := 0; i < 50; i++ {
		if _, err := d1.Get([]byte("k")); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
	}
}

// writer env and reader env open at the same time (the warden/discernd
// pattern: one writer process, one reader process).
func TestConcurrentReadWriteEnvs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "concurrent")
	env, _ := Open(dir, false, 1<<30, 4)
	defer env.Close()
	db, _ := env.OpenDB("d")
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}

	ro, _ := Open(dir, true, 1<<30, 4)
	defer ro.Close()
	db2, err := ro.OpenDB("d")
	if err != nil {
		t.Fatal(err)
	}
	// reader sees writes as they happen
	if err := db.Put([]byte("k2"), []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if v, err := db2.Get([]byte("k2")); err != nil || string(v) != "v2" {
		t.Fatalf("reader stale: %q %v", v, err)
	}
	// iteration on ro env
	n := 0
	_ = db2.Iter(nil, func(k, v []byte) bool { n++; return true })
	if n != 2 {
		t.Fatalf("iter saw %d entries", n)
	}
}
