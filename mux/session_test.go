package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeRelay struct {
	events []*eventMeta
	delay  time.Duration
	live   []*eventMeta

	mu          sync.Mutex
	reqs        int
	counts      int
	closed      int
	writes      int
	lastIP      string
	conns       map[*websocket.Conn]struct{}
	lastReqs    []json.RawMessage
	lastCnt     []json.RawMessage
	rejectREQ   bool
	rejectEvent bool
}

func (f *fakeRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	c.SetReadLimit(1 << 20)
	f.mu.Lock()
	if f.conns == nil {
		f.conns = make(map[*websocket.Conn]struct{})
	}
	f.conns[c] = struct{}{}
	f.lastIP = r.Header.Get("X-Real-IP")
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, c)
		f.mu.Unlock()
		_ = c.Close(websocket.StatusNormalClosure, "")
	}()
	for {
		typ, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var arr []json.RawMessage
		if json.Unmarshal(data, &arr) != nil || len(arr) == 0 {
			continue
		}
		cmd, _ := rawString(arr[0])
		switch cmd {
		case "REQ":
			if len(arr) < 2 {
				continue
			}
			id, _ := rawString(arr[1])
			f.mu.Lock()
			f.reqs++
			for i := 2; i < len(arr); i++ {
				f.lastReqs = append(f.lastReqs, arr[i])
			}
			reject := f.rejectREQ
			f.mu.Unlock()
			if reject {
				_ = c.Write(r.Context(), websocket.MessageText, mustJSON([]any{"CLOSED", id, "error: rejected for test"}))
				continue
			}
			if f.delay > 0 {
				time.Sleep(f.delay)
			}
			evs := f.match(arr[2:])
			for _, ev := range evs {
				sendFakeEvent(c, id, ev)
			}
			_ = c.Write(r.Context(), websocket.MessageText, mustJSON([]any{"EOSE", id}))
			if len(f.live) > 0 {
				go func(id string) {
					time.Sleep(20 * time.Millisecond)
					for _, ev := range f.live {
						sendFakeEvent(c, id, ev)
					}
				}(id)
			}
		case "COUNT":
			if len(arr) < 2 {
				continue
			}
			id, _ := rawString(arr[1])
			f.mu.Lock()
			f.counts++
			for i := 2; i < len(arr); i++ {
				f.lastCnt = append(f.lastCnt, arr[i])
			}
			f.mu.Unlock()
			evs := f.match(arr[2:])
			_ = c.Write(r.Context(), websocket.MessageText, mustJSON([]any{"COUNT", id, map[string]any{"count": len(evs)}}))
		case "CLOSE":
			f.mu.Lock()
			f.closed++
			f.mu.Unlock()
		case "EVENT":
			if len(arr) < 2 {
				continue
			}
			f.mu.Lock()
			f.writes++
			reject := f.rejectEvent
			f.mu.Unlock()
			var ev eventMeta
			_ = json.Unmarshal(arr[1], &ev)
			_ = c.Write(r.Context(), websocket.MessageText, mustJSON([]any{"OK", ev.ID, !reject, ""}))
		}
	}
}

func (f *fakeRelay) closeConnections() {
	f.mu.Lock()
	conns := make([]*websocket.Conn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.CloseNow()
	}
}

func (f *fakeRelay) setRejectREQ(v bool) {
	f.mu.Lock()
	f.rejectREQ = v
	f.mu.Unlock()
}

func (f *fakeRelay) setRejectEvent(v bool) {
	f.mu.Lock()
	f.rejectEvent = v
	f.mu.Unlock()
}

func (f *fakeRelay) ip() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastIP
}

