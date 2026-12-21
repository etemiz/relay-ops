package main

// warden config: defaults mirror the mom branch of the legacy python
// write policy. Every value is overridable
// via TOML; unknown keys are hard errors.

import (
	"fmt"
	"os"
	"strconv"
)

type Config struct {
	Relay   RelayCfg
	DB      DBCfg
	Limits  LimitsCfg
	Kinds   KindsCfg
	WoT     WoTCfg
	Pen     PenCfg
	Ladder  LadderCfg
	Algo3   Algo3Cfg
	Algo5   Algo5Cfg
	Barzakh BarzakhCfg
	Feed    FeedCfg
}

type RelayCfg struct {
	Name string
}

type DBCfg struct {
	Dir         string // counters.mdb + feed.mdb live here (warden-owned)
	WoTPath     string // comp3 wot-db (read-only)
	DiscernPath string // comp2 discern.mdb (read-only)
	MapSize     int64
}

type LimitsCfg struct {
	Valve5min     int64   // per-npub (high WoT) / per-IP (low WoT) events per 5-min window (RAM only)
	IPHOUR        int64   // per-IP weighted events per 2h window (hourly rollover)
	IPDAY         int64   // per-IP weighted events per ~24-48h window; over = daily-quota ban signal
	IPWEEK        int64   // per-IP weighted events per rolling 7d window; over = weekly-quota ban signal
	PubkWeek      int64   // per-npub weighted events per 14d window (weekly rollover)
	RejectBand    float64 // multiple of limit where client-visible reject starts
	ShadowMult    float64 // multiple of limit where reject-with-message + strike starts
	QuotaWarnBand float64 // fraction of ip_day/ip_week where accept carries a warning
	FloodLog      string  // flood_from_ip lines for flood-ban.sh pickup
	FloodLogEvery int64
}

type KindsCfg struct {
	WellKnown         []int64 // kinds without the unknown-kind limit penalty
	ZapKinds          []int64
	ZapMult           float64
	RelayChkKinds     []int64
	RelayChkMult      float64
	UnknownDiv        float64
	AddressableWeight int64 // absolute weight for kinds 30000-39999
}

type WoTCfg struct {
	High       float64 // npub-based algos above this
	MoreEvents float64 // x3 pubk limit above this
	CheapURL   float64 // url penalty relaxes above this
	FreeTags   float64 // p-tag costs relax above this
}

type PenCfg struct {
	ZhAdd      int64 // extra cost for zh content
	URLLow     int64 // url penalty below CheapURL
	URLHighDiv int64 // url penalty /= URLHighDiv above CheapURL
	PicVid     int64 // extra cost for pic/vid URLs below CheapURL
	PTagK7     int64 // per p-tag cost kind 7
	PTagK4     int64 // per p-tag cost kind 4
	PTagOther  int64 // per p-tag cost other kinds
	PTagAsym   int64 // asymmetry multiplier (kind 1, low wot)
}

type LadderCfg struct {
	StrikeRejects int64 // consecutive rejects before strike
	StrikeHours   float64
	DedupMax      int64 // dedup cache entries before reset
	StrikeLog     string
}

type Algo3Cfg struct {
	BaseLimit     int64   // base_limit_similar
	MaxSpamStore  int64   // max_spam_storage
	LSHLimit      int64   // keep at most this many LSH labels
	LSHQueryCap   int64   // max distinct candidates examined per LSH query (0 = exact)
	SpamForgetS   int64   // LSH evict check interval
	MinJaccard    float64 // shared-bands / 50 threshold for "similar"
	SpamzFile     string  // spam corpus (append; newline-escaped contents)
	SpamLast      int64   // corpus lines loaded at boot
	ImageLimitDiv int64   // image-only posts: limit = BaseLimit / ImageLimitDiv
	ImageShadow   float64 // image counter multiple -> shadow
	ImageReject   float64 // image counter multiple -> reject band
	ImgSeenCap    int64   // image URL map size cap (evict oldest)
}

type Algo5Cfg struct {
	RepFightToBan float64
}

type BarzakhCfg struct {
	HeartbeatStaleS int64   // older heartbeat = comp2 considered down
	ScoreReject     float64 // score <= this -> reject
	Kinds           []int64 // 42, 1311: always gated
	Kind1NeedsPTags bool    // kind 1 gated only when it carries p tags
}

