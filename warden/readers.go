package main

// Readers for LMDBs owned by OTHER components:
//
//   - wot.go:   the wot-db environment (comp3, separate repo). Sub-db "tru",
//     key = 32-byte pubkey, value = float32 LE.
//   - adj.go:   the discern.mdb environment (comp2 discernd). Sub-dbs:
//     "adj_npub" (key = 32-byte pubkey), "adj_ip24" (key = family byte
//     + 3B v4 / 8B v6 prefix), both -> [mult f32][score f32][credit
//     u64][flags u32]; "rep_fight" (key = 32-byte pubkey -> f32);
//     "meta" -> "heartbeat" = [ts u64][status u8].
//
// Both are opened read-only. If missing/unreadable at boot, the readers
// degrade: wot -> treat everyone as low-WoT (conservative), adj -> no
// adjustments (but barzakh sees an UNKNOWN heartbeat, i.e. fail-closed).
// A cheap retry runs from the maintenance tick until they open.

import (
	"encoding/binary"
	"strings"
	"sync"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

type wotReader struct {
	mu      sync.Mutex
	env     *lmdb.Env
	tru     *lmdb.DB
	cache   map[string]float32 // hourly-cleared, mirrors legacy tru_cached
	lastTry time.Time
	lastErr string
}

func openWot(path string) *wotReader {
	w := &wotReader{cache: make(map[string]float32)}
	w.tryOpen(path, true)
	return w
}

// tryOpen attempts (or re-attempts) to open the wot env.
func (w *wotReader) tryOpen(path string, boot bool) {
	env, err := lmdb.Open(path, true, 1<<40, 8)
	if err != nil {
		w.lastErr = err.Error()
		if boot {
			stderrAlert("wot-open", "wot-db unavailable ("+path+"); treating everyone as low-WoT: "+err.Error())
		}
		return
	}
	db, err := env.OpenDB("tru")
	if err != nil {
		env.Close()
		w.lastErr = err.Error()
		if boot {
			stderrAlert("wot-open", "sub-db tru missing ("+path+"); treating everyone as low-WoT")
		}
		return
	}
	w.env = env
	w.tru = db
	if boot {
		fmt2Stderr("warden: wot-db opened (" + path + ")")
	} else {
		fmt2Stderr("warden: wot-db RECOVERED (" + path + ")")
	}
}

// Get returns the WoT score for a hex pubkey. Unavailable db => 0.0
// (low-WoT handling; conservative per the failure model).
func (w *wotReader) Get(pkHex string, now time.Time) float32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.env == nil {
		return 0.0
	}
	if v, ok := w.cache[pkHex]; ok {
		return v
	}
	key, err := hexDecode32(pkHex)
	if err != nil {
		return 0.0
	}
	var score float32
	err = w.tru.View(key, func(val []byte) error {
		if len(val) == 4 {
			score = float32FromLE(val)
		}
		return nil
	})
	if err != nil && err != lmdb.ErrNotFound {
		stderrAlert("wot-read", err.Error())
		return 0.0
	}
	if len(w.cache) > 100_000 { // hourly-ish clear is done by ClearCache
		w.cache = make(map[string]float32)
	}
	w.cache[pkHex] = score
	return score
}

func (w *wotReader) ClearCache() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cache = make(map[string]float32)
}

// Retry re-attempts opening when previously failed (maintenance tick).
func (w *wotReader) Retry(path string) {
	w.mu.Lock()
	if w.env != nil {
		w.mu.Unlock()
		return
	}
	if time.Since(w.lastTry) < 60*time.Second {
		w.mu.Unlock()
		return
	}
	w.lastTry = time.Now()
	w.mu.Unlock()
	w.tryOpen(path, false)
}

// ---- discern.mdb (comp2) ----

type adjVal struct {
	mult   float32
	score  float32
	credit int64
	flags  uint32
	has    bool
}

const adjFlagForceShadow uint32 = 1 << 0