func sendFakeEvent(c *websocket.Conn, sub string, ev *eventMeta) {
	_ = c.Write(context.Background(), websocket.MessageText, mustJSON([]any{"EVENT", sub, json.RawMessage(ev.Raw)}))
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (f *fakeRelay) match(raws []json.RawMessage) []*eventMeta {
	type bound struct {
		kindOK bool
		kinds  map[int]bool
		ids    map[string]bool
		hasS   bool
		s      int64
		hasU   bool
		u      int64
		limit  int
	}
	var bs []bound
	for _, raw := range raws {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		b := bound{kinds: map[int]bool{}, ids: map[string]bool{}, limit: 1 << 30}
		if v, ok := m["kinds"]; ok {
			b.kindOK = true
			var ks []int
			_ = json.Unmarshal(v, &ks)
			for _, k := range ks {
				b.kinds[k] = true
			}
		}
		if v, ok := m["ids"]; ok {
			var ids []string
			_ = json.Unmarshal(v, &ids)
			for _, id := range ids {
				b.ids[id] = true
			}
		}
		if v, ok := m["since"]; ok {
			b.hasS = true
			b.s, _ = rawInt(v)
		}
		if v, ok := m["until"]; ok {
			b.hasU = true
			b.u, _ = rawInt(v)
		}
		if v, ok := m["limit"]; ok {
			x, _ := rawInt(v)
			b.limit = int(x)
		}
		bs = append(bs, b)
	}
	seen := map[string]bool{}
	var out []*eventMeta
	for _, ev := range f.events {
		for _, b := range bs {
			if b.kindOK && !b.kinds[ev.Kind] {
				continue
			}
			if len(b.ids) > 0 && !b.ids[ev.ID] {
				continue
			}
			if b.hasS && ev.CreatedAt < b.s {
				continue
			}
			if b.hasU && ev.CreatedAt > b.u {
				continue
			}
			if !seen[ev.ID] {
				seen[ev.ID] = true
				out = append(out, ev)
			}
			break
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	limit := 1 << 30
	for _, b := range bs {
		if b.limit < limit {
			limit = b.limit
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

type testMux struct {
	t       *testing.T
	dir     string
	m       *mux
	srv     *httptest.Server
	url     string
	recent  *fakeRelay
	hist    *fakeRelay
	histSrv *httptest.Server
	queue   string
}

func startTestMux(t *testing.T, T int64, recent, hist []*eventMeta, withHist bool) *testMux {
	t.Helper()
	dir := t.TempDir()
	rf := &fakeRelay{events: recent}
	rs := httptest.NewServer(rf)
	t.Cleanup(rs.Close)
	var hf *fakeRelay
	var hs *httptest.Server
	histURL := ""
	if withHist {
		hf = &fakeRelay{events: hist}
		hs = httptest.NewServer(hf)
		t.Cleanup(hs.Close)
		histURL = hs.URL
	}
	bp := filepath.Join(dir, "boundary")
	if err := writeBoundary(bp, T, T); err != nil {
		t.Fatal(err)
	}
	qp := filepath.Join(dir, "deletions.jsonl")
	q, err := openDeletionQueue(qp)
	if err != nil {
		t.Fatal(err)
	}
	m := &mux{
		cfg: config{
			recentURL: rs.URL, histURL: histURL, boundaryPath: bp, queuePath: qp,
			maxFilterLimit: 500, maxFilters: 200, maxSeen: 50000, maxLiveSeen: 4096,
			histRetry: 10 * time.Millisecond,
		},
		boundary: newBoundaryStore(bp, T),
		queue:    q,
		metrics:  newMetrics(),
		proxy:    makeProxy(rs.URL),
	}
	ms := httptest.NewServer(m)
	t.Cleanup(func() {
		ms.Close()
		q.Close()
	})
	return &testMux{t: t, dir: dir, m: m, srv: ms, url: ms.URL, recent: rf, hist: hf, histSrv: hs, queue: qp}
}

func writeBoundary(path string, read, write int64) error {
	b, _ := json.Marshal(boundaryFile{Read: read, Write: write})
	return os.WriteFile(path, b, 0o644)
}

func (tm *testMux) dial(t *testing.T) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, tm.url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(websocket.StatusNormalClosure, "") })
	return c
}

func (tm *testMux) dialIP(t *testing.T, ip string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, tm.url, &websocket.DialOptions{
		HTTPHeader: map[string][]string{"X-Real-IP": {ip}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(websocket.StatusNormalClosure, "") })
	return c
}

func readMessages(t *testing.T, c *websocket.Conn, sub string, wantEOSE bool) []any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out []any
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatal(err)
		}
		arr := v.([]any)
		if len(arr) >= 2 && arr[1] == sub && arr[0] == "EOSE" {
			if wantEOSE {
				return out
			}
			continue
		}
		out = append(out, v)
		if !wantEOSE {
			return out
		}
	}
}

