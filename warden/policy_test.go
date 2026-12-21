package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

// ---- fixtures ----

func testConfig(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	cfg := defaultConfig()
	cfg.Relay.Name = "test"
	cfg.DB.Dir = filepath.Join(dir, "db")
	cfg.DB.WoTPath = filepath.Join(dir, "wot-db")
	cfg.DB.DiscernPath = filepath.Join(dir, "db", "discern.mdb")
	cfg.Limits.Valve5min = 50
	cfg.Limits.IPHOUR = 100
	cfg.Limits.PubkWeek = 500
	cfg.Algo3.SpamzFile = filepath.Join(dir, "txt", "spamz.txt")
	cfg.Algo3.LSHLimit = 1000
	cfg.Algo3.BaseLimit = 10
	cfg.Algo3.MaxSpamStore = 20
	cfg.Feed.RejectRowsPerKey = 1000
	cfg.Limits.FloodLog = filepath.Join(dir, "txt", "flood.log")
	cfg.Ladder.StrikeLog = filepath.Join(dir, "txt", "strikes.log")
	return cfg
}

// buildWotDB creates a wot-db with tru scores (float32 LE, 32-byte keys).
func buildWotDB(t *testing.T, path string, scores map[string]float32) {
	t.Helper()
	env, err := lmdb.Open(path, false, 1<<30, 4)
	if err != nil {
		t.Fatal(err)
	}
	db, err := env.OpenDB("tru")
	if err != nil {
		t.Fatal(err)
	}
	for pk, s := range scores {
		key, _ := hexDecode32(pk)
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], float32Bits(s))
		if err := db.Put(key, b[:]); err != nil {
			t.Fatal(err)
		}
	}
	env.Close()
}

func float32Bits(f float32) uint32 { return mathFloat32bits(f) }