type FeedCfg struct {
	Enabled          bool
	Trace            bool  // embed the per-event decision trace in feed rows
	PruneH           int64 // delete feed rows older than this many hours
	RejectRowsPerKey int64 // per key per 5-min window: first N reject/shadow rows stored
}

func defaultConfig() Config {
	return Config{
		Relay: RelayCfg{Name: "nostr.mom"},
		DB: DBCfg{
			Dir:         "warden-db",
			WoTPath:     "wot-db",
			DiscernPath: "warden-db/discern.mdb",
			MapSize:     10 << 30,
		},
		Limits: LimitsCfg{
			Valve5min:     5000,
			IPHOUR:        2000,
			IPDAY:         10000,
			IPWEEK:        15000,
			PubkWeek:      40000,
			RejectBand:    1.0,
			ShadowMult:    2.0,
			QuotaWarnBand: 0.8,
			FloodLog:      "txt/warden-flood.log",
			FloodLogEvery: 500,
		},
		Kinds: KindsCfg{
			WellKnown:         []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 1984, 9734, 9735, 10002, 10011, 10012},
			ZapKinds:          []int64{9734, 9735},
			ZapMult:           5.0,
			RelayChkKinds:     []int64{10011, 10012},
			RelayChkMult:      3.0,
			UnknownDiv:        2.0,
			AddressableWeight: 2,
		},
		WoT: WoTCfg{
			High:       0.01,
			MoreEvents: 0.05,
			CheapURL:   0.03,
			FreeTags:   0.03,
		},
		Pen: PenCfg{
			ZhAdd:      7,
			URLLow:     20,
			URLHighDiv: 3,
			PicVid:     50,
			PTagK7:     2,
			PTagK4:     20,
			PTagOther:  10,
			PTagAsym:   10,
		},
		Ladder: LadderCfg{
			StrikeRejects: 3,
			StrikeHours:   1.0,
			DedupMax:      200000,
			StrikeLog:     "txt/warden-strikes.log",
		},
		Algo3: Algo3Cfg{
			BaseLimit:     400,
			MaxSpamStore:  700,
			LSHLimit:      100000,
			LSHQueryCap:   1000,
			SpamForgetS:   120,
			MinJaccard:    0.3,
			SpamzFile:     "txt/spamz.txt",
			SpamLast:      100000,
			ImageLimitDiv: 3,
			ImageShadow:   3.0,
			ImageReject:   0.5,
			ImgSeenCap:    100000,
		},
		Algo5:   Algo5Cfg{RepFightToBan: -0.10},
		Barzakh: BarzakhCfg{HeartbeatStaleS: 600, ScoreReject: 2.0, Kinds: []int64{42, 1311}, Kind1NeedsPTags: true},
		Feed:    FeedCfg{Enabled: true, Trace: true, PruneH: 48, RejectRowsPerKey: 20},
	}
}

