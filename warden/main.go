// warden: strfry writePolicy plugin (Go). One process, one stdin/stdout
// loop, sub-millisecond verdicts. See README.md / docs/ for the design.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

func regexpCompile(s string) *regexp.Regexp { return regexp.MustCompile(s) }

func main() {
	cfgPath := flag.String("c", "./warden.toml", "path to warden.toml")
	replayEpoch := flag.Int64("replay-epoch", 0, "replay mode: policy clock comes from each message's receivedAt, boot anchored at this unix time (0 = live mode)")
	flag.Parse()

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warden: FATAL config: %v\n", err)
		os.Exit(1)
	}
	lock, err := acquireInstanceLock(filepath.Join(cfg.DB.Dir, "warden.lock"), 5*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warden: FATAL lock: %v\n", err)
		os.Exit(1)
	}
	defer lock.Close()
	fmt.Fprintf(os.Stderr, "warden: starting relay=%s pid=%d config=%s\n", cfg.Relay.Name, os.Getpid(), *cfgPath)

	bootNow := time.Now()
	if *replayEpoch > 0 {
		bootNow = time.Unix(*replayEpoch, 0)
		fmt.Fprintf(os.Stderr, "warden: replay mode: event-time clock, boot anchored at %d\n", *replayEpoch)
	}

	w, err := boot(cfg, bootNow)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warden: FATAL boot: %v\n", err)
		os.Exit(1)
	}
	w.startPruner()
	w.startFeedFlusher()
	w.startMaintenance()

	// signal handling: flush + exit
	var closeOnce sync.Once
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		closeOnce.Do(func() {
			fmt.Fprintln(os.Stderr, "warden: signal received, flushing state")
			w.shutdown()
			os.Exit(0)
		})
	}()

	sc := bufio.NewReaderSize(os.Stdin, 1024*1024)
	out := bufio.NewWriter(os.Stdout)
	var n uint64
	for {
		line, err := readPluginLine(sc, maxPluginLine)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(err, errLineTooLong) {
				// Already consumed through the newline: skip this one
				// event but keep serving every later event.
				stderrAlert("msg-oversized", "plugin line exceeded 64MiB; dropped")
				continue
			}
			stderrAlert("stdin-read", err.Error())
			fmt.Fprintf(os.Stderr, "warden: stdin read failed after %d events: %v\n", n, err)
			break
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			continue
		}
		n++
		var msg pluginMsg
		if err := json.Unmarshal(line, &msg); err != nil {
			stderrAlert("msg-parse", err.Error())
			continue
		}
		now := time.Now()
		if *replayEpoch > 0 && msg.ReceivedAt > 0 {
			now = time.Unix(msg.ReceivedAt, 0)
		}
		w.maintain(now)
		tDecide := time.Now()
		w.DecideAt(&msg, msg.Event, func(raw string) {
			out.WriteString(raw)
			out.WriteByte('\n')
			out.Flush()
		}, now)
		if d := time.Since(tDecide); d >= 200*time.Millisecond {
			fmt.Fprintf(os.Stderr, "warden: decide slow total=%s\n", d.Round(time.Millisecond))
		}
	}
	fmt.Fprintf(os.Stderr, "warden: stdin closed after %d events\n", n)
	closeOnce.Do(func() { w.shutdown() })
}

const maxPluginLine = 64 * 1024 * 1024

var errLineTooLong = errors.New("plugin line too long")

