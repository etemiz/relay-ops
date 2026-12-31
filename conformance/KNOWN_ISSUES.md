# Known conformance and edge issues

Issues found during independent reviews of strfry commit `0207350` (`e157`)
and the follow-up e158 fixes. Latest candidate:
`/tmp/opencode/strfry-e163-fixes`
(sha256 `8f9dea6dd67d359358882a4ca3af89b4a8361a344b4eec18cd65ea19f4cb141f`), not deployed to mom or lol yet.

## Fixed in working tree (pending deploy)

### B1. Low-WoT subscription cap bypassed during scan
- `src/QueryScheduler.h`: tracks live/scanning subscriptions per connection
  (`activeSubs`) across completed REQ monitors; `removeSub`/`closeConn`
  release entries; completed COUNT and negentropy queries release their own
  slots. Early cap check uses `effectiveMaxSubsPerConn(fairPriority)` before
  pin/scan. Anonymized update: `QueryScheduler` takes `keepCompletedSubs`;
  ReqWorker passes `true`, negentropy uses `false`; COUNT always releases.
- Tests: pre-scan low-WoT cap, COUNT slot release, failed NEG slot release.

### B2. Cap helper zero/mismatch inversion
- `src/Subscription.h` helpers: low subs cap is clamped to high cap; matching
  cap `0` is unlimited for both tiers; high matching cap is never below low.
- `src/ActiveMonitors.h` allows replacing an existing subId even if the cap
  was reduced below current usage, and avoids empty-map leaks on zero caps.
- Tests: matching cap 0 unlimited, low/high sub caps, zero subscription cap.

### B3. EVENT object missing id returned NOTICE instead of OK
- `src/apps/relay/RelayIngester.cpp` inner catch uses `eventflood::idOf`.
- Test: `EVENT {}` returns `OK "?" false invalid:`.

### B4. NIP-09 a-tag deletion tombstone canonicalization and upgrade compatibility
- `golpe.yaml` hashes canonical `kind:lowercase-pubkey:d-tag` for
  `replaceDeletion`.
- `src/events.cpp` also checks historical noncanonical index hashes (uppercase
  hex pubkey, leading-zero/plus/space kind spellings) so existing e157
  databases remain consistent without an offline rebuild.
- Ordinary replaceable kinds (e.g. kind 0/10002) now work with a-tag deletion
  and tombstones in `golpe.yaml` and `src/events.cpp`.
- Tests: uppercase a-tag tombstone, ordinary replaceable a-tag deletion,
  upgrade e157->e162 replay of noncanonical addresses.

### B5. NIP-40 expiration on ephemeral events
- `src/events.cpp` preserves a real `expiration` tag for ephemeral kinds
  instead of overwriting it with sentinel `1`; no-expiration ephemerals keep
  legacy sentinel behavior.
- `src/EphemeralStore.h::expire()` also removes entries whose `expiration`
  timestamp has passed; `verifyEventTimestamp` identifies ephemeral by kind.
- Tests: past ephemeral expiration rejected; future expiration honored.

### B8. NIP-70 repost protection
- `src/apps/relay/RelayIngester.cpp` parses embedded event JSON only when it
  looks like an event (object with unsigned `kind` and array `tags`), scans
  for a `"-"` tag, bounds embedded nesting depth to 32, and no longer flags
  literal text or non-event `tags` objects. Escaped `\u002d` still blocked.
- Test: protected/escaped/variants and false-positive cases.

### NIP-09 deletion-of-deletion (inherited)
- `src/events.cpp` ignores kind-5 e-tag targets that are themselves kind 5, so
  deleting a deletion request does not revive its target.
- Test: deleting a deletion request has no effect.

### B6. Newest stored expired event (fixed read-time)
- `src/filters.h` + `src/DBQuery.h`: expired events (`expiration > 1 &&
  expiration <= now`) are hidden from REQ/COUNT even on index-only scans.
- `RelayCron.cpp` still skips deleting the newest stored event to avoid levId
  reuse, but it is no longer served. Old storage behavior remains only as an
  internal tombstone until a newer event arrives.

### B7. NIP-11 response Content-Type (fixed)
- `src/apps/relay/RelayWebsocket.cpp` serves NIP-11 JSON as
  `Content-Type: application/nostr+json`; NIP-11 tests updated.

### Noncanonical a-tag spellings
- `parseATag()` still accepts arbitrary leading whitespace/zeros/plus forms;
  common noncanonical historical hashes are looked up for upgrade
  compatibility, but new writes are canonical. Tightening parser acceptance is
  a possible future cleanup.

## Minor nits (not yet changed)

- `RelayWebsocket.cpp:912,915`: uncaught `decodeBech32Simple` on malformed
  `npub1...` in `relay.info.pubkey` / `relay.info.self`.
- `RelayIngester.cpp:548-554`: `sendAuthChallenge()` is outside
  `if (inserted.second)` (unreachable today because fair queue is FIFO per
  connection).
- Bare `["AUTH"]` bypasses websocket AUTH rate marking and per-connection
  AUTH attempt cap; cheap but still replies OK false.
- `FanoutLimiter.h:183-184`: with burst 5s and recent tau 30s, a within-budget
  IP's EWMA stays below the per-IP budget unless ingress drops; global
  overflow still sheds safely.
- `FanoutLimiter.h:381-386`: `if (!s.initialized)` in `refillIp()` is dead
  code; initialization relies on `lastRefillUs == 0`.
- `FanoutLimiter.h:410`, `RelayWebsocket.cpp:567`: wall-clock time is used for
  pauses/EWMA; backwards clock steps can extend pauses and window pruning.
- `RelayWebsocket.cpp:570-581`: `parseCfgDouble()` accepts `inf`/`nan`.
- `RelayReqWorker.cpp:63-65`: COUNT capped response uses `"limited": true`
  rather than NIP-45's optional `"approximate"`; COUNT metric is not
  incremented.
- `RelayIngester.cpp:709`: `maxFilterLimitCount + 1` wraps if configured to
  `UINT64_MAX`.
- `RelayIngester.cpp:859`: NEG-OPEN does not run the filter validator.
- `RelayIngester.cpp:770`: AUTH relay tag only strips trailing `/`, no
  case/default-port normalization.
- `EventUtils.h:38`: `parseATag()` uses `std::stoull()` accepting leading
  whitespace, `+`, or negative values.
- `events.cpp:44-47`: an invalid/foreign a-tag rejects the whole kind 5 event,
  including its valid e-tags.
- `events.cpp:54-56`: empty `expiration` value triggers `std::stoull("")`;
  values below 100 report `"invalid expiration"` rather than `"event expired"`.
- `apps/dbutils/cmd_import.cpp:82`: `parseFried()` bypasses the kind 22242
  filter.
- `bansuite/flood-ban.sh:381`: `READFANOUT ban` regex is IPv4-only, matching
  the rest of the ufw producers.