func eventIDs(msgs []any) []string {
	var ids []string
	for _, m := range msgs {
		arr, ok := m.([]any)
		if !ok || len(arr) < 3 || arr[0] != "EVENT" {
			continue
		}
		ev, _ := arr[2].(map[string]any)
		if ev != nil {
			ids = append(ids, ev["id"].(string))
		}
	}
	return ids
}

func mkEvent(id string, kind int, created int64, pubkey string, tags [][]string) *eventMeta {
	if pubkey == "" {
		pubkey = "pk"
	}
	raw, _ := json.Marshal(map[string]any{
		"id": id, "pubkey": pubkey, "created_at": created, "kind": kind,
		"tags": tags, "content": "", "sig": "",
	})
	return &eventMeta{ID: id, Pubkey: pubkey, CreatedAt: created, Kind: kind, Tags: tags, Raw: raw}
}

func sendJSON(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, mustJSON(v)); err != nil {
		t.Fatal(err)
	}
}

func TestMuxExactCapAcrossShards(t *testing.T) {
	const T = 1_000_000
	recent := []*eventMeta{
		mkEvent("r1", 1, T+1, "", nil), mkEvent("r2", 1, T+2, "", nil),
		mkEvent("r3", 1, T+3, "", nil), mkEvent("r4", 1, T+4, "", nil),
	}
	hist := []*eventMeta{
		mkEvent("h1", 1, T-4, "", nil), mkEvent("h2", 1, T-3, "", nil),
		mkEvent("h3", 1, T-2, "", nil), mkEvent("h4", 1, T-1, "", nil),
	}
	tm := startTestMux(t, T, recent, hist, true)
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 5}})
	msgs := readMessages(t, c, "s", true)
	ids := eventIDs(msgs)
	if len(ids) != 5 {
		t.Fatalf("got %d events %v, want 5", len(ids), ids)
	}
	if ids[4] != "h4" {
		t.Fatalf("oldest event should be h4, got %v", ids)
	}
}

func TestMuxRecentFillsCapSkipsHist(t *testing.T) {
	const T = 1_000_000
	var recent []*eventMeta
	for i := 0; i < 6; i++ {
		recent = append(recent, mkEvent(fmt.Sprintf("r%d", i), 1, T+int64(i), "", nil))
	}
	hist := []*eventMeta{mkEvent("h1", 1, T-1, "", nil)}
	tm := startTestMux(t, T, recent, hist, true)
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 5}})
	ids := eventIDs(readMessages(t, c, "s", true))
	if len(ids) != 5 {
		t.Fatalf("got %d, want 5", len(ids))
	}
	tm.hist.mu.Lock()
	reqs := tm.hist.reqs
	tm.hist.mu.Unlock()
	if reqs != 0 {
		t.Fatalf("historical should be skipped, got %d REQs", reqs)
	}
}

func TestMuxReplaceableLatestOnly(t *testing.T) {
	const T = 1_000_000
	recent := []*eventMeta{mkEvent("new", 0, T+10, "alice", nil)}
	hist := []*eventMeta{mkEvent("old", 0, T-10, "alice", nil)}
	tm := startTestMux(t, T, recent, hist, true)
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{0}, "authors": []string{"alice"}, "limit": 10}})
	ids := eventIDs(readMessages(t, c, "s", true))
	if len(ids) != 1 || ids[0] != "new" {
		t.Fatalf("got %v, want [new]", ids)
	}
}

