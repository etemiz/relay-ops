# bansuite — flood ban/unban automation

Producer/consumer suite that bans flood IPs via ufw and keeps banned IPs
connection-free. It was rewritten from an earlier single-script version for
one governing idea:

**ufw is the single source of truth for "who is banned".** No record files,
no parallel bookkeeping, no drift to audit. Every v4 `DENY IN` rule with a
source IP is a banned IP; its ufw comment is its metadata (tag + date).

## How it operates

```
PRODUCERS (evidence -> queue)              CONSUMER (flood-ban.sh, every 5 min)
  conn:   ss :443 >= CONN_THRESHOLD              1. parse `ufw status` once -> BANNED
  req:    rate-limit hits >= REQ_MIN_HITS        2. hourly: expiry (delete oc-* rules
  warden: valve trips >= WMIN_HITS (24h)            older than TTL, capped at
  daily:  daily_quota_ip >= DAILY_MIN_HITS (24h)    EXPIRY_MAX_PER_RUN) + slip sweep
  weekly: weekly_quota_ip >= WEEKLY_MIN_SIGNALS     (one conntrack -L dump; banned IPs
          (7d, WEEKLY_ENABLED=1)                     holding entries of any state/port
            |                                          get conntrack -D + ss -K)
            |                                   3. drain queue (cap MAX_BANS_PER_RUN,
            v                                      rest deferred): skip protected /
  logs/banq.txt (ip<TAB>type<TAB>detail)             already-banned -> ufw insert 1
            |                                      deny ... comment "oc-ban <date> <type>"
  consumed same run, deduped by IP                 4. kill: live :443 conns of every
UNBAN (unban.sh, operator, manual)                    ufw-banned IP (ss -K) + conntrack -D
  oldest-first N by comment date
```

Queue durability is deliberately ignored: producers re-derive their evidence
every run (fresh ss snapshot, cumulative log greps, 24h valve window), so a
lost/undrained queue costs nothing.

The current banned set still lives only in ufw, but ban **lifecycle events**
are kept forever in `$BAN_HISTORY` (default `$BASE/logs/ban-history.tsv`):
each `BANNED`, `EXPIRED`, and `UNBANNED` appends one tab-separated line
`TS<TAB>ACTION<TAB>IP<TAB>DETAIL`. This ledger is never rotated or truncated,
so repeat offenders and expiry history survive `$BAN_LOG` rotation. Seed it
once from an existing ban log with `ban-history-backfill.sh` (it refuses to
overwrite a non-empty ledger unless `--append` is passed).

Typical deployment has one loop on the relay host, watching both production
relays through the config file (one warden flood log and one strfry log per
relay). Warden writes `flood_from_ip <ip> <count> <unixts>`,
`daily_quota_ip <ip> <spent> <unixts>`, and `weekly_quota_ip ...` evidence
lines; bansuite consumes those plus nginx/strfry rate-limit lines and live
connection counts.

## Why kill + slip sweeps exist

`ufw deny` does not kill established connections (conntrack ESTABLISHED
accept runs before user rules), and killed conns leave ESTABLISHED conntrack
zombies (5-day timeout) that wave the flooder's re-SYNs past the deny.
Requires `CONFIG_INET_DIAG_DESTROY` (ss -K) and conntrack(8).

## Protection

`admin-ip.txt` + `no-auto-ban.txt` (incl. /24 entries) + `INFRA_IPS` are
never banned, never killed, never auto-unbanned — checked at produce-time
AND consume-time. Files allow trailing `# reason` comments. Keep relay,
monitor, and tailnet/admin addresses in these protected lists.

## ufw comment = the timestamp

ufw rules have no timestamp, so the comment IS one (visible in plain
`ufw status`):

```
oc-ban 2026-10-08 conn      # current suite
oc-ban 2026-10-08 req
oc-ban 2026-10-08 warden
oc-auto 2026-09-29          # legacy, still parsed (expiry/kill/unban)
oc-reqflood 2026-10-05      # legacy
oc-warden 2026-10-02        # legacy
```

