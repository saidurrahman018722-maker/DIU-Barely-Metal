package mathx

import (
	"math/big"
	"math/rand"
	"strings"
	"testing"
)

func referenceFNV1a64(fields []string) uint64 {
	joined := strings.Join(fields, "\x1f")
	h := FNVOffset64
	for i := 0; i < len(joined); i++ {
		h ^= uint64(joined[i])
		h *= FNVPrime64
	}
	return h
}

func referenceComputeScoreSquaring(d uint64, salt uint64) uint32 {
	x0 := ((d ^ salt) % (ScoreN - 3)) + 2
	x := new(big.Int).SetUint64(x0)
	modN := new(big.Int).SetUint64(ScoreN)
	for i := 0; i < 10000; i++ {
		x.Mul(x, x)
		x.Mod(x, modN)
	}
	xT := x.Uint64()
	return uint32((xT ^ d) & 0xFFFFFFFF)
}

func TestFNV1a64Hasher(t *testing.T) {
	// Basic mixed fields including empty fields.
	h := NewFNV1a64Hasher()
	h.WriteFieldString("alpha")
	h.WriteFieldBytes([]byte(""))
	h.WriteFieldString("")
	h.WriteFieldUint64(0)
	h.WriteFieldUint64(18446744073709551615)
	h.WriteFieldInt128(MinInt128)
	h.WriteFieldInt128(MaxInt128)
	h.WriteFieldInt128(Int128{})
	h.WriteFieldBytes([]byte("omega"))

	want := referenceFNV1a64([]string{
		"alpha",
		"",
		"",
		"0",
		"18446744073709551615",
		"-170141183460469231731687303715884105728",
		"170141183460469231731687303715884105727",
		"0",
		"omega",
	})
	if got := h.Sum64(); got != want {
		t.Fatalf("FNV1a64Hasher = 0x%x, want 0x%x", got, want)
	}

	// Leading empty field followed by empty field (must still hash single 0x1F).
	h2 := NewFNV1a64Hasher()
	h2.WriteFieldString("")
	h2.WriteFieldString("")
	if got, want2 := h2.Sum64(), referenceFNV1a64([]string{"", ""}); got != want2 {
		t.Fatalf("empty+empty hash = 0x%x, want 0x%x", got, want2)
	}

	// No fields written -> offset basis.
	h0 := NewFNV1a64Hasher()
	if got := h0.Sum64(); got != FNVOffset64 {
		t.Fatalf("empty hasher = 0x%x, want 0x%x", got, FNVOffset64)
	}
}

func TestComputeScoreReferenceVector(t *testing.T) {
	const (
		d    uint64 = 0x6d18578149795fc1
		salt uint64 = 123456789
		want uint32 = 4289308473
	)
	got := ComputeScore(d, salt)
	if got != want {
		t.Fatalf("ComputeScore(0x%x, %d) = %d, want %d", d, salt, got, want)
	}
	if ref := referenceComputeScoreSquaring(d, salt); ref != want {
		t.Fatalf("referenceComputeScoreSquaring = %d, want %d", ref, want)
	}
}

func TestComputeScoreEdgeCases(t *testing.T) {
	// Construct (d, salt) pairs so that x0 hits exact multiples of ScoreP and ScoreQ,
	// as well as boundaries x0 == 2 and x0 == ScoreN - 2.
	targetX0s := []uint64{
		2,
		3,
		ScoreP,
		2 * ScoreP,
		3 * ScoreP,
		ScoreQ,
		2 * ScoreQ,
		3 * ScoreQ,
		ScoreN - 2,
		ScoreN - 3,
	}
	for _, target := range targetX0s {
		// x0 = ((d ^ salt) % (ScoreN - 3)) + 2 => choose salt = 0, d = target - 2.
		d := target - 2
		salt := uint64(0)
		got := ComputeScore(d, salt)
		want := referenceComputeScoreSquaring(d, salt)
		if got != want {
			t.Fatalf("x0=%d: ComputeScore = %d, want %d", target, got, want)
		}
		// Also test with non-zero salt.
		salt = 0xdeadbeefcafebabe
		d = (target - 2) ^ salt
		got = ComputeScore(d, salt)
		want = referenceComputeScoreSquaring(d, salt)
		if got != want {
			t.Fatalf("x0=%d (with salt): ComputeScore = %d, want %d", target, got, want)
		}
	}
}

func TestComputeScoreRandom1000(t *testing.T) {
	rng := rand.New(rand.NewSource(987654321))
	for i := 0; i < 1000; i++ {
		d := rng.Uint64()
		salt := rng.Uint64()
		got := ComputeScore(d, salt)
		want := referenceComputeScoreSquaring(d, salt)
		if got != want {
			t.Fatalf("iter %d (d=0x%x, salt=0x%x): ComputeScore = %d, want %d", i, d, salt, got, want)
		}
	}
}

func TestZeroAllocsScore(t *testing.T) {
	b := []byte("field-bytes")
	allocs := testing.AllocsPerRun(100, func() {
		h := NewFNV1a64Hasher()
		h.WriteFieldString("field-str")
		h.WriteFieldBytes(b)
		h.WriteFieldUint64(1234567890)
		h.WriteFieldInt128(MinInt128)
		d := h.Sum64()
		_ = ComputeScore(d, 123456789)
	})
	if allocs != 0 {
		t.Fatalf("FNV1a64Hasher + ComputeScore allocs = %v, want 0", allocs)
	}
}