// buildDiscernDB creates a discern.mdb with adj tables + heartbeat.
func buildDiscernDB(t *testing.T, path string, npub map[string]adjVal, ip24 map[string]adjVal, repFight map[string]float32, hb *int64, hbStatus byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	env, err := lmdb.Open(path, false, 1<<30, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(npub) > 0 {
		db, _ := env.OpenDB("adj_npub")
		for pk, a := range npub {
			val := packAdj(a)
			if err := db.Put([]byte(pk), val); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(ip24) > 0 {
		db, _ := env.OpenDB("adj_ip24")
		for k, a := range ip24 {
			if err := db.Put([]byte(k), packAdj(a)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(repFight) > 0 {
		db, _ := env.OpenDB("rep_fight")
		for pk, s := range repFight {
			key, _ := hexDecode32(pk)
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], float32Bits(s))
			if err := db.Put(key, b[:]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if hb != nil {
		db, _ := env.OpenDB("meta")
		var b [9]byte
		binary.LittleEndian.PutUint64(b[:8], uint64(*hb))
		b[8] = hbStatus
		if err := db.Put([]byte("heartbeat"), b[:]); err != nil {
			t.Fatal(err)
		}
	}
	env.Close()
}

func packAdj(a adjVal) []byte {
	out := make([]byte, 20)
	binary.LittleEndian.PutUint32(out[0:4], float32Bits(a.mult))
	binary.LittleEndian.PutUint32(out[4:8], float32Bits(a.score))
	binary.LittleEndian.PutUint64(out[8:16], uint64(a.credit))
	binary.LittleEndian.PutUint32(out[16:20], a.flags)
	return out
}

func pkHex(n byte) string {
	return strings.Repeat(fmt.Sprintf("%02x", n), 32)
}

func mkEvent(id, pk string, kind int64, content string, tags ...[]string) json.RawMessage {
	ev := map[string]interface{}{
		"id":         id,
		"pubkey":     pk,
		"kind":       kind,
		"content":    content,
		"created_at": 1,
		"sig":        "00",
		"tags":       tags,
	}
	b, _ := json.Marshal(ev)
	return b
}

func mkLine(ev json.RawMessage, src string) string {
	return fmt.Sprintf(`{"type":"new","event":%s,"sourceType":"IP4","sourceInfo":"%s","receivedAt":1}`, ev, src)
}

func runOne(t *testing.T, w *warden, ev json.RawMessage, src string) verdict {
	t.Helper()
	var out verdict
	var raw string
	var msg pluginMsg
	if err := json.Unmarshal([]byte(mkLine(ev, src)), &msg); err != nil {
		t.Fatal(err)
	}
	w.Decide(&msg, msg.Event, func(r string) { raw = r })
	var resp struct {
		Action string `json:"action"`
		Msg    string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("bad response line %q: %v", raw, err)
	}
	out.action = resp.Action
	out.msg = resp.Msg
	// reason is inferred by re-checking known paths; tests that need
	// reasons use runOneReason below.
	return out
}

// runOneReason captures the machine-readable reason via the feed row the
// decision produced (the response itself never carries the reason).
func runOneReason(t *testing.T, w *warden, ev json.RawMessage, src string) verdict {
	t.Helper()
	var raw string
	var msg pluginMsg
	if err := json.Unmarshal([]byte(mkLine(ev, src)), &msg); err != nil {
		t.Fatal(err)
	}
	var id string
	var e eventFields
	_ = json.Unmarshal(msg.Event, &e)
	id = e.ID
	w.Decide(&msg, msg.Event, func(r string) { raw = r })
	var resp struct {
		Action string `json:"action"`
		Msg    string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("bad response line %q: %v", raw, err)
	}
	// find the newest feed row for this id
	v := verdict{action: resp.Action, msg: resp.Msg}
	w.feed.Flush()
	_ = w.feed.db.Iter(nil, func(k, val []byte) bool {
		var row feedRow
		if json.Unmarshal(val, &row) == nil && row.ID == id {
			v.reason = row.Reason
		}
		return true
	})
	return v
}

// ---- tests ----

func TestValveTrips(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.Valve5min = 3
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, err := boot(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pk := pkHex(1)
	// first 3 pass the valve
	seen := map[string]int{}
	msgs := map[string]int{}
	for i := 0; i < 5; i++ {
		e := mkEvent(idStr(i), pk, 1, fmt.Sprintf("note number %d with plenty of content", i))
		v := runOne(t, w, e, "9.9.9.9")
		seen[v.action]++
		if v.msg != "" {
			msgs[v.action]++
		}
	}
	if seen["reject"] != 2 || seen["accept"] != 3 {
		t.Fatalf("valve: %+v", seen)
	}
	if msgs["reject"] != 2 {
		t.Fatalf("valve shadows must carry client error messages: %+v", msgs)
	}
}

func idStr(i int) string { return fmt.Sprintf("%064x", i) }

func TestValveHighWotKeyedByPubkey(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.Valve5min = 3
	cfg.Limits.PubkWeek = 1000
	pk := pkHex(31)
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pk: 0.5})
	w, err := boot(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Same high-WoT pubkey from three different IPs shares one npub bucket.
	for i, src := range []string{"1.1.1.1", "2.2.2.2", "3.3.3.3"} {
		ev := mkEvent(idStr(100+i), pk, 1, fmt.Sprintf("high wot valve note number %d with plenty of content", i))
		if v := runOne(t, w, ev, src); v.action != "accept" {
			t.Fatalf("event %d from %s should pass valve, got %+v", i, src, v)
		}
	}
	ev := mkEvent(idStr(104), pk, 1, "high wot valve note number 4 over the npub cap")
	v := runOne(t, w, ev, "4.4.4.4")
	if v.action != "reject" || v.msg != msgRateLimited {
		t.Fatalf("4th high-wot event from another IP must hit npub valve, got %+v", v)
	}
	logb, err := os.ReadFile(cfg.Limits.FloodLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logb), "flood_from_pubk "+pk+" 4 ") {
		t.Fatalf("missing flood_from_pubk line:\n%s", logb)
	}
	if strings.Contains(string(logb), "flood_from_ip ") {
		t.Fatalf("high-wot valve must not log flood_from_ip:\n%s", logb)
	}
}

func TestValveLowWotKeyedByIP(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.Valve5min = 3
	cfg.Limits.IPHOUR = 1000
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, err := boot(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ip := "9.9.9.9"
	// Same low-WoT IP across three different pubkeys shares one IP bucket.
	for i := 0; i < 3; i++ {
		ev := mkEvent(idStr(200+i), pkHex(byte(40+i)), 1, fmt.Sprintf("low wot valve note number %d with plenty of content", i))
		if v := runOne(t, w, ev, ip); v.action != "accept" {
			t.Fatalf("event %d from %s should pass valve, got %+v", i, ip, v)
		}
	}
	ev := mkEvent(idStr(204), pkHex(44), 1, "low wot valve note number 4 over the IP cap")
	if v := runOne(t, w, ev, ip); v.action != "reject" || v.msg != msgRateLimited {
		t.Fatalf("4th low-wot event on same IP must hit IP valve, got %+v", v)
	}
	// A different IP has a fresh bucket.
	ev = mkEvent(idStr(205), pkHex(45), 1, "low wot valve note from a different IP address")
	if v := runOne(t, w, ev, "8.8.8.8"); v.action != "accept" {
		t.Fatalf("low-wot event from different IP should pass valve, got %+v", v)
	}
	logb, err := os.ReadFile(cfg.Limits.FloodLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logb), "flood_from_ip "+ip+" 4 ") {
		t.Fatalf("missing flood_from_ip line:\n%s", logb)
	}
	if strings.Contains(string(logb), "flood_from_pubk ") {
		t.Fatalf("low-wot valve must not log flood_from_pubk:\n%s", logb)
	}
}

func TestValveWotThresholdBoundary(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.Valve5min = 1
	cfg.Limits.IPHOUR = 1000
	cfg.Limits.PubkWeek = 1000
	low := pkHex(50)
	high := pkHex(51)
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{
		low:  float32(cfg.WoT.High),
		high: float32(cfg.WoT.High) + 0.001,
	})
	w, _ := boot(cfg, time.Now())

	// Score exactly equal to wot.high is low-WoT: keyed by IP, so the
	// same pubkey from a different IP gets a fresh bucket.
	if v := runOne(t, w, mkEvent(idStr(300), low, 1, "boundary low wot note one with content"), "5.5.5.1"); v.action != "accept" {
		t.Fatalf("low-wot first event should pass, got %+v", v)
	}
	if v := runOne(t, w, mkEvent(idStr(301), low, 1, "boundary low wot note two with content"), "5.5.5.2"); v.action != "accept" {
		t.Fatalf("tru==high must use IP key, got %+v", v)
	}

	// Score strictly above wot.high is high-WoT: keyed by pubkey, so the
	// same pubkey from a different IP shares the bucket and trips the valve.
	if v := runOne(t, w, mkEvent(idStr(302), high, 1, "boundary high wot note one with content"), "5.5.5.3"); v.action != "accept" {
		t.Fatalf("high-wot first event should pass, got %+v", v)
	}
	if v := runOne(t, w, mkEvent(idStr(303), high, 1, "boundary high wot note two with content"), "5.5.5.4"); v.action != "reject" || v.msg != msgRateLimited {
		t.Fatalf("tru>high must use npub key, got %+v", v)
	}
}

func TestDedupReplays(t *testing.T) {
	cfg := testConfig(t)
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pkHex(1): 0.5})
	w, _ := boot(cfg, time.Now())
	pk := pkHex(1)
	ev := mkEvent(idStr(42), pk, 1, "high wot note content here for testing")
	v1 := runOne(t, w, ev, "1.1.1.1")
	v2 := runOne(t, w, ev, "1.1.1.1")
	if v1.action != v2.action {
		t.Fatalf("dedup: %v then %v", v1, v2)
	}
	// same id from different source: NOT deduped
	v3 := runOne(t, w, ev, "2.2.2.2")
	if v3.action != v1.action {
		t.Fatalf("different src should re-decide: %v vs %v", v3, v1)
	}
	// two real decides (first + different-src), dedup replay adds none
	if got := w.pubkC.Spent(pk); got != 2 {
		t.Fatalf("dedup must not re-count: pubk spent=%d", got)
	}
}

func TestWoTBranchSelection(t *testing.T) {
	cfg := testConfig(t)
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pkHex(7): 0.5})
	w, _ := boot(cfg, time.Now())
	high := mkEvent(idStr(1), pkHex(7), 0, "")
	low := mkEvent(idStr(2), pkHex(8), 0, "")
	runOne(t, w, high, "3.3.3.3")
	runOne(t, w, low, "4.4.4.4")
	if got := w.ipC.Spent("3.3.3.3"); got != 0 {
		t.Fatalf("high-wot sender hit IP counters: %d", got)
	}
	if got := w.ipC.Spent("4.4.4.4"); got == 0 {
		t.Fatal("low-wot sender must hit IP counters")
	}
	if got := w.pubkC.Spent(pkHex(7)); got == 0 {
		t.Fatal("high-wot sender must hit pubk counters")
	}
}

func TestLadderIPPath(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.IPHOUR = 10
	cfg.Limits.ShadowMult = 2.0
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	pk := pkHex(2)
	// plain notes cost 1 each from a low-wot sender
	var last verdict
	for i := 1; i <= 12; i++ {
		last = runOneReason(t, w, mkEvent(idStr(i), pk, 0, ""), "5.5.5.5")
	}
	if last.reason != "ladder-reject" && last.reason != "strike" {
		t.Fatalf("expected ladder-reject (or strike after 3), got %+v", last)
	}
	// ladder SHADOW tier: a comp2 credit jump takes spent straight past 2x
	// with no intermediate rejects (consecutive-reject strikes can't intervene).
	pkJump := pkHex(12)
	cfg2 := testConfig(t)
	cfg2.Limits.IPHOUR = 1000
	now := nowUnix()
	buildWotDB(t, cfg2.DB.WoTPath, nil)
	buildDiscernDB(t, cfg2.DB.DiscernPath, nil, map[string]adjVal{string([]byte{4, 5, 5, 5}): {mult: 1, score: 0, credit: 2500, flags: 0, has: true}}, nil, &now, 0)
	w2, _ := boot(cfg2, time.Now())
	v := runOneReason(t, w2, mkEvent(idStr(1), pkJump, 0, ""), "5.5.5.5")
	if v.reason != "ladder-shadow" || v.action != "reject" || v.msg == "" {
		t.Fatalf("expected ladder-shadow as client-visible reject, got %+v", v)
	}
}

func TestStrikesAfterThreeRejects(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.IPHOUR = 2
	cfg.Limits.ShadowMult = 100 // keep ladder at reject band, no ladder shadows
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	pk := pkHex(3)
	var last verdict
	for i := 1; i <= 6; i++ {
		last = runOneReason(t, w, mkEvent(idStr(i), pk, 0, ""), "6.6.6.6")
	}
	// events 3,4,5 are ladder-rejects (consec 3 => strike window opens on 5),
	// event 6 must be insta-shadowed by the strike
	if last.reason != "strike" {
		t.Fatalf("expected strike shadow, got %+v", last)
	}
}

func TestForceShadowNoStrikeWedge(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.IPHOUR = 1000
	cfg.Limits.Valve5min = 100000
	now := nowUnix()
	buildWotDB(t, cfg.DB.WoTPath, nil)
	pk := pkHex(7)
	buildDiscernDB(t, cfg.DB.DiscernPath, map[string]adjVal{pk: {mult: 0.25, score: 0, credit: 0, flags: 1, has: true}}, nil, nil, &now, 0)
	w, _ := boot(cfg, time.Now())
	// force-shadow rejects must keep their feed reason (discernd rescores
	// on it) and must never open a strike window: a strike ban would
	// re-extend on every 3rd reject and wedge an active user forever.
	for i := 1; i <= 6; i++ {
		v := runOneReason(t, w, mkEvent(idStr(i), pk, 1, fmt.Sprintf("recovery note %d", i)), "11.0.0.1")
		if v.reason != "adj-force-shadow" {
			t.Fatalf("event %d: expected adj-force-shadow, got %+v", i, v)
		}
	}
	if w.strikes.Banned(pk, nowUnix()) {
		t.Fatal("force-shadow rejects must not open a strike window")
	}
}

func TestBarzakhStates(t *testing.T) {
	cfg := testConfig(t)
	// no discern db at all: heartbeat unknown -> reject (fail-closed)
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	pk := pkHex(4)
	ptag := [][]string{{"p", pkHex(9)}}
	v := runOneReason(t, w, mkEvent(idStr(1), pk, 1, "tagging someone", ptag...), "7.7.7.7")
	if v.reason != "barzakh-down" || v.action != "reject" {
		t.Fatalf("barzakh-down expected, got %+v", v)
	}

	// fresh heartbeat, no score -> shadow (barzakh limbo, resolvable via feed)
	now := nowUnix()
	w2cfg := testConfig(t)
	buildWotDB(t, w2cfg.DB.WoTPath, nil)
	buildDiscernDB(t, w2cfg.DB.DiscernPath, nil, nil, nil, &now, 0)
	w2, _ := boot(w2cfg, time.Now())
	v = runOneReason(t, w2, mkEvent(idStr(2), pk, 1, "tagging someone else", ptag...), "7.7.7.7")
	if v.reason != "barzakh" || v.action != "reject" || v.msg == "" {
		t.Fatalf("barzakh shadow expected as client-visible reject, got %+v", v)
	}

	// score present and high -> not rejected by barzakh
	w3cfg := testConfig(t)
	buildWotDB(t, w3cfg.DB.WoTPath, nil)
	buildDiscernDB(t, w3cfg.DB.DiscernPath, map[string]adjVal{pk: {mult: 1, score: 6.0, credit: 0, flags: 0, has: true}}, nil, nil, &now, 0)
	w3, _ := boot(w3cfg, time.Now())
	v = runOneReason(t, w3, mkEvent(idStr(3), pk, 1, "tagging a third person", ptag...), "7.7.7.7")
	if v.action != "accept" {
		t.Fatalf("high score should pass barzakh, got %+v", v)
	}

	// score too low -> reject
	w4cfg := testConfig(t)
	buildWotDB(t, w4cfg.DB.WoTPath, nil)
	buildDiscernDB(t, w4cfg.DB.DiscernPath, map[string]adjVal{pk: {mult: 1, score: 1.0, credit: 0, flags: 0, has: true}}, nil, nil, &now, 0)
	w4, _ := boot(w4cfg, time.Now())
	v = runOneReason(t, w4, mkEvent(idStr(4), pk, 1, "tagging a fourth person", ptag...), "7.7.7.7")
	if v.reason != "barzakh-score" || v.action != "reject" {
		t.Fatalf("low score should reject, got %+v", v)
	}
}

func TestAlgo5RepFight(t *testing.T) {
	cfg := testConfig(t)
	now := nowUnix()
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pkHex(5): 0.5}) // high wot -> pubk path
	buildDiscernDB(t, cfg.DB.DiscernPath, nil, nil, map[string]float32{pkHex(5): -0.5}, &now, 0)
	w, _ := boot(cfg, time.Now())
	v := runOneReason(t, w, mkEvent(idStr(1), pkHex(5), 0, ""), "8.8.8.8")
	if v.reason != "rep-fight" || v.action != "reject" {
		t.Fatalf("rep-fight reject expected, got %+v", v)
	}
}

