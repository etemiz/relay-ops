package main

// The decision pipeline. Ports the calibrated algorithms of the legacy
// python write policy into the new architecture:
//
//   valve (RAM; high WoT: per-npub, low WoT: per-IP) -> dedup replay ->
//   strike ban -> comp2 force-shadow -> [WoT branch]
//     high WoT: per-npub counters + penalties + ladder + algo3(similar)
//               + algo5(rep_fight)
//     low  WoT: per-IP counters + penalties + ladder + algo3 + barzakh
//               (comp2-score-gated p-tagged events) + algo5
//
// Intentional changes vs the legacy policy (per design decisions):
//   - no kind-29751 ingestion (comp2 talks LMDB directly)
//   - no pow walls: over limit -> client-visible reject band, at 2x ->
//     reject with an error message (kept out of storage as a shadow); 3
//     consecutive rejects -> 1h insta-shadow (strikes)
//   - barzakh shadowed/rejected events reach comp2 via the feed (the
//     legacy journald path only exposed accepts), so limbo resolves
//     itself instead of looping forever.

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/etemiz/relay-ops/internal/lmdb"
)

type pluginMsg struct {
	Type       string          `json:"type"`
	Event      json.RawMessage `json:"event"`
	ReceivedAt int64           `json:"receivedAt"`
	SourceType string          `json:"sourceType"`
	SourceInfo string          `json:"sourceInfo"`
}

type eventFields struct {
	ID      string            `json:"id"`
	Pubkey  string            `json:"pubkey"`
	Kind    int64             `json:"kind"`
	Content string            `json:"content"`
	Tags    []json.RawMessage `json:"tags"`
}

type verdict struct {
	action string // accept | reject | shadowReject
	msg    string
	reason string // machine-readable, goes to the feed
}

var (
	vAccept = verdict{"accept", "", ""}
)

// Client-facing messages for shadow decisions. The internal action stays
// shadowReject (feed keeps "shadow" for calibration), but encodeResponse
// turns it into a visible reject so clients learn why nothing was stored.
const (
	msgRateLimited   = "rate-limited: slow down matey"
	msgDailyLimit    = "daily event limit exceeded"
	msgWeeklyLimit   = "weekly event limit exceeded"
	msgDailyWarn     = "warning: approaching daily event limit"
	msgWeeklyWarn    = "warning: approaching weekly event limit"
	msgNotAcceptable = "blocked: not acceptable at this point"
)

// decision inputs gathered per event (mirrors the legacy prep block)
type eventCtx struct {
	ev      *eventFields
	src     string
	content string
	lang    string // "ko" | "ja" | "zh" | ""
	urls    []string
	nPTags  int64
	taggedP []string // up to 10, kind 1 asymmetry
	tru     float32
	adj     adjVal // npub adjustment (both branches use credit/mult/score)
	now     time.Time
	tr      *traceData
}

// traceData is the per-event decision record embedded in feed rows
// ([feed] trace = true): every number each pipeline stage saw when it
// made its call. For post-hoc calibration ("which decisions and
// numbers made it decide that way") — the phase-3 LLM audits read
// this joined with the event. Zero-value fields are omitted.
type traceData struct {
	Tru    float64   `json:"tru,omitempty"`    // wot score when fetched
	AdjN   *adjTrace `json:"adjn,omitempty"`   // npun adj {mult,score,credit,flags} when present
	AdjIP  *adjTrace `json:"adjip,omitempty"`  // ip/24 adj when read
	Pen    *penTrace `json:"pen,omitempty"`    // penalty breakdown when computed
	Spent  float64   `json:"spent,omitempty"`  // ladder spend at check (counters + credit)
	Lim    float64   `json:"lim,omitempty"`    // ladder effective limit (after mults)
	SpentD float64   `json:"spentd,omitempty"` // daily per-IP spend at check (low-WoT)
	LimD   float64   `json:"limd,omitempty"`   // daily per-IP quota (ip_day)
	SpentW float64   `json:"spentw,omitempty"` // rolling 7-day per-IP spend when tracked
	LimW   float64   `json:"limw,omitempty"`   // weekly per-IP quota (ip_week)
	Sim    int       `json:"sim,omitempty"`    // algo3 similar-label count when checked
	Img    int64     `json:"img,omitempty"`    // imageSeen count for image-only posts
	RepF   *float64  `json:"repf,omitempty"`   // rep_fight score when read
	Bzk    *bzkTrace `json:"bzk,omitempty"`    // barzakh gate values when gated
	Strike int64     `json:"strike,omitempty"` // consecutive rejects on a strike row
}

