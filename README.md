# relay-ops

Defense stack for [strfry](https://github.com/hoytech/strfry) nostr relays:
a fast Go write policy, an async LLM discernment daemon, a two-shard query
mux, IP ban automation, and a simulator that gates every calibration change.

We run this stack on our production relays: **nostr.mom** (experimental) and
**nos.lol** (stable). New features and tuning go to mom first; lol only
changes after mom soaks and the replay simulator says PASS.

## How the stack operates

Request and event flow on a relay:

```
nostr clients
      |
   nginx (TLS, connection/rate limits)
      |
      +--> bansuite (ufw bans from flood/quota evidence in logs)
      |
   mux (optional, two-shard read/write router)
      |
   strfry (recent shard + historical shard)
      |
      +--> warden (Go writePolicy plugin: verdict per incoming event)
      |        |-------------------------------|
      |        reads: wot-db, discern.mdb     owns: counters.mdb, feed.mdb
      |        RAM: flood valve, strikes, dedup, MinHash/LSH
      |
      +--> feed.mdb (all verdicts + source IP + optional decision trace)
                    |
                    v
             discernd (async Python daemon)
               - text and image scoring through an OpenAI-compatible LLM
               - writes adjustment tables, reputations, heartbeat into discern.mdb
               - optional kind-1984 reports through the remote bunker
                    |
                    v
               bunker (separate machine, holds relay NSEC, posts only kind-1984)

wot (separate component/repo) --writes--> wot-db (read by warden and discernd)
iprepd --tails score_log--> iprep.mdb (long-term confirmed-offender ledger)
```

The core rule is **the write path must never block**:

- `warden` answers strfry in under a millisecond. Its flood valve, strike
  cache, and dedup live in RAM, so flood protection works even if every
  disk-backed dependency is broken.
- `warden` and `discernd` never talk over a socket. They share only LMDB
  files, with **one writer per environment**: warden owns `counters.mdb` and
  `feed.mdb`; discernd owns `discern.mdb`; the WoT builder owns `wot-db`.
  Readers attach read-only. A crash on either side never wedges the other.
- Unknown/low-trust p-tagged traffic (`barzakh`) fails closed while discernd's
  heartbeat is stale. Everything else fails open with rate-limited alerts.
- `bansuite` is the network-level backstop: it turns repeated flood, quota,
  or warden valve evidence into dated `ufw` deny rules, then kills matching
  established connections with `ss -K` and `conntrack -D`.

Deployment follows a mom-first loop: change -> unit/e2e tests -> replay sim
(phase 1 migration or phase 2 tuning, including comp2-down scenario) ->
deploy to mom -> soak/watch -> only then consider lol.

## Components

| Component | Language | Role |
|---|---|---|
| **warden** | Go | strfry writePolicy plugin. Per-event verdict: flood valve (RAM; high-WoT npub / low-WoT IP), per-pubkey/per-IP counters, penalties, escalation ladder, MinHash/LSH similar-text detection, WoT-gated handling, barzakh fail-closed. Owns its counter + feed LMDBs; reads WoT and discernment tables read-only. |
| **discernd** | Python | Async daemon. Tails warden's feed, scores text batches and images with a vision LLM, consumes/spends credits, adjusts per-key limits, keeps 365d npub + IP/24 reputations, processes kind-1984 reports (`rep_fight`), posts NSFW findings through the remote bunker. |
| **wot** | (separate repo) | Web-of-trust builder: crawls kind-3 contact lists, propagates trust from roots, writes `wot-db` LMDB. |
| **mux** | Go | Optional two-shard relay front: routes reads/writes between a recent shard and a historical shard, caps filters/counts, carries a deletion queue + janitor, exposes local metrics. |
| **bansuite** | Bash | Producer/consumer flood ban: conn/req/warden/quota detectors queue candidate IPs; consumer bans via ufw (comment = ban date) and kills banned connections; hourly expiry + slip sweeps. ufw is the single source of truth. |
| **bunker** | Python | Separate-machine HTTP signer for kind-1984 reports. Holds the relay identity `NSEC`; the relay box never does. Structurally scoped to kind-1984 only. |
| **iprep** | Python | Long-term IP reputation ledger built from discernd's confirmed `score_log` findings, keyed by /32 and /24, with crash-safe cursors. Policy consumption is specified in `docs/iprep.md`. |
| **health** | Bash + Python | Standalone health probes (LMDB heartbeat/feed/readers, write + read self-tests, LLM/bunker reachability) and a configurable terminal status panel with per-run JSON stats. See `health/README.md`. |
| **conformance** | Python | Isolated relay protocol/policy conformance suite: NIP-01/02/09/11/28/40/42/45/70/77, limits, fanout modes, and write-plugin checks against temporary loopback relays. See `conformance/README.md`. |
| **sim** | Python | Replay harness: pushes historical event dumps through old and new policies, diffs verdicts, LLM-audits diffs, produces confusion matrices and go/no-go reports. |

## Data flow details

```
warden owns: counters.mdb (pubk/ip/day/week rolling budgets), feed.mdb
             (verdict rows + sourceInfo IP + optional trace)
discernd owns: discern.mdb (adj limit multipliers, credits, flags,
               rep_fight, 365d reps, text_state, score_log, heartbeat)
wot owns: wot-db (32-byte pubkey -> float32 trust score)
iprepd writes: iprep.mdb (ip32/ip24 confirmed offense history + cursors)
mux state: boundary file + deletion queue (jsonl) + optional janitor
bansuite state: ufw rules + append-only ban log + producer queue
```

## Security notes

- No secrets in the repo. `NSEC` and `BUNKER_TOKEN` come from environment
  files (chmod 600, systemd `EnvironmentFile`) and are used only in memory.
- discernd runs fine WITHOUT an NSEC: it warns and skips nostr posting.
- Example configs use placeholder endpoints; real paths/endpoints live
  server-side and are ignored by git.
- A pre-push scan blocks commits containing `nsec1…` keys, credential
  patterns, and private endpoints (see `ops/scan-secrets.sh`).
- Publish with `git archive` or a fresh clone; never publish runtime logs,
  binaries, or local config files.

## Repo layout

```
warden/           Go write policy (single package main)
discern/          discernd.py + example config + system prompt
mux/              Go two-shard relay mux + tests
internal/         shared Go helpers (LMDB bindings, MinHash/LSH)
bunker/           remote kind-1984 signer service
iprep/            long-term IP reputation daemon + tests
bansuite/         ufw flood-ban producer/consumer scripts
health/           health probes + configurable terminal status panel
conformance/      isolated relay conformance suite (NIP + policy limits)
sim/              replay/diff/audit/report tooling
tests/e2e/        full warden <-> discernd <-> mock LLM integration tests
ops/              secret scan, split migration, split-lab, runbooks
configs/          example configs (placeholders only)
docs/             architecture, deployment, calibration, iprep design
```

## Build & test

```
# Go: warden, mux, internal tests
go test ./...
go build -o dist/warden ./warden/
go build -o dist/relaymux ./mux/

# Python integration/unit checks
python3 tests/e2e/run_e2e.py
python3 iprep/iprep_test.py
python3 -m py_compile health/*.py

# Shell tests
bash bansuite/ufwlib.sh --selftest
```

Requires liblmdb headers (`liblmdb-dev`), gcc (cgo), Go 1.22+.

Python: python3.11+, `pip install lmdb` (and `nostr-sdk>=0.39` only on the
bunker machine; Pillow optional for WebP image conversion; `websocket-client`
for split-lab probes). See `discern/requirements.txt`.

## Status

Under active development. See `docs/` for the full design and
`docs/deployment.md` for the rollout checklist.