func TestAdjCreditConsumed(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.IPHOUR = 1000
	cfg.Limits.Valve5min = 100000
	now := nowUnix()
	buildWotDB(t, cfg.DB.WoTPath, nil)
	// ip24 adj: 700 credit pre-spent
	buildDiscernDB(t, cfg.DB.DiscernPath, nil, map[string]adjVal{string([]byte{4, 10, 0, 0}): {mult: 1, score: 0, credit: 700, flags: 0, has: true}}, nil, &now, 0)
	w, _ := boot(cfg, time.Now())
	pk := pkHex(6)
	// plain kind-0 notes: 1 credit each. 700 pre-spent => the reject band
	// must fire at event ~300 instead of ~1001. Strikes will take over
	// after 3 consecutive rejects; what matters is WHERE the first
	// non-accept appeared.
	var firstHit int = -1
	var firstReason string
	for i := 1; i <= 320; i++ {
		v := runOneReason(t, w, mkEvent(idStr(i), pk, 0, ""), "10.0.0.1")
		if v.action != "accept" {
			firstHit = i
			firstReason = v.reason
			break
		}
	}
	if firstHit < 290 || firstHit > 310 {
		t.Fatalf("credit 700 must move the reject band to ~event 300, hit at %d (%s)", firstHit, firstReason)
	}
}

