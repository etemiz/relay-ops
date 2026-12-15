# tests/e2e — integration and regression tests

End-to-end and focused tests that exercise the Go warden, Python discernd,
and the HTTP interfaces with local mocks (no production relay or real LLM
needed).

## Tests

- `run_e2e.py` — full comp1 ↔ comp2 loop: builds warden, feeds crafted
  events, runs discernd against a mock LLM and mock bunker, verifies feed
  rows, credits, limit multipliers, force-shadow recovery, IP/24 credit
  cap, and kind-1984 posting (plus a no-bunker boot path). Needs Go,
  python3.11+, and `lmdb`.
- `test_discernd_fixes.py` — SSRF/download and image-pipeline regression
  checks.
- `test_force_shadow.py` — force-shadow evidence, migration, and recovery
  regression checks.

## Run

```
python3 tests/e2e/run_e2e.py
python3 tests/e2e/test_discernd_fixes.py
python3 tests/e2e/test_force_shadow.py
```

Go unit tests live next to their packages; run all from the repo root:

```
go test ./...
```

Python tests use temp directories and clean up after themselves. Real
replay/calibration tests are in `../sim/`; mux lab tools are in
`../ops/split-lab/`.
