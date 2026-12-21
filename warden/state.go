package main

// In-RAM fast-path state: the 5-min valve (keyed by npub for high WoT,
// by IP for low WoT), the per-pubkey strike cache, the dedup cache, and
// rate-limited alert lines. None of these touch disk — they must keep
// working when everything else is broken (the fail-closed layer of the
// failure model).

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// ---- valve ----

const (
	valveKeyIP   = "ip:"
	valveKeyPubk = "pk:"
)

type valve struct {
	mu        sync.Mutex
	perKey    map[string]int64
	nextReset int64
	limit     int64
	// flood log: "flood_from_ip <ip> <count> <unixts>" for flood-ban.sh
	// pickup (low WoT) or "flood_from_pubk <hex> <count> <unixts>"
	// (high WoT, ignored by bansuite)
	floodLog *os.File
	logEvery int64
	logMu    sync.Mutex
}

func newValve(limit int64, floodLogPath string, logEvery int64, bootNow time.Time) *valve {
	v := &valve{
		perKey:    make(map[string]int64),
		nextReset: bootNow.Unix() + 300,
		limit:     limit,
		logEvery:  logEvery,
	}
	if floodLogPath != "" {
		f, err := os.OpenFile(floodLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			v.floodLog = f
		} else {
			stderrAlert("valve-floodlog-open", err.Error())
		}
	}
	return v
}

// Check counts the event and reports whether key is over the valve.
// Pure RAM: always available.
func (v *valve) Check(key string) (over bool, count int64) {
	return v.CheckAt(key, time.Now())
}

// CheckAt is Check with an explicit clock (replay mode runs the valve on
// event time; live mode uses wall time via Check). key must start with
// valveKeyPubk (high WoT) or valveKeyIP (low WoT).
func (v *valve) CheckAt(key string, now time.Time) (over bool, count int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := now.Unix()
	if n >= v.nextReset {
		v.perKey = make(map[string]int64)
		v.nextReset = n + 300
	}
	v.perKey[key]++
	c := v.perKey[key]
	if c > v.limit {
		shadowed := c - v.limit
		if shadowed == 1 || shadowed%v.logEvery == 0 {
			if strings.HasPrefix(key, valveKeyPubk) {
				v.logLine("flood_from_pubk", strings.TrimPrefix(key, valveKeyPubk), c, n)
			} else {
				v.logLine("flood_from_ip", strings.TrimPrefix(key, valveKeyIP), c, n)
			}
		}
		return true, c
	}
	return false, c
}

// logLine appends one evidence line to the flood log shared by the valve
// and the daily-quota signaler.
func (v *valve) logLine(tag, ip string, count, ts int64) {
	v.logMu.Lock()
	defer v.logMu.Unlock()
	fmt.Fprintf(v.floodLogOrStderr(), "%s %s %d %d\n", tag, ip, count, ts)
}

func (v *valve) floodLogOrStderr() *os.File {
	if v.floodLog != nil {
		return v.floodLog
	}
	return os.Stderr
}

// ---- strike cache ----

type strike struct {
	consec int64
	until  int64
}

type strikes struct {
	mu        sync.Mutex
	perPubk   map[string]*strike
	need      int64
	windowSec int64
	// recent flood-ban style log so ops can see who got struck
	log *os.File
}

func newStrikes(need int64, hours float64, logPath string) *strikes {
	s := &strikes{
		perPubk:   make(map[string]*strike),
		need:      need,
		windowSec: int64(hours * 3600),
	}
	if logPath != "" {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			s.log = f
		}
	}
	return s
}

// Banned reports whether the pubkey is inside a strike window.
func (s *strikes) Banned(pk string, now int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.perPubk[pk]
	return ok && st.until > now
}

// Consec reports the current consecutive-reject count (for the
// decision trace; not used by the policy itself).
func (s *strikes) Consec(pk string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.perPubk[pk]; ok {
		return st.consec
	}
	return 0
}

// Record updates consecutive-reject counters. accepted resets the
// streak; a non-accept verdict grows it; hitting need opens a strike
// window.
func (s *strikes) Record(pk string, accepted bool, now int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.perPubk[pk]
	if !ok {
		st = &strike{}
		s.perPubk[pk] = st
	}
	if accepted {
		if st.consec == 0 && st.until < now {
			delete(s.perPubk, pk) // cold entry, drop to save RAM
		} else {
			st.consec = 0
		}
		return
	}
	st.consec++
	if st.consec >= s.need {
		if st.until <= now {
			if s.log != nil {
				fmt.Fprintf(s.log, "pubk_strike_ban %s %d %d\n", pk, st.consec, now)
			}
		}
		st.until = now + s.windowSec
		st.consec = 0
	}
}

// ---- dedup ----

// dedup caches (event id -> last response) so identical re-submissions
// from the same source get the identical response without re-running the
// policy (strfry may resend duplicates across aggregators).
type dedupEntry struct {
	resp   string // full response line
	action string
	reason string
	src    string
}

type dedup struct {
	mu  sync.Mutex
	m   map[string]dedupEntry
	cap int64
}

func newDedup(capacity int64) *dedup {
	if capacity <= 0 {
		capacity = 1
	}
	return &dedup{m: make(map[string]dedupEntry), cap: capacity}
}

func (d *dedup) Lookup(id, src string) (dedupEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.m[id]
	if !ok || e.src != src {
		return dedupEntry{}, false
	}
	return e, true
}

func (d *dedup) Store(id, src, resp, action, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if int64(len(d.m)) >= d.cap {
		d.m = make(map[string]dedupEntry) // reset wholesale, like the weekly reset
	}
	d.m[id] = dedupEntry{resp: resp, action: action, reason: reason, src: src}
}

// ---- alerts ----

// stderrAlert writes a rate-limited alert line to stderr (strfry captures
// plugin stderr). One line per (class) per minute; a total counter is
// kept so maintenance can report suppressed counts.
var alertMu sync.Mutex
var alertLast = map[string]int64{}
var alertCounts = map[string]int64{}

func stderrAlert(class, detail string) {
	alertMu.Lock()
	now := time.Now().Unix()
	alertCounts[class]++
	if now-alertLast[class] < 60 {
		alertMu.Unlock()
		return
	}
	alertLast[class] = now
	n := alertCounts[class]
	alertMu.Unlock()
	fmt.Fprintf(os.Stderr, "warden: ALERT %s count=%d %s\n", class, n, detail)
}

func alertTotals() map[string]int64 {
	alertMu.Lock()
	defer alertMu.Unlock()
	out := make(map[string]int64, len(alertCounts))
	for k, v := range alertCounts {
		out[k] = v
	}
	return out
}
