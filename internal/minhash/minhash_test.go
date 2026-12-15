package minhash

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func TestSignatureDeterministic(t *testing.T) {
	a := Signature("hello world this is a test of signatures")
	b := Signature("hello world this is a test of signatures")
	if a != b {
		t.Fatal("same text must give same signature")
	}
}

func TestSignatureDistinguishes(t *testing.T) {
	a := Signature("hello world this is a test of signatures")
	b := Signature("completely unrelated content about gardening")
	diff := 0
	for i := range a {
		if a[i] != b[i] {
			diff++
		}
	}
	if diff < 50 {
		t.Fatalf("unrelated texts share %d/100 permutation values", 100-diff)
	}
}

func TestLSHSimilarTexts(t *testing.T) {
	base := "gm nostr this fine morning, drinking coffee and watching the rain fall on the street"
	l := NewLSH()
	sig1 := Signature(base)
	if !l.Insert("e1", sig1) {
		t.Fatal("insert e1")
	}
	// near-duplicate: a few chars changed
	mut := strings.Replace(base, "coffee", "tee", 1)
	sig2 := Signature(mut)
	if !l.Insert("e2", sig2) {
		t.Fatal("insert e2")
	}
	// unrelated
	sig3 := Signature("bitcoin price analysis report q3 with charts and projections for investors")
	if !l.Insert("e3", sig3) {
		t.Fatal("insert e3")
	}
	sim12 := l.Query("e1", 0.3)
	if !contains(sim12, "e2") {
		t.Fatalf("near-duplicate not detected: %v", sim12)
	}
	sim13 := l.Query("e1", 0.3)
	if contains(sim13, "e3") {
		t.Fatalf("unrelated text flagged similar: %v", sim13)
	}
	sim2 := l.Query("e2", 0.3)
	if !contains(sim2, "e1") {
		t.Fatalf("symmetry broken: %v", sim2)
	}
}

func TestLSHQueryRequiresMembership(t *testing.T) {
	l := NewLSH()
	l.Insert("e1", Signature("some sufficiently long text for a signature here ok"))
	if got := l.Query("missing", 0.3); got != nil {
		t.Fatalf("query of missing label returned %v", got)
	}
	if got := l.Query("e1", 0.3); len(got) != 0 {
		t.Fatalf("query without duplicates returned %v", got)
	}
}

func TestLSHRemoveAndEvict(t *testing.T) {
	l := NewLSH()
	texts := makeTexts(100)
	for i, s := range texts {
		l.Insert(fmt.Sprintf("e%d", i), Signature(s))
	}
	if l.Len() != 100 {
		t.Fatalf("len=%d", l.Len())
	}
	removed := l.EvictOldest(30)
	if removed != 30 || l.Len() != 70 {
		t.Fatalf("evict removed=%d len=%d", removed, l.Len())
	}
	if l.Has("e0") || l.Has("e29") {
		t.Fatal("oldest labels must be evicted first")
	}
	if !l.Has("e30") {
		t.Fatal("e30 must survive eviction")
	}
	// remove explicitly
	if !l.Remove("e99") {
		t.Fatal("remove e99")
	}
	if l.Has("e99") {
		t.Fatal("e99 still present")
	}
	if l.Len() != 69 {
		t.Fatalf("len after manual remove=%d", l.Len())
	}
}

func TestLSHDuplicateInsertRejected(t *testing.T) {
	l := NewLSH()
	l.Insert("e1", Signature("some sufficiently long text for a signature here ok"))
	if l.Insert("e1", Signature("other text but same label")) {
		t.Fatal("duplicate insert must be rejected")
	}
}

// Spam-wave behavior: N copies of near-identical text must all be found
// by the query (this is the legacy algo3 counting semantics).
func TestLSHSpamWave(t *testing.T) {
	l := NewLSH()
	rng := rand.New(rand.NewSource(7))
	base := "Limited time offer, buy now with discount code SAVE20 on our website"
	for i := 0; i < 50; i++ {
		mut := fmt.Sprintf("%s (ref %d)", base, rng.Intn(1000))
		l.Insert(fmt.Sprintf("e%d", i), Signature(mut))
	}
	sim := l.Query("e25", 0.3)
	if len(sim) < 40 {
		t.Fatalf("spam wave query found only %d/49 similars", len(sim))
	}
}

// QueryCapped: small candidate sets are exact; wave-sized candidate
// sets are bounded at maxExam examined candidates, all of which are
// similar in wave conditions (verdict thresholds <= cap unaffected).
func TestLSHQueryCapped(t *testing.T) {
	// small set: capped and exact must agree
	l := NewLSH()
	base := "gm nostr this fine morning, drinking coffee and watching the rain fall"
	for i := 0; i < 20; i++ {
		l.Insert(fmt.Sprintf("e%d", i), Signature(fmt.Sprintf("%s (variant %d)", base, i%4)))
	}
	exact := l.QueryCapped("e5", 0.3, 0)
	if len(exact) < 15 {
		t.Fatalf("exact query found %d/19", len(exact))
	}
	capped := l.QueryCapped("e5", 0.3, 1000)
	if len(capped) != len(exact) {
		t.Fatalf("cap above candidate count must be exact: %d vs %d", len(capped), len(exact))
	}

	// wave: 5000 near-identical labels; cap 100 must examine exactly 100
	// candidates and (near-identical wave) count them all as similar
	lw := NewLSH()
	rng := rand.New(rand.NewSource(11))
	for i := 0; i < 5000; i++ {
		mut := fmt.Sprintf("%s (ref %d)", base, rng.Intn(50))
		lw.Insert(fmt.Sprintf("w%d", i), Signature(mut))
	}
	sim := lw.QueryCapped("w2500", 0.3, 100)
	if len(sim) != 100 {
		t.Fatalf("wave cap 100 must examine exactly 100 candidates, got %d", len(sim))
	}
	simBig := lw.QueryCapped("w2500", 0.3, 1000)
	if len(simBig) != 1000 {
		t.Fatalf("wave cap 1000 must examine exactly 1000 candidates, got %d", len(simBig))
	}
}

func contains(s []string, x string) bool {
	for _, v := range s {
		if v == x {
			return true
		}
	}
	return false
}

func makeTexts(n int) []string {
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = fmt.Sprintf("document number %d talks about topic %d in detail with words", i, i*7%13)
	}
	return out
}
