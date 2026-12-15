package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalControlRequest(t *testing.T) {
	r := httptest.NewRequest("GET", "/_mux/metrics", nil)
	r.RemoteAddr = "127.0.0.1:12345"
	if !localControlRequest(r) {
		t.Fatal("direct loopback request must be local control")
	}
	r2 := httptest.NewRequest("GET", "/_mux/metrics", nil)
	r2.RemoteAddr = "127.0.0.1:12345"
	r2.Header.Set("X-Real-IP", "203.0.113.9")
	if localControlRequest(r2) {
		t.Fatal("request proxied by nginx (X-Real-IP set) must not be local control")
	}
	r3 := httptest.NewRequest("GET", "/_mux/metrics", nil)
	r3.RemoteAddr = "203.0.113.9:12345"
	if localControlRequest(r3) {
		t.Fatal("non-loopback remote must not be local control")
	}
}

func TestPublicMetricsAndMuxDebugBlocked(t *testing.T) {
	m := &mux{metrics: newMetrics()}
	for _, path := range []string{"/metrics", "/_mux/metrics", "/_mux/debug/goroutines"} {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("X-Real-IP", "203.0.113.9")
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s public status=%d want 404", path, w.Code)
		}
	}
}

func TestEventFrameEscapesSubscriptionID(t *testing.T) {
	id := `s"][\"inject\`
	raw := json.RawMessage(`{"id":"x"}`)
	frame := eventFrame(id, raw)
	var arr []json.RawMessage
	if err := json.Unmarshal(frame, &arr); err != nil {
		t.Fatalf("frame invalid JSON: %v (%s)", err, frame)
	}
	if len(arr) != 3 {
		t.Fatalf("frame has %d elements: %s", len(arr), frame)
	}
	var got string
	if err := json.Unmarshal(arr[1], &got); err != nil || got != id {
		t.Fatalf("subscription id roundtrip failed: %q err=%v", got, err)
	}
	if string(arr[2]) != string(raw) {
		t.Fatalf("event payload changed: %s", arr[2])
	}
}

func TestCompactionCrashWindowClampsAck(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "d.jsonl")
	q, err := openDeletionQueue(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if err := q.Append(testAuthor, []string{testID}, nil); err != nil {
			t.Fatal(err)
		}
	}
	q.Close()
	st, _ := os.Stat(p)
	// Simulate crash after compaction rename but before ack update: the
	// compacted file is smaller than the old ack offset.
	ack := p + ".ack"
	if err := writeAck(ack, st.Size()); err != nil {
		t.Fatal(err)
	}
	newData := strings.Repeat("x", 10)
	_ = newData
	compacted := `{"ts":1,"author":"` + testAuthor + `","ids":["` + testID + `"]}` + "\n"
	tmp := filepath.Join(dir, ".tmp")
	if err := os.WriteFile(tmp, []byte(compacted), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	if err := janitorOnce(config{queuePath: p}, ack); err != nil {
		t.Fatal(err)
	}
	got, err := readAck(ack)
	if err != nil {
		t.Fatal(err)
	}
	st2, _ := os.Stat(p)
	if got != st2.Size() {
		t.Fatalf("ack not clamped to new queue size: ack=%d size=%d", got, st2.Size())
	}
}

func TestTotalFilterBytesCap(t *testing.T) {
	const T = 1_000_000
	tm := startTestMux(t, T, nil, nil, false)
	tm.m.cfg.maxTotalFilterBytes = 10
	c := tm.dial(t)
	sendJSON(t, c, []any{"REQ", "s", map[string]any{"kinds": []int{1}, "limit": 10}})
	msg := readMessages(t, c, "s", false)
	arr := msg[0].([]any)
	if arr[0] != "CLOSED" {
		t.Fatalf("expected CLOSED for total filter byte cap, got %v", arr)
	}
}
