package main

import (
	"encoding/json"
	"testing"
)

func mustFilter(t *testing.T, s string) *shardFilter {
	t.Helper()
	f, err := parseShardFilter(json.RawMessage(s), 500)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFilterCapAndBounds(t *testing.T) {
	f := mustFilter(t, `{"kinds":[1]}`)
	if f.limit != 500 || f.explicit {
		t.Fatalf("expected implicit cap 500, got %d explicit=%v", f.limit, f.explicit)
	}
	f = mustFilter(t, `{"kinds":[1],"limit":1000}`)
	if f.limit != 500 {
		t.Fatalf("expected clamp to 500, got %d", f.limit)
	}
	f = mustFilter(t, `{"kinds":[1],"limit":0}`)
	if f.limit != 0 {
		t.Fatalf("expected 0, got %d", f.limit)
	}
}

func TestFilterShardExistence(t *testing.T) {
	const T = int64(1_000_000)
	cases := []struct {
		q            string
		recent, hist bool
	}{
		{`{"kinds":[1]}`, true, true},
		{`{"kinds":[1],"since":900000}`, true, true},
		{`{"kinds":[1],"since":1000001}`, true, false},
		{`{"kinds":[1],"until":999999}`, false, true},
		{`{"kinds":[1],"since":900000,"until":999999}`, false, true},
		{`{"kinds":[1],"since":1000001,"until":1100000}`, true, false},
		{`{"kinds":[20001]}`, true, false},
		{`{"kinds":[20001],"until":999999}`, false, false},
		{`{"kinds":[20001],"since":1000001}`, true, false},
		{`{"kinds":[1,20001]}`, true, true},
		{`{}`, true, true},
	}
	for _, c := range cases {
		f := mustFilter(t, c.q)
		if got := f.recentExists(T); got != c.recent {
			t.Errorf("%s recent=%v want %v", c.q, got, c.recent)
		}
		if got := f.histExists(T); got != c.hist {
			t.Errorf("%s hist=%v want %v", c.q, got, c.hist)
		}
	}
}

func TestFilterRewrite(t *testing.T) {
	const T = int64(1_000_000)
	f := mustFilter(t, `{"kinds":[1],"since":900000,"until":1100000,"limit":999}`)
	r, err := f.recentJSON(T, 123)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(r, &m); err != nil {
		t.Fatal(err)
	}
	if int64(m["since"].(float64)) != T {
		t.Fatalf("recent since=%v", m["since"])
	}
	if int64(m["until"].(float64)) != 1100000 {
		t.Fatalf("recent until=%v", m["until"])
	}
	if int64(m["limit"].(float64)) != 123 {
		t.Fatalf("recent limit=%v", m["limit"])
	}
	h, err := f.histJSON(T, 50)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(h, &m); err != nil {
		t.Fatal(err)
	}
	if int64(m["until"].(float64)) != T-1 {
		t.Fatalf("hist until=%v", m["until"])
	}
	if int64(m["limit"].(float64)) != 50 {
		t.Fatalf("hist limit=%v", m["limit"])
	}
}

func TestReplaceableKeys(t *testing.T) {
	e := &eventMeta{ID: "bb", Pubkey: "pk", Kind: 0, CreatedAt: 10}
	if e.replaceKey() != "r:0:pk" {
		t.Fatalf("replace key %q", e.replaceKey())
	}
	a := &eventMeta{ID: "aa", Pubkey: "pk", Kind: 30023, CreatedAt: 10, Tags: [][]string{{"d", "slug"}}}
	if a.replaceKey() != "a:30023:pk:slug" {
		t.Fatalf("addr key %q", a.replaceKey())
	}
	older := &eventMeta{ID: "cc", Pubkey: "pk", Kind: 0, CreatedAt: 9}
	if !e.newer(older) {
		t.Fatal("newer created_at should win")
	}
	tieHigh := &eventMeta{ID: "ff", Pubkey: "pk", Kind: 0, CreatedAt: 10}
	tieLow := &eventMeta{ID: "aa", Pubkey: "pk", Kind: 0, CreatedAt: 10}
	if !tieLow.newer(tieHigh) {
		t.Fatal("lowest id should win ties")
	}
}