// heartbeatFutureToleranceS is how far ahead of local time a heartbeat
// may be before we call it bogus. Small NTP jitter is clamped to zero;
// a larger gap is treated as unknown (barzakh fail-closed) instead of
// letting a negative age pass the freshness check.
const heartbeatFutureToleranceS int64 = 120

type discernReader struct {
	mu      sync.Mutex
	env     *lmdb.Env
	adjNpub *lmdb.DB
	adjIP24 *lmdb.DB
	repF    *lmdb.DB
	meta    *lmdb.DB

	npubCache map[string]adjCacheEnt
	ipCache   map[string]adjCacheEnt
	cacheTTL  time.Duration

	hbCache  map[string]time.Time // "heartbeat" -> last fetch
	hbStamp  int64
	hbStatus byte
	lastTry  time.Time
	lastErr  string
}

type adjCacheEnt struct {
	val adjVal
	at  time.Time
}

func openDiscern(path string) *discernReader {
	d := &discernReader{
		npubCache: make(map[string]adjCacheEnt),
		ipCache:   make(map[string]adjCacheEnt),
		cacheTTL:  time.Second, // comp2->comp1 propagation budget
	}
	d.tryOpen(path, true)
	return d
}

func (d *discernReader) tryOpen(path string, boot bool) {
	env, err := lmdb.Open(path, true, 1<<40, 16)
	if err != nil {
		d.lastErr = err.Error()
		if boot {
			// Not fatal: discernd may start after warden. Barzakh will
			// treat the missing heartbeat as DOWN (fail-closed) until it
			// appears.
			stderrAlert("discern-open", "discern.mdb unavailable ("+path+"); no adj/rep_fight/scores until it appears: "+err.Error())
		}
		return
	}
	// sub-dbs may not exist yet — tolerate per-db
	d.env = env
	if db, err := env.OpenDB("adj_npub"); err == nil {
		d.adjNpub = db
	}
	if db, err := env.OpenDB("adj_ip24"); err == nil {
		d.adjIP24 = db
	}
	if db, err := env.OpenDB("rep_fight"); err == nil {
		d.repF = db
	}
	if db, err := env.OpenDB("meta"); err == nil {
		d.meta = db
	}
	if boot {
		fmt2Stderr("warden: discern.mdb opened (" + path + ")")
	} else {
		fmt2Stderr("warden: discern.mdb RECOVERED (" + path + ")")
	}
}

func (d *discernReader) Retry(path string) {
	d.mu.Lock()
	if d.env != nil {
		d.mu.Unlock()
		return
	}
	if time.Since(d.lastTry) < 60*time.Second {
		d.mu.Unlock()
		return
	}
	d.lastTry = time.Now()
	d.mu.Unlock()
	d.tryOpen(path, false)
}

func parseAdj(val []byte) adjVal {
	if len(val) < 20 {
		return adjVal{mult: 1.0, has: false}
	}
	return adjVal{
		mult:   float32FromLE(val[0:4]),
		score:  float32FromLE(val[4:8]),
		credit: int64(binary.LittleEndian.Uint64(val[8:16])),
		flags:  binary.LittleEndian.Uint32(val[16:20]),
		has:    true,
	}
}

