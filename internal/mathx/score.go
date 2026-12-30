package mathx

import "strconv"

const (
	FNVOffset64   uint64 = 0xCBF29CE484222325
	FNVPrime64    uint64 = 0x100000001B3
	ScoreN        uint64 = 3671305772618396357
	ScoreP        uint64 = 1851879739
	ScoreQ        uint64 = 1982475263
	ScoreEp       uint64 = 1765510156
	ScoreEq       uint64 = 56221558
	ScoreInvPModQ uint64 = 187582637
)

// FNV1a64Hasher computes an FNV-1a 64-bit hash over a sequence of fields
// separated by byte 0x1F (pointer-free / noscan, zero heap allocations).
type FNV1a64Hasher struct {
	h       uint64
	started bool
}

// NewFNV1a64Hasher returns a new FNV1a64Hasher initialized to FNVOffset64.
func NewFNV1a64Hasher() FNV1a64Hasher {
	return FNV1a64Hasher{h: FNVOffset64}
}

// WriteFieldBytes hashes a byte-slice field, automatically prefixing 0x1F
// before every field after the first (even if b is empty).
func (f *FNV1a64Hasher) WriteFieldBytes(b []byte) {
	h := f.h
	if f.started {
		h ^= 0x1F
		h *= FNVPrime64
	} else {
		f.started = true
	}
	for _, c := range b {
		h ^= uint64(c)
		h *= FNVPrime64
	}
	f.h = h
}

// WriteFieldString hashes a string field without allocating, automatically
// prefixing 0x1F before every field after the first (even if s is empty).
func (f *FNV1a64Hasher) WriteFieldString(s string) {
	h := f.h
	if f.started {
		h ^= 0x1F
		h *= FNVPrime64
	} else {
		f.started = true
	}
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= FNVPrime64
	}
	f.h = h
}

// WriteFieldUint64 hashes the base-10 decimal representation of v using a
// stack buffer with zero heap allocations.
func (f *FNV1a64Hasher) WriteFieldUint64(v uint64) {
	var buf [40]byte
	f.WriteFieldBytes(strconv.AppendUint(buf[:0], v, 10))
}

// WriteFieldInt128 hashes the canonical base-10 decimal representation of v
// using a stack buffer with zero heap allocations.
func (f *FNV1a64Hasher) WriteFieldInt128(v Int128) {
	var buf [40]byte
	f.WriteFieldBytes(AppendInt128(buf[:0], v))
}

// Sum64 returns the current 64-bit FNV-1a hash value.
func (f FNV1a64Hasher) Sum64() uint64 {
	return f.h
}

// ComputeScore computes the deterministic score for digest d and salt using
// CRT modular exponentiation in pure uint64 arithmetic.
func ComputeScore(d uint64, salt uint64) uint32 {
	x0 := ((d ^ salt) % (ScoreN - 3)) + 2
	rp := modPowU64(x0%ScoreP, ScoreEp, ScoreP)
	rq := modPowU64(x0%ScoreQ, ScoreEq, ScoreQ)

	// Reconstruct xT mod (ScoreP * ScoreQ) via Garner's CRT formula.
	rpModQ := rp % ScoreQ
	diff := (rq + ScoreQ - rpModQ) % ScoreQ
	t := (diff * ScoreInvPModQ) % ScoreQ
	xT := rp + ScoreP*t

	return uint32((xT ^ d) & 0xFFFFFFFF)
}

// modPowU64 computes (base^exp) % mod for mod < 2^31 (products < 2^62 never overflow uint64).
func modPowU64(base, exp, mod uint64) uint64 {
	res := uint64(1)
	for exp > 0 {
		if exp&1 != 0 {
			res = (res * base) % mod
		}
		base = (base * base) % mod
		exp >>= 1
	}
	return res
}
