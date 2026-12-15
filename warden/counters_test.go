package main

import (
	"testing"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

func TestCountersRolloverClearsCurAndPersists(t *testing.T) {
	dir := t.TempDir()
	env, err := lmdb.Open(dir, false, 1<<30, 8)
	if err != nil {
		t.Fatal(err)
	}
	boot := time.Unix(1_800_000_000, 0)
	c, err := openCounters(env, "ipday", time.Hour, boot)
	if err != nil {
		t.Fatal(err)
	}
	c.Inc("1.2.3.4", 5)
	c.Flush()
	if n, _ := c.cur.Entries(); n != 1 {
		t.Fatalf("cur before rollover=%d want 1", n)
	}

	// Simulate a stale key left in cur from an old window (the historical
	// bug: keys never removed from the current bucket).
	var v [8]byte
	if err := c.cur.Put([]byte("9.9.9.9"), v[:]); err != nil {
		t.Fatal(err)
	}

	if !c.MaybeRollover(boot.Add(time.Hour + time.Second)) {
		t.Fatal("rollover did not fire")
	}
	if n, _ := c.cur.Entries(); n != 0 {
		t.Fatalf("cur after rollover=%d want 0 (stale keys must be cleared)", n)
	}
	if n, _ := c.prev.Entries(); n != 1 {
		t.Fatalf("prev after rollover=%d want 1", n)
	}
	if got := c.Spent("1.2.3.4"); got != 5 {
		t.Fatalf("spent after rollover=%d want 5", got)
	}
	if got := c.Spent("9.9.9.9"); got != 0 {
		t.Fatalf("stale key leaked into spent: %d", got)
	}
	env.Close()

	// Reload: Spent must survive, and stale cur keys must not resurrect.
	env2, err := lmdb.Open(dir, false, 1<<30, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer env2.Close()
	c2, err := openCounters(env2, "ipday", time.Hour, boot)
	if err != nil {
		t.Fatal(err)
	}
	if got := c2.Spent("1.2.3.4"); got != 5 {
		t.Fatalf("reloaded spent=%d want 5", got)
	}
}