// AdjNpub returns comp2's adjustment for a hex pubkey.
func (d *discernReader) AdjNpub(pkHex string, now time.Time) adjVal {
	pkHex = strings.ToLower(pkHex)
	if err := hexValid32(pkHex); err != nil {
		return adjVal{mult: 1.0}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.adjNpub == nil {
		return adjVal{mult: 1.0}
	}
	if e, ok := d.npubCache[pkHex]; ok && now.Sub(e.at) < d.cacheTTL {
		return e.val
	}
	var out adjVal
	err := d.adjNpub.View([]byte(pkHex), func(val []byte) error {
		out = parseAdj(val)
		return nil
	})
	if err != nil && err != lmdb.ErrNotFound {
		stderrAlert("discern-read", err.Error())
		return adjVal{mult: 1.0}
	}
	if !out.has {
		out.mult = 1.0
	}
	if len(d.npubCache) > 200_000 {
		d.npubCache = make(map[string]adjCacheEnt)
	}
	d.npubCache[pkHex] = adjCacheEnt{val: out, at: now}
	return out
}

// AdjIP24 returns comp2's adjustment for an IP's /24 (v4) or /64 (v6)
// prefix key. key = familyByte + prefix bytes.
func (d *discernReader) AdjIP24(key []byte, now time.Time) adjVal {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.adjIP24 == nil {
		return adjVal{mult: 1.0}
	}
	ks := string(key)
	if e, ok := d.ipCache[ks]; ok && now.Sub(e.at) < d.cacheTTL {
		return e.val
	}
	var out adjVal
	err := d.adjIP24.View(key, func(val []byte) error {
		out = parseAdj(val)
		return nil
	})
	if err != nil && err != lmdb.ErrNotFound {
		stderrAlert("discern-read", err.Error())
		return adjVal{mult: 1.0}
	}
	if !out.has {
		out.mult = 1.0
	}
	if len(d.ipCache) > 200_000 {
		d.ipCache = make(map[string]adjCacheEnt)
	}
	d.ipCache[ks] = adjCacheEnt{val: out, at: now}
	return out
}

// RepFight returns the rep_fight score and whether it exists.
func (d *discernReader) RepFight(pkHex string) (float32, bool) {
	if err := hexValid32(pkHex); err != nil {
		return 0, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.repF == nil {
		return 0, false
	}
	key, err := hexDecode32(pkHex)
	if err != nil {
		return 0, false
	}
	var score float32
	err = d.repF.View(key, func(val []byte) error {
		if len(val) == 4 {
			score = float32FromLE(val)
		}
		return nil
	})
	if err == lmdb.ErrNotFound {
		return 0, false
	}
	if err != nil {
		stderrAlert("repfight-read", err.Error())
		return 0, false
	}
	return score, true
}

// Heartbeat returns (ageSeconds, status, known). known=false when
// discernd has never written a heartbeat (or the db is unreadable) —
// barzakh treats that as DOWN.
func (d *discernReader) Heartbeat(now time.Time) (age int64, status byte, known bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.meta == nil {
		return 0, 0, false
	}
	val, err := d.meta.Get([]byte("heartbeat"))
	if err != nil || len(val) < 9 {
		return 0, 0, false
	}
	ts := int64(binary.LittleEndian.Uint64(val[0:8]))
	if ts <= 0 {
		stderrAlert("heartbeat-clock", "invalid heartbeat timestamp; treating comp2 as down")
		return 0, 0, false
	}
	age = now.Unix() - ts
	if age < -heartbeatFutureToleranceS {
		// A timestamp far in the future means clock skew (or a bogus
		// writer). Returning known=false makes barzakh fail closed
		// instead of treating a negative age as fresh.
		stderrAlert("heartbeat-clock", "heartbeat timestamp is in the future; treating comp2 as down")
		return 0, 0, false
	}
	if age < 0 {
		age = 0
	}
	return age, val[8], true
}

// ---- helpers ----

func float32FromLE(b []byte) float32 {
	return float32FromBits(binary.LittleEndian.Uint32(b))
}

func hexDecode32(s string) ([]byte, error) {
	if len(s) != 64 {
		return nil, errHex()
	}
	out := make([]byte, 32)
	for i := 0; i < 32; i++ {
		hi, ok1 := hexNibble(s[i*2])
		lo, ok2 := hexNibble(s[i*2+1])
		if !ok1 || !ok2 {
			return nil, errHex()
		}
		out[i] = hi<<4 | lo
	}
	return out, nil
}

func hexValid32(s string) error {
	_, err := hexDecode32(s)
	return err
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

type hexErr struct{}

func (hexErr) Error() string { return "bad hex pubkey" }
func errHex() error          { return hexErr{} }