func TestMuxMultiFilterDedupe(t *testing.T) {
	const T = 1_000_000
	ev := mkEvent("same", 1, T+1, "", nil)
	tm := startTestMux(t, T, []*eventMeta{ev}, nil, false)
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s",
		map[string]any{"kinds": []int{1}, "limit": 10},
		map[string]any{"authors": []string{"pk"}, "limit": 10},
	})
	ids := eventIDs(readMessages(t, c, "s", true))
	if len(ids) != 1 || ids[0] != "same" {
		t.Fatalf("got %v, want one same", ids)
	}
}

func TestMuxLimitZeroEOSE(t *testing.T) {
	const T = 1_000_000
	tm := startTestMux(t, T, []*eventMeta{mkEvent("e", 1, T+1, "", nil)}, nil, false)
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 0}})
	ids := eventIDs(readMessages(t, c, "s", true))
	if len(ids) != 0 {
		t.Fatalf("limit zero returned %v", ids)
	}
}

func TestMuxOldWriteRejected(t *testing.T) {
	const T = 1_000_000
	tm := startTestMux(t, T, nil, nil, false)
	c := tm.dial(t)
	ev := mkEvent("old", 1, T-1, "", nil)
	sendJSON(t, c, []any{"EVENT", json.RawMessage(ev.Raw)})
	msg := readMessages(t, c, "", false)
	arr := msg[0].([]any)
	if arr[0] != "OK" || arr[1] != "old" || arr[2] != false {
		t.Fatalf("got %v", arr)
	}
	tm.recent.mu.Lock()
	writes := tm.recent.writes
	tm.recent.mu.Unlock()
	if writes != 0 {
		t.Fatalf("old event reached recent: %d", writes)
	}
}

func TestMuxOldKind5QueuedAfterRecentOK(t *testing.T) {
	const T = 1_000_000
	target := strings.Repeat("c", 64)
	tm := startTestMux(t, T, nil, nil, true)
	c := tm.dial(t)
	ev := mkEvent("del", 5, T-1, testAuthor, [][]string{{"e", target}})
	sendJSON(t, c, []any{"EVENT", json.RawMessage(ev.Raw)})
	msg := readMessages(t, c, "", false)
	arr := msg[0].([]any)
	if arr[0] != "OK" || arr[2] != true {
		t.Fatalf("got %v", arr)
	}
	tm.recent.mu.Lock()
	writes := tm.recent.writes
	tm.recent.mu.Unlock()
	if writes != 1 {
		t.Fatalf("old kind-5 did not reach recent: writes=%d", writes)
	}
	b, err := os.ReadFile(tm.queue)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(string(b), target) || !contains(string(b), testAuthor) {
		t.Fatalf("queue missing target/author: %s", b)
	}
}

func TestMuxRecentKind5QueuedAfterOK(t *testing.T) {
	const T = 1_000_000
	target := strings.Repeat("c", 64)
	tm := startTestMux(t, T, nil, nil, true)
	c := tm.dial(t)
	ev := mkEvent("del", 5, T+1, testAuthor, [][]string{{"e", target}})
	sendJSON(t, c, []any{"EVENT", json.RawMessage(ev.Raw)})
	msg := readMessages(t, c, "", false)
	arr := msg[0].([]any)
	if arr[0] != "OK" || arr[2] != true {
		t.Fatalf("got %v", arr)
	}
	b, err := os.ReadFile(tm.queue)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(string(b), target) {
		t.Fatalf("queue missing target: %s", b)
	}
}

func TestMuxRecentRejectDoesNotQueueKind5(t *testing.T) {
	const T = 1_000_000
	target := strings.Repeat("c", 64)
	tm := startTestMux(t, T, nil, nil, true)
	tm.recent.setRejectEvent(true)
	c := tm.dial(t)
	ev := mkEvent("del", 5, T-1, testAuthor, [][]string{{"e", target}})
	sendJSON(t, c, []any{"EVENT", json.RawMessage(ev.Raw)})
	msg := readMessages(t, c, "", false)
	arr := msg[0].([]any)
	if arr[0] != "OK" || arr[2] != false {
		t.Fatalf("got %v", arr)
	}
	b, err := os.ReadFile(tm.queue)
	if err != nil {
		t.Fatal(err)
	}
	if contains(string(b), target) {
		t.Fatalf("rejected kind-5 reached queue: %s", b)
	}
}

