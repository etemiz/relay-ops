# Deployment — mom first, lol only after mom soaks + sim PASS

Everything below assumes the relay working directory (e.g. <relay-dir>)
and that strfry is the patched s114 build with REQ caps.

## 1. Build + offline validation (no relay impact)

```
cd <repo-dir>
go test ./...                          # unit tests
python3 tests/e2e/run_e2e.py           # full comp1<->comp2 loop (mock LLM)
go build -o dist/warden ./warden/
go build -o dist/relaymux ./mux/       # only if using the two-shard mux
```

## 2. Prepare the relay dir

```
cp dist/warden <relay-dir>/warden              # NEW file (never over a
                                               # running plugin)
cp configs/warden.mom.example.toml <relay-dir>/warden.toml
$EDITOR <relay-dir>/warden.toml                # real paths:
                                               #   wot_path -> <wot-db-path>
mkdir -p <relay-dir>/warden-db <relay-dir>/txt
```

NOTES:
- warden does NOT spawn discernd; they are independent processes.
- strfry hot-reloads the plugin when the plugin FILE changes — do not
  touch the warden binary after cutover without the kill/wait/copy
  dance, and edit strfry.conf with ONE atomic write.

## 3. Start discernd (before cutover)

Two equivalent supervisors; the mom production choice is (a) —
user space, no sudo, easy agent management:

(a) systemd --user (linger enabled):

```
# unit: ~/.config/systemd/user/mom-discernd.service
#   ExecStart=<venv-python> discernd.py <relay-dir>/discern.toml
#   WorkingDirectory=<relay-dir>
systemctl --user start mom-discernd
journalctl --user -u mom-discernd -f    # expect: heartbeat, text scores
```

(b) root systemd:

```
sudo systemctl edit mom-discernd
  [Service]
  EnvironmentFile=<relay-dir>/discernd.env   # chmod 600; BUNKER_TOKEN=... only
sudo systemctl start mom-discernd
journalctl -u mom-discernd -f
```

discernd holds no NSEC (key material lives only on the separate bunker
machine, section 3b). If `bunker_url`/`BUNKER_TOKEN` are not configured,
it runs normally and skips NSFW reporting with a warning.

## 3b. Bunker (kind-1984 posting) — separate machine, never the relay box

kind-1984 NSFW reports are signed+published by `bunker/bunker.py`
running on a NON-public machine (e.g. another tailnet node). The
relay identity NSEC lives ONLY there — the relay machine holds no
key material in any form. The API is structurally scoped: it can
ONLY post kind-1984 reports.

Setup (on the bunker machine — full steps in bunker/bunker.service
header):
1. venv + `uv pip install 'nostr-sdk>=0.39'`; install bunker.py
2. env file (chmod 600): `NSEC=nsec1...`, `NSFW_RELAY=wss://...`,
   `BUNKER_TOKEN=<openssl rand -hex 32>`, `BUNKER_BIND=<tailnet ip>`,
   `BUNKER_PORT=8019`
3. systemd unit (bunker.service template), enable + start
4. verify: `curl http://<tailnet-ip>:8019/health` (no auth)

Relay side: `discern.toml` gets `bunker_url = "http://<tailnet-ip>:8019"`;
the token goes in the discernd service's env file (chmod 600,
`BUNKER_TOKEN=...`), never a config file. discernd probes `/npub` at
startup — if the bunker is down, posting stays off with a warning
(everything else works). Token and NSEC values never appear in
configs, logs, or chat.

## 3c. Optional components (relay host)

- **mux** (two-shard front): build `dist/relaymux` (section 1), run
  `relaymux --listen <addr> --recent <ws-url> --hist <ws-url> --boundary
  ./mux-boundary --deletion-queue ./mux-deletions.jsonl`, and run a
  separate `relaymux --janitor` loop; migration tool is
  `ops/split/migrate.py`. See `mux/README.md` and `ops/README.md`.
- **bansuite** (ufw backstop): copy `configs/bansuite.example.conf` to
  `bansuite.conf` server-side, symlink the scripts into the ops dir, and
  run `flood-ban-loop.sh` under systemd. See `bansuite/README.md`.
- **iprep** (long-term IP ledger): copy the config shape from
  `iprep/README.md`, run `iprepd.py -c <path>` as a service after
  discernd. See `docs/iprep.md`.

## 4. Cutover (ONE conf write)

```
cd <relay-dir>
python3 - <<'EOF'                    # atomic single-write conf edit
p = "strfry.conf"
s = open(p).read()
s = s.replace('plugin = "./legacy-policy.py"',
              'plugin = "./warden"')
open(p + ".new", "w").write(s)
os = __import__("os"); os.replace(p + ".new", p)
EOF
```

strfry hot-reloads and respawns the plugin as warden. Expect on stderr
(systemd journal or the unit's log file): boot banner, wot-db opened,
spam corpus loaded, `warden: ready ...`. When the relay dir starts
cold (not an in-place swap), strfry itself is just started under the
same supervisor as discernd (start discernd FIRST so the heartbeat
exists).

Rollback: one atomic write back to the python plugin path (in-place
swap), or stop the new units and start the old service (cold-swap).

## 5. Watch (first hours)

```
watch -c -n 30 ./nos-status.sh            # server-side status collector
sudo ufw status | grep -c oc-             # flood-ban picking up
                                         # warden-flood.log lines
journalctl -u mom -f | grep warden         # alerts are rate-limited
```

Barzakh note: until discernd's first scores exist, low-WoT p-tagged
events are shadowed (comp2 alive) — this resolves within minutes via
the feed, unlike the legacy limbo.

## 6. Soak gates before lol

- 24h+ without relay-side anomalies (backlog, CLOSE-WAIT, 502s)
- live FP spot-check on the feed (`rejected` rows)
- sim phase-1 run on mom's exported week: audited FP/FN acceptable
- comp2-down drill: stop discernd 10 min, verify barzakh fail-closed +
  defaults hold; restart, verify recovery

## 7. lol port (explicit operator decision)

Same steps with warden.lol.example.toml (higher limits, stricter
rep_fight). After lol is stable: retire the old wot builder.
