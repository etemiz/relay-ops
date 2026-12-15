// Package lmdb is a minimal cgo binding over liblmdb, sufficient for
// relay-ops: named sub-databases, read transactions (get / iterate from
// key) and serialized write transactions (put / del / clear / batch put).
//
// Handle semantics (per liblmdb docs): a DBI is private to its opening
// transaction until commit; abort closes it. For write environments we
// open sub-databases once in a committed write txn and reuse the handle.
// For read-only environments there are no write txns, so every operation
// re-opens the sub-database inside its own read txn (cheap: name lookup).
//
// Concurrency model: every Env has an internal mutex; all operations are
// serialized through it. warden's verdict path is single-goroutine and
// write-behind batches are small, so this is fine. Concurrent readers
// should open their own Env (LMDB supports many).
//
// Error model: ErrNotFound = missing key. ErrNoDB = sub-database does not
// exist (read-only envs), so a not-yet-created producer DB (e.g.
// discernd's) is treated as empty instead of fatal.
package lmdb

/*
#cgo LDFLAGS: -llmdb
#include <lmdb.h>
#include <stdlib.h>
#include <string.h>

static int mdb_put_raw(MDB_txn *txn, MDB_dbi dbi, void *k, size_t klen, void *v, size_t vlen) {
    MDB_val key, val;
    key.mv_data = k; key.mv_size = klen;
    val.mv_data = v; val.mv_size = vlen;
    return mdb_put(txn, dbi, &key, &val, 0);
}
static int mdb_get_raw(MDB_txn *txn, MDB_dbi dbi, void *k, size_t klen, MDB_val *val_out) {
    MDB_val key;
    key.mv_data = k; key.mv_size = klen;
    return mdb_get(txn, dbi, &key, val_out);
}
static int mdb_del_raw(MDB_txn *txn, MDB_dbi dbi, void *k, size_t klen) {
    MDB_val key;
    key.mv_data = k; key.mv_size = klen;
    return mdb_del(txn, dbi, &key, NULL);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"unsafe"
)

var (
	ErrNotFound = errors.New("lmdb: key not found")
	ErrNoDB     = errors.New("lmdb: sub-database does not exist")
)

// Env is an LMDB environment (one directory).
type Env struct {
	mu       sync.Mutex
	cenv     *C.MDB_env
	readOnly bool
}

// Op is a single mutation inside a write transaction.
type Op struct {
	Key []byte
	Val []byte // nil Val = delete
}

// DB is a handle to one sub-database.
type DB struct {
	env  *Env
	name string // "" = default (unnamed) database
	dbi  C.MDB_dbi
}

// Open creates/opens an environment at path. mapSize is the mmap size in
// bytes (not disk usage); maxDBs is the maximum number of named
// sub-databases.
func Open(path string, readOnly bool, mapSize int64, maxDBs uint) (*Env, error) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, fmt.Errorf("lmdb: mkdir: %w", err)
	}
	var cenv *C.MDB_env
	rc := C.mdb_env_create(&cenv)
	if rc != 0 {
		return nil, mkerr("mdb_env_create", rc)
	}
	rc = C.mdb_env_set_mapsize(cenv, C.size_t(mapSize))
	if rc != 0 {
		C.mdb_env_close(cenv)
		return nil, mkerr("mdb_env_set_mapsize", rc)
	}
	rc = C.mdb_env_set_maxdbs(cenv, C.MDB_dbi(maxDBs))
	if rc != 0 {
		C.mdb_env_close(cenv)
		return nil, mkerr("mdb_env_set_maxdbs", rc)
	}
	flags := C.uint(C.MDB_NOTLS)
	if readOnly {
		flags |= C.uint(C.MDB_RDONLY)
	}
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	rc = C.mdb_env_open(cenv, cpath, flags, 0o644)
	if rc != 0 {
		C.mdb_env_close(cenv)
		return nil, mkerr("mdb_env_open", rc)
	}
	return &Env{cenv: cenv, readOnly: readOnly}, nil
}

// Close closes the environment.
func (e *Env) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cenv != nil {
		C.mdb_env_close(e.cenv)
		e.cenv = nil
	}
}

// ReaderCheck clears reader-table slots owned by dead processes (killed
// readers that would otherwise pin old pages and force the writer to
// append instead of reusing). Returns the number of stale slots cleared.
func (e *Env) ReaderCheck() (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cenv == nil {
		return 0, errors.New("lmdb: env closed")
	}
	var dead C.int
	rc := C.mdb_reader_check(e.cenv, &dead)
	if rc != 0 {
		return 0, mkerr("mdb_reader_check", rc)
	}
	return int(dead), nil
}

// Sync flushes the environment to disk.
func (e *Env) Sync() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cenv == nil {
		return errors.New("lmdb: env closed")
	}
	rc := C.mdb_env_sync(e.cenv, 1)
	if rc != 0 {
		return mkerr("mdb_env_sync", rc)
	}
	return nil
}

// OpenDB opens (and creates on write envs) a named sub-database.
// name == "" selects the default database.
func (e *Env) OpenDB(name string) (*DB, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cenv == nil {
		return nil, errors.New("lmdb: env closed")
	}
	runtime.LockOSThread() // write path begins+commits a txn; see Batch
	defer runtime.UnlockOSThread()
	var txn *C.MDB_txn
	tflags := C.uint(0)
	if e.readOnly {
		tflags |= C.uint(C.MDB_RDONLY)
	}
	rc := C.mdb_txn_begin(e.cenv, nil, tflags, &txn)
	if rc != 0 {
		return nil, mkerr("mdb_txn_begin", rc)
	}
	var dbi C.MDB_dbi
	var cname *C.char
	if name != "" {
		cname = C.CString(name)
		defer C.free(unsafe.Pointer(cname))
	}
	dbflags := C.uint(0)
	if !e.readOnly {
		dbflags = C.uint(C.MDB_CREATE)
	}
	rc = C.mdb_dbi_open(txn, cname, dbflags, &dbi)
	if rc != 0 {
		C.mdb_txn_abort(txn)
		if rc == C.int(C.MDB_NOTFOUND) && e.readOnly {
			return nil, fmt.Errorf("%w: %q", ErrNoDB, name)
		}
		return nil, mkerr("mdb_dbi_open", rc)
	}
	if e.readOnly {
		// Handle closes with the aborted read txn; ops re-open per txn.
		C.mdb_txn_abort(txn)
		return &DB{env: e, name: name}, nil
	}
	rc = C.mdb_txn_commit(txn)
	if rc != 0 {
		return nil, mkerr("mdb_txn_commit", rc)
	}
	return &DB{env: e, name: name, dbi: dbi}, nil
}

// dbiForTxn returns a handle valid inside txn.
func (d *DB) dbiForTxn(txn *C.MDB_txn) (C.MDB_dbi, error) {
	if !d.env.readOnly {
		return d.dbi, nil
	}
	var dbi C.MDB_dbi
	var cname *C.char
	if d.name != "" {
		cname = C.CString(d.name)
		defer C.free(unsafe.Pointer(cname))
	}
	rc := C.mdb_dbi_open(txn, cname, 0, &dbi)
	if rc != 0 {
		if rc == C.int(C.MDB_NOTFOUND) {
			return 0, fmt.Errorf("%w: %q", ErrNoDB, d.name)
		}
		return 0, mkerr("mdb_dbi_open", rc)
	}
	return dbi, nil
}

// Get returns a copy of the value for key.
func (d *DB) Get(key []byte) ([]byte, error) {
	d.env.mu.Lock()
	defer d.env.mu.Unlock()
	var out []byte
	err := d.withRead(func(txn *C.MDB_txn, dbi C.MDB_dbi) error {
		var val C.MDB_val
		rc := C.mdb_get_raw(txn, dbi, unsafe.Pointer(&key[0]), C.size_t(len(key)), &val)
		if rc != 0 {
			if rc == C.int(C.MDB_NOTFOUND) {
				return ErrNotFound
			}
			return mkerr("mdb_get", rc)
		}
		out = C.GoBytes(unsafe.Pointer(val.mv_data), C.int(val.mv_size))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// View runs fn with the value for key inside a read transaction. The
// bytes passed to fn are only valid during the call.
func (d *DB) View(key []byte, fn func(val []byte) error) error {
	d.env.mu.Lock()
	defer d.env.mu.Unlock()
	return d.withRead(func(txn *C.MDB_txn, dbi C.MDB_dbi) error {
		var val C.MDB_val
		rc := C.mdb_get_raw(txn, dbi, unsafe.Pointer(&key[0]), C.size_t(len(key)), &val)
		if rc != 0 {
			if rc == C.int(C.MDB_NOTFOUND) {
				return ErrNotFound
			}
			return mkerr("mdb_get", rc)
		}
		return fn(C.GoBytes(unsafe.Pointer(val.mv_data), C.int(val.mv_size)))
	})
}

// LastKey returns a copy of the greatest key in the sub-database.
// ErrNotFound is returned when the database is empty.
func (d *DB) LastKey() ([]byte, error) {
	d.env.mu.Lock()
	defer d.env.mu.Unlock()
	var out []byte
	err := d.withRead(func(txn *C.MDB_txn, dbi C.MDB_dbi) error {
		var cur *C.MDB_cursor
		rc := C.mdb_cursor_open(txn, dbi, &cur)
		if rc != 0 {
			return mkerr("mdb_cursor_open", rc)
		}
		defer C.mdb_cursor_close(cur)
		var k, v C.MDB_val
		rc = C.mdb_cursor_get(cur, &k, &v, C.MDB_LAST)
		if rc != 0 {
			if rc == C.int(C.MDB_NOTFOUND) {
				return ErrNotFound
			}
			return mkerr("mdb_cursor_get", rc)
		}
		out = C.GoBytes(unsafe.Pointer(k.mv_data), C.int(k.mv_size))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Iter iterates the sub-database starting at the first key >= from
// (nil from = from the beginning). Iteration stops when fn returns
// false or at the end of the db. Keys/values are copied and safe to
// retain after the callback.
func (d *DB) Iter(from []byte, fn func(k, v []byte) bool) error {
	return d.iter(from, true, fn)
}

// IterRaw is Iter without the per-row key/value copies: the slices point
// into LMDB's mapped memory and are only valid for the duration of the
// callback. Use it for scans that only inspect a small prefix of large
// values (for example the feed prune's ts lookup).
func (d *DB) IterRaw(from []byte, fn func(k, v []byte) bool) error {
	return d.iter(from, false, fn)
}

func (d *DB) iter(from []byte, copyVals bool, fn func(k, v []byte) bool) error {
	d.env.mu.Lock()
	defer d.env.mu.Unlock()
	return d.withRead(func(txn *C.MDB_txn, dbi C.MDB_dbi) error {
		var cur *C.MDB_cursor
		rc := C.mdb_cursor_open(txn, dbi, &cur)
		if rc != 0 {
			return mkerr("mdb_cursor_open", rc)
		}
		defer C.mdb_cursor_close(cur)

		var k, v C.MDB_val
		op := C.MDB_cursor_op(C.MDB_FIRST)
		var fromBuf unsafe.Pointer
		if len(from) > 0 {
			fromBuf = C.malloc(C.size_t(len(from)))
			defer C.free(fromBuf)
			C.memcpy(fromBuf, unsafe.Pointer(&from[0]), C.size_t(len(from)))
			k.mv_data = fromBuf
			k.mv_size = C.size_t(len(from))
			op = C.MDB_SET_RANGE
		}
		for {
			rc = C.mdb_cursor_get(cur, &k, &v, op)
			if rc == C.int(C.MDB_NOTFOUND) {
				return nil
			}
			if rc != 0 {
				return mkerr("mdb_cursor_get", rc)
			}
			var kb, vb []byte
			if copyVals {
				kb = C.GoBytes(unsafe.Pointer(k.mv_data), C.int(k.mv_size))
				vb = C.GoBytes(unsafe.Pointer(v.mv_data), C.int(v.mv_size))
			} else {
				kb = unsafe.Slice((*byte)(k.mv_data), int(k.mv_size))
				vb = unsafe.Slice((*byte)(v.mv_data), int(v.mv_size))
			}
			if !fn(kb, vb) {
				return nil
			}
			op = C.MDB_NEXT
		}
	})
}

// Put writes key/val (one write txn).
func (d *DB) Put(key, val []byte) error {
	return d.Batch([]Op{{Key: key, Val: val}})
}

// Batch applies all ops in one write transaction, in order. A nil Val
// deletes the key (missing key delete is a no-op).
//
// The whole txn is pinned to one OS thread: LMDB's writer mutex is a
// ROBUST pthread mutex owned by the thread that began the txn, and
// glibc rejects unlock from any other thread with EPERM — leaving the
// mutex locked forever (every later write blocks in futex). Go may
// migrate the goroutine between cgo calls, so without LockOSThread the
// begin and commit can land on different threads. Found by the sim
// replay (2026-10-02): random stalls of warden inside mdb_txn_begin.
func (d *DB) Batch(ops []Op) error {
	if d.env.readOnly {
		return errors.New("lmdb: write on read-only environment")
	}
	d.env.mu.Lock()
	defer d.env.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var txn *C.MDB_txn
	rc := C.mdb_txn_begin(d.env.cenv, nil, 0, &txn)
	if rc != 0 {
		return mkerr("mdb_txn_begin", rc)
	}
	for _, op := range ops {
		var kp, vp unsafe.Pointer
		if len(op.Key) > 0 {
			kp = unsafe.Pointer(&op.Key[0])
		}
		if op.Val == nil {
			rc := C.mdb_del_raw(txn, d.dbi, kp, C.size_t(len(op.Key)))
			if rc != 0 && rc != C.int(C.MDB_NOTFOUND) {
				C.mdb_txn_abort(txn)
				return mkerr("mdb_del", rc)
			}
			continue
		}
		if len(op.Val) > 0 {
			vp = unsafe.Pointer(&op.Val[0])
		}
		rc := C.mdb_put_raw(txn, d.dbi, kp, C.size_t(len(op.Key)), vp, C.size_t(len(op.Val)))
		if rc != 0 {
			C.mdb_txn_abort(txn)
			return mkerr("mdb_put", rc)
		}
	}
	rc = C.mdb_txn_commit(txn)
	if rc != 0 {
		return mkerr("mdb_txn_commit", rc)
	}
	return nil
}

// Clear empties the sub-database (keeps it). Same thread-pinning as
// Batch (see there for why).
func (d *DB) Clear() error {
	if d.env.readOnly {
		return errors.New("lmdb: write on read-only environment")
	}
	d.env.mu.Lock()
	defer d.env.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var txn *C.MDB_txn
	rc := C.mdb_txn_begin(d.env.cenv, nil, 0, &txn)
	if rc != 0 {
		return mkerr("mdb_txn_begin", rc)
	}
	rc = C.mdb_drop(txn, d.dbi, 0)
	if rc != 0 {
		C.mdb_txn_abort(txn)
		return mkerr("mdb_drop", rc)
	}
	rc = C.mdb_txn_commit(txn)
	if rc != 0 {
		return mkerr("mdb_txn_commit", rc)
	}
	return nil
}

// Entries returns the number of entries in the sub-database.
func (d *DB) Entries() (uint64, error) {
	d.env.mu.Lock()
	defer d.env.mu.Unlock()
	var n uint64
	err := d.withRead(func(txn *C.MDB_txn, dbi C.MDB_dbi) error {
		var st C.MDB_stat
		rc := C.mdb_stat(txn, dbi, &st)
		if rc != 0 {
			return mkerr("mdb_stat", rc)
		}
		n = uint64(st.ms_entries)
		return nil
	})
	return n, err
}

// withRead runs fn inside a read txn with a valid dbi handle.
// Caller must hold env.mu.
func (d *DB) withRead(fn func(txn *C.MDB_txn, dbi C.MDB_dbi) error) error {
	if d.env.cenv == nil {
		return errors.New("lmdb: env closed")
	}
	var txn *C.MDB_txn
	rc := C.mdb_txn_begin(d.env.cenv, nil, C.MDB_RDONLY, &txn)
	if rc != 0 {
		return mkerr("mdb_txn_begin", rc)
	}
	dbi, err := d.dbiForTxn(txn)
	if err == nil {
		err = fn(txn, dbi)
	}
	C.mdb_txn_abort(txn) // read txns are aborted, never committed
	return err
}

func mkerr(what string, rc C.int) error {
	return fmt.Errorf("lmdb: %s: %s (%d)", what, C.GoString(C.mdb_strerror(rc)), int(rc))
}