func TestMuxQueueFailureRejectsKind5(t *testing.T) {
	const T = 1_000_000
	tm := startTestMux(t, T, nil, nil, true)
	if err := os.WriteFile(tm.queue, []byte(`{"unfinished":`), 0o644); err != nil {
		t.Fatal(err)
	}
	c := tm.dial(t)
	ev := mkEvent("del", 5, T+1, testAuthor, [][]string{{"e", testID}})
	sendJSON(t, c, []any{"EVENT", json.RawMessage(ev.Raw)})
	arr := readMessages(t, c, "", false)[0].([]any)
	if arr[0] != "OK" || arr[2] != false {
		t.Fatalf("expected queue failure response, got %v", arr)
	}
}

func TestMuxCountSum(t *testing.T) {
	const T = 1_000_000
	recent := []*eventMeta{mkEvent("r1", 1, T+1, "", nil), mkEvent("r2", 1, T+2, "", nil)}
	hist := []*eventMeta{mkEvent("h1", 1, T-1, "", nil)}
	tm := startTestMux(t, T, recent, hist, true)
	c := tm.dial(t)
	sendJSON(t, c, []any{"COUNT", "c", map[string]any{"kinds": []int{1}}})
	msg := readMessages(t, c, "", false)
	arr := msg[0].([]any)
	if arr[0] != "COUNT" || arr[1] != "c" {
		t.Fatalf("got %v", arr)
	}
	body := arr[2].(map[string]any)
	if int64(body["count"].(float64)) != 3 {
		t.Fatalf("count=%v want 3", body)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestMuxWaitsForHistoricalEOSE(t *testing.T) {
	const T = 1_000_000
	recent := []*eventMeta{mkEvent("r1", 1, T+1, "", nil)}
	hist := []*eventMeta{mkEvent("h1", 1, T-1, "", nil)}
	tm := startTestMux(t, T, recent, hist, true)
	tm.hist.delay = 150 * time.Millisecond
	c := tm.dial(t)
	start := time.Now()
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 10}})
	ids := eventIDs(readMessages(t, c, "s", true))
	elapsed := time.Since(start)
	if len(ids) != 2 {
		t.Fatalf("got %v, want r1 and h1", ids)
	}
	if elapsed < 140*time.Millisecond {
		t.Fatalf("EOSE arrived before historical delay: %v", elapsed)
	}
}

func TestMuxLimitZeroLive(t *testing.T) {
	const T = 1_000_000
	live := mkEvent("live", 1, T+5, "", nil)
	tm := startTestMux(t, T, nil, nil, false)
	tm.recent.live = []*eventMeta{live}
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 0}})
	readMessages(t, c, "s", true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var v any
		_ = json.Unmarshal(data, &v)
		arr := v.([]any)
		if arr[0] == "EVENT" && arr[1] == "s" {
			ev := arr[2].(map[string]any)
			if ev["id"] == "live" {
				return
			}
		}
	}
}

