package main

// Feed: warden-owned append-only LMDB that comp2 (discernd) tails.
//
// Row layout (key = 8-byte BE seq, monotonic):
//   {"seq":N,"ts":unix,"verdict":"accept|reject|shadow","reason":"...",
//    "kind":K,"pubkey":"<hex>","ip":"<src>","id":"<event id>",
//    "event":{...raw event, omitted when no consumer needs it...},
//    "trace":{...decision record when [feed] trace = true...}}
//
// Raw-event policy (261226): keep the full event only for accepted
// persistent events, kind 1984, barzakh* rows and force-rescore rows
// (strike / adj-force-shadow). Accepted ephemeral (20000-29999) and plain
// reject/shadow rows keep metadata + trace only.
//
// trace = the numbers each pipeline stage saw when it made its call
// (wot score, adj tuples, penalty breakdown, ladder spent/lim, LSH
// similar count, barzakh gate values, machine/eph window counts) —
// the calibration dataset for post-hoc LLM audits ("which decisions
// and numbers made it decide that way").
//
// Write policy per the design decision (all verdicts, flood-downsampled):
//   - accept rows: always written (comp2 scores these; strfry stores
//     them anyway, but the feed carries the source IP which strfry's DB
//     does not).
//   - reject/shadow rows: the first RejectRowsPerKey per key (npub OR
//     ip) per 5-min window; beyond that they are dropped (a flooded key
//     would otherwise write unbounded rows).
//   - valve shadows: never written (pure flood, comp2 has nothing to
//     learn from them; the flood log records the IPs instead).
//
// Pruning: rows older than PruneH are deleted by the maintenance tick
// (seq order matches time order closely enough; scan advances a
// watermark so old rows are visited exactly once).

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

const (
	// Prune runs in a background goroutine in small chunks so event
	// writes only wait for one bounded LMDB transaction at a time.
	feedPruneChunk      = 4096
	feedPruneInterval   = 30 * time.Second
	feedPruneTickBudget = 5 * time.Second
	feedPruneMaxRows    = 131072

	// Write-behind feed: rows accumulate in RAM and are committed in one
	// LMDB batch by the maintenance tick (like counters). The caps force
	// an in-line flush so a burst cannot grow the queue without bound.
	feedPendingMaxRows  = 4096
	feedPendingMaxBytes = 16 << 20
)

type feedWriter struct {
	mu   sync.Mutex
	dbMu sync.Mutex // serializes LMDB writes (flush batches, prune, meta)

	env  *lmdb.Env
	db   *lmdb.DB
	meta *lmdb.DB

	seq        uint64
	flushedSeq uint64 // last seq whose row is committed to LMDB
	prunedTo   uint64 // exclusive watermark: all seq < prunedTo are pruned
	maxEvent   int

	// reject/shadow downsample state: key -> {windowStart, written}
	window     map[string]*feedWin
	winSec     int64
	rowsPerKey int64

	// write-behind queue: rows committed in one batch by Flush(). Kept
	// under f.mu so pruning and flushing see a consistent seq order.
	pending        []lmdb.Op
	pendingBytes   int
	pendingLastSeq uint64
	flushMu        sync.Mutex // serializes swap+commit so batches stay seq-ordered

	enabled bool
	trace   bool
	dropped uint64
}

type feedWin struct {
	start   int64
	written int64
}

func openFeed(dir string, mapSize int64, rowsPerKey int64, maxEvent int, enabled, trace bool) (*feedWriter, error) {
	f := &feedWriter{
		window:     make(map[string]*feedWin),
		winSec:     300,
		rowsPerKey: rowsPerKey,
		maxEvent:   maxEvent,
		enabled:    enabled,
		trace:      trace,
	}
	if !enabled {
		return f, nil
	}
	env, err := lmdb.Open(dir, false, mapSize, 8)
	if err != nil {
		return nil, err
	}
	f.env = env
	if f.db, err = env.OpenDB("feed"); err != nil {
		return nil, err
	}
	if f.meta, err = env.OpenDB("meta"); err != nil {
		return nil, err
	}
	// restore seq + prune watermark
	if v, err := f.meta.Get([]byte("seq")); err == nil && len(v) == 8 {
		f.seq = binary.LittleEndian.Uint64(v)
	}
	if v, err := f.meta.Get([]byte("pruned_to")); err == nil && len(v) == 8 {
		f.prunedTo = binary.LittleEndian.Uint64(v)
	}
	// The seq meta key is only flushed every 5s / on clean close, so a
	// SIGKILL or OOM can leave it behind the rows already committed.
	// Resuming from that stale value would reuse keys and silently
	// overwrite rows discernd already consumed. Recover the true high
	// water mark from the database itself.
	if k, err := f.db.LastKey(); err == nil && len(k) == 8 {
		if last := binary.BigEndian.Uint64(k); last > f.seq {
			f.seq = last
		}
	}
	// pruned_to is exclusive: starting below it would write rows the
	// pruner never revisits, so never resume beneath the watermark.
	if f.prunedTo > f.seq {
		f.seq = f.prunedTo
	}
	f.flushedSeq = f.seq
	return f, nil
}

