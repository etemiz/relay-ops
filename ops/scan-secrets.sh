#!/usr/bin/env bash
# scan-secrets — block secrets from ever entering the repo history.
# Run manually or install as a pre-push hook:
#   git config --local core.hooksPath .githooks
# (see .githooks/pre-push.sample)
#
# Checks: nostr private keys (nsec1...), generic API keys, tailscale
# hostnames, IP-literal endpoints in committed files. Prints matches
# with line numbers; exits 1 on any hit.

set -u
cd "$(git rev-parse --show-toplevel 2>/dev/null || echo .)"

fails=0

# 1. nostr private keys (bech32 nsec, real length)
while IFS=: read -r file lineno; do
    echo "SECRET: nostr nsec in $file:$lineno"
    fails=$((fails+1))
done < <(grep -rInE 'nsec1[qpzry9x8gf2tvdw0s3jn54khce6mua7l]{40,}' \
            --exclude-dir=.git --exclude-dir=.venv --exclude="*.md" . 2>/dev/null | cut -d: -f1,2)

# 2. generic secrets in tracked files only (key=value patterns)
if git rev-parse --git-dir >/dev/null 2>&1; then
    while IFS= read -r hit; do
        echo "SECRET: credential-looking string: $hit"
        fails=$((fails+1))
    done < <(git grep -InE '(password|passwd|secret|token|api[_-]?key)["'"'"']?\s*[:=]\s*["'"'"'][^"'"'"']{8,}' \
                -- ':!*.md' ':!*.example.toml' 2>/dev/null | head -20)

    # 3. private tailnet hostnames / raw IP endpoints in tracked files
    #    (loopback 127/8 is allowed: local service defaults like llama-swap
    #    are not leaks — operator decision 2026-10-02)
    while IFS= read -r hit; do
        echo "LEAK: private endpoint in tracked file: $hit"
        fails=$((fails+1))
    done < <(git grep -InE '\.ts\.net|http://[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}:[0-9]+' \
                -- ':!*.md' 2>/dev/null \
                | grep -vE 'http://127\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}:[0-9]+' \
                | head -20)
fi

if [ "$fails" -gt 0 ]; then
    echo
    echo "scan-secrets: $fails problem(s). NSEC LEAKS ARE IRREVERSIBLE —"
    echo "if a real key was committed: do NOT push; rotate the key; rewrite history."
    exit 1
fi
echo "scan-secrets: clean"
