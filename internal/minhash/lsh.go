package minhash

// LSH mirrors akin.LSH: signatures split into Bands bands, each band
// hashed to a bucket; two labels are "similar" (candidates for the
// legacy similar-text algorithms) when they co-occur in at least
// minJaccard * Bands buckets.
//
// Mirrored semantics from akin:
//   - Insert adds a label with its 50 bucket ids (label must not exist).
//   - Query(label, minJaccard) counts SHARED buckets per other label and
//     keeps those with shared/Bands >= minJaccard. The queried label
//     itself is excluded.
//   - Remove deletes a label from all its buckets.
//   - Evict removes the n oldest labels (insertion order).

type entry struct {
	sig   [Permutations]uint64
	bands [Bands]uint64
}

// LSH is the band index. Not safe for concurrent use (the write policy
// is single-goroutine).
type LSH struct {
	buckets map[uint64]map[string]struct{}
	labels  map[string]*entry
	order   []string // insertion order; head points at the oldest alive
	head    int
}

func NewLSH() *LSH {
	return &LSH{
		buckets: make(map[uint64]map[string]struct{}),
		labels:  make(map[string]*entry),
	}
}

func bandID(band int, sig [Permutations]uint64) uint64 {
	// fnv-1a over band index + the row values
	h := uint64(14695981039346656037)
	h ^= uint64(band)
	h *= 1099511628211
	for r := 0; r < rows; r++ {
		v := sig[band*rows+r]
		for i := 0; i < 8; i++ {
			h ^= (v >> (8 * i)) & 0xff
			h *= 1099511628211
		}
	}
	return h
}

// Has reports whether label is in the index.
func (l *LSH) Has(label string) bool {
	_, ok := l.labels[label]
	return ok
}

// Len returns the number of labels in the index.
func (l *LSH) Len() int { return len(l.labels) }

// Insert adds label with its signature. Returns false if the label
// already exists (mirrors akin's duplicate-label error).
func (l *LSH) Insert(label string, sig [Permutations]uint64) bool {
	if _, ok := l.labels[label]; ok {
		return false
	}
	e := &entry{sig: sig}
	for b := 0; b < Bands; b++ {
		id := bandID(b, sig)
		e.bands[b] = id
		if l.buckets[id] == nil {
			l.buckets[id] = make(map[string]struct{})
		}
		l.buckets[id][label] = struct{}{}
	}
	l.labels[label] = e
	l.order = append(l.order, label)
	return true
}

// Query returns labels sharing >= minJaccard * Bands buckets with label.
// label must exist in the index.
func (l *LSH) Query(label string, minJaccard float64) []string {
	return l.QueryCapped(label, minJaccard, 0)
}

// QueryCapped is Query with a work budget. The akin-style Query is
// O(50 x cluster size): a near-identical wave makes every query walk
// every member of all 50 buckets. QueryCapped examines at most
// maxExam distinct candidates (0 = uncapped/exact) and computes their
// exact shared-band counts, so per-query work is bounded at
// O(50 x maxExam). Verdicts are identical whenever the thresholds
// compared against the result are <= maxExam and the examined
// candidates are themselves near-identical (wave conditions); small
// candidate sets (< maxExam) are always exact.
func (l *LSH) QueryCapped(label string, minJaccard float64, maxExam int) []string {
	e, ok := l.labels[label]
	if !ok {
		return nil
	}
	cand := make(map[string]struct{})
	if maxExam <= 0 {
		for b := 0; b < Bands; b++ {
			for other := range l.buckets[e.bands[b]] {
				if other != label {
					cand[other] = struct{}{}
				}
			}
		}
	} else {
		for b := 0; b < Bands && len(cand) < maxExam; b++ {
			for other := range l.buckets[e.bands[b]] {
				if other == label {
					continue
				}
				if _, seen := cand[other]; !seen {
					cand[other] = struct{}{}
					if len(cand) >= maxExam {
						break
					}
				}
			}
		}
	}
	var out []string
	for c := range cand {
		ce := l.labels[c]
		n := 0
		for b := 0; b < Bands; b++ {
			if e.bands[b] == ce.bands[b] {
				n++
			}
		}
		if float64(n)/float64(Bands) >= minJaccard {
			out = append(out, c)
		}
	}
	return out
}

// Remove deletes a label from the index. Returns false if not present.
func (l *LSH) Remove(label string) bool {
	e, ok := l.labels[label]
	if !ok {
		return false
	}
	for b := 0; b < Bands; b++ {
		bucket := l.buckets[e.bands[b]]
		delete(bucket, label)
		if len(bucket) == 0 {
			delete(l.buckets, e.bands[b])
		}
	}
	delete(l.labels, label)
	return true
}

// EvictOldest removes the n oldest inserted labels and returns how many
// were actually removed.
func (l *LSH) EvictOldest(n int) int {
	removed := 0
	for removed < n && l.head < len(l.order) {
		lbl := l.order[l.head]
		l.head++
		if _, ok := l.labels[lbl]; ok {
			l.Remove(lbl)
			removed++
		}
	}
	// compact the order slice when the consumed prefix is large
	if l.head > 4096 && l.head*2 > len(l.order) {
		l.order = append([]string(nil), l.order[l.head:]...)
		l.head = 0
	}
	return removed
}