type feedRow struct {
	Seq     uint64          `json:"seq"`
	Ts      int64           `json:"ts"`
	Verdict string          `json:"verdict"`
	Reason  string          `json:"reason"`
	Kind    int64           `json:"kind"`
	Pubkey  string          `json:"pubkey"`
	IP      string          `json:"ip"`
	ID      string          `json:"id"`
	Event   json.RawMessage `json:"event,omitempty"`
	Trace   *traceData      `json:"trace,omitempty"`
}

// feedNeedsRawEvent reports whether the full raw event JSON is needed by a
// consumer. discernd only reads raw events for accepted persistent events,
// kind-1984 reports, barzakh rows and force-rescore rows (strike /
// adj-force-shadow); its ev_pubk map is rebuilt from top-level row metadata
// when event is omitted. Accepted ephemeral kinds (20000-29999) are kept in
// strfry's RAM store and ignored by discernd, so their raw payload is omitted.
func feedNeedsRawEvent(verdict, reason string, ev *eventFields) bool {
	if ev.Kind == 1984 {
		return true
	}
	if strings.HasPrefix(reason, "barzakh") || reason == "adj-force-shadow" || reason == "strike" {
		return true
	}
	if verdict == "accept" && !(ev.Kind >= 20000 && ev.Kind < 30000) {
		return true
	}
	return false
}

// Write appends a row for a decided event. verdict: "accept" (always
// written), "reject" or "shadow" (downsampled per key per window).
// rawEvent is the original event JSON from the plugin line. tr is the
// per-event decision trace (nil rows mean [feed] trace = false).
func (f *feedWriter) Write(verdict, reason string, ev *eventFields, ip string, rawEvent json.RawMessage, now time.Time, tr *traceData) {
	if !f.enabled {
		return
	}
	overCap := false
	func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.env == nil {
			return
		}
		if !f.trace {
			tr = nil
		}
		if len(rawEvent) > f.maxEvent {
			rawEvent = json.RawMessage(`{}`) // oversized: keep the row, drop the payload
		}
		if !feedNeedsRawEvent(verdict, reason, ev) {
			rawEvent = nil // metadata + trace only; discernd does not need it
		}

		if verdict != "accept" {
			key := ev.Pubkey + "|" + ip // per-npub AND per-ip bucket
			w, ok := f.window[key]
			if !ok || now.Unix()-w.start >= f.winSec {
				w = &feedWin{start: now.Unix()}
				f.window[key] = w
				if len(f.window) > 100_000 {
					f.window = make(map[string]*feedWin)
				}
			}
			if w.written >= f.rowsPerKey {
				f.dropped++
				return
			}
			w.written++
		}

		f.seq++
		row := feedRow{
			Seq:     f.seq,
			Ts:      now.Unix(),
			Verdict: verdict,
			Reason:  reason,
			Kind:    ev.Kind,
			Pubkey:  ev.Pubkey,
			IP:      ip,
			ID:      ev.ID,
			Event:   rawEvent,
			Trace:   tr,
		}
		val, err := json.Marshal(row)
		if err != nil {
			stderrAlert("feed-marshal", err.Error())
			return
		}
		var key [8]byte
		binary.BigEndian.PutUint64(key[:], row.Seq)
		k := append([]byte(nil), key[:]...)
		f.pending = append(f.pending, lmdb.Op{Key: k, Val: val})
		f.pendingBytes += len(k) + len(val)
		f.pendingLastSeq = row.Seq
		overCap = len(f.pending) >= feedPendingMaxRows || f.pendingBytes >= feedPendingMaxBytes
	}()
	// Last-resort backpressure: the normal flusher drains far below this
	// cap, so only an extreme burst reaches the synchronous path.
	if overCap {
		f.Flush()
	}
}