type adjTrace struct {
	Mult   float64 `json:"m"`
	Score  float64 `json:"s,omitempty"`
	Credit int64   `json:"c,omitempty"`
	Flags  uint32  `json:"f,omitempty"`
}

type penTrace struct {
	Base int64 `json:"b"` // the 1 every event costs
	Zh   int64 `json:"zh,omitempty"`
	URL  int64 `json:"url,omitempty"`
	Pic  int64 `json:"pic,omitempty"`
	PTag int64 `json:"pt,omitempty"`
	Asym int64 `json:"asym,omitempty"`
}

type bzkTrace struct {
	Score   *float64 `json:"s,omitempty"` // adj score when present
	HBAge   int64    `json:"hba,omitempty"`
	HBSt    byte     `json:"hbs,omitempty"`
	KnownHB bool     `json:"hbk,omitempty"`
}

type warden struct {
	cfg     Config
	valve   *valve
	strikes *strikes
	dedup   *dedup
	pubkC   *counters
	ipC     *counters
	ipDayC  *counters
	spam    *spamManager
	wot     *wotReader
	discern *discernReader
	feed    *feedWriter

	countersEnv *lmdb.Env
	week        *weeklyQuota

	// low-WoT daily-quota ban signal dedup: ip -> earliest next signal ts.
	// One flood-log line per IP per day (24h) is enough for flood-ban.sh.
	dailySignaled map[string]int64

	// weekly-quota ban signal dedup (same pattern, 24h).
	weeklySignaled map[string]int64

	pruneStop    chan struct{}
	pruneDone    chan struct{}
	pruneStarted bool

	feedFlushStop    chan struct{}
	feedFlushDone    chan struct{}
	feedFlushStarted bool

	maintStop    chan struct{}
	maintDone    chan struct{}
	maintStarted bool
}

func newWarden(cfg Config) (*warden, error) {
	w := &warden{
		cfg:            cfg,
		dailySignaled:  make(map[string]int64),
		weeklySignaled: make(map[string]int64),
	}
	return w, nil
}

// Decide runs the full pipeline for one plugin message. resp receives
// the raw response line (main writes it to stdout).
func (w *warden) Decide(msg *pluginMsg, rawEvent json.RawMessage, resp func(raw string)) {
	w.DecideAt(msg, rawEvent, resp, time.Now())
}

