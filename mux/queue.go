package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxDeletionIDs   = 1000
	maxDeletionAddrs = 20
	maxDeletionDTag  = 1024
)

type addrTarget struct {
	Kind   int    `json:"kind"`
	Pubkey string `json:"pubkey"`
	D      string `json:"d"`
	Until  int64  `json:"until,omitempty"` // deletion event's created_at
}

type deletionID struct{ id, author string }

type deletionEntry struct {
	TS     int64        `json:"ts"`
	Author string       `json:"author,omitempty"`
	IDs    []string     `json:"ids,omitempty"`
	Addrs  []addrTarget `json:"addrs,omitempty"`
}

type deletionQueue struct {
	path string

	mu   sync.RWMutex
	file *os.File
	lock *os.File
	ids  map[deletionID]struct{}
	addr map[string]int64 // address -> newest deletion event timestamp
}

func openDeletionQueue(path string) (*deletionQueue, error) {
	q := &deletionQueue{
		path: path,
		ids:  make(map[deletionID]struct{}),
		addr: make(map[string]int64),
	}
	if path == "" {
		return q, nil
	}
	lock, err := openQueueLock(path)
	if err != nil {
		return nil, err
	}
	q.lock = lock
	// Replay every entry to rebuild the durable tombstone view. The janitor
	// uses a separate ack offset; compaction dedupes applied entries in place.
	f, err := os.Open(path)
	if err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		sc.Split(completeQueueLines)
		for sc.Scan() {
			var e deletionEntry
			if json.Unmarshal(sc.Bytes(), &e) == nil {
				q.remember(e)
			}
		}
		if err := sc.Err(); err != nil {
			_ = f.Close()
			_ = lock.Close()
			return nil, err
		}
		_ = f.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		_ = lock.Close()
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	q.file = file
	return q, nil
}

func openQueueLock(path string) (*os.File, error) {
	return os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o644)
}

