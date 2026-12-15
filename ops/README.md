# ops — runbook pieces that live with the repo

## scan-secrets.sh
Pre-push secret scan (nsec1 keys, credential patterns, private
endpoints). Install once per clone:

```
git config --local core.hooksPath .githooks
```

## flood-ban integration
warden writes `flood_from_ip <ip> <count> <unixts>` lines to
`txt/warden-flood.log` (same format the legacy plugin and wp-shim
produced). bansuite/flood-ban.sh consumes them (WARDEN_LOGS config key;
only trips in the last 24h count). Ban comments and expiry rules are
managed by bansuite — see bansuite/README.md.

## discernd.service (server-side)
Unit sketch (real one lives in the systemd unit directory on the server):

```
[Unit]
Description=discernd (relay-ops component 2)
After=network-online.target mom.service

[Service]
User=<user>
WorkingDirectory=<relay-dir>
ExecStart=<venv-python> <repo-dir>/discern/discernd.py <relay-dir>/discern.toml
Restart=on-failure
RestartSec=5
# NSEC via drop-in only, never in the unit file:
#   systemctl edit discernd
#     [Service]
#     EnvironmentFile=<relay-dir>/discernd.env   # chmod 600
#     # containing: NSEC=nsec1...

[Install]
WantedBy=multi-user.target
```