// DecideAt is Decide with an explicit policy clock (replay mode runs the
// whole pipeline on event time; live mode uses wall time via Decide).
func (w *warden) DecideAt(msg *pluginMsg, rawEvent json.RawMessage, resp func(raw string), now time.Time) {
	if msg.Type != "new" || len(msg.Event) == 0 {
		return // strfry 1.1.3 only sends "new"; anything else is ignored
	}
	var ev eventFields
	if err := json.Unmarshal(msg.Event, &ev); err != nil {
		stderrAlert("event-parse", err.Error())
		return // no id to answer; strfry will treat the event as errored
	}
	if ev.ID == "" || ev.Pubkey == "" {
		return
	}
	rawID := ev.ID
	idNorm, okID := normalizeHex64(ev.ID)
	pkNorm, okPK := normalizeHex64(ev.Pubkey)
	if !okID || !okPK {
		resp(encodeResponse(rawID, "reject", "invalid: malformed event id or pubkey"))
		return
	}
	ev.ID, ev.Pubkey = idNorm, pkNorm
	src := msg.SourceInfo

	// WoT is fetched before the valve so high-WoT senders are keyed by
	// npub and low-WoT senders by source IP. Reuse the same score later
	// in the decision pipeline; unavailable/zero WoT still falls back to
	// the per-IP valve.
	tru := w.wot.Get(ev.Pubkey, now)
	highWoT := tru > float32(w.cfg.WoT.High)

	// fast path: valve (RAM, always-on). Valve shadows never reach the
	// feed; low-WoT trips log the IP for flood-ban.sh, high-WoT trips
	// log the npub and stay out of bansuite. Loopback is exempt: only
	// local processes (the nos-status self-test) use it.
	// Never record a pubkey strike here: this runs before dedup and
	// signature-derived events can be replayed by anyone, so a strike
	// would let an attacker mute a victim's pubkey.
	if !isLoopbackSrc(src) {
		valveKey := valveKeyIP + src
		if highWoT {
			valveKey = valveKeyPubk + ev.Pubkey
		}
		if over, _ := w.valve.CheckAt(valveKey, now); over {
			resp(encodeResponse(rawID, "shadowReject", msgRateLimited))
			return
		}
	}

	// dedup: identical id from the same source replays the stored answer
	if e, ok := w.dedup.Lookup(rawID, src); ok {
		resp(e.resp)
		return
	}

	// strike ban: 1h insta-shadow. Do not count rejects while already
	// banned: repeated retries/replays must not keep extending the ban.
	if w.strikes.Banned(ev.Pubkey, now.Unix()) {
		tr := &traceData{Strike: w.strikes.Consec(ev.Pubkey)}
		w.feed.Write("shadow", "strike", &ev, src, rawEvent, now, tr)
		resp(encodeResponse(rawID, "shadowReject", msgRateLimited))
		return
	}

	tr := &traceData{}
	ctx := &eventCtx{
		ev:      &ev,
		src:     src,
		content: ev.Content,
		now:     now,
		tr:      tr,
	}
	ctx.lang = cjkDetect(ctx.content)
	ctx.urls = findURLs(ctx.content)
	ctx.countPTags()
	ctx.tru = tru
	ctx.adj = w.discern.AdjNpub(ev.Pubkey, now)
	tr.Tru = float64(ctx.tru)
	if ctx.adj.has {
		tr.AdjN = &adjTrace{Mult: float64(ctx.adj.mult), Score: float64(ctx.adj.score),
			Credit: ctx.adj.credit, Flags: ctx.adj.flags}
	}

	// comp2 hard ban (adj flag)
	if ctx.adj.has && ctx.adj.flags&adjFlagForceShadow != 0 {
		w.feed.Write("shadow", "adj-force-shadow", &ev, src, rawEvent, now, tr)
		resp(encodeResponse(rawID, "shadowReject", msgNotAcceptable))
		return
	}

	var v verdict
	if highWoT {
		v = w.pubkPath(ctx)
	} else {
		v = w.ipPath(ctx)
	}

	w.strikes.Record(ev.Pubkey, v.action == "accept", now.Unix())
	w.feed.Write(feedVerdict(v.action), v.reason, &ev, src, rawEvent, now, tr)
	resp(encodeResponse(rawID, v.action, v.msg))
	w.dedup.Store(rawID, src, encodeResponse(rawID, v.action, v.msg), v.action, v.reason)
}

func feedVerdict(action string) string {
	switch action {
	case "accept":
		return "accept"
	case "reject":
		return "reject"
	default:
		return "shadow"
	}
}

// ---- high-WoT path: per-npub limits ----

func (w *warden) pubkPath(ctx *eventCtx) verdict {
	ev := ctx.ev
	toAdd, pen := w.penalties(ctx)
	w.pubkC.Inc(ev.Pubkey, toAdd)
	ctx.tr.Pen = pen

	effLim := float64(w.cfg.Limits.PubkWeek) * kindMult(w.cfg.Kinds, ev.Kind)
	if ctx.tru > float32(w.cfg.WoT.MoreEvents) {
		effLim *= 3
	}
	if ctx.adj.has {
		effLim *= float64(ctx.adj.mult)
	}
	spent := float64(w.pubkC.Spent(ev.Pubkey) + ctx.adj.credit)
	ctx.tr.Spent, ctx.tr.Lim = spent, effLim

	if v := ladderCheck(spent, effLim, w.cfg.Limits); !isAccept(v) {
		return v
	}
	if v := w.algo3(ctx); !isAccept(v) {
		return v
	}
	return w.algo5(ctx)
}

// ---- low-WoT path: per-IP limits + barzakh ----