func TestEphemeralNoPubkeyCap(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.Valve5min = 100000
	cfg.Limits.PubkWeek = 100000
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pkHex(7): 0.5})
	w, _ := boot(cfg, time.Now())
	for i := 1; i <= 20; i++ {
		v := runOneReason(t, w, mkEvent(idStr(i), pkHex(7), 25000, ""), "1.2.3.4")
		if v.action != "accept" {
			t.Fatalf("ephemeral event %d unexpectedly rejected: %+v", i, v)
		}
	}
}

func TestSimilarTextWave(t *testing.T) {
	cfg := testConfig(t)
	cfg.Algo3.BaseLimit = 10
	cfg.Algo3.MaxSpamStore = 50
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pkHex(8): 0.5})
	w, _ := boot(cfg, time.Now())
	base := "limited time offer buy now with discount code spring sale event happening today only"
	sawSimilar, sawNonAccept := false, false
	for i := 0; i < 12; i++ {
		content := fmt.Sprintf("%s (variant %d)", base, i%3)
		v := runOneReason(t, w, mkEvent(idStr(100+i), pkHex(8), 1, content), "2.3.4.5")
		if v.action != "accept" {
			sawNonAccept = true
		}
		if v.reason == "similar-shadow" || v.reason == "similar-band" {
			sawSimilar = true
		}
	}
	if !sawNonAccept || !sawSimilar {
		t.Fatalf("similar wave must trip algo3 (similar=%v nonAccept=%v)", sawSimilar, sawNonAccept)
	}
}

