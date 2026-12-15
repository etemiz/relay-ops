# sim (component 4) — the calibration gate

Replays historical event dumps through policies, compares verdicts,
LLM-audits the differences, and produces the confusion matrix that decides
go/no-go for every change. No tuning constant ships without a sim verdict.

## Why it exists

Punishment rules have two kinds of mistakes: blocking legitimate users (FP)
and letting spam through (FN). Both are hard to see in production without
labels. sim turns old traffic into a repeatable test: replay the same events
through the old/new policy or old/new constants, inspect every changed
verdict, and have the LLM label the changes as spam/ham/unclear.

## Two phases

**Phase 1 — paradigm shift** (legacy python write policy -> warden+discernd):
the legacy policy's verdicts are a *comparison baseline*, NOT ground truth
(it was useful but flawed — e.g. it rejected p-tagged low-WoT notes while
discernment was down). Every verdict change gets LLM-audited; "old was
wrong" cases must count FOR the new policy.

**Phase 2 — within the new stack**: any change to warden constants or
discernd config/prompt gets replayed over a stored corpus + cached feed
dump; FP/FN deltas vs audited labels decide go/no-go. This includes the
**comp2-down scenario**: replay with a stale heartbeat to tune barzakh
strictness and default limits for discernd outages.

## Pipeline

```
strfry export (or live feed dump)
        |
        v
replay.py  --> out/warden.jsonl  (and out/legacy.jsonl for phase 1)
        |
        v
diff.py    --> out/diff.jsonl + out/agreement.jsonl + out/report.md
        |                        (transition matrix — never decides alone)
        v
audit.py   --> out/audit.jsonl   (LLM labels: spam/ham/unclear, who was right)
        |
        v
confusion matrix (manual or scripted) vs audited labels -> go/no-go
```

## Example run (phase 1)

```
# export a day from the relay (strfry binary has its own DB reader):
strfry export --since 1234567890 --until 1234654290 > day.jsonl

# replay through both policies (warden replay is hermetic: fresh dbs)
python3 replay.py day.jsonl --warden ../dist/warden --config \
    ../configs/warden.mom.example.toml -o out/ \
    --legacy <relay-dir>/legacy-policy.py --legacy-dir legacywork/

# diff
python3 diff.py out/legacy.jsonl out/warden.jsonl -o out/

# LLM audit of changes + agreement sample
python3 audit.py --events day.jsonl --diff out/diff.jsonl \
    --agreement out/agreement.jsonl -o out/ \
    --llm http://<llm-host>:8085/v1 --model Qwen3-VL-8B --max 300
```

The go/no-go call lives with the operator: read `out/report.md`
(transitions) + `out/audit.jsonl` (labels) and judge FP/FN against the
calibration notes in `docs/calibration.md`.

## Notes

- `--feed-dump` mode replays a live warden feed capture (warden-db/feed.mdb
  exported to jsonl): rows carry the true sourceInfo IP AND warden's own
  verdict — the closest thing to a labeled corpus we have.
- Raw event exports have no source IP: use `--ips` (pubkey->IP map built
  from feed dumps) or accept that IP-path decisions replay differently.
- audit.py skips events on LLM failure; rerun to retry (idempotent by
  construction, LLM calls are the cost).

## Other tests

- `tests/e2e/run_e2e.py` — full warden + discernd + mock LLM + mock bunker
  loop; checks feed rows, credits, force-shadow recovery, IP/24 cap, and
  kind-1984 posting without needing a real relay or LLM.
- `tests/e2e/test_discernd_fixes.py` — SSRF/image-pipeline unit checks.
- `tests/e2e/test_force_shadow.py` — force-shadow recovery regression checks.
- Go unit tests cover warden policy/config/counters/feed, mux filters/queue/
  sessions/security, and internal LMDB/MinHash helpers: `go test ./...`.
