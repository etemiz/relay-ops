package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type deleteBatch struct {
	ids   []string
	addrs map[string]addrTarget
}

func runJanitor(c config) {
	if c.queuePath == "" {
		log.Fatal("janitor: --deletion-queue is required")
	}
	ackPath := c.janitorAck
	if ackPath == "" {
		ackPath = c.queuePath + ".ack"
	}
	log.Printf("relaymux janitor: queue=%s ack=%s every=%s dry=%v compact=%dB", c.queuePath, ackPath, c.janitorEvery, c.janitorDryRun, c.queueCompact)
	t := time.NewTicker(c.janitorEvery)
	defer t.Stop()
	for {
		if err := janitorOnce(c, ackPath); err != nil {
			log.Printf("janitor: %v", err)
		}
		<-t.C
	}
}

func janitorOnce(c config, ackPath string) error {
	offset, err := readAck(ackPath)
	if err != nil {
		return err
	}
	f, err := os.Open(c.queuePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	if offset > size {
		offset = size
		if !c.janitorDryRun {
			if err := writeAck(ackPath, offset); err != nil {
				return err
			}
		}
	}
	if size <= offset {
		if !c.janitorDryRun {
			return maybeCompactQueue(c, ackPath, offset)
		}
		return nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}

	var entries []deletionEntry
	var newOffset = offset
	sc := bufio.NewScanner(io.LimitReader(f, size-offset))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	sc.Split(completeQueueLines)
	for sc.Scan() {
		line := sc.Bytes()
		var e deletionEntry
		if err := json.Unmarshal(line, &e); err != nil {
			// A torn final line is possible; stop here and retry next tick.
			break
		}
		entries = append(entries, e)
		newOffset += int64(len(line)) + 1
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if len(entries) == 0 {
		if !c.janitorDryRun {
			return maybeCompactQueue(c, ackPath, offset)
		}
		return nil
	}

	byAuthor := make(map[string]*deleteBatch)
	skipped := 0
	for _, e := range entries {
		// Legacy entries without an author cannot be safely applied: the
		// janitor must never delete events the kind-5 signer did not author.
		if !validHex64(e.Author) {
			skipped++
			continue
		}
		author := strings.ToLower(e.Author)
		b := byAuthor[author]
		if b == nil {
			b = &deleteBatch{addrs: make(map[string]addrTarget)}
			byAuthor[author] = b
		}
		for _, id := range e.IDs {
			if !validHex64(id) {
				skipped++
				continue
			}
			b.ids = append(b.ids, strings.ToLower(id))
		}
		for _, a := range e.Addrs {
			if !strings.EqualFold(a.Pubkey, author) || !validAddressKind(a.Kind) || a.Until <= 0 || (a.Kind < 30000 && a.D != "") {
				skipped++
				continue
			}
			a.Pubkey = author
			key := addrKey(a.Kind, author, a.D)
			if previous, ok := b.addrs[key]; !ok || a.Until > previous.Until {
				b.addrs[key] = a
			}
		}
	}
	if skipped > 0 {
		log.Printf("janitor: skipped %d unsafe legacy targets", skipped)
	}
	ids := 0
	addrs := 0
	for author, b := range byAuthor {
		if err := applyDeletes(c, author, b.ids, b.addrs); err != nil {
			return err
		}
		ids += len(b.ids)
		addrs += len(b.addrs)
	}
	if c.janitorDryRun {
		log.Printf("janitor dry-run: planned %d entries, ids=%d addrs=%d", len(entries), ids, addrs)
		return nil
	}
	if err := writeAck(ackPath, newOffset); err != nil {
		return err
	}
	log.Printf("janitor: applied %d entries, ids=%d addrs=%d offset=%d", len(entries), ids, addrs, newOffset)
	return maybeCompactQueue(c, ackPath, newOffset)
}

// Never acknowledge an unterminated line, even if its JSON happens to parse.
func completeQueueLines(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	return 0, nil, nil
}

func maybeCompactQueue(c config, ackPath string, offset int64) error {
	if c.queueCompact <= 0 || c.queuePath == "" {
		return nil
	}
	st, err := os.Stat(c.queuePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if st.Size() <= c.queueCompact {
		return nil
	}
	lock, err := openQueueLock(c.queuePath)
	if err != nil {
		return err
	}
	if err := lockQueueFile(lock); err != nil {
		_ = lock.Close()
		return err
	}
	defer func() {
		unlockQueueFile(lock)
		_ = lock.Close()
	}()

	st, err = os.Stat(c.queuePath)
	if err != nil {
		return err
	}
	size := st.Size()
	if size <= c.queueCompact || offset != size {
		return nil
	}
	complete, err := queueHasCompleteTail(c.queuePath, size)
	if err != nil {
		return err
	}
	if !complete {
		return fmt.Errorf("deletion queue has an unterminated final line; refusing compaction")
	}
	entries, err := readDeletionEntries(c.queuePath)
	if err != nil {
		return err
	}
	compacted := compactDeletionEntries(entries)
	var buf []byte
	for _, e := range compacted {
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		buf = append(buf, line...)
		buf = append(buf, '\n')
	}
	newSize := int64(len(buf))
	if newSize >= size-size/10 {
		return nil
	}
	dir := filepath.Dir(c.queuePath)
	tmp, err := os.CreateTemp(dir, ".mux-deletions-compact-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(buf); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	// Reset the checkpoint before replacing the queue. If the process or
	// host crashes at either side of the rename, replaying already-applied
	// deletes is safe; retaining an old byte offset in the new file is not.
	if err := writeAck(ackPath, 0); err != nil {
		return err
	}
	if err := os.Rename(tmpName, c.queuePath); err != nil {
		return err
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	// The compacted entries were already applied. If this fails, the zero
	// checkpoint causes a safe, idempotent replay on the next run.
	if err := writeAck(ackPath, newSize); err != nil {
		return err
	}
	log.Printf("janitor: compacted queue %d -> %d bytes (%d entries)", size, newSize, len(compacted))
	return nil
}

func readDeletionEntries(path string) ([]deletionEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []deletionEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var e deletionEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func compactDeletionEntries(entries []deletionEntry) []deletionEntry {
	ids := make(map[string]map[string]struct{})
	addrs := make(map[string]map[string]addrTarget)
	for _, e := range entries {
		if !validHex64(e.Author) {
			continue
		}
		author := strings.ToLower(e.Author)
		for _, id := range e.IDs {
			if !validHex64(id) {
				continue
			}
			m := ids[author]
			if m == nil {
				m = make(map[string]struct{})
				ids[author] = m
			}
			m[strings.ToLower(id)] = struct{}{}
		}
		for _, a := range e.Addrs {
			if !strings.EqualFold(a.Pubkey, author) {
				continue
			}
			a.Pubkey = author
			m := addrs[author]
			if m == nil {
				m = make(map[string]addrTarget)
				addrs[author] = m
			}
			key := addrKey(a.Kind, author, a.D)
			if previous, ok := m[key]; !ok || a.Until > previous.Until {
				m[key] = a
			}
		}
	}
	seen := make(map[string]struct{}, len(ids)+len(addrs))
	authors := make([]string, 0, len(ids)+len(addrs))
	for a := range ids {
		seen[a] = struct{}{}
		authors = append(authors, a)
	}
	for a := range addrs {
		if _, ok := seen[a]; !ok {
			authors = append(authors, a)
		}
	}
	sort.Strings(authors)

	var out []deletionEntry
	for _, a := range authors {
		if m := ids[a]; len(m) > 0 {
			list := make([]string, 0, len(m))
			for id := range m {
				list = append(list, id)
			}
			sort.Strings(list)
			for start := 0; start < len(list); start += maxDeletionIDs {
				end := start + maxDeletionIDs
				if end > len(list) {
					end = len(list)
				}
				out = append(out, deletionEntry{Author: a, IDs: list[start:end]})
			}
		}
		if m := addrs[a]; len(m) > 0 {
			list := make([]addrTarget, 0, len(m))
			for _, v := range m {
				list = append(list, v)
			}
			sort.Slice(list, func(i, j int) bool {
				if list[i].Kind != list[j].Kind {
					return list[i].Kind < list[j].Kind
				}
				return list[i].D < list[j].D
			})
			for start := 0; start < len(list); start += maxDeletionAddrs {
				end := start + maxDeletionAddrs
				if end > len(list) {
					end = len(list)
				}
				out = append(out, deletionEntry{Author: a, Addrs: list[start:end]})
			}
		}
	}
	return out
}

// Linux MAX_ARG_STRLEN is 128 KiB per argv string. 1000 uppercase-hex
// ids + JSON quoting/punctuation is ~68 KiB, leaving headroom for the
// author field and wrapper args (5000 overflowed -> E2BIG).
const maxJanitorIDsPerDelete = 1000

func deleteFilters(author string, ids []string, addrs map[string]addrTarget) []json.RawMessage {
	var out []json.RawMessage
	if len(ids) > 0 {
		// Deduplicate IDs.
		seen := make(map[string]struct{}, len(ids))
		uniq := make([]string, 0, len(ids))
		for _, id := range ids {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			uniq = append(uniq, id)
		}
		for start := 0; start < len(uniq); start += maxJanitorIDsPerDelete {
			end := start + maxJanitorIDsPerDelete
			if end > len(uniq) {
				end = len(uniq)
			}
			// authors is essential: strfry delete --filter is an admin
			// operation and does not enforce NIP-09 ownership itself.
			filter, _ := json.Marshal(map[string]any{"ids": uniq[start:end], "authors": []string{author}})
			out = append(out, filter)
		}
	}
	for _, a := range addrs {
		if a.Pubkey != author || !validAddressKind(a.Kind) || a.Until <= 0 || (a.Kind < 30000 && a.D != "") {
			continue
		}
		f := map[string]any{"kinds": []int{a.Kind}, "authors": []string{author}, "until": a.Until}
		if a.Kind >= 30000 && a.Kind < 40000 {
			f["#d"] = []string{a.D}
		}
		filter, _ := json.Marshal(f)
		out = append(out, filter)
	}
	return out
}

func applyDeletes(c config, author string, ids []string, addrs map[string]addrTarget) error {
	if len(ids) == 0 && len(addrs) == 0 {
		return nil
	}
	if !validHex64(author) {
		return fmt.Errorf("janitor: invalid deletion author")
	}
	if c.histDir == "" || c.strfryBin == "" {
		return fmt.Errorf("janitor needs --hist-dir and --strfry")
	}
	if !c.janitorDryRun {
		if _, err := os.Stat(filepath.Join(c.histDir, "strfry.conf")); err != nil {
			return fmt.Errorf("hist dir: %w", err)
		}
	}
	for _, filter := range deleteFilters(author, ids, addrs) {
		if err := runDelete(c, filter); err != nil {
			return err
		}
	}
	return nil
}

func runDelete(c config, filter []byte) error {
	if c.janitorDryRun {
		log.Printf("janitor dry-run: %s delete --filter %s", c.strfryBin, filter)
		return nil
	}
	cmd := exec.Command(c.strfryBin, "delete", "--filter", string(filter))
	cmd.Dir = c.histDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("delete %s: %w: %s", filter, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func readAck(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad ack %q", string(data))
	}
	return n, nil
}

func writeAck(path string, n int64) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".mux-ack-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.WriteString(strconv.FormatInt(n, 10) + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
