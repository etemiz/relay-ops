package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testAuthor = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testID     = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	testID2    = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

func TestDeletionQueueTombstones(t *testing.T) {
	p := filepath.Join(t.TempDir(), "d.jsonl")
	q, err := openDeletionQueue(p)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err := q.Append(testAuthor, []string{testID}, []addrTarget{{Kind: 30023, Pubkey: testAuthor, D: "slug"}}); err != nil {
		t.Fatal(err)
	}
	if !q.Tombstoned(&eventMeta{ID: testID, Kind: 1, Pubkey: testAuthor}) {
		t.Fatal("id not tombstoned")
	}
	if !q.Tombstoned(&eventMeta{ID: testID2, Kind: 30023, Pubkey: testAuthor, Tags: [][]string{{"d", "slug"}}}) {
		t.Fatal("address not tombstoned")
	}
	if q.Tombstoned(&eventMeta{ID: testID2, Kind: 30023, Pubkey: testAuthor, Tags: [][]string{{"d", "other"}}}) {
		t.Fatal("wrong address tombstoned")
	}
	if q.Tombstoned(&eventMeta{ID: testID, Kind: 1, Pubkey: strings.Repeat("b", 64)}) {
		t.Fatal("another author's event suppressed by deletion id")
	}
	q.Close()
	// Reopen must replay durable entries.
	q2, err := openDeletionQueue(p)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	if !q2.Tombstoned(&eventMeta{ID: testID, Kind: 1, Pubkey: testAuthor}) {
		t.Fatal("durable id not replayed")
	}
}

func TestParseATag(t *testing.T) {
	k, pk, d, err := parseATag("30023:abc:slug:with:colons")
	if err != nil || k != 30023 || pk != "abc" || d != "slug:with:colons" {
		t.Fatalf("got %d %q %q %v", k, pk, d, err)
	}
	if _, _, _, err := parseATag("bad"); err == nil {
		t.Fatal("expected error")
	}
	if _, _, _, err := parseATag("999999999999999999999:abc:d"); err == nil {
		t.Fatal("expected overflow error")
	}
}

func TestDeletionFromEventValidatesTargets(t *testing.T) {
	own := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	goodID := strings.Repeat("c", 64)
	tags := [][]string{
		{"e", "short"},
		{"e", goodID},
		{"a", "30023:" + other + ":slug"},
		{"a", "30023:" + own + ":slug"},
		{"a", "30023:" + own + ":" + strings.Repeat("d", maxDeletionDTag+1)},
	}
	for i := 0; i < maxDeletionIDs+10; i++ {
		tags = append(tags, []string{"e", strings.Repeat("d", 64)})
	}
	ids, addrs := deletionFromEvent(&eventMeta{Kind: 5, Pubkey: own, Tags: tags})
	if len(ids) != maxDeletionIDs {
		t.Fatalf("ids=%d, want cap %d", len(ids), maxDeletionIDs)
	}
	if ids[0] != goodID {
		t.Fatalf("first id=%q", ids[0])
	}
	if len(addrs) != 1 || addrs[0].Pubkey != own || addrs[0].D != "slug" {
		t.Fatalf("addrs=%v, want only own slug", addrs)
	}
}

func TestDeleteFiltersRestrictAuthor(t *testing.T) {
	own := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	addrs := map[string]addrTarget{
		addrKey(30023, own, "slug"):    {Kind: 30023, Pubkey: own, D: "slug"},
		addrKey(30023, other, "other"): {Kind: 30023, Pubkey: other, D: "other"},
	}
	filters := deleteFilters(own, []string{"id1", "id1", "id2"}, addrs)
	if len(filters) != 2 {
		t.Fatalf("got %d filters, want 2: %v", len(filters), filters)
	}
	for _, raw := range filters {
		var f struct {
			IDs     []string `json:"ids"`
			Authors []string `json:"authors"`
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatal(err)
		}
		if len(f.Authors) != 1 || f.Authors[0] != own {
			t.Fatalf("filter lost author restriction: %s", raw)
		}
		if len(f.IDs) > 0 && len(f.IDs) != 2 {
			t.Fatalf("ids not deduped: %s", raw)
		}
		if strings.Contains(string(raw), other) {
			t.Fatalf("filter includes another author's address: %s", raw)
		}
	}
}

func TestDeletionQueueEmptyPath(t *testing.T) {
	q, err := openDeletionQueue("")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err := q.Append(testAuthor, []string{"x"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestDeletionQueueCompact(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "d.jsonl")
	ack := p + ".ack"
	q, err := openDeletionQueue(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if err := q.Append(testAuthor, []string{testID}, []addrTarget{{Kind: 30023, Pubkey: testAuthor, D: "slug"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Append(testAuthor, []string{testID2}, nil); err != nil {
		t.Fatal(err)
	}
	q.Close()

	legacy, _ := json.Marshal(deletionEntry{TS: 1, IDs: []string{testID}})
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(legacy, '\n')); err != nil {
		t.Fatal(err)
	}
	f.Close()

	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAck(ack, st.Size()); err != nil {
		t.Fatal(err)
	}
	if err := maybeCompactQueue(config{queuePath: p, queueCompact: 1}, ack, st.Size()); err != nil {
		t.Fatal(err)
	}
	st2, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Size() >= st.Size() {
		t.Fatalf("queue did not shrink: %d -> %d", st.Size(), st2.Size())
	}
	ackN, err := readAck(ack)
	if err != nil {
		t.Fatal(err)
	}
	if ackN != st2.Size() {
		t.Fatalf("ack=%d want size=%d", ackN, st2.Size())
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"ts":1,"ids"`) {
		t.Fatalf("legacy authorless entry survived compaction: %s", data)
	}
	q2, err := openDeletionQueue(p)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	if !q2.Tombstoned(&eventMeta{ID: testID, Kind: 1, Pubkey: testAuthor}) {
		t.Fatal("id tombstone lost after compaction")
	}
	if !q2.Tombstoned(&eventMeta{ID: testID2, Kind: 1, Pubkey: testAuthor}) {
		t.Fatal("second id tombstone lost after compaction")
	}
}

func TestDeletionQueueAppendAfterRename(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "d.jsonl")
	q, err := openDeletionQueue(p)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err := q.Append(testAuthor, []string{testID}, nil); err != nil {
		t.Fatal(err)
	}

	entry, _ := json.Marshal(deletionEntry{TS: 0, Author: testAuthor, IDs: []string{testID}})
	tmp := p + ".new"
	if err := os.WriteFile(tmp, append(entry, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	if err := q.Append(testAuthor, []string{testID2}, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), testID) || !strings.Contains(string(data), testID2) {
		t.Fatalf("append did not follow renamed queue inode: %s", data)
	}
}