func TestMuxTombstoneSuppressesHistoricalEvent(t *testing.T) {
	const T = 1_000_000
	dir := t.TempDir()
	qp := filepath.Join(dir, "deletions.jsonl")
	entry := deletionEntry{TS: T, Author: testAuthor, IDs: []string{testID}}
	b, _ := json.Marshal(entry)
	if err := os.WriteFile(qp, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	rf := &fakeRelay{}
	rs := httptest.NewServer(rf)
	t.Cleanup(rs.Close)
	hf := &fakeRelay{events: []*eventMeta{mkEvent(testID, 1, T-1, testAuthor, nil)}}
	hs := httptest.NewServer(hf)
	t.Cleanup(hs.Close)
	bp := filepath.Join(dir, "boundary")
	if err := writeBoundary(bp, T, T); err != nil {
		t.Fatal(err)
	}
	q, err := openDeletionQueue(qp)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	m := &mux{
		cfg: config{recentURL: rs.URL, histURL: hs.URL, boundaryPath: bp, queuePath: qp,
			maxFilterLimit: 500, maxFilters: 200, maxSeen: 50000, maxLiveSeen: 4096, histRetry: 10 * time.Millisecond},
		boundary: newBoundaryStore(bp, T), queue: q, metrics: newMetrics(), proxy: makeProxy(rs.URL),
	}
	ms := httptest.NewServer(m)
	t.Cleanup(ms.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cc, _, err := websocket.Dial(ctx, ms.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close(websocket.StatusNormalClosure, "")
	sendJSON(t, cc, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 10}})
	ids := eventIDs(readMessages(t, cc, "s", true))
	if len(ids) != 0 {
		t.Fatalf("tombstoned event returned: %v", ids)
	}
}

func TestMuxWriteFloorAboveReadBoundary(t *testing.T) {
	const T = 1_000_000
	dir := t.TempDir()
	bp := filepath.Join(dir, "boundary")
	if err := writeBoundary(bp, T, T+100); err != nil {
		t.Fatal(err)
	}
	rf := &fakeRelay{}
	rs := httptest.NewServer(rf)
	t.Cleanup(rs.Close)
	q, err := openDeletionQueue("")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	m := &mux{
		cfg: config{recentURL: rs.URL, boundaryPath: bp, maxFilterLimit: 500, maxFilters: 200,
			maxSeen: 50000, maxLiveSeen: 4096, histRetry: 10 * time.Millisecond},
		boundary: newBoundaryStore(bp, T), queue: q, metrics: newMetrics(), proxy: makeProxy(rs.URL),
	}
	ms := httptest.NewServer(m)
	t.Cleanup(ms.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, ms.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	ev := mkEvent("between", 1, T+50, "", nil)
	sendJSON(t, c, []any{"EVENT", json.RawMessage(ev.Raw)})
	msg := readMessages(t, c, "", false)
	arr := msg[0].([]any)
	if arr[0] != "OK" || arr[2] != false {
		t.Fatalf("got %v, want reject", arr)
	}
	rf.mu.Lock()
	writes := rf.writes
	rf.mu.Unlock()
	if writes != 0 {
		t.Fatalf("event below write floor reached recent: %d", writes)
	}
}

func TestMuxLargeREQAboveDefaultReadLimit(t *testing.T) {
	const T = 1_000_000
	tm := startTestMux(t, T, nil, nil, false)
	c := tm.dial(t)
	ids := make([]string, 1500)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064x", i+1)
	}
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"ids": ids}})
	msgs := readMessages(t, c, "s", true)
	if len(eventIDs(msgs)) != 0 {
		t.Fatal("unexpected events")
	}
}

func TestMuxHistDownServesRecent(t *testing.T) {
	const T = 1_000_000
	recent := []*eventMeta{mkEvent("r1", 1, T+1, "", nil)}
	hist := []*eventMeta{mkEvent("h1", 1, T-1, "", nil)}
	tm := startTestMux(t, T, recent, hist, true)
	tm.histSrv.Close()
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 10}})
	ids := eventIDs(readMessages(t, c, "s", true))
	if len(ids) != 1 || ids[0] != "r1" {
		t.Fatalf("got %v, want recent-only [r1]", ids)
	}
}

func TestMuxClosesSocketsOnUpstreamError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc/self/fd")
	}
	const T = 1_000_000
	tm := startTestMux(t, T, []*eventMeta{mkEvent("r1", 1, T+1, "", nil)}, nil, false)
	fdCount := func() int {
		ents, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(ents)
	}
	warm := func() {
		c := tm.dial(t)
		sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 1}})
		_ = readMessages(t, c, "s", true)
		_ = c.CloseNow()
	}
	for i := 0; i < 3; i++ {
		warm()
	}
	time.Sleep(200 * time.Millisecond)
	before := fdCount()

	const n = 30
	for i := 0; i < n; i++ {
		c := tm.dial(t)
		sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 1}})
		_ = readMessages(t, c, "s", true)
		tm.recent.closeConnections()
		time.Sleep(20 * time.Millisecond)
		_ = c.CloseNow()
	}
	deadline := time.Now().Add(5 * time.Second)
	for tm.m.metrics.connActive.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)

	if delta := fdCount() - before; delta > 10 {
		t.Fatalf("socket/fd leak: before=%d after=%d delta=%d (%d cycles)",
			before, before+delta, delta, n)
	}
}

