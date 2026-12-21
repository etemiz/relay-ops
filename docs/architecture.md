# Architecture

relay-ops is the defense stack for the strfry relays (nostr.mom and
nos.lol). It was designed during (and hardened by) real connection-flood
and spam attacks and now runs in production. Besides the core
warden/discernd/wot/sim loop documented here, the full stack includes the
network-level bansuite, the optional two-shard mux, the remote kind-1984
bunker, and the long-term iprep ledger — see the top-level README for the
component map.

```
              nostr clients
                   |
                 nginx (limit_conn/limit_req, ufw bans)
                   |
               strfry s114 (REQ rate caps)
                   | stdin/stdout plugin protocol (one line in, one out)
                   v
   +-----------  warden (Go)  <1ms/event ---------------------------+
   | RAM: 5-min valve (high-WoT npub / low-WoT IP), strike cache,   |
   |     dedup, MinHash/LSH (LSH rebuilt at boot from spam corpus)  |
   | LMDB (owner): counters.mdb, feed.mdb                           |
   | LMDB (reader): wot-db (comp3), discern.mdb (comp2)              |
   +----------------------+-----------------------------------------+
                          | feed rows (all verdicts + sourceInfo,
                          |  flood-downsampled, pruned after 48h)
                          v
   +----------- discernd (python, own systemd service) -------------+
   | text pipeline: prefilter -> WoT gate -> per-pubkey batching    |
   |   -> LLM -> EMA -> adj tables; deterministic layers never stop  |
   | image pipeline: URL fetch -> vision LLM -> credit + 1984 report |
   | reports: kind-1984 -> rep_fight (reporter-WoT-weighted)         |
   | heartbeat: ok/degraded/down; LLM circuit breaker                |
   +----------------------+-----------------------------------------+
                          | adj tables (limit_mult, credit_spent,
                          |  score, flags), rep_fight, 365d reps
                          v
                    warden reads (µs, mmap)

   wot (comp3, separate repo): crawls kind-3 contact lists,
   propagates trust from roots, writes wot-db.
```

## Design rules

1. **One writer per LMDB environment.** warden owns counters.mdb +
   feed.mdb; discernd owns discern.mdb; wot owns wot-db. Readers use
   LMDB read transactions (mmap, ~µs). No sockets, no shared state,
   no process ever blocks another. A crash of either side never wedges
   the other.
2. **The verdict path is pure and in-RAM where it matters.** The flood
   valve, strike cache and dedup never touch disk, so flood protection
   survives ANY dependency failure (the fail-closed layer). Everything
   else fails open with rate-limited alert lines (a corrupted db must
   never turn the relay read-only for legit users).
3. **No pow walls.** Ladder: over limit -> client-visible reject band;
   at 2x -> silent shadow; 3 consecutive rejects -> 1h insta-shadow
   strike. The legacy pow escape hatch was removed by operator decision.
4. **29751 is dead.** The old kind-29751 nostr control channel (scores
   posted as signed events from bots on another machine) is replaced by
   direct LMDB tables. No own-bots, no cross-machine nostr coupling.
5. **comp2 sees everything warden decides.** The feed carries accepts,
   rejects AND shadows (flood-downsampled) with the sourceInfo IP that
   strfry's own DB does not store. Scoring barzakh-shadowed events
   resolves the legacy limbo where p-tagged low-WoT users could never
   get scored and looped forever.
6. **LLM flakiness is weather, not error.** Deterministic layers
   (prefilter, jaccard flood, reports, decay, heartbeat) never need the
   LLM. Score failures freeze the EMA (never learn wrong values); the
   circuit breaker degrades the heartbeat so warden fail-closes barzakh
   for unknown keys until the LLM returns.

## LMDB layouts

- **wot-db** (comp3): sub-db `tru`, key = 32-byte pubkey, value =
  float32 LE score in (0,1].
