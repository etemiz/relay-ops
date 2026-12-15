package main

// Spam corpus + LSH index manager: mirrors the legacy algo3 machinery.
//
//   - spamz file: newline-escaped contents of texts that tripped the
//     similar-text limits (same escaping as the legacy policy: \n -> \\n,
//     \r -> \\r). Appended as new spam is detected.
//   - boot: last SpamLast lines are loaded, deduped, and inserted into
//     the LSH index (labels corpus-1..N). The corpus lines are used in
//     their escaped form, exactly like the legacy policy (quirk
//     preserved deliberately).
//   - per event (kinds 1/42, content > 15 chars): insert-if-absent into
//     the LSH under the event id, then query for similar labels.
//   - maintenance: evict oldest labels down to LSHLimit every
//     SpamForgetS seconds.

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/etemiz/relay-ops/internal/minhash"
)

const maxSpamzBytes = 128 << 20 // hard cap on the append-only corpus file

type spamManager struct {
	mu     sync.RWMutex
	lsh    *minhash.LSH
	spam   map[string]struct{} // corpus contents (escaped form)
	f      *os.File            // spamz append handle
	fBytes int64               // size of spamz file (cap writes at maxSpamzBytes)
	cfg    Algo3Cfg

	// image URL dedup (algo3 image branch): url -> count, with
	// insertion order + cap
	imgSeen  map[string]int64
	imgOrder []string
	imgHead  int
}

func openSpam(cfg Algo3Cfg) (*spamManager, error) {
	s := &spamManager{
		lsh:     minhash.NewLSH(),
		spam:    make(map[string]struct{}),
		cfg:     cfg,
		imgSeen: make(map[string]int64),
	}
	// load corpus
	if cfg.SpamzFile != "" {
		fh, err := os.Open(cfg.SpamzFile)
		if err == nil {
			var lines []string
			sc := bufio.NewScanner(fh)
			sc.Buffer(make([]byte, 1024*1024), 8*1024*1024)
			for sc.Scan() {
				lines = append(lines, sc.Text())
			}
			fh.Close()
			if int64(len(lines)) > cfg.SpamLast {
				lines = lines[len(lines)-int(cfg.SpamLast):]
			}
			start := time.Now()
			inserted := 0
			for i, ln := range lines {
				if ln == "" {
					continue
				}
				if _, dup := s.spam[ln]; dup {
					continue
				}
				s.spam[ln] = struct{}{}
				if s.lsh.Insert(fmt.Sprintf("corpus-%d", i), minhash.Signature(ln)) {
					inserted++
				}
			}
			fmt.Fprintf(os.Stderr, "warden: spam corpus loaded: %d texts into LSH in %s\n", inserted, time.Since(start).Round(time.Millisecond))
		} else if !os.IsNotExist(err) {
			stderrAlert("spamz-open", err.Error())
		}
		// open append handle (remember existing size for the hard cap)
		if err := os.MkdirAll(dirOf(cfg.SpamzFile), 0o755); err == nil {
			if st, serr := os.Stat(cfg.SpamzFile); serr == nil {
				s.fBytes = st.Size()
			}
			if af, aerr := os.OpenFile(cfg.SpamzFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); aerr == nil {
				s.f = af
			} else {
				stderrAlert("spamz-append-open", aerr.Error())
			}
		}
	}
	return s, nil
}

func dirOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i > 0 {
		return p[:i]
	}
	return "."
}

// escape mirrors the legacy corpus escaping.
func escapeContent(c string) string {
	c = strings.ReplaceAll(c, "\n", "\\n")
	return strings.ReplaceAll(c, "\r", "\\r")
}

// markSpam records a newly-detected spam text (escaped) into the corpus
// map + file.
func (s *spamManager) markSpam(content string) {
	esc := escapeContent(content)
	if _, dup := s.spam[esc]; dup {
		return
	}
	s.spam[esc] = struct{}{}
	if s.f != nil {
		lineLen := int64(len(esc) + 1)
		if s.fBytes+lineLen <= maxSpamzBytes {
			if _, err := s.f.WriteString(esc + "\n"); err != nil {
				stderrAlert("spamz-write", err.Error())
			} else {
				s.fBytes += lineLen
			}
		} else {
			stderrAlert("spamz-cap", "spamz file reached 128MiB cap; new corpus lines not appended")
		}
	}
	if len(s.spam) > int(s.cfg.SpamLast)*2 {
		// corpus map grows unbounded in the legacy policy (until weekly
		// reset); cap it harder here to keep RAM sane under a wave
		s.spam = make(map[string]struct{})
		s.spam[esc] = struct{}{}
	}
}

// similarCheck inserts the event into the LSH (if absent) and returns
// the number of similar labels. Caller ensures kind 1/42 and content
// length > 15. Query work is capped at LSHQueryCap distinct candidates
// (0 = exact): a grown corpus under wave conditions would otherwise
// make every query O(50 x cluster size).
func (s *spamManager) similarCheck(id, content string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lsh.Has(id) {
		s.lsh.Insert(id, minhash.Signature(content))
	}
	return len(s.lsh.QueryCapped(id, s.cfg.MinJaccard, int(s.cfg.LSHQueryCap)))
}

// removeSimilar drops the event's own label from the index (legacy:
// max_spam_storage exceeded -> don't store all the spam).
func (s *spamManager) removeSimilar(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lsh.Remove(id)
}

// forgetSpam evicts the oldest labels down to LSHLimit (maintenance).
func (s *spamManager) forgetSpam() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.lsh.Len() - int(s.cfg.LSHLimit)
	if n <= 0 {
		return 0
	}
	return s.lsh.EvictOldest(n)
}

func (s *spamManager) lshLen() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lsh.Len()
}

// imageSeen counts a URL occurrence and returns the new count.
// The insertion-order list holds one entry per URL (not per occurrence),
// so repeatedly posting the same URL cannot grow imgOrder without bound.
func (s *spamManager) imageSeen(url string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.imgSeen[url] + 1
	s.imgSeen[url] = n
	if n == 1 {
		s.imgOrder = append(s.imgOrder, url)
	}
	for int64(len(s.imgSeen)) > s.cfg.ImgSeenCap && s.imgHead < len(s.imgOrder) {
		old := s.imgOrder[s.imgHead]
		s.imgHead++
		delete(s.imgSeen, old)
	}
	if s.imgHead > 4096 && s.imgHead*2 > len(s.imgOrder) {
		s.imgOrder = append([]string(nil), s.imgOrder[s.imgHead:]...)
		s.imgHead = 0
	}
	return n
}