// Flush swaps the pending write-behind queue and commits it in one LMDB
// batch. Normal callers are the background feed flusher and Close; the
// event loop only reaches this via the pending-cap backpressure path.
// A failed commit drops the batch with an alert (fail-loud: a lost feed
// row is reported, never silently stuck in RAM).
func (f *feedWriter) Flush() {
	if !f.enabled {
		return
	}
	t0 := time.Now()
	f.flushMu.Lock()
	defer f.flushMu.Unlock()
	f.mu.Lock()
	ops := f.pending
	last := f.pendingLastSeq
	f.pending = nil
	f.pendingBytes = 0
	f.pendingLastSeq = 0
	lockWait := time.Since(t0)
	f.mu.Unlock()
	if len(ops) == 0 {
		return
	}
	dbStart := time.Now()
	f.dbMu.Lock()
	err := f.db.Batch(ops)
	f.dbMu.Unlock()
	dbWait := time.Since(dbStart)
	if err != nil {
		stderrAlert("feed-flush", err.Error())
	} else if last > 0 {
		f.mu.Lock()
		if last > f.flushedSeq {
			f.flushedSeq = last
		}
		f.mu.Unlock()
	}
	if d := time.Since(t0); d >= time.Second {
		fmt.Fprintf(os.Stderr, "warden: feed flush slow lockwait=%s commit=%s total=%s rows=%d\n",
			lockWait.Round(time.Millisecond), dbWait.Round(time.Millisecond),
			d.Round(time.Millisecond), len(ops))
	}
}

// feedRowTs returns the row's ts without decoding the whole value. Feed
// values start with {"seq":N,"ts":T,...}, so the first "ts": is the row
// timestamp. Fall back to json.Unmarshal for anything unexpected.
func feedRowTs(v []byte) (int64, bool) {
	prefix := v
	if len(prefix) > 128 {
		prefix = prefix[:128]
	}
	if i := bytes.Index(prefix, []byte(`"ts":`)); i >= 0 {
		j := i + len(`"ts":`)
		k := j
		if k < len(prefix) && prefix[k] == '-' {
			k++
		}
		start := k
		for k < len(prefix) && prefix[k] >= '0' && prefix[k] <= '9' {
			k++
		}
		if k > start {
			if n, err := strconv.ParseInt(string(prefix[j:k]), 10, 64); err == nil {
				return n, true
			}
		}
	}
	var row struct {
		Ts int64 `json:"ts"`
	}
	if err := json.Unmarshal(v, &row); err == nil {
		return row.Ts, true
	}
	return 0, false
}

// Prune deletes rows older than cutoff in bounded chunks. It is called
// from a background goroutine, so every chunk releases the feed lock
// and the LMDB writer briefly between commits. maxRows/time budget cap
// one wake; if more eligible rows remain, the next wake continues from
// the persisted pruned_to watermark.
func (f *feedWriter) Prune(cutoff time.Time, maxRows int, deadline time.Time) (deleted int, lastSeq uint64, more bool) {
	if !f.enabled || maxRows <= 0 {
		return
	}
	started := time.Now()
	cutoffUnix := cutoff.Unix()
	for {
		if deleted >= maxRows {
			more = true
			break
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			more = true
			break
		}
		limit := feedPruneChunk
		if remain := maxRows - deleted; remain < limit {
			limit = remain
		}
		n, last, hasMore, err := f.pruneChunk(cutoffUnix, limit)
		if err != nil {
			stderrAlert("feed-prune", err.Error())
			break
		}
		if n == 0 {
			more = false
			break
		}
		deleted += n
		lastSeq = last
		more = hasMore
		if !hasMore {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if deleted > 0 {
		fmt.Fprintf(os.Stderr, "warden: feed pruned %d rows in %s (seq<=%d, more=%v)\n",
			deleted, time.Since(started).Round(time.Millisecond), lastSeq, more)
	}
	return
}

// pruneChunk scans at most limit eligible rows from pruned_to and deletes
// them in one LMDB batch. more=true means the scan stopped at the cap, so
// another chunk may have work.
//
// Only the single pruner goroutine writes pruned_to, so the scan runs
// without f.mu: a 175-220ms page scan must not block feed writes. The
// delete commit is serialized with flush/ReaderCheck by dbMu.
func (f *feedWriter) pruneChunk(cutoffUnix int64, limit int) (deleted int, lastSeq uint64, more bool, err error) {
	if limit <= 0 {
		return
	}
	t0 := time.Now()
	f.mu.Lock()
	if f.env == nil {
		f.mu.Unlock()
		return
	}
	start := f.prunedTo
	f.mu.Unlock()
	stateWait := time.Since(t0)
	var scanD, batchD time.Duration
	defer func() {
		if d := time.Since(t0); d >= 100*time.Millisecond {
			fmt.Fprintf(os.Stderr, "warden: prune chunk slow statewait=%s scan=%s batch=%s total=%s deleted=%d\n",
				stateWait.Round(time.Millisecond), scanD.Round(time.Millisecond),
				batchD.Round(time.Millisecond), d.Round(time.Millisecond), deleted)
		}
	}()

	keys := make([][8]byte, 0, limit)
	tScan := time.Now()
	scanErr := f.db.IterRaw(u64BE(start), func(k, v []byte) bool {
		if len(k) != 8 {
			return false
		}
		ts, ok := feedRowTs(v)
		if !ok {
			stderrAlert("feed-prune-ts", "unparseable row timestamp")
			return false
		}
		if ts >= cutoffUnix {
			return false
		}
		var kk [8]byte
		copy(kk[:], k)
		keys = append(keys, kk)
		return len(keys) < limit
	})
	scanD = time.Since(tScan)
	if scanErr != nil {
		return 0, 0, false, scanErr
	}
	if len(keys) == 0 {
		return 0, 0, false, nil
	}
	more = len(keys) == limit

	deletes := make([]lmdb.Op, 0, len(keys))
	for i := range keys {
		lastSeq = binary.BigEndian.Uint64(keys[i][:])
		deletes = append(deletes, lmdb.Op{Key: keys[i][:]})
	}
	tBatch := time.Now()
	f.dbMu.Lock()
	batchErr := f.db.Batch(deletes)
	if batchErr == nil {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], lastSeq+1)
		if err := f.meta.Put([]byte("pruned_to"), buf[:]); err != nil {
			// The delete committed; keep the in-memory watermark advanced and
			// let the next run rescan after a crash (idempotent).
			stderrAlert("feed-prune-meta", err.Error())
		}
		f.mu.Lock()
		f.prunedTo = lastSeq + 1
		f.mu.Unlock()
	}
	f.dbMu.Unlock()
	batchD = time.Since(tBatch)
	if batchErr != nil {
		return 0, 0, false, batchErr
	}
	return len(keys), lastSeq, more, nil
}