- **counters.mdb** (warden): sub-dbs `pubk_cur`/`pubk_prev` (weekly
  rollover; spent = cur+prev over ~14d), `ip_cur`/`ip_prev` (hourly
  rollover; spent over ~2h), `ipday_cur`/`ipday_prev` (daily rollover),
  and `ipweek` (rolling 7 daily buckets per tracked IP). Keys: hex
  pubkey / IP string. Values: uint64 LE weighted event counts (ipweek:
  7 buckets + lastDay). Write-behind (~5s batches).
- **feed.mdb** (warden): sub-db `feed`, key = 8-byte BE seq, value =
  JSON row {seq, ts, verdict, reason, kind, pubkey, ip, id, event,
  trace}. trace (when [feed] trace = true) is the per-event decision
  record: {tru, adjn/adjip {m,s,c,f}, pen {b,zh,url,pic,pt,asym},
  spent, lim, sim, img, repf, bzk {s,hba,hbs,hbk}, eph, mk, strike} —
  every number each pipeline stage saw, the calibration dataset for
  post-hoc LLM audits. Comp2 tails it with a persisted cursor.
- **discern.mdb** (discernd):
  - `adj_npub` (key: hex pubkey) and `adj_ip24` (key: family byte
    4/6 + 3B v4 / 8B v6 prefix): value `[mult f32][score f32][credit
    u64][flags u32]` — 20 bytes LE. mult multiplies the key's limit;
    credit adds to warden's own counters (comp2-spent punishment);
    flag bit0 = force-shadow.
  - `rep_fight` (key: 32-byte pubkey, value f32): report-scored
    reputations from kind-1984 processing (warden's algo5 reads).
  - `rep_npub`/`rep_ip24`: long-term (365d, decaying) reputations.
  - `text_state`: per-pubkey {count, ema} for batch scheduling.
  - `score_log`: comp2's decision record — every text finish (mode,
    category, score, ema, cost, batch event ids) and image finding;
    key = 8B BE ts + 8B BE ctr, pruned after score_log_days (30d).
    Joins with warden's feed traces for calibration audits.
  - `reports`: raw incoming kind-1984 report ledger (who reported what,
    tag type, whether the e-tag resolved); key = 8B BE ts + 8B BE ctr,
    never pruned.
  - `meta`: `heartbeat` = `[ts u64][status u8]` (0 ok, 1 degraded,
    2 down), `feed_cursor`, and one-time migration markers.

## Verdict semantics

- `accept` -> stored; `reject` -> client-visible refusal with msg;
  `shadowReject` (internal action; feed records it as `shadow`) -> event
  dropped, client receives a visible `reject` with a message.
- Order: valve (RAM; high WoT keyed by npub, low WoT keyed by IP) ->
  dedup replay -> strike ban -> comp2 force-shadow ->
  [WoT branch: high = per-npub limits, low = per-IP limits] -> ladder ->
  algo3 (similar-text MinHash/LSH with a
  per-query candidate cap + same-image dedup) -> barzakh (low-WoT
  p-tagged; score-gated; fail-closed when comp2 is down) -> algo5
  (rep_fight).
- discernd deterministic shortcuts split by precision: hard-bad tags
  keep the full punishment; flood/buffer-overflow/link-limit finishes
  are SOFT (LLM-saver only: no EMA write, no force-shadow, no IP/24
  splash; credit only to an existing npub row). adj force-shadow is
  tri-state (set only after `force_shadow_min_finishes` confirmed-low
  finishes, cleared on recovery, preserved by image findings).
  Force-shadowed and strike feed rows are re-offered to the scorer
  (bounded by `force_rescore_max_count` and `force_rescore_per_hour`) so
  a single bad sample cannot mute a fresh sender permanently; clearing
  needs `force_clear_min_goods` good finishes; adj_ip24 credit is
  hard-capped.
- Penalties (weighted event costs) mirror the calibrated legacy values:
  zh content +7, URLs +20 low-WoT (÷3 high), pic/vid extension +50,
  p-tags ×2/20/10 by kind, tagged-tru asymmetry.

## What is deliberately NOT here

- The kind-29751 ingestion, pow walls, and per-event synchronous
  counter writes of the legacy policy (replaced per design decisions).
- Any secret. NSEC comes from the environment; endpoints from
  server-side config. ops/scan-secrets.sh guards the repo.