func loadConfig(path string) (Config, error) {
	cfg := defaultConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}
	doc, err := parseTOML(string(raw))
	if err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}

	known := map[string]map[string]bool{}
	// Sections may be omitted (defaults apply), but any section present
	// in the file must be a known one — catches [limit] vs [limits].
	for name := range doc {
		switch name {
		case "relay", "db", "limits", "kinds", "wot", "penalties", "ladder", "algo3", "algo5", "barzakh", "feed":
		default:
			return cfg, fmt.Errorf("in %s: unknown config section [%s]", path, name)
		}
	}
	must := func(sec string) (*section, error) {
		vals, ok := doc[sec]
		if !ok {
			vals = map[string]tomlVal{} // absent section: all defaults
		}
		if known[sec] == nil {
			known[sec] = map[string]bool{}
		}
		return &section{name: sec, vals: vals}, nil
	}
	track := func(sec, key string) { known[sec][key] = true }

	s, err := must("relay")
	if err != nil {
		return cfg, err
	}
	cfg.Relay.Name, _ = s.str("name", cfg.Relay.Name)
	track("relay", "name")

	s, err = must("db")
	if err != nil {
		return cfg, err
	}
	if cfg.DB.Dir, err = s.str("dir", cfg.DB.Dir); err != nil {
		return cfg, err
	}
	if cfg.DB.WoTPath, err = s.str("wot_path", cfg.DB.WoTPath); err != nil {
		return cfg, err
	}
	if cfg.DB.DiscernPath, err = s.str("discern_path", cfg.DB.DiscernPath); err != nil {
		return cfg, err
	}
	if cfg.DB.MapSize, err = s.numI("map_size", cfg.DB.MapSize); err != nil {
		return cfg, err
	}
	track("db", "dir")
	track("db", "wot_path")
	track("db", "discern_path")
	track("db", "map_size")

	s, err = must("limits")
	if err != nil {
		return cfg, err
	}
	if cfg.Limits.Valve5min, err = s.numI("valve_5min", cfg.Limits.Valve5min); err != nil {
		return cfg, err
	}
	if cfg.Limits.IPHOUR, err = s.numI("ip_hour", cfg.Limits.IPHOUR); err != nil {
		return cfg, err
	}
	if cfg.Limits.IPDAY, err = s.numI("ip_day", cfg.Limits.IPDAY); err != nil {
		return cfg, err
	}
	if cfg.Limits.IPWEEK, err = s.numI("ip_week", cfg.Limits.IPWEEK); err != nil {
		return cfg, err
	}
	if cfg.Limits.PubkWeek, err = s.numI("pubk_week", cfg.Limits.PubkWeek); err != nil {
		return cfg, err
	}
	if cfg.Limits.RejectBand, err = s.num("reject_band", cfg.Limits.RejectBand); err != nil {
		return cfg, err
	}
	if cfg.Limits.ShadowMult, err = s.num("shadow_mult", cfg.Limits.ShadowMult); err != nil {
		return cfg, err
	}
	if cfg.Limits.QuotaWarnBand, err = s.num("quota_warn_band", cfg.Limits.QuotaWarnBand); err != nil {
		return cfg, err
	}
	if cfg.Limits.FloodLogEvery, err = s.numI("flood_log_every", cfg.Limits.FloodLogEvery); err != nil {
		return cfg, err
	}
	if cfg.Limits.FloodLog, err = s.str("flood_log", cfg.Limits.FloodLog); err != nil {
		return cfg, err
	}
	track("limits", "valve_5min")
	track("limits", "ip_hour")
	track("limits", "ip_day")
	track("limits", "ip_week")
	track("limits", "pubk_week")
	track("limits", "reject_band")
	track("limits", "shadow_mult")
	track("limits", "quota_warn_band")
	track("limits", "flood_log")
	track("limits", "flood_log_every")

	s, err = must("kinds")
	if err != nil {
		return cfg, err
	}
	if cfg.Kinds.WellKnown, err = s.numArrI("well_known", cfg.Kinds.WellKnown); err != nil {
		return cfg, err
	}
	if cfg.Kinds.ZapKinds, err = s.numArrI("zap_kinds", cfg.Kinds.ZapKinds); err != nil {
		return cfg, err
	}
	if cfg.Kinds.ZapMult, err = s.num("zap_mult", cfg.Kinds.ZapMult); err != nil {
		return cfg, err
	}
	if cfg.Kinds.RelayChkKinds, err = s.numArrI("relaycheck_kinds", cfg.Kinds.RelayChkKinds); err != nil {
		return cfg, err
	}
	if cfg.Kinds.RelayChkMult, err = s.num("relaycheck_mult", cfg.Kinds.RelayChkMult); err != nil {
		return cfg, err
	}
	if cfg.Kinds.UnknownDiv, err = s.num("unknown_div", cfg.Kinds.UnknownDiv); err != nil {
		return cfg, err
	}
	if cfg.Kinds.AddressableWeight, err = s.numI("addressable_weight", cfg.Kinds.AddressableWeight); err != nil {
		return cfg, err
	}
	for _, k := range []string{"well_known", "zap_kinds", "zap_mult", "relaycheck_kinds", "relaycheck_mult", "unknown_div", "addressable_weight"} {
		track("kinds", k)
	}

	s, err = must("wot")
	if err != nil {
		return cfg, err
	}
	if cfg.WoT.High, err = s.num("high", cfg.WoT.High); err != nil {
		return cfg, err
	}
	if cfg.WoT.MoreEvents, err = s.num("more_events", cfg.WoT.MoreEvents); err != nil {
		return cfg, err
	}
	if cfg.WoT.CheapURL, err = s.num("cheap_url", cfg.WoT.CheapURL); err != nil {
		return cfg, err
	}
	if cfg.WoT.FreeTags, err = s.num("free_tags", cfg.WoT.FreeTags); err != nil {
		return cfg, err
	}
	track("wot", "high")
	track("wot", "more_events")
	track("wot", "cheap_url")
	track("wot", "free_tags")

	s, err = must("penalties")
	if err != nil {
		return cfg, err
	}
	if cfg.Pen.ZhAdd, err = s.numI("zh_add", cfg.Pen.ZhAdd); err != nil {
		return cfg, err
	}
	if cfg.Pen.URLLow, err = s.numI("url_low", cfg.Pen.URLLow); err != nil {
		return cfg, err
	}
	if cfg.Pen.URLHighDiv, err = s.numI("url_high_div", cfg.Pen.URLHighDiv); err != nil {
		return cfg, err
	}
	if cfg.Pen.PicVid, err = s.numI("picvid", cfg.Pen.PicVid); err != nil {
		return cfg, err
	}
	if cfg.Pen.PTagK7, err = s.numI("ptag_kind7", cfg.Pen.PTagK7); err != nil {
		return cfg, err
	}
	if cfg.Pen.PTagK4, err = s.numI("ptag_kind4", cfg.Pen.PTagK4); err != nil {
		return cfg, err
	}
	if cfg.Pen.PTagOther, err = s.numI("ptag_other", cfg.Pen.PTagOther); err != nil {
		return cfg, err
	}
	if cfg.Pen.PTagAsym, err = s.numI("ptag_asym", cfg.Pen.PTagAsym); err != nil {
		return cfg, err
	}
	for _, k := range []string{"zh_add", "url_low", "url_high_div", "picvid", "ptag_kind7", "ptag_kind4", "ptag_other", "ptag_asym"} {
		track("penalties", k)
	}

	s, err = must("ladder")
	if err != nil {
		return cfg, err
	}
	if cfg.Ladder.StrikeRejects, err = s.numI("strike_rejects", cfg.Ladder.StrikeRejects); err != nil {
		return cfg, err
	}
	if cfg.Ladder.StrikeHours, err = s.num("strike_hours", cfg.Ladder.StrikeHours); err != nil {
		return cfg, err
	}
	if cfg.Ladder.DedupMax, err = s.numI("dedup_max", cfg.Ladder.DedupMax); err != nil {
		return cfg, err
	}
	if cfg.Ladder.StrikeLog, err = s.str("strike_log", cfg.Ladder.StrikeLog); err != nil {
		return cfg, err
	}
	track("ladder", "strike_rejects")
	track("ladder", "strike_hours")
	track("ladder", "dedup_max")
	track("ladder", "strike_log")

	s, err = must("algo3")
	if err != nil {
		return cfg, err
	}
	if cfg.Algo3.BaseLimit, err = s.numI("base_limit", cfg.Algo3.BaseLimit); err != nil {
		return cfg, err
	}
	if cfg.Algo3.MaxSpamStore, err = s.numI("max_spam_storage", cfg.Algo3.MaxSpamStore); err != nil {
		return cfg, err
	}
	if cfg.Algo3.LSHLimit, err = s.numI("lsh_limit", cfg.Algo3.LSHLimit); err != nil {
		return cfg, err
	}
	if cfg.Algo3.LSHQueryCap, err = s.numI("lsh_query_cap", cfg.Algo3.LSHQueryCap); err != nil {
		return cfg, err
	}
	if cfg.Algo3.SpamForgetS, err = s.numI("spam_forget_s", cfg.Algo3.SpamForgetS); err != nil {
		return cfg, err
	}
	if cfg.Algo3.MinJaccard, err = s.num("min_jaccard", cfg.Algo3.MinJaccard); err != nil {
		return cfg, err
	}
	if cfg.Algo3.SpamzFile, err = s.str("spamz_file", cfg.Algo3.SpamzFile); err != nil {
		return cfg, err
	}
	if cfg.Algo3.SpamLast, err = s.numI("spam_last", cfg.Algo3.SpamLast); err != nil {
		return cfg, err
	}
	if cfg.Algo3.ImageLimitDiv, err = s.numI("image_limit_div", cfg.Algo3.ImageLimitDiv); err != nil {
		return cfg, err
	}
	if cfg.Algo3.ImageShadow, err = s.num("image_shadow", cfg.Algo3.ImageShadow); err != nil {
		return cfg, err
	}
	if cfg.Algo3.ImageReject, err = s.num("image_reject", cfg.Algo3.ImageReject); err != nil {
		return cfg, err
	}
	if cfg.Algo3.ImgSeenCap, err = s.numI("img_seen_cap", cfg.Algo3.ImgSeenCap); err != nil {
		return cfg, err
	}
	for _, k := range []string{"base_limit", "max_spam_storage", "lsh_limit", "lsh_query_cap", "spam_forget_s", "min_jaccard", "spamz_file", "spam_last", "image_limit_div", "image_shadow", "image_reject", "img_seen_cap"} {
		track("algo3", k)
	}

	s, err = must("algo5")
	if err != nil {
		return cfg, err
	}
	if cfg.Algo5.RepFightToBan, err = s.num("rep_fight_to_ban", cfg.Algo5.RepFightToBan); err != nil {
		return cfg, err
	}
	track("algo5", "rep_fight_to_ban")

	s, err = must("barzakh")
	if err != nil {
		return cfg, err
	}
	if cfg.Barzakh.HeartbeatStaleS, err = s.numI("heartbeat_stale_s", cfg.Barzakh.HeartbeatStaleS); err != nil {
		return cfg, err
	}
	if cfg.Barzakh.ScoreReject, err = s.num("score_reject", cfg.Barzakh.ScoreReject); err != nil {
		return cfg, err
	}
	if cfg.Barzakh.Kinds, err = s.numArrI("kinds", cfg.Barzakh.Kinds); err != nil {
		return cfg, err
	}
	if cfg.Barzakh.Kind1NeedsPTags, err = s.boolean("kind1_needs_ptags", cfg.Barzakh.Kind1NeedsPTags); err != nil {
		return cfg, err
	}
	track("barzakh", "heartbeat_stale_s")
	track("barzakh", "score_reject")
	track("barzakh", "kinds")
	track("barzakh", "kind1_needs_ptags")

	s, err = must("feed")
	if err != nil {
		return cfg, err
	}
	if cfg.Feed.Enabled, err = s.boolean("enabled", cfg.Feed.Enabled); err != nil {
		return cfg, err
	}
	if cfg.Feed.Trace, err = s.boolean("trace", cfg.Feed.Trace); err != nil {
		return cfg, err
	}
	if cfg.Feed.PruneH, err = s.numI("prune_h", cfg.Feed.PruneH); err != nil {
		return cfg, err
	}
	if cfg.Feed.RejectRowsPerKey, err = s.numI("reject_rows_per_key", cfg.Feed.RejectRowsPerKey); err != nil {
		return cfg, err
	}
	track("feed", "enabled")
	track("feed", "trace")
	track("feed", "prune_h")
	track("feed", "reject_rows_per_key")

	// strictness: no unknown keys anywhere
	for sec, keys := range known {
		s := &section{name: sec, vals: doc[sec]}
		for _, k := range s.unknown(keys) {
			return cfg, fmt.Errorf("in %s: unknown config key [%s] %s", path, sec, k)
		}
	}

	// validation
	if cfg.Limits.Valve5min <= 0 || cfg.Limits.IPHOUR <= 0 || cfg.Limits.IPDAY <= 0 || cfg.Limits.IPWEEK <= 0 || cfg.Limits.PubkWeek <= 0 {
		return cfg, fmt.Errorf("limits must be positive")
	}
	if cfg.Limits.ShadowMult <= cfg.Limits.RejectBand {
		return cfg, fmt.Errorf("shadow_mult must be > reject_band")
	}
	if cfg.Limits.QuotaWarnBand <= 0 || cfg.Limits.QuotaWarnBand >= 1 {
		return cfg, fmt.Errorf("quota_warn_band must be > 0 and < 1")
	}
	if cfg.Kinds.AddressableWeight <= 0 {
		return cfg, fmt.Errorf("addressable_weight must be positive")
	}
	return cfg, nil
}

// numI: int64 view of a num value (rejects non-integers).
func (s *section) numI(key string, def int64) (int64, error) {
	v, ok := s.vals[key]
	if !ok {
		return def, nil
	}
	if v.kind != 'n' {
		return 0, fmt.Errorf("[%s] %s: want number", s.name, key)
	}
	if v.num != float64(int64(v.num)) {
		return 0, fmt.Errorf("[%s] %s: want integer", s.name, key)
	}
	return int64(v.num), nil
}

func (s *section) numArrI(key string, def []int64) ([]int64, error) {
	v, ok := s.vals[key]
	if !ok {
		return def, nil
	}
	if v.kind != 'A' {
		return nil, fmt.Errorf("[%s] %s: want number array", s.name, key)
	}
	out := make([]int64, len(v.nums))
	for i, n := range v.nums {
		if n != float64(int64(n)) {
			return nil, fmt.Errorf("[%s] %s: want integers", s.name, key)
		}
		out[i] = int64(n)
	}
	return out, nil
}

func itoa(i int64) string { return strconv.FormatInt(i, 10) }