Undated rules (`oc-*-260928`, bare `flood`) and other manual tags
(`oc-audit`) are manual territory: never expired, never auto-unbanned —
but still kill targets, like every deny rule in ufw.

## Lifecycle

- **Ban:** consumer inserts `deny from <ip> to any` at position 1 with the
  dated comment.
- **Kill:** within the same run (fast path: live :443 conns) and hourly
  (slip path: full conntrack dump, any state/port).
- **Expire:** `BAN_TTL_DAYS` after the comment date (default 30), swept
  hourly. Each sweep deletes at most `EXPIRY_MAX_PER_RUN` rules (default
  50); the rest stay eligible and drain on the next run because the hourly
  state is only advanced once the backlog is empty. Persistent flooders get
  re-banned automatically on fresh evidence.
- **Unban:** operator runs `unban.sh N` — oldest first, no loop-stop needed
  (no record files to rewrite; the loop re-parses ufw every cycle).

## Files and requirements

```
flood-ban.sh        producer + consumer run (cron/systemd timer or loop)
flood-ban-loop.sh   long-running loop around flood-ban.sh
unban.sh            manual oldest-first unban tool
ban-history-backfill.sh   one-time seed of $BAN_HISTORY from a ban log
ufwlib.sh           shared config, ufw parser, protection, kill helpers
configs/bansuite.example.conf   every key with comments
```

Needs bash, ufw, iproute2 (`ss`), conntrack, awk. Run as root (or with
`--dry-run` / `BANSUITE_UFW_FIXTURE=file` for parser-only runs).

## Config

`BANSUITE_CONFIG` env or `bansuite.conf` next to the invoked script (works
through deploy symlinks). Plain bash assignments; see
`configs/bansuite.example.conf` for every key with comments. Real configs
are server-side and never committed (`.gitignore` covers `bansuite.conf`).

## Deploy (server)

```
ln -sf <repo-dir>/bansuite/flood-ban.sh      <ops-dir>/flood-ban.sh
ln -sf <repo-dir>/bansuite/flood-ban-loop.sh <ops-dir>/flood-ban-loop.sh
ln -sf <repo-dir>/bansuite/unban.sh          <ops-dir>/unban.sh
sudo systemctl restart flood-ban-loop
```

The systemd unit keeps pointing at `<ops-dir>/flood-ban-loop.sh` — the
symlink resolves to the repo copy, so `git pull` = deploy.

## Dry-run + testing

- `flood-ban.sh --dry-run` / `unban.sh N --dry-run`: zero writes. As root
  this previews against the live ufw; non-root cannot read `ufw status`,
  so set `BANSUITE_UFW_FIXTURE=file` (captured `ufw status`) for a
  full-pipeline dry-run — or just run dry as root.
- `bash ufwlib.sh --selftest`: parser fixture test (no ufw touched).

## Log grammar

`$BAN_LOG` lines: `run start (mode)`, `PRODUCE skip`, `BANNED ip (detail)
[comment]`, `KILLED ip (n conns, ct: ...)`, `SLIP-KILL ip (n ct entries...)`,
`EXPIRED ip (banned date, >Nd)`, `UNBANNED ip [comment]`, `ERROR ...`,
`run end (banned: X conn + Y req + Z warden, killed: ... slip-purged: ...
expired: ..., expiry-deferred: ...)`.

`$BAN_HISTORY` lines: `TS<TAB>BANNED<TAB>ip<TAB>(detail) [comment]`,
`TS<TAB>EXPIRED<TAB>ip<TAB>(banned date, >Nd)`,
`TS<TAB>UNBANNED<TAB>ip<TAB>[comment] (unban.sh)`. Query repeat bans with
e.g. `awk -F'\t' '$2=="BANNED"{c[$3]++} END{for(i in c) print c[i], i}' "$BAN_HISTORY" | sort -rn`.