func (w *warden) ipPath(ctx *eventCtx) verdict {
	toAdd, pen := w.penalties(ctx)
	ctx.tr.Pen = pen

	// loopback: local-only sources (nos-status self-test) skip per-IP
	// counters and the ladder entirely; content checks still apply.
	warnMsg, warnReason := "", ""
	if !isLoopbackSrc(ctx.src) {
		w.ipC.Inc(ctx.src, toAdd)
		w.ipDayC.Inc(ctx.src, toAdd)

		// daily quota: the hourly ladder only throttles, the daily quota
		// escalates sustained senders to a ufw ban (flood-ban.sh pickup).
		dayLim := float64(w.cfg.Limits.IPDAY)
		daySpent := float64(w.ipDayC.Spent(ctx.src))
		ctx.tr.SpentD, ctx.tr.LimD = daySpent, dayLim
		if daySpent > dayLim {
			w.signalDailyQuota(ctx.src, daySpent, ctx.now)
			return verdict{"shadowReject", msgDailyLimit, "daily-quota"}
		}
		if daySpent > dayLim*w.cfg.Limits.QuotaWarnBand {
			warnMsg, warnReason = msgDailyWarn, "daily-warn"
		}

		// weekly quota: rolling 7-day weighted units. Catches senders that
		// stay under the hourly/daily windows but grind all week; signals
		// flood-ban.sh for a ufw ban. Promotion floor keeps the tracker
		// bounded (see weekly.go).
		if w.week != nil {
			weekSum, tracked := w.week.Inc(ctx.src, toAdd, w.ipDayC.Today(ctx.src), ctx.now)
			if tracked {
				weekLim := float64(w.cfg.Limits.IPWEEK)
				ctx.tr.SpentW, ctx.tr.LimW = float64(weekSum), weekLim
				if float64(weekSum) > weekLim {
					w.signalWeeklyQuota(ctx.src, float64(weekSum), ctx.now)
					return verdict{"shadowReject", msgWeeklyLimit, "weekly-quota"}
				}
				if warnMsg == "" && float64(weekSum) > weekLim*w.cfg.Limits.QuotaWarnBand {
					warnMsg, warnReason = msgWeeklyWarn, "weekly-warn"
				}
			}
		}

		ipAdj := w.discern.AdjIP24(ip24Key(ctx.src), ctx.now)
		if ipAdj.has {
			ctx.tr.AdjIP = &adjTrace{Mult: float64(ipAdj.mult), Score: float64(ipAdj.score),
				Credit: ipAdj.credit, Flags: ipAdj.flags}
		}
		effLim := float64(w.cfg.Limits.IPHOUR)
		if ipAdj.has {
			effLim *= float64(ipAdj.mult)
		}
		spent := float64(w.ipC.Spent(ctx.src) + ipAdj.credit)
		ctx.tr.Spent, ctx.tr.Lim = spent, effLim

		if v := ladderCheck(spent, effLim, w.cfg.Limits); !isAccept(v) {
			return v
		}
	}
	if v := w.algo3(ctx); !isAccept(v) {
		return v
	}
	if v := w.barzakh(ctx); !isAccept(v) {
		return v
	}
	v := w.algo5(ctx)
	if isAccept(v) && warnMsg != "" {
		return verdict{"accept", warnMsg, warnReason}
	}
	return v
}

// signalDailyQuota writes at most one daily_quota_ip line per IP per 24h
// so flood-ban.sh can queue a ban without the flood log growing unbounded.
// Runs on the single event-loop goroutine, so the map needs no lock.
func (w *warden) signalDailyQuota(ip string, spent float64, now time.Time) {
	ts := now.Unix()
	if next, ok := w.dailySignaled[ip]; ok && ts < next {
		return
	}
	if len(w.dailySignaled) > 200_000 {
		w.dailySignaled = make(map[string]int64)
	}
	w.dailySignaled[ip] = ts + 86400
	w.valve.logLine("daily_quota_ip", ip, int64(spent), ts)
}

// signalWeeklyQuota is the weekly companion: at most one
// weekly_quota_ip line per IP per 24h so flood-ban.sh can queue a ban
// without the flood log growing unbounded.
func (w *warden) signalWeeklyQuota(ip string, spent float64, now time.Time) {
	ts := now.Unix()
	if next, ok := w.weeklySignaled[ip]; ok && ts < next {
		return
	}
	if len(w.weeklySignaled) > 200_000 {
		w.weeklySignaled = make(map[string]int64)
	}
	w.weeklySignaled[ip] = ts + weekLogInterval
	w.valve.logLine("weekly_quota_ip", ip, int64(spent), ts)
}

// ---- pieces ----

func isAccept(v verdict) bool { return v.action == "accept" }

// ladderCheck: spent over reject_band -> client-visible reject; over
// shadow_mult -> reject with an error message (stored as a shadow).
func ladderCheck(spent, effLim float64, L LimitsCfg) verdict {
	if spent > effLim*L.ShadowMult {
		return verdict{"shadowReject", msgRateLimited, "ladder-shadow"}
	}
	if spent > effLim*L.RejectBand {
		return verdict{"reject", "rate-limited: slow down matey", "ladder-reject"}
	}
	return vAccept
}

