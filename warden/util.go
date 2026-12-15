package main

import (
	"fmt"
	"math"
	"math/rand"
	"net/netip"
	"os"
	"strings"
)

func fmt2Stderr(s string) { fmt.Fprintln(os.Stderr, s) }

func float32FromBits(b uint32) float32 { return math.Float32frombits(b) }

// normalizeHex64 validates a 64-character hex id/pubkey and returns the
// canonical lowercase form. Strfry accepts mixed-case hex and preserves
// the original string in the write-policy event JSON, so all policy/LMDB
// keys must be canonicalized or the same key could evade counters,
// strikes, force-shadow rows, and counters by changing case.
func normalizeHex64(s string) (string, bool) {
	if len(s) != 64 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return "", false
	}
	return strings.ToLower(s), true
}

// isLoopbackSrc reports whether a source IP is loopback. Such sources are
// local-only (strfry binds 127.0.0.1; nginx supplies the real client IP
// via x-real-ip), so they bypass the valve and per-IP quotas to keep the
// nos-status write self-test from ever tripping its own limits.
func isLoopbackSrc(ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && a.Unmap().IsLoopback()
}

// ip24Key builds the adj_ip24 key for an IP string: family byte (4/6) +
// 3 bytes of v4 prefix (a.b.c) or 8 bytes of v6 prefix (/64). This is
// the long-term IP reputation granularity comp2 uses.
func ip24Key(ip string) []byte {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return []byte{0} // unparseable: shared bucket, never matches anything real
	}
	if addr.Is4() {
		b := addr.As4()
		return []byte{4, b[0], b[1], b[2]}
	}
	b := addr.As16()
	key := make([]byte, 9)
	key[0] = 6
	copy(key[1:], b[:8])
	return key
}

// randHex for synthetic warmup/probe events (not needed for decisions,
// but useful in the offline harness).
func randHex(n int) string {
	const hexdigits = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = hexdigits[rand.Intn(16)]
	}
	return string(b)
}
