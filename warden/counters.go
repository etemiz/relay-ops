package main

// LMDB-backed weighted event counters with the legacy rollover
// semantics:
//
//   - per-npub store: "cur" + "prev" maps; weekly rollover turns cur
//     into prev and clears cur. spent = cur + prev (~14-day window).
//   - per-IP store: same with hourly rollover (~2h window).
//
// Like the legacy policy, the rollover timer restarts with the process:
// boot always sets nextReset = now + resetEvery.
//
// Writes are batched (write-behind) instead of the legacy per-event
// synchronous LMDB write. Dirty keys are flushed by the maintenance
// tick; shutdown flushes everything. Boot loads both maps into RAM.
//
// On any LMDB error the counters keep counting in RAM (fail-open with
// alert): limits stay enforced for this session, persistence is lost.

import (
	"encoding/binary"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

type counters struct {
	mu   sync.Mutex
	env  *lmdb.Env
	cur  *lmdb.DB
	prev *lmdb.DB

	curM  map[string]int64
	prevM map[string]int64
	dirty map[string]struct{}

	resetEvery time.Duration
	nextReset  time.Time

	name string // "pubk" or "ip", for logs
}

func openCounters(env *lmdb.Env, name string, resetEvery time.Duration, bootNow time.Time) (*counters, error) {
	c := &counters{
		env:        env,
		curM:       make(map[string]int64),
		prevM:      make(map[string]int64),
		dirty:      make(map[string]struct{}),
		resetEvery: resetEvery,
		nextReset:  bootNow.Add(resetEvery),
		name:       name,
	}
	var err error
	if c.cur, err = env.OpenDB(name + "_cur"); err != nil {
		return nil, err
	}
	if c.prev, err = env.OpenDB(name + "_prev"); err != nil {
		return nil, err
	}
	if err := c.load(); err != nil {
		return nil, fmt.Errorf("%s counters load: %w", name, err)
	}
	return c, nil
}

func (c *counters) load() error {
	if err := c.cur.Iter(nil, func(k, v []byte) bool {
		c.curM[string(k)] = int64(binary.LittleEndian.Uint64(v))
		return true
	}); err != nil {
		return err
	}
	return c.prev.Iter(nil, func(k, v []byte) bool {
		c.prevM[string(k)] = int64(binary.LittleEndian.Uint64(v))
		return true
	})
}

// Inc adds n to key's current counter and marks it dirty.
func (c *counters) Inc(key string, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.curM[key] += n
	c.dirty[key] = struct{}{}
}

// Spent returns cur+prev for key.
func (c *counters) Spent(key string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.curM[key] + c.prevM[key]
}

// Today returns only the current (pre-rollover) bucket for key. Used to
// seed a promoted weekly entry without counting the previous window twice.
func (c *counters) Today(key string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.curM[key]
}

// MaybeRollover moves cur -> prev and resets cur when the window fires.
// Returns true if a rollover happened.
func (c *counters) MaybeRollover(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Before(c.nextReset) {
		return false
	}
	ops := make([]lmdb.Op, 0, len(c.curM)+len(c.prevM))
	for k := range c.prevM { // old prev is dropped, like the legacy db.clear()
		ops = append(ops, lmdb.Op{Key: []byte(k)})
	}
	var buf [8]byte
	for k, v := range c.curM {
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		kb := append([]byte(nil), k...)
		ops = append(ops, lmdb.Op{Key: kb, Val: append([]byte(nil), buf[:]...)})
	}
	if err := c.prev.Batch(ops); err != nil {
		stderrAlert("counters-"+c.name, "rollover batch: "+err.Error())
		// in-memory rollover still happens: limits must keep moving
	}
	// Empty the on-disk current bucket. Deleting only the keys in curM
	// would leave older stale keys in the DB forever; that is exactly the
	// bug that let ip_cur grow to the union of every IP ever seen and
	// inflated Spent on restart. mdb_drop is O(1).
	if err := c.cur.Clear(); err != nil {
		stderrAlert("counters-"+c.name, "rollover clear cur: "+err.Error())
	}
	c.prevM = c.curM
	c.curM = make(map[string]int64)
	c.dirty = make(map[string]struct{})
	c.nextReset = now.Add(c.resetEvery)
	fmt.Fprintf(os.Stderr, "warden: %s counters rolled over (%d keys carried to prev)\n", c.name, len(c.prevM))
	return true
}

// Flush writes all dirty current counters to LMDB (write-behind).
func (c *counters) Flush() {
	c.mu.Lock()
	if len(c.dirty) == 0 {
		c.mu.Unlock()
		return
	}
	ops := make([]lmdb.Op, 0, len(c.dirty))
	var buf [8]byte
	for k := range c.dirty {
		binary.LittleEndian.PutUint64(buf[:], uint64(c.curM[k]))
		ops = append(ops, lmdb.Op{Key: append([]byte(nil), k...), Val: append([]byte(nil), buf[:]...)})
	}
	c.dirty = make(map[string]struct{})
	c.mu.Unlock()

	if err := c.cur.Batch(ops); err != nil {
		stderrAlert("counters-"+c.name, "flush batch: "+err.Error())
	}
}