// kindMult: zap x5, relay-check x3, unknown kinds /2 (legacy algo2).
func kindMult(K KindsCfg, kind int64) float64 {
	m := 1.0
	for _, k := range K.ZapKinds {
		if k == kind {
			return K.ZapMult
		}
	}
	for _, k := range K.RelayChkKinds {
		if k == kind {
			return K.RelayChkMult
		}
	}
	if kind >= 30000 && kind <= 39999 {
		return float64(K.AddressableWeight)
	}
	for _, k := range K.WellKnown {
		if k == kind {
			return m
		}
	}
	return m / K.UnknownDiv
}

// penalties ports to_add_with_penalties: zh content, URLs (wot-gated),
// pic/vid extension, p-tag costs + tagged-tru asymmetry. Returns the
// weighted cost and the breakdown for the decision trace.
func (w *warden) penalties(ctx *eventCtx) (int64, *penTrace) {
	ev := ctx.ev
	toAdd := int64(1)
	if ev.Kind >= 30000 && ev.Kind <= 39999 {
		toAdd = w.cfg.Kinds.AddressableWeight
	}
	pen := &penTrace{Base: toAdd}
	if len(ctx.content) > 0 && ctx.lang == "zh" {
		toAdd += w.cfg.Pen.ZhAdd
		pen.Zh = w.cfg.Pen.ZhAdd
	}
	if len(ctx.urls) > 0 {
		tru := ctx.tru
		if tru < float32(w.cfg.WoT.CheapURL) {
			c := w.cfg.Pen.URLLow + int64(len(ctx.urls))
			toAdd += c
			pen.URL = c
			u := strings.ToLower(ctx.urls[0])
			if hasSuffixAny(u, picVidExts) {
				toAdd += w.cfg.Pen.PicVid
				pen.Pic = w.cfg.Pen.PicVid
			}
		} else {
			c := w.cfg.Pen.URLLow/w.cfg.Pen.URLHighDiv + int64(len(ctx.urls))
			toAdd += c
			pen.URL = c
		}
	}
	if ctx.nPTags > 0 && ctx.tru < float32(w.cfg.WoT.FreeTags) {
		mul := w.cfg.Pen.PTagOther
		switch ev.Kind {
		case 7:
			mul = w.cfg.Pen.PTagK7
		case 4:
			mul = w.cfg.Pen.PTagK4
		}
		c := ctx.nPTags * mul
		toAdd += c
		pen.PTag = c
		if ev.Kind == 1 {
			asym := int64(0)
			for _, tp := range ctx.taggedP {
				if len(tp) != 64 {
					continue
				}
				truTagged := w.wot.Get(tp, ctx.now)
				ratio := float64(truTagged) / (float64(ctx.tru) + 0.01)
				asym += int64(ratio * float64(w.cfg.Pen.PTagAsym))
			}
			toAdd += asym
			pen.Asym = asym
		}
	}
	return toAdd, pen
}

var picVidExts = []string{".jpg", ".jpeg", ".png", ".gif", ".webp", ".webm", ".mov", ".mp4", ".avi", ".mkv"}
var imageExts = []string{".jpg", ".png", ".jpeg", ".gif", ".webp"}

// algo3 ports the similar-text + same-image detection.
func (w *warden) algo3(ctx *eventCtx) verdict {
	ev := ctx.ev
	if ev.Kind != 1 && ev.Kind != 42 {
		return vAccept
	}
	content := ctx.content

	// image-only post?
	if len(ctx.urls) == 1 {
		u := ctx.urls[0]
		if len(content)-len(u) < 6 && hasSuffixAny(strings.ToLower(u), imageExts) {
			limit := w.cfg.Algo3.BaseLimit / w.cfg.Algo3.ImageLimitDiv
			n := w.spam.imageSeen(u)
			ctx.tr.Img = n
			if float64(n) > float64(limit)*w.cfg.Algo3.ImageShadow {
				return verdict{"shadowReject", msgRateLimited, "image-same-shadow"}
			}
			if float64(n) > float64(limit)*w.cfg.Algo3.ImageReject {
				return verdict{"reject", "rate-limited: slow down matey", "image-same-band"}
			}
			return vAccept
		}
	}

	if len(content) > 15 { // n_gram guard, legacy value
		limit := w.cfg.Algo3.BaseLimit
		if len(ctx.urls) > 0 {
			limit /= 4
		}
		if ctx.lang == "zh" {
			limit /= 5
		}
		similars := w.spam.similarCheck(ev.ID, content)
		ctx.tr.Sim = similars
		if similars > int(w.cfg.Algo3.MaxSpamStore) {
			w.spam.removeSimilar(ev.ID)
			w.spam.markSpam(content)
			return verdict{"shadowReject", msgRateLimited, "similar-shadow"}
		}
		if similars > int(limit) {
			w.spam.markSpam(content)
			return verdict{"shadowReject", msgRateLimited, "similar-shadow"}
		}
		if similars > int(limit)/2 {
			w.spam.markSpam(content)
			return verdict{"reject", "rate-limited: slow down matey", "similar-band"}
		}
	}
	return vAccept
}

