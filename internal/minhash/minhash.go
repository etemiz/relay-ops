// Package minhash ports the akin (python) MinHash+LSH stack used by the
// legacy write policy: char 5-gram shingles, 100-permutation minhash
// signatures, 50 band LSH with bucket-agreement Jaccard estimation.
//
// Parity with akin is behavioral, not bitwise: the LSH index is rebuilt
// from the spam corpus on every boot, so cross-run/cross-language hash
// equality is meaningless. What matters (and what the offline harness
// checks) is the decision curve: which texts get flagged as similar.
//
// Differences from akin worth knowing:
//   - each shingle is hashed once (murmur3 x64-128); the 100 permutations
//     are universal-hash affine transforms (a*h+b, wrapping uint64) of
//     that single hash. akin re-hashes every shingle 100 times with
//     different seeds — 100x more hash work for the same statistical
//     result.
//   - eviction order is explicit insertion order (akin's dict order in
//     CPython 3.7+ happens to be the same).
package minhash

import "math/bits"

const (
	// NGram is the shingle size in runes (characters).
	NGram = 5
	// Permutations is the signature length.
	Permutations = 100
	// Bands is the number of LSH bands (Permutations must divide evenly).
	Bands = 50
	rows  = Permutations / Bands // 2
)

// Murmur3_x64_128 returns the two 64-bit halves of MurmurHash3 x64 128.
// Public-domain reference implementation.
func Murmur3_x64_128(data []byte, seed uint64) (uint64, uint64) {
	const (
		c1 = 0x87c37b91114253d5
		c2 = 0x4cf5ad432745937f
	)
	h1 := seed
	h2 := seed
	n := len(data)
	nblocks := n / 16
	for i := 0; i < nblocks; i++ {
		k1 := le64(data[i*16:])
		k2 := le64(data[i*16+8:])
		k1 *= c1
		k1 = bits.RotateLeft64(k1, 31)
		k1 *= c2
		h1 ^= k1
		h1 = bits.RotateLeft64(h1, 27)
		h1 += h2
		h1 = h1*5 + 0x52dce729
		k2 *= c2
		k2 = bits.RotateLeft64(k2, 33)
		k2 *= c1
		h2 ^= k2
		h2 = bits.RotateLeft64(h2, 31)
		h2 += h1
		h2 = h2*5 + 0x38495ab5
	}
	tail := data[nblocks*16:]
	var k1, k2 uint64
	switch len(tail) & 15 {
	case 15:
		k2 ^= uint64(tail[14]) << 48
		fallthrough
	case 14:
		k2 ^= uint64(tail[13]) << 40
		fallthrough
	case 13:
		k2 ^= uint64(tail[12]) << 32
		fallthrough
	case 12:
		k2 ^= uint64(tail[11]) << 24
		fallthrough
	case 11:
		k2 ^= uint64(tail[10]) << 16
		fallthrough
	case 10:
		k2 ^= uint64(tail[9]) << 8
		fallthrough
	case 9:
		k2 ^= uint64(tail[8])
		k2 *= c2
		k2 = bits.RotateLeft64(k2, 33)
		k2 *= c1
		h2 ^= k2
		fallthrough
	case 8:
		k1 ^= uint64(tail[7]) << 56
		fallthrough
	case 7:
		k1 ^= uint64(tail[6]) << 48
		fallthrough
	case 6:
		k1 ^= uint64(tail[5]) << 40
		fallthrough
	case 5:
		k1 ^= uint64(tail[4]) << 32
		fallthrough
	case 4:
		k1 ^= uint64(tail[3]) << 24
		fallthrough
	case 3:
		k1 ^= uint64(tail[2]) << 16
		fallthrough
	case 2:
		k1 ^= uint64(tail[1]) << 8
		fallthrough
	case 1:
		k1 ^= uint64(tail[0])
		k1 *= c1
		k1 = bits.RotateLeft64(k1, 31)
		k1 *= c2
		h1 ^= k1
	}
	h1 ^= uint64(n)
	h2 ^= uint64(n)
	h1 += h2
	h2 += h1
	h1 = fmix64(h1)
	h2 = fmix64(h2)
	h1 += h2
	h2 += h1
	return h1, h2
}

func le64(b []byte) uint64 {
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
}

func fmix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

// permutation parameters: a[i] odd, generated from a fixed splitmix64
// stream. Deterministic across builds and boots.
var permA [Permutations]uint64
var permB [Permutations]uint64

func init() {
	x := uint64(0x9E3779B97F4A7C15) // splitmix64 seed
	next := func() uint64 {
		x += 0x9E3779B97F4A7C15
		z := x
		z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
		z = (z ^ (z >> 27)) * 0x94D049BB133111EB
		return z ^ (z >> 31)
	}
	for i := 0; i < Permutations; i++ {
		a := next() | 1 // odd multiplier
		permA[i] = a
		permB[i] = next()
	}
}

// Signature computes the minhash signature of text using char n-grams.
// Texts shorter than NGram+1 runes yield a zero signature (caller drops
// them, mirroring the legacy >15-char guard).
func Signature(text string) [Permutations]uint64 {
	runes := []rune(text)
	n := len(runes)
	if n <= NGram {
		return [Permutations]uint64{}
	}
	buf := make([]byte, 0, NGram*4)
	var sig [Permutations]uint64
	for i := range sig {
		sig[i] = ^uint64(0)
	}
	for i := 0; i+NGram <= n; i++ {
		buf = buf[:0]
		for _, r := range runes[i : i+NGram] {
			buf = appendRune(buf, r)
		}
		h, _ := Murmur3_x64_128(buf, 3)
		for i := 0; i < Permutations; i++ {
			v := permA[i]*h + permB[i]
			if v < sig[i] {
				sig[i] = v
			}
		}
	}
	return sig
}

func appendRune(b []byte, r rune) []byte {
	switch {
	case r < 0x80:
		return append(b, byte(r))
	case r < 0x800:
		return append(b, byte(0xC0|r>>6), byte(0x80|r&0x3F))
	case r < 0x10000:
		return append(b, byte(0xE0|r>>12), byte(0x80|r>>6&0x3F), byte(0x80|r&0x3F))
	default:
		return append(b, byte(0xF0|r>>18), byte(0x80|r>>12&0x3F), byte(0x80|r>>6&0x3F), byte(0x80|r&0x3F))
	}
}
