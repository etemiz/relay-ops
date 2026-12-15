# bunker — remote kind-1984 signer

Small HTTP service that holds the relay identity `NSEC` and signs/publishes
kind-1984 (NIP-56 report) events on behalf of discernd. It runs on a
separate, non-public machine; the relay host never holds key material.

The API is structurally scoped: it can only sign kind-1984 events.

## API

- `GET /health` — no auth, returns `{"ok": true}`.
- `GET /npub` — bearer auth, returns `{"npub": "npub1..."}`.
- `POST /sign` — bearer auth, body `{"kind", "content", "tags"}`;
  returns `200 {"ok": true, "event_id": "..."}` or error JSON.

Limits: kind must be 1984; content <= 4000 chars; <= 16 tags; each tag has
1–3 elements; each element <= 512 chars; body <= 64 KB. Tokens are compared
with `hmac.compare_digest`; the NSEC and token are never logged.

## Environment

Set via a chmod-600 env file (systemd `EnvironmentFile`):

- `NSEC` — relay identity private key (bech32 `nsec1...`)
- `NSFW_RELAY` — target relay WebSocket URL for publishing
- `BUNKER_TOKEN` — shared secret with discernd
- `BUNKER_BIND` — bind address (default `127.0.0.1`; bind to tailnet/private IP only)
- `BUNKER_PORT` — listen port (default `8019`)

## Setup

On the bunker machine:

```
uv venv
uv pip install 'nostr-sdk>=0.39'
# create /etc/bunker.env (chmod 600) with the variables above
sudo cp bunker.py /home/bunker/
sudo cp bunker.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now bunker
```

Verify from the relay side: `curl http://<tailnet-ip>:8019/health`.

On the relay side, set `bunker_url = "http://<tailnet-ip>:8019"` in
`discern.toml` and put `BUNKER_TOKEN=<same token>` in discernd's env file.
If the bunker is down, discernd disables posting with a warning; everything
else keeps working.

## Security

- Never run the bunker on the public relay machine.
- Bind only to a private address; do not expose `/sign` publicly.
- Rotate both `NSEC` and `BUNKER_TOKEN` if the env file leaks; nothing
  sensitive belongs in logs or chat.
