# configs — example configurations

Templates with placeholder paths and public relay names. Copy next to the
running service and edit for the real server. Real configs are gitignored
and never committed.

| File | Used by | Notes |
|---|---|---|
| `warden.mom.example.toml` | warden | experimental relay defaults (first rollout) |
| `warden.lol.example.toml` | warden | stable relay plan: higher limits, stricter `rep_fight`, smaller URL penalties |
| `bansuite.example.conf` | bansuite scripts | paths to warden/strfry logs, thresholds, ban TTL, protection lists |
| `relay-status.example.conf` | health/relay-status.sh | relay paths/ports/units, optional services, host checks for the health panel |

Other component examples live beside their code:

- `../discern/discern.example.toml` — discernd config (LLM endpoint,
  limits, image pipeline, bunker URL; secret token comes from env).
- `../iprep/README.md` — iprep config shape (no separate configs/ file yet).

Common local config names ignored by git: `warden.toml`, `discern.toml`,
`bansuite.conf`, `*.local.toml`, `db/`, `logs/`, `*.log`, and `*.mdb`.
Env files are not automatically ignored, so keep them outside the repo and
chmod 600; keep all secrets in them, never in these TOML or bash configs.