// ReaderCheck clears dead reader slots that would otherwise pin old
// pages and make the writer append (file growth) instead of reusing.
// Env.mu serializes it with LMDB writes; f.mu is taken only to snapshot
// the env pointer so a concurrent Close cannot race it.
func (f *feedWriter) ReaderCheck() (int, error) {
	if !f.enabled {
		return 0, nil
	}
	f.mu.Lock()
	env := f.env
	f.mu.Unlock()
	if env == nil {
		return 0, nil
	}
	return env.ReaderCheck()
}

// PersistSeq stores the current seq so a SIGKILLed restart resumes
// without key collisions (called from the maintenance tick).
func (f *feedWriter) PersistSeq() {
	if !f.enabled {
		return
	}
	t0 := time.Now()
	f.mu.Lock()
	seq := f.flushedSeq
	f.mu.Unlock()
	f.dbMu.Lock()
	if f.env == nil {
		f.dbMu.Unlock()
		return
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], seq)
	if err := f.meta.Put([]byte("seq"), buf[:]); err != nil {
		stderrAlert("feed-seq-persist", err.Error())
	}
	f.dbMu.Unlock()
	if d := time.Since(t0); d >= 100*time.Millisecond {
		fmt.Fprintf(os.Stderr, "warden: feed persist slow total=%s\n", d.Round(time.Millisecond))
	}
}

func (f *feedWriter) Close() {
	if !f.enabled {
		return
	}
	f.Flush()
	f.PersistSeq()
	f.dbMu.Lock()
	defer f.dbMu.Unlock()
	if f.env == nil {
		return
	}
	_ = f.env.Sync()
	f.env.Close()
	f.env = nil
}

// startFeedFlusher commits the write-behind queue off the event loop.
// The event path only appends under f.mu (a short swap), so a slow LMDB
// commit no longer blocks warden's plugin replies. Seq persistence stays
// on the 5s cadence and tracks flushedSeq, never a row still pending.
func (w *warden) startFeedFlusher() {
	if w.feed == nil || !w.feed.enabled {
		return
	}
	w.feedFlushStop = make(chan struct{})
	w.feedFlushDone = make(chan struct{})
	w.feedFlushStarted = true
	go func() {
		defer close(w.feedFlushDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		lastPersist := time.Now()
		for {
			select {
			case <-w.feedFlushStop:
				return
			case <-ticker.C:
				w.feed.Flush()
				if time.Since(lastPersist) >= 5*time.Second {
					w.feed.PersistSeq()
					lastPersist = time.Now()
				}
			}
		}
	}()
}

func (w *warden) stopFeedFlusher() {
	if !w.feedFlushStarted {
		return
	}
	close(w.feedFlushStop)
	<-w.feedFlushDone
	w.feedFlushStarted = false
}

func u64BE(v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return b[:]
}