func TestMuxForwardsRealIPToBothShards(t *testing.T) {
	const T = 1_000_000
	const ip = "203.0.113.7"
	recent := []*eventMeta{mkEvent("r1", 1, T+1, "", nil)}
	hist := []*eventMeta{mkEvent("h1", 1, T-1, "", nil)}
	tm := startTestMux(t, T, recent, hist, true)
	c := tm.dialIP(t, ip)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 5}})
	_ = readMessages(t, c, "s", true)
	if got := tm.recent.ip(); got != ip {
		t.Fatalf("recent upstream X-Real-IP = %q, want %q", got, ip)
	}
	if got := tm.hist.ip(); got != ip {
		t.Fatalf("hist upstream X-Real-IP = %q, want %q", got, ip)
	}
}

func TestMuxUpstreamClosedCleansSub(t *testing.T) {
	const T = 1_000_000
	tm := startTestMux(t, T, nil, nil, false)
	tm.recent.setRejectREQ(true)
	c := tm.dial(t)

	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 5}})
	msg := readMessages(t, c, "s", false)
	arr := msg[0].([]any)
	if arr[0] != "CLOSED" || arr[1] != "s" {
		t.Fatalf("got %v, want CLOSED", arr)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		tm.recent.mu.Lock()
		n := tm.recent.closed
		tm.recent.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mux never sent CLOSE upstream after upstream CLOSED")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The session must remain usable; the leak must not poison later REQs.
	sendJSON(t, c, []any{"REQ", "s2", map[string]any{"kinds": []int{1}, "limit": 5}})
	msg = readMessages(t, c, "s2", false)
	arr = msg[0].([]any)
	if arr[0] != "CLOSED" || arr[1] != "s2" {
		t.Fatalf("got %v, want CLOSED for s2", arr)
	}
}

