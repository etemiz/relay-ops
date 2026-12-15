# relay-ops

Defense stack for [strfry](https://github.com/hoytech/strfry) nostr relays:
a fast Go write policy, an async LLM discernment daemon, and a simulator that
gates every calibration change.

Battle-tested on production relays (nostr.mom, nos.lol) through real
connection-flood and spam attacks. Designed for **mom-first deployment**:
everything is tried on the experimental relay before touching the stable one.

## Components

| Component | Language | Role |
|---|---|---|
| **warden** | Go | strfry writePolicy plugin. Per-event verdict in <1ms: flood valve (RAM), per-pubkey/per-IP counters, penalties, escalation ladder, MinHash/LSH similar-text detection, WoT-gated handling, barzakh fail-closed. Reads WoT + discernment tables from LMDBs owned by others; owns its counter + feed LMDBs. |
| **discernd** | Python | Async daemon. Tails warden's feed LMDB, scores text batches and images with a vision LLM, consumes/spends credits, adjusts per-key limits, keeps 365d npub + IP/24 reputations, processes kind-1984 reports (rep_fight), posts NSFW findings as kind-1984 events (optional, needs NSEC env). Never blocks warden: they talk only via LMDB. |
| **wot** | Python | (separate repo/module) Web-of-trust builder: crawls kind-3 contact lists, propagates trust from roots, writes `wot-db` LMDB that warden and discernd read. |
| **sim** | Python | Replay harness: pushes historical event dumps through old and new policies, diffs verdicts, LLM-audits the diffs, produces confusion matrices and go/no-go reports. Two phases: paradigm shift (old policy -> warden+discernd) and tuning within the new stack. |
| **bansuite** | Bash | Producer/consumer flood ban: conn/req/warden detectors queue candidate IPs, a consumer bans via ufw (comment = ban date) and kills banned IPs' connections (ss -K + conntrack), hourly expiry + slip sweeps. ufw is the single source of truth; oldest-first manual unban. |

## Data flow

```
strfry ──stdin/stdout──> warden (Go, <1ms/event)
                         ├─ reads (RO): wot-db, discern.mdb   [updated by others]
                         ├─ owns (RW): counters.mdb, feed.mdb
                         └─ RAM: valve, strikes, dedup, MinHash/LSH (rebuilt from spamz.txt)

discernd (python, own systemd service)
    ├─ tails feed.mdb (cursor in discern.mdb)
    ├─ text + image pipelines -> LLM (OpenAI-compatible, e.g. llama-swap)
    └─ writes discern.mdb: adj tables (limit_mult, credit_spent, score),
      365d reputations, rep_fight, heartbeat (ok/degraded/down)

wot (systemd service) ──writes──> wot-db
```

Design rule: **one writer per LMDB environment**. warden never writes what
discernd reads mid-flight and vice versa; readers use LMDB read transactions
(mmap, ~µs). No sockets between components; a crash of either never wedges
the other.

## Security notes

- No secrets in the repo. `NSEC` comes from the environment (systemd
  `EnvironmentFile`, chmod 600) and is used only in memory.
- discernd runs fine WITHOUT an NSEC: it warns and skips nostr posting.
- Example configs use placeholder endpoints; real ones live server-side.
- A pre-push scan blocks commits containing `nsec1…` keys (see ops/scan-secrets).

## Repo layout

```
warden/           Go write policy (single package main, zero external deps)
discern/          discernd.py + example config + system prompt
sim/              replay/diff/audit/report tooling
docs/             architecture + deployment + calibration docs
ops/              ops scripts (ban tooling, secret scan)
configs/          example configs (placeholders only)
```

## Build & test

```
cd warden && go build -o warden . && go test ./...
```

Requires liblmdb headers (`liblmdb-dev`), gcc (cgo), Go 1.22+.

discernd: python3.11+, `pip install lmdb` (and `nostr-sdk` only if you want
kind-1984 posting).

## Status

Under active development. See docs/ for the full design.