func TestSameImageShadow(t *testing.T) {
	cfg := testConfig(t)
	cfg.Algo3.BaseLimit = 30 // image limit = 10
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pkHex(9): 0.5})
	w, _ := boot(cfg, time.Now())
	url := "https://example.com/pic.jpg"
	sawImage := false
	for i := 0; i < 40; i++ {
		v := runOneReason(t, w, mkEvent(idStr(200+i), pkHex(9), 1, url), "3.4.5.6")
		if v.reason == "image-same-shadow" || v.reason == "image-same-band" {
			sawImage = true
		}
	}
	if !sawImage {
		t.Fatal("same-image repetition must trip algo3's image branch")
	}
}

func TestFeedWritesAndDownsampling(t *testing.T) {
	cfg := testConfig(t)
	cfg.Feed.RejectRowsPerKey = 3
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	pk := pkHex(10)
	// 10 accepts
	for i := 0; i < 10; i++ {
		runOne(t, w, mkEvent(idStr(300+i), pk, 0, ""), "4.5.6.7")
	}
	// force the reject band (limit 100): pre-spend 150 => rows land at
	// spent ~151-160, inside (>100, <=200)
	w.ipC.Inc("4.5.6.7", 150)
	for i := 0; i < 10; i++ {
		runOne(t, w, mkEvent(idStr(400+i), pk, 0, ""), "4.5.6.7")
	}
	// feed: 10 accepts + 3 reject rows (downsampled at 3/key/window)
	n := 0
	accepts, rejects := 0, 0
	w.feed.Flush()
	_ = w.feed.db.Iter(nil, func(k, v []byte) bool {
		var row feedRow
		if json.Unmarshal(v, &row) == nil {
			n++
			switch row.Verdict {
			case "accept":
				accepts++
			case "reject":
				rejects++
			}
		}
		return true
	})
	if accepts != 10 {
		t.Fatalf("accept rows: %d", accepts)
	}
	if rejects != 3 {
		t.Fatalf("reject rows should be downsampled to 3, got %d", rejects)
	}
	_ = n
}