func lockQueueFile(f *os.File) error {
	if f == nil {
		return nil
	}
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

func unlockQueueFile(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

func (q *deletionQueue) Close() error {
	var err error
	if q.file != nil {
		err = q.file.Close()
	}
	if q.lock != nil {
		_ = q.lock.Close()
	}
	return err
}

func (q *deletionQueue) ensureOpen() error {
	if q.path == "" {
		return nil
	}
	st, statErr := os.Stat(q.path)
	if statErr == nil && q.file != nil {
		if fst, err := q.file.Stat(); err == nil && os.SameFile(st, fst) {
			return nil
		}
	}
	if q.file != nil {
		_ = q.file.Close()
		q.file = nil
	}
	f, err := os.OpenFile(q.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	q.file = f
	return nil
}

func (q *deletionQueue) Append(author string, ids []string, addrs []addrTarget) error {
	if q.path == "" || (len(ids) == 0 && len(addrs) == 0) {
		return nil
	}
	if !validHex64(author) {
		return errors.New("invalid deletion author")
	}
	author = strings.ToLower(author)
	normIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if validHex64(id) {
			normIDs = append(normIDs, strings.ToLower(id))
		}
	}
	normAddrs := make([]addrTarget, 0, len(addrs))
	for _, a := range addrs {
		if validHex64(a.Pubkey) && strings.EqualFold(a.Pubkey, author) && validAddressKind(a.Kind) && a.Until > 0 && (a.Kind >= 30000 || a.D == "") {
			a.Pubkey = strings.ToLower(a.Pubkey)
			normAddrs = append(normAddrs, a)
		}
	}
	ids, addrs = normIDs, normAddrs
	if len(ids) == 0 && len(addrs) == 0 {
		return nil
	}
	e := deletionEntry{TS: time.Now().Unix(), Author: author, IDs: ids, Addrs: addrs}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := lockQueueFile(q.lock); err != nil {
		return err
	}
	defer unlockQueueFile(q.lock)
	if err := q.ensureOpen(); err != nil {
		return err
	}
	// Do not concatenate a new JSON record onto an interrupted final write.
	st, err := q.file.Stat()
	if err != nil {
		return err
	}
	complete, err := queueHasCompleteTail(q.path, st.Size())
	if err != nil {
		return err
	}
	if !complete {
		return errors.New("deletion queue has an unterminated final line; repair it before appending")
	}
	if _, err := q.file.Write(data); err != nil {
		return err
	}
	if err := q.file.Sync(); err != nil {
		return err
	}
	q.remember(e)
	return nil
}

func queueHasCompleteTail(path string, size int64) (bool, error) {
	if size == 0 {
		return true, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return false, err
	}
	return last[0] == '\n', nil
}

func (q *deletionQueue) remember(e deletionEntry) {
	// Old queue entries have no author. They cannot be scoped safely, so
	// they are not used for read suppression or janitor deletes.
	if !validHex64(e.Author) {
		return
	}
	author := strings.ToLower(e.Author)
	for _, id := range e.IDs {
		if validHex64(id) {
			q.ids[deletionID{strings.ToLower(id), author}] = struct{}{}
		}
	}
	for _, a := range e.Addrs {
		if strings.EqualFold(a.Pubkey, author) && validAddressKind(a.Kind) && a.Until > 0 && (a.Kind >= 30000 || a.D == "") {
			key := addrKey(a.Kind, author, a.D)
			if a.Until > q.addr[key] {
				q.addr[key] = a.Until
			}
		}
	}
}

func (q *deletionQueue) Tombstoned(ev *eventMeta) bool {
	if q == nil || ev == nil {
		return false
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	// NIP-09: a deletion only applies to events authored by the signer.
	// Without this check any client could hide another user's old events
	// from reads just by queueing their IDs.
	evID := strings.ToLower(ev.ID)
	evPK := strings.ToLower(ev.Pubkey)
	if _, ok := q.ids[deletionID{evID, evPK}]; ok {
		return true
	}
	if ev.Kind >= 30000 && ev.Kind < 40000 {
		until, ok := q.addr[addrKey(ev.Kind, evPK, ev.dTag())]
		return ok && ev.CreatedAt <= until
	}
	if ev.Kind == 0 || ev.Kind == 3 || (ev.Kind >= 10000 && ev.Kind < 20000) {
		until, ok := q.addr[addrKey(ev.Kind, evPK, "")]
		return ok && ev.CreatedAt <= until
	}
	return false
}

func addrKey(kind int, pubkey, d string) string {
	return jsonNumber(int64(kind)) + ":" + strings.ToLower(pubkey) + ":" + d
}

func jsonNumber(n int64) string {
	// Kept tiny to avoid pulling strconv into hot paths in callers.
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func deletionFromEvent(ev *eventMeta) ([]string, []addrTarget) {
	var ids []string
	var addrs []addrTarget
	if ev.Kind != 5 || !validHex64(ev.Pubkey) {
		return nil, nil
	}
	for _, t := range ev.Tags {
		if len(t) < 2 {
			continue
		}
		switch t[0] {
		case "e":
			if len(ids) >= maxDeletionIDs {
				continue
			}
			if validHex64(t[1]) {
				ids = append(ids, t[1])
			}
		case "a":
			if len(addrs) >= maxDeletionAddrs {
				continue
			}
			var kind int
			var pubkey, d string
			var err error
			kind, pubkey, d, err = parseATag(t[1])
			if err != nil || !validAddressKind(kind) || ev.CreatedAt <= 0 || !validHex64(pubkey) || !strings.EqualFold(pubkey, ev.Pubkey) || len(d) > maxDeletionDTag {
				continue
			}
			if kind < 30000 && d != "" {
				continue
			}
			addrs = append(addrs, addrTarget{Kind: kind, Pubkey: strings.ToLower(pubkey), D: d, Until: ev.CreatedAt})
		}
	}
	return ids, addrs
}

func validAddressKind(kind int) bool {
	return kind == 0 || kind == 3 || (kind >= 10000 && kind < 20000) || (kind >= 30000 && kind < 40000)
}

// validHex64 reports whether s is a 64-character hex string. Nostr event IDs
// and pubkeys are 32-byte values; keeping this strict prevents arbitrary
// client strings from reaching the janitor's strfry delete filters.
func validHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return true
}

func parseATag(s string) (int, string, string, error) {
	// format: <kind>:<pubkey>:<d>
	first := -1
	second := -1
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			if first < 0 {
				first = i
			} else {
				second = i
				break
			}
		}
	}
	if first <= 0 || first > 10 || second < 0 {
		return 0, "", "", errors.New("bad a tag")
	}
	for _, c := range s[:first] {
		if c < '0' || c > '9' {
			return 0, "", "", errors.New("bad a tag kind")
		}
	}
	kind, err := strconv.Atoi(s[:first])
	if err != nil || kind < 0 || kind > 1<<31-1 {
		return 0, "", "", errors.New("bad a tag kind")
	}
	pubkey := s[first+1 : second]
	d := s[second+1:]
	return kind, pubkey, d, nil
}

func logQueueError(what string, err error) {
	if err != nil {
		log.Printf("deletion queue: %s: %v", what, err)
	}
}
