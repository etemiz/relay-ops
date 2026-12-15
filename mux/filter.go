package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
)

const day = int64(24 * 60 * 60)

type shardFilter struct {
	raw map[string]json.RawMessage

	hasSince bool
	since    int64
	hasUntil bool
	until    int64

	limit    int64 // effective per-filter cap
	explicit bool  // limit was present

	replaceable bool
	// ephemeralOnly means the filter has an explicit, non-empty kinds list
	// containing only kinds 20000-29999. Strfry never persists those kinds,
	// so the historical shard cannot have any matches for such a filter.
	ephemeralOnly bool
}

func parseShardFilter(raw json.RawMessage, maxLimit int64) (*shardFilter, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("filter is not an object: %w", err)
	}
	if m == nil {
		return nil, fmt.Errorf("filter is null")
	}
	f := &shardFilter{raw: m}
	if v, ok := m["since"]; ok {
		x, err := rawInt(v)
		if err != nil {
			return nil, fmt.Errorf("since: %w", err)
		}
		f.hasSince, f.since = true, x
	}
	if v, ok := m["until"]; ok {
		x, err := rawInt(v)
		if err != nil {
			return nil, fmt.Errorf("until: %w", err)
		}
		f.hasUntil, f.until = true, x
	}
	f.limit = maxLimit
	if v, ok := m["limit"]; ok {
		x, err := rawInt(v)
		if err != nil {
			return nil, fmt.Errorf("limit: %w", err)
		}
		f.explicit = true
		if x < 0 {
			x = 0
		}
		if x < maxLimit {
			f.limit = x
		}
	}
	f.replaceable = filterMayMatchReplaceable(m)
	f.ephemeralOnly = filterOnlyEphemeral(m)
	return f, nil
}

func rawInt(v json.RawMessage) (int64, error) {
	var n json.Number
	if err := json.Unmarshal(v, &n); err != nil {
		return 0, err
	}
	x, err := n.Int64()
	if err != nil {
		return 0, err
	}
	return x, nil
}

func filterMayMatchReplaceable(m map[string]json.RawMessage) bool {
	v, ok := m["kinds"]
	if !ok {
		return true // no kinds: any kind, including replaceable/addressable
	}
	var kinds []int
	if err := json.Unmarshal(v, &kinds); err != nil {
		return true
	}
	for _, k := range kinds {
		if isReplaceableKind(k) {
			return true
		}
	}
	return false
}

func isReplaceableKind(k int) bool {
	return k == 0 || k == 3 || (k >= 10000 && k < 20000) || (k >= 30000 && k < 40000)
}

func isEphemeralKind(k int) bool {
	return k >= 20000 && k < 30000
}

func filterOnlyEphemeral(m map[string]json.RawMessage) bool {
	v, ok := m["kinds"]
	if !ok {
		return false // no kinds can match persistent events too
	}
	var kinds []int
	if err := json.Unmarshal(v, &kinds); err != nil || len(kinds) == 0 {
		return false
	}
	for _, k := range kinds {
		if !isEphemeralKind(k) {
			return false
		}
	}
	return true
}

// recentExists reports whether the filter has any part at or above T.
func (f *shardFilter) recentExists(T int64) bool {
	if f.hasUntil && f.until < T {
		return false
	}
	if f.hasSince && f.hasUntil && f.since > f.until {
		return false
	}
	return true
}

// histExists reports whether the filter has any part below T.
func (f *shardFilter) histExists(T int64) bool {
	if f.ephemeralOnly {
		return false
	}
	if f.hasSince && f.since >= T {
		return false
	}
	if f.hasSince && f.hasUntil && f.since > f.until {
		return false
	}
	return true
}

func (f *shardFilter) recentJSON(T, limit int64) (json.RawMessage, error) {
	since := T
	if f.hasSince && f.since > since {
		since = f.since
	}
	return rewriteFilter(f.raw, &since, nil, &limit)
}

func (f *shardFilter) histJSON(T, limit int64) (json.RawMessage, error) {
	u := T - 1
	if f.hasUntil && f.until < u {
		u = f.until
	}
	return rewriteFilter(f.raw, nil, &u, &limit)
}

func (f *shardFilter) originalJSON() (json.RawMessage, error) {
	return json.Marshal(f.raw)
}

func rewriteFilter(src map[string]json.RawMessage, since, until, limit *int64) (json.RawMessage, error) {
	m := make(map[string]json.RawMessage, len(src)+3)
	for k, v := range src {
		m[k] = v
	}
	if since != nil {
		m["since"] = json.RawMessage(strconv.FormatInt(*since, 10))
	}
	if until != nil {
		m["until"] = json.RawMessage(strconv.FormatInt(*until, 10))
	}
	if limit != nil {
		m["limit"] = json.RawMessage(strconv.FormatInt(*limit, 10))
	}
	return json.Marshal(m)
}

type eventMeta struct {
	ID        string
	Pubkey    string
	CreatedAt int64
	Kind      int
	Tags      [][]string
	Raw       json.RawMessage
}

func parseEvent(raw json.RawMessage) (*eventMeta, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	ev := &eventMeta{Raw: raw}
	if v, ok := m["id"]; ok {
		_ = json.Unmarshal(v, &ev.ID)
	}
	if v, ok := m["pubkey"]; ok {
		_ = json.Unmarshal(v, &ev.Pubkey)
	}
	if v, ok := m["created_at"]; ok {
		ev.CreatedAt, _ = rawInt(v)
	}
	if v, ok := m["kind"]; ok {
		var k int
		if json.Unmarshal(v, &k) == nil {
			ev.Kind = k
		}
	}
	if v, ok := m["tags"]; ok {
		_ = json.Unmarshal(v, &ev.Tags)
	}
	return ev, nil
}

func (e *eventMeta) dTag() string {
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "d" {
			return t[1]
		}
	}
	return ""
}

// replaceKey returns a latest-only key for replaceable/addressable events.
// Regular events return "".
func (e *eventMeta) replaceKey() string {
	switch {
	case e.Kind == 0 || e.Kind == 3 || (e.Kind >= 10000 && e.Kind < 20000):
		return "r:" + strconv.Itoa(e.Kind) + ":" + e.Pubkey
	case e.Kind >= 30000 && e.Kind < 40000:
		return "a:" + strconv.Itoa(e.Kind) + ":" + e.Pubkey + ":" + e.dTag()
	default:
		return ""
	}
}

// newer reports whether a should win over b for a replaceable key.
func (e *eventMeta) newer(b *eventMeta) bool {
	if e.CreatedAt != b.CreatedAt {
		return e.CreatedAt > b.CreatedAt
	}
	return e.ID < b.ID // NIP-01: lowest id wins on ties
}

type replaceableBest struct {
	byKey map[string]*eventMeta
}

func newReplaceableBest() *replaceableBest {
	return &replaceableBest{byKey: make(map[string]*eventMeta)}
}

func (r *replaceableBest) add(ev *eventMeta) {
	k := ev.replaceKey()
	if k == "" {
		return
	}
	old := r.byKey[k]
	if old == nil || ev.newer(old) {
		r.byKey[k] = ev
	}
}

func (r *replaceableBest) has(ev *eventMeta) bool {
	k := ev.replaceKey()
	return k != "" && r.byKey[k] != nil && r.byKey[k].ID == ev.ID
}

func sortEventsDesc(evs []*eventMeta) {
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].CreatedAt != evs[j].CreatedAt {
			return evs[i].CreatedAt > evs[j].CreatedAt
		}
		return evs[i].ID < evs[j].ID
	})
}
