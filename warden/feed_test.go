package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func newTestFeed(t *testing.T) *feedWriter {
	t.Helper()
	f, err := openFeed(filepath.Join(t.TempDir(), "feed.mdb"), 1<<30, 1000, 128*1024, true, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	return f
}

func feedPut(t *testing.T, f *feedWriter, ts int64) {
	t.Helper()
	ev := &eventFields{ID: fmt.Sprintf("%064x", ts), Pubkey: pkHex(1), Kind: 1}
	f.Write("accept", "", ev, "1.2.3.4", json.RawMessage(`{"id":"x"}`), time.Unix(ts, 0), nil)
	f.Flush()
}

func feedTsSet(t *testing.T, f *feedWriter) map[int64]bool {
	t.Helper()
	out := map[int64]bool{}
	if err := f.db.Iter(nil, func(k, v []byte) bool {
		var row feedRow
		if err := json.Unmarshal(v, &row); err != nil {
			t.Fatal(err)
		}
		out[row.Ts] = true
		return true
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFeedRawEventSelection(t *testing.T) {
	f, err := openFeed(filepath.Join(t.TempDir(), "feed.mdb"), 1<<30, 1000, 128*1024, true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	raw := json.RawMessage(`{"id":"x","kind":1,"content":"hello"}`)
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		name      string
		verdict   string
		reason    string
		kind      int64
		wantEvent bool
	}{
		{"accept-persistent", "accept", "", 1, true},
		{"accept-daily-warn", "accept", "daily-warn", 0, true},
		{"accept-ephemeral", "accept", "", 20001, false},
		{"reject-plain", "reject", "ladder-reject", 1, false},
		{"shadow-plain", "shadow", "similar-shadow", 1, false},
		{"shadow-barzakh", "shadow", "barzakh", 42, true},
		{"reject-barzakh-score", "reject", "barzakh-score", 42, true},
		{"shadow-strike", "shadow", "strike", 1, true},
		{"shadow-force", "shadow", "adj-force-shadow", 1, true},
		{"reject-1984", "reject", "ladder-reject", 1984, true},
		{"shadow-ephemeral-strike", "shadow", "strike", 20001, true},
	}
	for i, c := range cases {
		ev := &eventFields{ID: fmt.Sprintf("%064x", i+1), Pubkey: pkHex(1), Kind: c.kind}
		f.Write(c.verdict, c.reason, ev, "1.2.3.4", raw, now.Add(time.Duration(i)*time.Second), &traceData{})
	}
	f.Flush()
	seen := 0
	if err := f.db.Iter(nil, func(k, v []byte) bool {
		var row feedRow
		if err := json.Unmarshal(v, &row); err != nil {
			t.Fatal(err)
		}
		idx := int(row.Seq) - 1
		if idx < 0 || idx >= len(cases) {
			t.Fatalf("unexpected seq %d", row.Seq)
		}
		c := cases[idx]
		gotEvent := len(row.Event) > 0 && string(row.Event) != "null"
		if gotEvent != c.wantEvent {
			t.Errorf("%s: event present=%v want %v", c.name, gotEvent, c.wantEvent)
		}
		if rawHasEventField(v) != c.wantEvent {
			t.Errorf("%s: JSON event field present=%v want %v", c.name, rawHasEventField(v), c.wantEvent)
		}
		if row.Trace == nil {
			t.Errorf("%s: trace should be preserved", c.name)
		}
		if row.Reason != c.reason || row.Verdict != c.verdict || row.Kind != c.kind || row.IP != "1.2.3.4" {
			t.Errorf("%s: metadata changed: %+v", c.name, row)
		}
		seen++
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if seen != len(cases) {
		t.Fatalf("saw %d rows, want %d", seen, len(cases))
	}
}

func rawHasEventField(v []byte) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(v, &m); err != nil {
		return false
	}
	_, ok := m["event"]
	return ok
}

func TestFeedRowTs(t *testing.T) {
	cases := []struct {
		in string
		ts int64
		ok bool
	}{
		{`{"seq":1,"ts":1793457727,"verdict":"accept"}`, 1793457727, true},
		{`{"seq":1,"ts":-5,"verdict":"accept"}`, -5, true},
		{`{"seq":1,"ts": 123}`, 123, true},
		{`not json`, 0, false},
	}
	for _, c := range cases {
		got, ok := feedRowTs([]byte(c.in))
		if ok != c.ok || got != c.ts {
			t.Fatalf("feedRowTs(%q) = %d,%v want %d,%v", c.in, got, ok, c.ts, c.ok)
		}
	}
}

func TestFeedPruneChunked(t *testing.T) {
	f := newTestFeed(t)
	base := int64(1_800_000_000)
	for i := 0; i < 10; i++ {
		feedPut(t, f, base+int64(i)*60)
	}
	cutoff := time.Unix(base+5*60, 0)
	deadline := time.Now().Add(time.Second)
	total := 0
	more := true
	for i := 0; i < 10 && more; i++ {
		n, _, m := f.Prune(cutoff, 3, deadline)
		if n > 3 {
			t.Fatalf("chunk deleted %d > cap 3", n)
		}
		total += n
		more = m
	}
	if total != 5 {
		t.Fatalf("deleted %d rows, want 5", total)
	}
	if n, _ := f.db.Entries(); n != 5 {
		t.Fatalf("entries left %d, want 5", n)
	}
	for ts := range feedTsSet(t, f) {
		if ts < cutoff.Unix() {
			t.Fatalf("young-cutoff row survived: ts=%d cutoff=%d", ts, cutoff.Unix())
		}
	}
}

func TestFeedPruneAllAndPersistWatermark(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "feed.mdb")
	f, err := openFeed(dir, 1<<30, 1000, 128*1024, true, false)
	if err != nil {
		t.Fatal(err)
	}
	base := int64(1_800_000_000)
	for i := 0; i < 5; i++ {
		feedPut(t, f, base+int64(i))
	}
	n, last, more := f.Prune(time.Unix(base+100, 0), 100, time.Now().Add(time.Second))
	if n != 5 || more {
		t.Fatalf("prune all: n=%d more=%v", n, more)
	}
	if entries, _ := f.db.Entries(); entries != 0 {
		t.Fatalf("entries left %d", entries)
	}
	want := last + 1
	f.Close()

	f2, err := openFeed(dir, 1<<30, 1000, 128*1024, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if f2.prunedTo != want {
		t.Fatalf("watermark restored %d want %d", f2.prunedTo, want)
	}
}

func TestFeedPruneConcurrentWrite(t *testing.T) {
	f := newTestFeed(t)
	base := time.Now().Add(-48 * time.Hour).Unix()
	for i := 0; i < 50; i++ {
		feedPut(t, f, base+int64(i))
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				f.Prune(time.Now().Add(-time.Hour), 7, time.Now().Add(20*time.Millisecond))
				time.Sleep(time.Millisecond)
			}
		}
	}()
	for i := 0; i < 200; i++ {
		feedPut(t, f, time.Now().Unix())
	}
	close(stop)
	<-done
	f.Prune(time.Now().Add(-time.Hour), 1000, time.Now().Add(time.Second))
	if n, _ := f.db.Entries(); n != 200 {
		t.Fatalf("concurrent prune left %d rows, want 200", n)
	}
}

func TestFeedSeqRecoversFromRowsAfterStaleMeta(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "feed.mdb")
	f, err := openFeed(dir, 1<<30, 1000, 128*1024, true, false)
	if err != nil {
		t.Fatal(err)
	}
	base := int64(1_800_000_000)
	for i := 0; i < 3; i++ {
		feedPut(t, f, base+int64(i))
	}
	if f.seq != 3 {
		t.Fatalf("seq=%d want 3", f.seq)
	}
	// Simulate a crash between the last row write and the 5s seq flush:
	// the meta key says 1 while rows 1..3 are already committed.
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], 1)
	if err := f.meta.Put([]byte("seq"), buf[:]); err != nil {
		t.Fatal(err)
	}
	if err := f.env.Sync(); err != nil {
		t.Fatal(err)
	}
	f.env.Close()
	f.env = nil

	f2, err := openFeed(dir, 1<<30, 1000, 128*1024, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if f2.seq != 3 {
		t.Fatalf("recovered seq=%d want 3 (stale meta must not win)", f2.seq)
	}
	feedPut(t, f2, base+3)
	if n, _ := f2.db.Entries(); n != 4 {
		t.Fatalf("entries=%d want 4 (row must not overwrite)", n)
	}
}

func TestFeedPersistSeqTracksFlushedOnly(t *testing.T) {
	f := newTestFeed(t)
	raw := json.RawMessage(`{"id":"x"}`)
	ev := func(i int) *eventFields {
		return &eventFields{ID: fmt.Sprintf("%064x", i), Pubkey: pkHex(1), Kind: 1}
	}

	f.Write("accept", "", ev(1), "1.2.3.4", raw, time.Unix(1_800_000_000, 0), nil)
	f.Flush()
	f.Write("accept", "", ev(2), "1.2.3.4", raw, time.Unix(1_800_000_001, 0), nil)
	f.PersistSeq()

	read := func() uint64 {
		t.Helper()
		v, err := f.meta.Get([]byte("seq"))
		if err != nil {
			t.Fatal(err)
		}
		if len(v) != 8 {
			t.Fatalf("meta seq len=%d", len(v))
		}
		return binary.LittleEndian.Uint64(v)
	}
	if got := read(); got != 1 {
		t.Fatalf("persisted seq=%d want 1 (row 2 still pending)", got)
	}
	f.Flush()
	f.PersistSeq()
	if got := read(); got != 2 {
		t.Fatalf("persisted seq=%d want 2 after flush", got)
	}
}

func TestFeedConcurrentWriteFlush(t *testing.T) {
	f := newTestFeed(t)
	const n = 200
	done := make(chan struct{})
	go func() {
		defer close(done)
		raw := json.RawMessage(`{}`)
		for i := 0; i < n; i++ {
			ev := &eventFields{ID: fmt.Sprintf("%064x", i), Pubkey: pkHex(1), Kind: 1}
			f.Write("accept", "", ev, "1.2.3.4", raw, time.Unix(1_800_000_000+int64(i), 0), nil)
		}
	}()
	for i := 0; i < 20; i++ {
		f.Flush()
		time.Sleep(time.Millisecond)
	}
	<-done
	f.Flush()
	if entries, err := f.db.Entries(); err != nil {
		t.Fatal(err)
	} else if entries != n {
		t.Fatalf("entries=%d want %d", entries, n)
	}
	if f.flushedSeq != f.seq {
		t.Fatalf("flushedSeq=%d seq=%d", f.flushedSeq, f.seq)
	}
}

func TestFeedConcurrentWritePruneReaderCheck(t *testing.T) {
	f := newTestFeed(t)
	base := int64(1_800_000_000)
	raw := json.RawMessage(`{}`)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			ev := &eventFields{ID: fmt.Sprintf("%064x", i), Pubkey: pkHex(1), Kind: 1}
			f.Write("accept", "", ev, "1.2.3.4", raw, time.Unix(base+int64(i), 0), nil)
		}
	}()
	cutoff := time.Unix(base, 0)
	for i := 0; i < 5; i++ {
		f.Prune(cutoff, 10, time.Now().Add(100*time.Millisecond))
		f.ReaderCheck()
		f.Flush()
		time.Sleep(time.Millisecond)
	}
	<-done
	f.Flush()
}