func TestPenaltiesZhAndURLs(t *testing.T) {
	cfg := testConfig(t)
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	pk := pkHex(11)
	// zh content: +7 penalty per event
	runOne(t, w, mkEvent(idStr(1), pk, 1, "这是一段中文内容"), "5.6.7.8")
	if got := w.ipC.Spent("5.6.7.8"); got != 1+7 {
		t.Fatalf("zh penalty: %d", got)
	}
	// url from low-wot: +20 +1 (+50 if image ext)
	runOne(t, w, mkEvent(idStr(2), pk, 1, "look https://spam.example/x.jpg now"), "5.6.7.9")
	if got := w.ipC.Spent("5.6.7.9"); got != 1+20+1+50 {
		t.Fatalf("url+pic penalty: %d", got)
	}
}

// TestFeedTrace verifies the per-event decision record lands in feed
// rows: the numbers each stage saw when it made its call.
func TestFeedTrace(t *testing.T) {
	cfg := testConfig(t)
	hbTs := nowUnix()
	// low-WoT sender with a low comp2 score -> barzakh-score trace
	buildWotDB(t, cfg.DB.WoTPath, nil)
	buildDiscernDB(t, cfg.DB.DiscernPath,
		map[string]adjVal{pkHex(1): {mult: 1, score: 1.0, credit: 0, flags: 0, has: true}},
		nil, nil, &hbTs, 0)
	w, _ := boot(cfg, time.Now())
	ptag := []string{"p", pkHex(2)}
	// ladder reject: pre-spend into the reject band (ip_hour=100)
	w.ipC.Inc("1.1.1.1", 30)
	v := runOneReason(t, w, mkEvent(idStr(2), pkHex(3), 1, "another note https://b.example/y.jpg here", ptag), "1.1.1.1")
	if v.reason != "ladder-reject" {
		t.Fatalf("expected ladder-reject, got %+v", v)
	}
	// barzakh-score reject (pkHex(1), p-tagged kind 1, score 1.0 <= 2.0)
	v = runOneReason(t, w, mkEvent(idStr(3), pkHex(1), 1, "tagging someone from a scored sender", ptag), "2.2.2.2")
	if v.reason != "barzakh-score" {
		t.Fatalf("expected barzakh-score, got %+v", v)
	}

	// collect traces by id
	traces := map[string]*traceData{}
	w.feed.Flush()
	_ = w.feed.db.Iter(nil, func(k, val []byte) bool {
		var row feedRow
		if json.Unmarshal(val, &row) == nil && row.Trace != nil {
			traces[row.ID] = row.Trace
		}
		return true
	})
	tr1 := traces[idStr(2)]
	if tr1 == nil || tr1.Pen == nil || tr1.Spent == 0 || tr1.Lim != 100 {
		t.Fatalf("ladder trace wrong: %+v", tr1)
	}
	if tr1.Pen.URL == 0 || tr1.Pen.Pic == 0 {
		t.Fatalf("penalty breakdown missing url/pic: %+v", tr1.Pen)
	}
	if tr1.AdjN != nil {
		t.Fatalf("unscored sender must not carry adjn trace: %+v", tr1.AdjN)
	}
	tr2 := traces[idStr(3)]
	if tr2 == nil || tr2.Bzk == nil || tr2.Bzk.Score == nil || *tr2.Bzk.Score != 1.0 {
		t.Fatalf("barzakh trace wrong: %+v", tr2)
	}
	if tr2.AdjN == nil || tr2.AdjN.Score != 1.0 {
		t.Fatalf("scored sender must carry adjn trace: %+v", tr2.AdjN)
	}
}