// readPluginLine reads one newline-terminated line without bufio.Scanner's
// hard failure on oversized lines. If a line exceeds max, the rest of it
// is consumed and errLineTooLong is returned so the caller can skip it and
// keep reading. A trailing line without a newline is returned once, then
// EOF on the next call.
func readPluginLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	oversized := false
	for {
		chunk, err := r.ReadSlice('\n')
		if !oversized {
			if len(buf)+len(chunk) > max {
				oversized = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		switch {
		case err == bufio.ErrBufferFull:
			continue
		case err == nil:
			if oversized {
				return nil, errLineTooLong
			}
			return trimEOL(buf), nil
		case errors.Is(err, io.EOF):
			if oversized {
				return nil, errLineTooLong
			}
			if len(buf) > 0 {
				return trimEOL(buf), nil
			}
			return nil, io.EOF
		default:
			return nil, err
		}
	}
}

func trimEOL(b []byte) []byte {
	b = bytes.TrimSuffix(b, []byte("\n"))
	return bytes.TrimSuffix(b, []byte("\r"))
}

// boot assembles all components. Tolerant parts (wot, discern) open
// best-effort and retry from the maintenance tick. bootNow anchors all
// window state (valve reset, counter rollovers): wall time in live mode,
// the replay epoch in replay mode.
func boot(cfg Config, bootNow time.Time) (*warden, error) {
	w, err := newWarden(cfg)
	if err != nil {
		return nil, err
	}

	// counters (single env, two stores)
	cntDir := filepath.Join(cfg.DB.Dir, "counters.mdb")
	cntEnv, err := lmdb.Open(cntDir, false, cfg.DB.MapSize, 8)
	if err != nil {
		return nil, fmt.Errorf("counters env: %w", err)
	}
	if w.pubkC, err = openCounters(cntEnv, "pubk", 7*24*time.Hour, bootNow); err != nil {
		return nil, err
	}
	if w.ipC, err = openCounters(cntEnv, "ip", time.Hour, bootNow); err != nil {
		return nil, err
	}
	if w.ipDayC, err = openCounters(cntEnv, "ipday", 24*time.Hour, bootNow); err != nil {
		return nil, err
	}
	// rolling 7-day per-IP quota store (shares the counters env)
	if w.week, err = openWeekly(cntEnv, weekTrackFloor, weekTrackerCap, bootNow); err != nil {
		return nil, fmt.Errorf("ipweek: %w", err)
	}
	w.countersEnv = cntEnv

	// feed
	feedDir := filepath.Join(cfg.DB.Dir, "feed.mdb")
	w.feed, err = openFeed(feedDir, cfg.DB.MapSize, cfg.Feed.RejectRowsPerKey, 128*1024, cfg.Feed.Enabled, cfg.Feed.Trace)
	if err != nil {
		return nil, fmt.Errorf("feed: %w", err)
	}

	// spam corpus + LSH (blocking boot; corpus is bounded by spam_last)
	w.spam, err = openSpam(cfg.Algo3)
	if err != nil {
		return nil, fmt.Errorf("spam: %w", err)
	}

	// tolerant readers
	w.wot = openWot(cfg.DB.WoTPath)
	w.discern = openDiscern(cfg.DB.DiscernPath)

	// fast-path state
	w.valve = newValve(cfg.Limits.Valve5min, cfg.Limits.FloodLog, cfg.Limits.FloodLogEvery, bootNow)
	w.strikes = newStrikes(cfg.Ladder.StrikeRejects, cfg.Ladder.StrikeHours, cfg.Ladder.StrikeLog)
	w.dedup = newDedup(cfg.Ladder.DedupMax)

	fmt.Fprintf(os.Stderr, "warden: ready valve=%d ip_hour=%d ip_day=%d ip_week=%d pubk_week=%d addr_w=%d wot_high=%v\n",
		cfg.Limits.Valve5min, cfg.Limits.IPHOUR, cfg.Limits.IPDAY, cfg.Limits.IPWEEK, cfg.Limits.PubkWeek, cfg.Kinds.AddressableWeight, cfg.WoT.High)
	return w, nil
}

// maintenance state (cheap timers run inline between events; LMDB
// flushes and reader checks run in startMaintenance off the event loop)
type maint struct {
	lastSpamForgetTime time.Time
	lastRetry          time.Time
	lastWeekPrune      time.Time
}

var maintState = maint{}

func (w *warden) maintain(now time.Time) {
	start := time.Now()
	var dWeekPrune, dRetry, dRoll time.Duration

	// weekly tracker: drop IPs with no activity in the rolling window (60s)
	if w.week != nil && now.Sub(maintState.lastWeekPrune) >= weekPruneEvery {
		maintState.lastWeekPrune = now
		t := time.Now()
		w.week.Prune(now)
		dWeekPrune = time.Since(t)
	}
	// LSH evict check (legacy spam_forget_seconds)
	if now.Sub(maintState.lastSpamForgetTime) >= time.Duration(w.cfg.Algo3.SpamForgetS)*time.Second {
		maintState.lastSpamForgetTime = now
		if n := w.spam.forgetSpam(); n > 0 {
			fmt.Fprintf(os.Stderr, "warden: lsh evicted %d (now %d)\n", n, w.spam.lshLen())
		}
	}
	// reader retries (60s when degraded)
	if now.Sub(maintState.lastRetry) >= 60*time.Second {
		maintState.lastRetry = now
		t := time.Now()
		w.wot.Retry(w.cfg.DB.WoTPath)
		w.discern.Retry(w.cfg.DB.DiscernPath)
		dRetry = time.Since(t)
	}
	// rollovers + wot cache clear (hourly), pubk (weekly)
	t := time.Now()
	if w.ipC.MaybeRollover(now) {
		w.wot.ClearCache() // legacy: tru cache cleared on hourly reset
	}
	w.ipDayC.MaybeRollover(now)
	w.pubkC.MaybeRollover(now)
	dRoll = time.Since(t)

	if total := time.Since(start); total >= 100*time.Millisecond {
		fmt.Fprintf(os.Stderr, "warden: maintain slow total=%s weekprune=%s retry=%s roll=%s\n",
			total.Round(time.Millisecond), dWeekPrune, dRetry, dRoll)
	}
}

// startPruner launches the background feed pruner. It is independent of
// the event loop so a quiet relay still prunes, and it takes the feed
// lock in small chunks so event writes interleave between chunks.
func (w *warden) startPruner() {
	if w.feed == nil || !w.feed.enabled {
		return
	}
	w.pruneStop = make(chan struct{})
	w.pruneDone = make(chan struct{})
	w.pruneStarted = true
	go w.runPruner(w.pruneStop, w.pruneDone)
}

func (w *warden) runPruner(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(feedPruneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		cutoff := time.Now().Add(-time.Duration(w.cfg.Feed.PruneH) * time.Hour)
		_, _, more := w.feed.Prune(cutoff, feedPruneMaxRows, time.Now().Add(feedPruneTickBudget))
		if more {
			stderrAlert("feed-prune-backlog", "prune hit per-wake cap; continuing next tick")
		}
	}
}

func (w *warden) stopPruner() {
	if !w.pruneStarted {
		return
	}
	close(w.pruneStop)
	<-w.pruneDone
	w.pruneStarted = false
}

// startMaintenance moves the periodic LMDB work (counter flushes and
// stale-reader checks) off the plugin event loop. The feed flusher is
// separate; both run in the background and are stopped before Close.
func (w *warden) startMaintenance() {
	w.maintStop = make(chan struct{})
	w.maintDone = make(chan struct{})
	w.maintStarted = true
	go func() {
		defer close(w.maintDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		lastFlush := time.Now()
		lastReader := time.Now()
		for {
			select {
			case <-w.maintStop:
				return
			case <-ticker.C:
			}
			now := time.Now()
			if now.Sub(lastFlush) >= 5*time.Second {
				lastFlush = now
				t := time.Now()
				w.pubkC.Flush()
				w.ipC.Flush()
				w.ipDayC.Flush()
				if w.week != nil {
					w.week.Flush()
				}
				if d := time.Since(t); d >= 100*time.Millisecond {
					fmt.Fprintf(os.Stderr, "warden: counters flush slow total=%s\n", d.Round(time.Millisecond))
				}
			}
			if now.Sub(lastReader) >= 60*time.Second {
				lastReader = now
				t := time.Now()
				if w.feed != nil {
					if n, err := w.feed.ReaderCheck(); err != nil {
						stderrAlert("feed-reader-check", err.Error())
					} else if n > 0 {
						fmt.Fprintf(os.Stderr, "warden: reader_check feed cleared %d stale reader(s)\n", n)
					}
				}
				if n, err := w.countersEnv.ReaderCheck(); err != nil {
					stderrAlert("counters-reader-check", err.Error())
				} else if n > 0 {
					fmt.Fprintf(os.Stderr, "warden: reader_check counters cleared %d stale reader(s)\n", n)
				}
				if d := time.Since(t); d >= 100*time.Millisecond {
					fmt.Fprintf(os.Stderr, "warden: reader check slow total=%s\n", d.Round(time.Millisecond))
				}
			}
		}
	}()
}

func (w *warden) stopMaintenance() {
	if !w.maintStarted {
		return
	}
	close(w.maintStop)
	<-w.maintDone
	w.maintStarted = false
}

func (w *warden) shutdown() {
	w.stopPruner()
	w.stopFeedFlusher()
	w.stopMaintenance()
	w.pubkC.Flush()
	w.ipC.Flush()
	w.ipDayC.Flush()
	if w.week != nil {
		w.week.Flush()
	}
	w.feed.Close()
	if err := w.countersEnv.Sync(); err != nil {
		stderrAlert("counters-sync", err.Error())
	}
	w.countersEnv.Close()
	for cls, n := range alertTotals() {
		fmt.Fprintf(os.Stderr, "warden: alert-total %s=%d\n", cls, n)
	}
}

// encodeResponse builds the legacy-compatible response line:
// {"id": "...", "action": "..."} (+ ,"msg": "..." when set).
// shadowReject stays the internal policy action (feed/strike semantics),
// but the client must see a real rejection: strfry only sends OK=false
// for action "reject", so shadow responses are emitted as reject+msg.
func encodeResponse(id, action, msg string) string {
	if action == "shadowReject" {
		action = "reject"
		if msg == "" {
			msg = msgNotAcceptable
		}
	}
	if msg != "" {
		return fmt.Sprintf("{\"id\": %q, \"action\": %q, \"msg\": %q}", id, action, msg)
	}
	return fmt.Sprintf("{\"id\": %q, \"action\": %q}", id, action)
}
