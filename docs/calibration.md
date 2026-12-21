# Calibration notes

The constants default to the mom branch of the legacy python policy —
years of production tuning. Changing them goes through sim (component
4), never straight to prod.

## What maps to what (legacy -> warden)

| legacy (python wp)            | warden config                    |
|---|---|
| g_lim_in_5min                  | limits.valve_5min (RAM only; high-WoT npub / low-WoT IP) |
| g_lim_in_hour                  | limits.ip_hour                  |
| lim_in_days                    | limits.pubk_week                |
| reset_every_days                | code: weekly/hourly rollovers   |
| tru_needed_for_pubk_based_algos| wot.high                        |
| tru_needed_for_more_events     | wot.more_events                 |
| g_tru_needed_for_cheap_url     | wot.cheap_url                    |
| tru_needed_for_free_tags       | wot.free_tags                   |
| url_penalty / g_pic_vid_penalty| penalties.url_low / picvid       |
| base_limit_similar, max_spam_storage, lsh_limit, spam_forget_seconds | algo3.* |
| rep_fight_to_ban               | algo5.rep_fight_to_ban          |
| pow walls (6-8 hex)            | REMOVED -> ladder reject band + shadow at shadow_mult |
| pubk_strike_bans (hardened)    | ladder.strike_*                 |
| kind-29751 ingestion           | REMOVED -> discernd LMDB tables |

## New knobs with no legacy equivalent

- `limits.ip_day` — per-IP daily (24h rollover, ~24-48h window) weighted
  budget. Above `quota_warn_band` (0.8) accepted events return `OK true`
  with a warning message; exceeding it rejects the event with a
  client-visible error (stored as a shadow for the feed) and appends one
  `daily_quota_ip` line to the flood log per IP per day; flood-ban.sh
  turns that into a dated ufw ban. This is the escalation companion to
  `ip_hour` (which only throttles via the ladder).
- `limits.ip_week` — per-IP **rolling 7-day** weighted budget (7 daily
  buckets). Above `quota_warn_band` accepted events carry a weekly
  warning; over it rejects with `weekly-quota` and appends one
  `weekly_quota_ip` line per IP per 24h; flood-ban.sh turns that into a
  dated ufw ban (WEEKLY_ENABLED). Only IPs above a daily floor (~500
  units) are tracked, so the map stays bounded.
- `limits.reject_band` / `shadow_mult` — where the client-visible
  reject band ends and the reject-with-message tier starts (1.0 / 2.0).
  Shadows are dropped from storage but now return `OK false` + an error
  message to the client.
- `algo3.lsh_query_cap` — per-query LSH candidate budget (1000);
  boot corpus + wave clusters made uncapped queries O(50 x cluster).
- `discernd.ip24_credit_cap` — one sender's sin must not eat a shared
  exit's budget (300 vs mom's 1500/2h ip ladder; pass-2 observed up
  to 2,598 uncapped).
- `barzakh.score_reject` — discernd EMA at/below which low-WoT p-tagged
  events reject (2.0, mirrors the legacy discern3 threshold). Phase-2
  measured the band 45-50% ham for ANY threshold in [1,3] under
  qwen3vl-8b (it scores news/aggregator ham near 0): threshold tuning
  is a dead end, system-prompt tuning is the phase-3 lead.
- `discernd.adj_*` — EMA-to-limit-mult mapping (0.25 floor below EMA 2,
  1.0 above EMA 5), force-shadow at EMA <= 0.5 (LLM-confirmed finishes
  only; deterministic shortcuts never set it; recovery clears it).
- `discernd.*_decay_hourly` — punishments fade (0.99/hour ~ 0.78/day);
  the legacy equivalent was "until the weekly reset".
- `feed.reject_rows_per_key` — flood downsampling (20/5min/key).

## Known calibration leads (from the attack logs + wp-debug mining)

- The legacy `too_low_tru_for_tagging` rejects (~11.5k/40h while discern
  was down) mostly disappear once discernd is alive: verify in sim that
  the remainder are true positives.
- Stale rep_fight entries caused ~2.7k rejects/40h with the old bot
  dead; the new decay makes this self-healing — verify entries aged out
  in sim replays.
- akin's LSH with b=50,r=2 at min_jaccard 0.3 buckets text with true
  Jaccard ≈ >0.55; if sim phase-2 shows similar-text misses, consider an
  exact-Jaccard re-verification pass or a second sharper index.
- WoT thresholds were tuned against the OLD mostar-db scores; the new
  wot-db distribution differs — the first sim phase-1 run must include
  a spot-check of high-WoT senders against both DBs before trusting
  `wot.high`.
- Phase-2 measured leads (2026-10-02, sim sim4 vs sim3 on the same
  window): (a) qwen3vl-8b scores some ham (news/aggregator) near 0 ->
  the barzakh band is ~45-50% ham at any threshold in [1,3]; tune the
  system prompt, not the knob. (b) The global machine-kind cap was
  reverted 2026-11-06: a per-kind global allowance is the wrong shape
  for abuse control. These events now use the normal per-IP/per-pubkey
  budgets and ladder. (c) shortcut-caught spam with lenient LLM scores
  passes once the shortcuts are demoted (19/40 of the shadow->accept
  stratum); ladder/rates still bound them.

## The gate

No constant ships without a sim verdict. Phase-1 (migration) uses
audited transitions; phase-2 (tuning) uses FP/FN deltas on the stored
corpus + the comp2-down scenario replay.

## 2026-12-04 — force-shadow was a single-sample fresh-user ban

A probe found fresh pubkeys rejected after their first accepted note with
`not acceptable at this point`. It was not a cooldown: comp2 scored the
first note 0.0 ~3 s later, set `adj_npub.flags` bit0 (force-shadow), and
warden rejected every later event from that key. Force rows were never
re-scored, so the flag was permanent. At the time, 97%+ of force-shadow
flags had exactly one confirmed finish (mom 26.5k, lol 31.7k), and ~9.6%
of LLM finishes were score 0.

Fix (mom first, then lol):

- `force_shadow_min_finishes = 2` — force-shadow requires two confirmed
  (non-soft) finishes at/below `force_shadow_ema`. `text_state.hard`
  counts those finishes; soft shortcuts do not count.
- `force_rescore_max_count = 10` — feed rows with reason
  `adj-force-shadow` are re-offered to the text scorer (urgent on the
  next sweep) while `hard` is below the cap, so a false positive clears
  after later good content; strike reason rows are re-scored too, and
  `force_rescore_per_hour = 60` caps this work. Recovery needs
  `force_clear_min_goods = 2` good finishes above the EMA threshold.
- One-time migration `force_min_finishes_v1` clears flags on keys with
  fewer than two confirmed finishes. It is guarded by a `meta` marker
  and runs at discernd startup; back up `discern.mdb` first.
- One-time repair `migrate_force_shadow_v2` (marker
  `force_min_finishes_v2`, 2026-12-15): v1 counted soft finishes as
  evidence on rows without a `hard` counter, so flags survived on
  mostly-soft histories. v2 clears bit0 on every flagged key whose text
  state has no `hard` counter; the fixed `finish()` logic rebuilds `hard`
  from confirmed signals only.

Verified on mom with a fresh key: notes 1–3 accepted, the first score-0
sample no longer forced, recovery cleared the flag after a good `gm`
batch, and later notes accepted. Backups were kept server-side before
deployment.