func TestDailyQuotaSignalsAndShadows(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.IPHOUR = 1000 // keep the hourly ladder out of the way
	cfg.Limits.IPDAY = 5
	if err := os.MkdirAll(filepath.Dir(cfg.Limits.FloodLog), 0o755); err != nil {
		t.Fatal(err)
	}
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	ip := "5.5.5.5"
	pk := pkHex(11)
	var last verdict
	sawWarning := false
	for i := 1; i <= 6; i++ {
		v := runOneReason(t, w, mkEvent(idStr(i), pk, 0, ""), ip)
		if i == 5 {
			if v.action != "accept" || v.msg != msgDailyWarn || v.reason != "daily-warn" {
				t.Fatalf("expected pre-ban daily warning on event 5, got %+v", v)
			}
			sawWarning = true
		}
		if i == 6 {
			last = v
		}
	}
	if !sawWarning {
		t.Fatal("missing daily warning")
	}
	if last.reason != "daily-quota" || last.action != "reject" || last.msg == "" {
		t.Fatalf("expected daily-quota as client-visible reject on event 6, got %+v", last)
	}
	// dedup: another over-quota event must not append a second line
	runOneReason(t, w, mkEvent(idStr(7), pk, 0, ""), ip)
	logb, err := os.ReadFile(cfg.Limits.FloodLog)
	if err != nil {
		t.Fatal(err)
	}
	sig := "daily_quota_ip " + ip + " "
	if n := strings.Count(string(logb), sig); n != 1 {
		t.Fatalf("expected exactly 1 daily_quota_ip line, got %d:\n%s", n, logb)
	}
}

func TestLoopbackExemptFromQuotas(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.Valve5min = 1
	cfg.Limits.IPHOUR = 1
	cfg.Limits.IPDAY = 1
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	pk := pkHex(13)
	for _, src := range []string{"127.0.0.1", "::1"} {
		for i := 1; i <= 5; i++ {
			v := runOneReason(t, w, mkEvent(idStr(i), pk, 0, ""), src)
			if v.action != "accept" {
				t.Fatalf("loopback %s event %d should bypass quotas, got %+v", src, i, v)
			}
		}
	}
}

func TestKindWeights(t *testing.T) {
	cfg := defaultConfig()
	if got := kindMult(cfg.Kinds, 30078); got != 2.0 {
		t.Fatalf("30078 weight=%v want 2.0", got)
	}
	if got := kindMult(cfg.Kinds, 1059); got != 0.5 {
		t.Fatalf("1059 weight=%v want 0.5 (unknown)", got)
	}
	if got := kindMult(cfg.Kinds, 1); got != 1.0 {
		t.Fatalf("kind1 weight=%v want 1.0", got)
	}
}

func TestAddressablePenaltyBase(t *testing.T) {
	cfg := defaultConfig()
	w := &warden{cfg: cfg}
	for _, kind := range []int64{30023, 30078, 39999} {
		ctx := &eventCtx{ev: &eventFields{Kind: kind}, tru: 0}
		toAdd, pen := w.penalties(ctx)
		if toAdd != 2 || pen.Base != 2 {
			t.Fatalf("kind %d base cost=%d pen.Base=%d want 2", kind, toAdd, pen.Base)
		}
	}
	ctx := &eventCtx{ev: &eventFields{Kind: 1059}, tru: 0}
	if toAdd, pen := w.penalties(ctx); toAdd != 1 || pen.Base != 1 {
		t.Fatalf("1059 base cost=%d pen.Base=%d want 1", toAdd, pen.Base)
	}
}

func TestMixedCasePubkeyCanonicalized(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.IPHOUR = 1000
	cfg.Limits.Valve5min = 100000
	now := nowUnix()
	pk := pkHex(21)
	upper := strings.ToUpper(pk)
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pk: 0.5})
	buildDiscernDB(t, cfg.DB.DiscernPath, map[string]adjVal{
		pk: {mult: 0.25, score: 0, credit: 0, flags: 1, has: true},
	}, nil, nil, &now, 0)
	w, _ := boot(cfg, time.Now())

	// Mixed-case pubkey must hit the lowercase adj_npub row (force-shadow),
	// not bypass it as a different key.
	v := runOneReason(t, w, mkEvent(idStr(1), upper, 1, "mixed case test"), "12.0.0.1")
	if v.reason != "adj-force-shadow" || v.action != "reject" {
		t.Fatalf("mixed-case pubkey bypassed force-shadow: %+v", v)
	}
	if a := w.discern.AdjNpub(upper, time.Now()); a.flags&adjFlagForceShadow == 0 {
		t.Fatalf("AdjNpub did not normalize mixed-case key: %+v", a)
	}

	// Same key must share per-pubkey counters regardless of case.
	cfg2 := testConfig(t)
	cfg2.Limits.IPHOUR = 1000
	cfg2.Limits.Valve5min = 100000
	buildWotDB(t, cfg2.DB.WoTPath, map[string]float32{pk: 0.5})
	w2, _ := boot(cfg2, time.Now())
	for i := 1; i <= 4; i++ {
		p := pk
		if i%2 == 0 {
			p = upper
		}
		runOne(t, w2, mkEvent(idStr(10+i), p, 0, ""), "12.0.0.2")
	}
	if got := w2.pubkC.Spent(pk); got != 4 {
		t.Fatalf("mixed-case pubkey split pubk counters: spent=%d want 4", got)
	}
}