func TestMuxMalformedClientMessagesDoNotCrash(t *testing.T) {
	const T = 1_000_000
	tm := startTestMux(t, T, nil, nil, true)
	c := tm.dial(t)

	msgs := []any{
		[]any{},
		[]any{"REQ"},
		[]any{"REQ", 123},
		[]any{"REQ", strings.Repeat("x", 65)},
		[]any{"REQ", "a", nil},
		[]any{"REQ", "b", map[string]any{"limit": "nope"}},
		[]any{"REQ", "c", map[string]any{"kinds": []any{"not-a-kind"}}},
		[]any{"REQ", "d", map[string]any{"since": []any{}}},
		[]any{"EVENT"},
		[]any{"EVENT", map[string]any{"id": "x"}},
		[]any{"EVENT", map[string]any{
			"id": "x", "pubkey": "not-hex", "created_at": 1, "kind": 5,
			"tags": []any{[]any{"e", "short"}, []any{"a", "999999999999999999999:x:y"}},
		}},
		[]any{"EVENT", map[string]any{
			"id": "y", "pubkey": strings.Repeat("a", 64), "created_at": 1, "kind": 5,
			"tags": []any{[]any{"e", "short"}},
		}},
		[]any{"COUNT"},
		[]any{"COUNT", "z"},
		[]any{"CLOSE"},
		[]any{"CLOSE", map[string]any{}},
		[]any{"JUNK", "payload"},
		"not-an-array",
		42,
	}
	for _, m := range msgs {
		sendJSON(t, c, m)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deep := strings.Repeat("[", 10001) + strings.Repeat("]", 10001)
	if err := c.Write(ctx, websocket.MessageText, []byte(deep)); err != nil {
		t.Fatal(err)
	}

	sendJSON(t, c, []any{"REQ", "ok", map[string]any{"kinds": []int{1}, "limit": 1}})
	readMessages(t, c, "ok", true)
}

func TestMuxEphemeralOnlyFilterSkipsHist(t *testing.T) {
	const T = 1_000_000
	hist := []*eventMeta{mkEvent("old-ephemeral", 20001, T-10, testAuthor, nil)}
	tm := startTestMux(t, T, nil, hist, true)
	c := tm.dial(t)

	sendJSON(t, c, []any{"REQ", "e", map[string]any{"kinds": []int{20001}, "limit": 10}})
	ids := eventIDs(readMessages(t, c, "e", true))
	if len(ids) != 0 {
		t.Fatalf("ephemeral-only REQ returned historical events: %v", ids)
	}

	sendJSON(t, c, []any{"COUNT", "ec", map[string]any{"kinds": []int{20001}}})
	msg := readMessages(t, c, "ec", false)
	arr := msg[0].([]any)
	if arr[0] != "COUNT" {
		t.Fatalf("got %v, want COUNT", arr)
	}
	body := arr[2].(map[string]any)
	if int64(body["count"].(float64)) != 0 {
		t.Fatalf("count=%v want 0", body["count"])
	}

	tm.hist.mu.Lock()
	reqs, counts := tm.hist.reqs, tm.hist.counts
	tm.hist.mu.Unlock()
	if reqs != 0 || counts != 0 {
		t.Fatalf("ephemeral-only filter reached hist: reqs=%d counts=%d", reqs, counts)
	}
}

func TestMuxReqSplitMetric(t *testing.T) {
	const T = 1_000_000
	recent := []*eventMeta{mkEvent("r", 1, T+1, "", nil)}
	hist := []*eventMeta{mkEvent("h", 1, T-1, "", nil)}
	tm := startTestMux(t, T, recent, hist, true)
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 10}})
	readMessages(t, c, "s", true)
	if got := tm.m.metrics.reqSplit.Load(); got != 1 {
		t.Fatalf("req_split=%d, want 1 for a spanning filter", got)
	}
	sendJSON(t, c, []any{"REQ", "s2", map[string]any{"kinds": []int{1}, "since": T + 100, "limit": 10}})
	readMessages(t, c, "s2", true)
	if got := tm.m.metrics.reqSplit.Load(); got != 1 {
		t.Fatalf("req_split=%d, want 1 after a recent-only filter", got)
	}
}

func TestMuxReplaceableEventMetrics(t *testing.T) {
	const T = 1_000_000
	t.Run("recent", func(t *testing.T) {
		tm := startTestMux(t, T,
			[]*eventMeta{mkEvent("new", 0, T+10, "alice", nil)},
			[]*eventMeta{mkEvent("old", 0, T-10, "alice", nil)}, true)
		c := tm.dial(t)
		sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{0}, "authors": []string{"alice"}, "limit": 10}})
		ids := eventIDs(readMessages(t, c, "s", true))
		if len(ids) != 1 || ids[0] != "new" {
			t.Fatalf("got %v, want [new]", ids)
		}
		if got := tm.m.metrics.evRecent.Load(); got != 1 {
			t.Fatalf("ev_recent=%d, want 1", got)
		}
		if got := tm.m.metrics.evHist.Load(); got != 0 {
			t.Fatalf("ev_hist=%d, want 0", got)
		}
	})
	t.Run("hist", func(t *testing.T) {
		tm := startTestMux(t, T, nil,
			[]*eventMeta{mkEvent("old", 0, T-10, "alice", nil)}, true)
		c := tm.dial(t)
		sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{0}, "authors": []string{"alice"}, "limit": 10}})
		ids := eventIDs(readMessages(t, c, "s", true))
		if len(ids) != 1 || ids[0] != "old" {
			t.Fatalf("got %v, want [old]", ids)
		}
		if got := tm.m.metrics.evHist.Load(); got != 1 {
			t.Fatalf("ev_hist=%d, want 1", got)
		}
		if got := tm.m.metrics.evRecent.Load(); got != 0 {
			t.Fatalf("ev_recent=%d, want 0", got)
		}
	})
}
