package main

import (
	"encoding/json"
	"testing"
)

func FuzzParseShardFilter(f *testing.F) {
	for _, seed := range []string{
		`{}`,
		`{"kinds":[1],"limit":500}`,
		`{"limit":0}`,
		`{"limit":-1}`,
		`{"since":1,"until":2}`,
		`{"limit":"x"}`,
		`{"kinds":[0,3,10002,30023,31989]}`,
		`null`,
		`[]`,
		`{"ids":["` + string(make([]byte, 0)) + `"]}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = parseShardFilter(json.RawMessage(b), 500)
	})
}

func FuzzParseEvent(f *testing.F) {
	for _, seed := range []string{
		`{}`,
		`{"id":"x","pubkey":"y","created_at":1,"kind":1,"tags":[]}`,
		`{"created_at":-1}`,
		`{"tags":[["e","x"],["a","30023:pk:d"],["d"]]}`,
		`{"tags":[["d",1]]}`,
		`{"kind":5,"tags":[["a","999999999999999999999:pk:d"]]}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		ev, err := parseEvent(json.RawMessage(b))
		if err != nil {
			return
		}
		_ = ev.replaceKey()
		_, _ = deletionFromEvent(ev)
	})
}

func FuzzParseATag(f *testing.F) {
	for _, seed := range []string{
		"30023:abc:slug",
		"30023:abc:slug:with:colons",
		"bad",
		"999999999999999999999:abc:d",
		"0::",
		":abc:d",
		"30023:abc:",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _, _, _ = parseATag(s)
		_ = validHex64(s)
	})
}