func TestValveReplayDoesNotStrikeVictim(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.Valve5min = 3
	cfg.Limits.IPHOUR = 1000
	buildWotDB(t, cfg.DB.WoTPath, map[string]float32{pkHex(22): 0.5})
	w, _ := boot(cfg, time.Now())
	pk := pkHex(22)
	// Three normal accepts reset/keep consec 0; then replays over the valve.
	for i := 1; i <= 6; i++ {
		runOne(t, w, mkEvent(idStr(700+i), pk, 0, ""), "13.0.0.1")
	}
	if w.strikes.Banned(pk, nowUnix()) {
		t.Fatal("valve over-limit replay must not strike the event's pubkey")
	}
}

func TestStrikeBannedDoesNotRearmOnRejects(t *testing.T) {
	cfg := testConfig(t)
	cfg.Limits.IPHOUR = 2
	cfg.Limits.ShadowMult = 100
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	pk := pkHex(24)
	start := nowUnix()
	for i := 0; i < 3; i++ {
		w.strikes.Record(pk, false, start)
	}
	if !w.strikes.Banned(pk, start) {
		t.Fatal("strike did not open")
	}
	w.strikes.mu.Lock()
	until := w.strikes.perPubk[pk].until
	w.strikes.mu.Unlock()
	for i := 1; i <= 9; i++ {
		v := runOneReason(t, w, mkEvent(idStr(900+i), pk, 0, ""), "15.0.0.1")
		if v.reason != "strike" {
			t.Fatalf("expected strike shadow, got %+v", v)
		}
	}
	w.strikes.mu.Lock()
	until2 := w.strikes.perPubk[pk].until
	w.strikes.mu.Unlock()
	if until2 != until {
		t.Fatalf("rejects while banned extended strike: %d -> %d", until, until2)
	}
}

func TestImageSeenOrderBoundedOnRepeat(t *testing.T) {
	cfg := testConfig(t)
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	url := "https://example.com/repeat.jpg"
	for i := 0; i < 5000; i++ {
		if got := w.spam.imageSeen(url); got != int64(i+1) {
			t.Fatalf("count=%d want %d", got, i+1)
		}
	}
	w.spam.mu.RLock()
	orderLen := len(w.spam.imgOrder)
	mapLen := len(w.spam.imgSeen)
	w.spam.mu.RUnlock()
	if orderLen != 1 || mapLen != 1 {
		t.Fatalf("repeated URL grew order: order=%d map=%d", orderLen, mapLen)
	}

	cfg.Algo3.ImgSeenCap = 3
	cfg2 := testConfig(t)
	cfg2.Algo3.ImgSeenCap = 3
	buildWotDB(t, cfg2.DB.WoTPath, nil)
	w2, _ := boot(cfg2, time.Now())
	for i := 0; i < 5000; i++ {
		w2.spam.imageSeen(fmt.Sprintf("https://example.com/p%d.jpg", i))
	}
	w2.spam.mu.RLock()
	orderLen = len(w2.spam.imgOrder) - w2.spam.imgHead
	mapLen = len(w2.spam.imgSeen)
	w2.spam.mu.RUnlock()
	if mapLen > 3 || orderLen > 4096+3 {
		t.Fatalf("image cache not bounded: order=%d map=%d", orderLen, mapLen)
	}
}

func TestSpamzAppendCap(t *testing.T) {
	cfg := testConfig(t)
	buildWotDB(t, cfg.DB.WoTPath, nil)
	w, _ := boot(cfg, time.Now())
	w.spam.mu.Lock()
	w.spam.fBytes = maxSpamzBytes
	w.spam.mu.Unlock()
	w.spam.markSpam("unique spam content beyond the cap")
	st, err := os.Stat(cfg.Algo3.SpamzFile)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 0 {
		t.Fatalf("spamz wrote past cap: size=%d", st.Size())
	}
}
