package main

import (
	"testing"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

func openTestWeek(t *testing.T, floor int64, cap int, now time.Time) (*weeklyQuota, *lmdb.Env, func()) {
	t.Helper()
	dir := t.TempDir()
	env, err := lmdb.Open(dir, false, 1<<30, 8)
	if err != nil {
		t.Fatal(err)
	}
	q, err := openWeekly(env, floor, cap, now)
	if err != nil {
		env.Close()
		t.Fatal(err)
	}
	return q, env, func() { env.Close() }
}

func dayAt(base time.Time, n int64) time.Time {
	return base.Add(time.Duration(n) * 24 * time.Hour)
}

func TestWeeklyRollingWindow(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	q, _, done := openTestWeek(t, 0, 1000, base)
	defer done()

	if s, ok := q.Inc("a", 100, 100, dayAt(base, 0)); !ok || s != 100 {
		t.Fatalf("day0: sum=%d tracked=%v", s, ok)
	}
	if s, _ := q.Inc("a", 50, 150, dayAt(base, 0)); s != 150 {
		t.Fatalf("day0 second: sum=%d", s)
	}
	if s, _ := q.Inc("a", 200, 200, dayAt(base, 1)); s != 350 {
		t.Fatalf("day1: sum=%d want 350", s)
	}
	// Day 7 reuses day0's slot; the 150 from day0 must roll out.
	if s, _ := q.Inc("a", 10, 10, dayAt(base, 7)); s != 210 {
		t.Fatalf("day7: sum=%d want 210", s)
	}
}

func TestWeeklyPromotionFloorSeed(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	q, _, done := openTestWeek(t, 500, 1000, base)
	defer done()

	if _, ok := q.Inc("b", 100, 100, base); ok {
		t.Fatal("below floor must not be tracked")
	}
	// Cross the floor: seed with today's spend (500), do not double-add.
	if s, ok := q.Inc("b", 400, 500, base); !ok || s != 500 {
		t.Fatalf("promotion: sum=%d tracked=%v want 500 true", s, ok)
	}
	if s, _ := q.Inc("b", 10, 510, base); s != 510 {
		t.Fatalf("after promotion: sum=%d want 510", s)
	}
}

func TestWeeklyCap(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	q, _, done := openTestWeek(t, 0, 2, base)
	defer done()

	q.Inc("a", 1, 1, base)
	q.Inc("b", 1, 1, base)
	if _, ok := q.Inc("c", 1, 1, base); ok {
		t.Fatal("cap must reject new promotions")
	}
}

func TestWeeklyPersistAndReload(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	dir := t.TempDir()
	env, err := lmdb.Open(dir, false, 1<<30, 8)
	if err != nil {
		t.Fatal(err)
	}
	q, err := openWeekly(env, 0, 1000, base)
	if err != nil {
		t.Fatal(err)
	}
	q.Inc("a", 100, 100, base)
	q.Inc("a", 50, 150, base)
	q.Flush()
	env.Close()

	env2, err := lmdb.Open(dir, false, 1<<30, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer env2.Close()
	q2, err := openWeekly(env2, 0, 1000, base)
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := q2.Inc("a", 0, 0, base); !ok || s != 150 {
		t.Fatalf("reload: sum=%d tracked=%v want 150 true", s, ok)
	}
	if n := q2.Tracked(); n != 1 {
		t.Fatalf("tracked after reload=%d want 1", n)
	}
}

func TestWeeklyPruneExpires(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	q, _, done := openTestWeek(t, 0, 1000, base)
	defer done()

	q.Inc("a", 10, 10, base)
	if n := q.Tracked(); n != 1 {
		t.Fatalf("tracked=%d", n)
	}
	q.Prune(dayAt(base, 6))
	if n := q.Tracked(); n != 1 {
		t.Fatalf("pruned inside window: %d", n)
	}
	q.Prune(dayAt(base, 7))
	if n := q.Tracked(); n != 0 {
		t.Fatalf("tracked after expiry=%d want 0", n)
	}
}