// algo5: rep_fight (comp2-owned report scoring).
func (w *warden) algo5(ctx *eventCtx) verdict {
	score, ok := w.discern.RepFight(ctx.ev.Pubkey)
	if ok {
		s := float64(score)
		ctx.tr.RepF = &s
		if s < w.cfg.Algo5.RepFightToBan {
			return verdict{"reject", "blocked: not acceptable at this point (10)", "rep-fight"}
		}
	}
	return vAccept
}

// barzakh: low-WoT p-tagged events are gated on comp2's score for the
// npub. Score exists: <= ScoreReject -> reject. No score yet: comp2
// alive -> shadow (it will score this npub from the feed); comp2 down
// (or degraded long) -> reject (fail-closed, legacy behavior).
func (w *warden) barzakh(ctx *eventCtx) verdict {
	ev := ctx.ev
	gated := false
	if ev.Kind == 1 && ctx.nPTags > 0 && w.cfg.Barzakh.Kind1NeedsPTags {
		gated = true
	}
	for _, k := range w.cfg.Barzakh.Kinds {
		if ev.Kind == k {
			gated = true
		}
	}
	if !gated {
		return vAccept
	}
	bzk := &bzkTrace{}
	defer func() { ctx.tr.Bzk = bzk }()
	if ctx.adj.has {
		s := float64(ctx.adj.score)
		bzk.Score = &s
		if s <= w.cfg.Barzakh.ScoreReject {
			return verdict{"reject", "blocked: not acceptable at this point (7)", "barzakh-score"}
		}
		return vAccept // high discern score: continue (later checks apply)
	}
	age, status, known := w.discern.Heartbeat(ctx.now)
	bzk.HBAge, bzk.HBSt, bzk.KnownHB = age, status, known
	if known && age < w.cfg.Barzakh.HeartbeatStaleS && status != hbDown {
		return verdict{"shadowReject", msgNotAcceptable, "barzakh"}
	}
	return verdict{"reject", "blocked: not acceptable at this point (8)", "barzakh-down"}
}

const hbDown = 2 // discernd heartbeat status codes: 0 ok, 1 degraded, 2 down

// ---- content prep helpers ----

func cjkDetect(text string) string {
	for _, r := range text {
		switch {
		case r >= 0xAC00 && r <= 0xD7A3:
			return "ko"
		case r >= 0x3040 && r <= 0x30FF:
			return "ja"
		case r >= 0x4E00 && r <= 0x9FFF:
			return "zh"
		}
	}
	return ""
}

var urlRe = regexpCompile(`https?://\S+`)

func findURLs(content string) []string {
	if !strings.Contains(content, "http") {
		return nil
	}
	return urlRe.FindAllString(content, -1)
}

func hasSuffixAny(s string, suffixes []string) bool {
	for _, sx := range suffixes {
		if strings.HasSuffix(s, sx) {
			return true
		}
	}
	return false
}

// countPTags fills ctx.nPTags and ctx.taggedP (kinds 1, 4, 7; first 10
// values, legacy behavior).
func (ctx *eventCtx) countPTags() {
	if ctx.ev.Kind != 1 && ctx.ev.Kind != 4 && ctx.ev.Kind != 7 {
		return
	}
	for _, raw := range ctx.ev.Tags {
		var tag []json.RawMessage
		if err := json.Unmarshal(raw, &tag); err != nil || len(tag) < 2 {
			continue
		}
		var name string
		if err := json.Unmarshal(tag[0], &name); err != nil || name != "p" {
			continue
		}
		var val string
		if err := json.Unmarshal(tag[1], &val); err != nil {
			continue
		}
		ctx.nPTags++
		if len(ctx.taggedP) < 10 {
			ctx.taggedP = append(ctx.taggedP, val)
		}
	}
}
