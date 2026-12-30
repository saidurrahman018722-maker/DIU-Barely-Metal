package mathx

import (
	"math/big"
	"math/rand"
	"testing"
)

func int128ToBig(v Int128) *big.Int {
	b := new(big.Int).SetInt64(v.Hi)
	b.Lsh(b, 64)
	lo := new(big.Int).SetUint64(v.Lo)
	b.Add(b, lo)
	return b
}

func int192ToBig(v Int192) *big.Int {
	b := new(big.Int).SetInt64(v.Hi)
	b.Lsh(b, 64)
	b.Add(b, new(big.Int).SetUint64(v.Mid))
	b.Lsh(b, 64)
	b.Add(b, new(big.Int).SetUint64(v.Lo))
	return b
}

func bigToInt192(b *big.Int) Int192 {
	mask64 := new(big.Int).SetUint64(^uint64(0))
	lo := new(big.Int).And(b, mask64).Uint64()
	midBig := new(big.Int).Rsh(b, 64)
	mid := new(big.Int).And(midBig, mask64).Uint64()
	hiBig := new(big.Int).Rsh(b, 128)
	return Int192{Lo: lo, Mid: mid, Hi: hiBig.Int64()}
}

func bigSignedSqrt(b *big.Int) string {
	if b.Sign() == 0 {
		return "0"
	}
	abs := new(big.Int).Abs(b)
	r := new(big.Int).Sqrt(abs)
	if b.Sign() < 0 {
		return "-" + r.String()
	}
	return r.String()
}

func TestParseCanonicalInt128Valid(t *testing.T) {
	cases := []struct {
		in   string
		want Int128
	}{
		{"0", Int128{Lo: 0, Hi: 0}},
		{"1", Int128{Lo: 1, Hi: 0}},
		{"-1", Int128{Lo: ^uint64(0), Hi: -1}},
		{"9", Int128{Lo: 9, Hi: 0}},
		{"-9", Int128{Lo: ^uint64(0) - 8, Hi: -1}},
		{"10", Int128{Lo: 10, Hi: 0}},
		{"-10", Int128{Lo: ^uint64(0) - 9, Hi: -1}},
		{"9999999999999999999", Int128{Lo: 9999999999999999999, Hi: 0}},
		{"10000000000000000000", Int128{Lo: 10000000000000000000, Hi: 0}},
		{"18446744073709551615", Int128{Lo: ^uint64(0), Hi: 0}},
		{"18446744073709551616", Int128{Lo: 0, Hi: 1}},
		{"-18446744073709551616", Int128{Lo: 0, Hi: -1}},
		{"170141183460469231731687303715884105727", MaxInt128},
		{"170141183460469231731687303715884105726", Int128{Lo: ^uint64(0) - 1, Hi: 1<<63 - 1}},
		{"-170141183460469231731687303715884105728", MinInt128},
		{"-170141183460469231731687303715884105727", Int128{Lo: 1, Hi: -1 << 63}},
	}

	for _, tc := range cases {
		got, ok := ParseCanonicalInt128([]byte(tc.in))
		if !ok {
			t.Fatalf("ParseCanonicalInt128(%q) failed, want %v", tc.in, tc.want)
		}
		if got != tc.want {
			t.Fatalf("ParseCanonicalInt128(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
		if s := got.String(); s != tc.in {
			t.Fatalf("Int128(%+v).String() = %q, want %q", got, s, tc.in)
		}
	}
}

func TestParseCanonicalInt128Invalid(t *testing.T) {
	invalids := []string{
		"",
		"-",
		"+",
		"-0",
		"+0",
		"+1",
		"00",
		"01",
		"-01",
		"-00",
		"000",
		" 1",
		"1 ",
		" 0",
		"0 ",
		"\t1",
		"1\n",
		"1e5",
		"1E5",
		"1.0",
		"-1.0",
		"1_000",
		"abc",
		"12a",
		"--1",
		"170141183460469231731687303715884105728",   // 2^127 (overflow)
		"170141183460469231731687303715884105729",   // 2^127 + 1
		"-170141183460469231731687303715884105729",  // -2^127 - 1 (underflow)
		"340282366920938463463374607431768211455",   // 2^128 - 1
		"340282366920938463463374607431768211456",   // 2^128
		"999999999999999999999999999999999999999",   // 39 nines
		"1000000000000000000000000000000000000000",  // 40 digits
		"-1000000000000000000000000000000000000000", // -40 digits
	}

	for _, s := range invalids {
		if v, ok := ParseCanonicalInt128([]byte(s)); ok {
			t.Fatalf("ParseCanonicalInt128(%q) unexpectedly succeeded with %+v", s, v)
		}
	}
}

func TestInt128Cmp(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	vals := []Int128{
		MinInt128,
		{Lo: 1, Hi: -1 << 63},
		{Lo: ^uint64(0) - 1, Hi: -1},
		{Lo: ^uint64(0), Hi: -1},
		{Lo: 0, Hi: 0},
		{Lo: 1, Hi: 0},
		{Lo: ^uint64(0), Hi: 0},
		{Lo: 0, Hi: 1},
		MaxInt128,
	}
	for i := 0; i < 200; i++ {
		vals = append(vals, Int128{Lo: rng.Uint64(), Hi: int64(rng.Uint64())})
	}
	for i := 0; i < len(vals); i++ {
		bi := int128ToBig(vals[i])
		for j := 0; j < len(vals); j++ {
			bj := int128ToBig(vals[j])
			got := vals[i].Cmp(vals[j])
			want := bi.Cmp(bj)
			if got != want {
				t.Fatalf("Cmp(%v, %v) = %d, want %d", vals[i], vals[j], got, want)
			}
		}
	}
}

func TestInt192OracleAndBoundaries(t *testing.T) {
	// Explicit boundary examples from spec.
	examples := []struct {
		v    Int192
		want string
	}{
		{Int192{}, "0"},
		{Int192{Lo: 1}, "1"},
		{Int192{Lo: ^uint64(0), Mid: ^uint64(0), Hi: -1}, "-1"},
		{Int192{Lo: 99}, "9"},
		{Int192{}.Sub(Int192{Lo: 99}), "-9"},
		{Int192{Lo: 100}, "10"},
		{Int192{}.Sub(Int192{Lo: 100}), "-10"},
		{Int192{Lo: 0xfffffffe00000001}, "4294967295"},
		{Int192{Lo: ^uint64(0)}, "4294967295"},
		{Int192{Mid: 1}, "4294967296"},
	}
	for _, tc := range examples {
		if got := tc.v.SignedSqrt(); got != tc.want {
			t.Fatalf("Int192(%+v).SignedSqrt() = %q, want %q", tc.v, got, tc.want)
		}
	}

	// 1,000,000 * MaxInt128 and 1,000,000 * MinInt128.
	{
		var sumMax, sumMin Int192
		bigMax := new(big.Int)
		bigMin := new(big.Int)
		bMax128 := int128ToBig(MaxInt128)
		bMin128 := int128ToBig(MinInt128)
		for i := 0; i < 1000000; i++ {
			sumMax = sumMax.AddInt128(MaxInt128)
			sumMin = sumMin.AddInt128(MinInt128)
		}
		bigMax.Mul(bMax128, big.NewInt(1000000))
		bigMin.Mul(bMin128, big.NewInt(1000000))
		if int192ToBig(sumMax).Cmp(bigMax) != 0 {
			t.Fatalf("1e6 * MaxInt128 mismatch")
		}
		if int192ToBig(sumMin).Cmp(bigMin) != 0 {
			t.Fatalf("1e6 * MinInt128 mismatch")
		}
		if got, want := sumMax.SignedSqrt(), bigSignedSqrt(bigMax); got != want {
			t.Fatalf("SignedSqrt(1e6*MaxInt128) = %q, want %q", got, want)
		}
		if got, want := sumMin.SignedSqrt(), bigSignedSqrt(bigMin); got != want {
			t.Fatalf("SignedSqrt(1e6*MinInt128) = %q, want %q", got, want)
		}
		if sumMax.IsZero() || sumMax.IsNeg() {
			t.Fatalf("sumMax flags wrong")
		}
		if sumMin.IsZero() || !sumMin.IsNeg() {
			t.Fatalf("sumMin flags wrong")
		}
		if !sumMax.Sub(sumMax).IsZero() {
			t.Fatalf("sumMax - sumMax should be zero")
		}
	}

	// Extreme Int192 values: MinInt192 and MaxInt192.
	extremes := []Int192{
		{Lo: 0, Mid: 0, Hi: -1 << 63},
		{Lo: 1, Mid: 0, Hi: -1 << 63},
		{Lo: ^uint64(0), Mid: ^uint64(0), Hi: 1<<63 - 1},
		{Lo: ^uint64(0) - 1, Mid: ^uint64(0), Hi: 1<<63 - 1},
	}
	for _, v := range extremes {
		bv := int192ToBig(v)
		if got, want := v.SignedSqrt(), bigSignedSqrt(bv); got != want {
			t.Fatalf("SignedSqrt(%s) = %q, want %q", bv.String(), got, want)
		}
	}

	// Perfect squares k^2, k^2 - 1, k^2 + 1 across bit lengths 1..95.
	rng := rand.New(rand.NewSource(12345))
	one := big.NewInt(1)
	checkBig := func(bv *big.Int) {
		v := bigToInt192(bv)
		if got, want := v.SignedSqrt(), bigSignedSqrt(bv); got != want {
			t.Fatalf("SignedSqrt(%s) = %q, want %q", bv.String(), got, want)
		}
	}
	for bitsLen := 1; bitsLen <= 95; bitsLen++ {
		k := new(big.Int).Lsh(one, uint(bitsLen))
		for _, deltaK := range []int64{-1, 0, 1} {
			kk := new(big.Int).Add(k, big.NewInt(deltaK))
			if kk.Sign() <= 0 {
				continue
			}
			sq := new(big.Int).Mul(kk, kk)
			// Skip if sq >= 2^191.
			if sq.BitLen() >= 192 {
				continue
			}
			for _, d := range []int64{-1, 0, 1} {
				val := new(big.Int).Add(sq, big.NewInt(d))
				checkBig(val)
				checkBig(new(big.Int).Neg(val))
			}
		}
	}

	// 10,000 random tests for AddInt128, Add, Sub, SignedSqrt, ParseCanonicalInt128, AppendInt128.
	for i := 0; i < 10000; i++ {
		// Random Int128 roundtrip
		x := Int128{Lo: rng.Uint64(), Hi: int64(rng.Uint64())}
		bx := int128ToBig(x)
		xs := x.String()
		if xs != bx.String() {
			t.Fatalf("Int128.String() = %q, want %q", xs, bx.String())
		}
		parsed, ok := ParseCanonicalInt128([]byte(xs))
		if !ok || parsed != x {
			t.Fatalf("ParseCanonicalInt128(%q) = (%+v, %v), want (%+v, true)", xs, parsed, ok, x)
		}

		// Random Int192 (vary magnitude across 64, 128, 191 bits)
		var a Int192
		switch i % 4 {
		case 0:
			a = Int192{Lo: rng.Uint64()}
			if rng.Intn(2) == 0 {
				a = Int192{}.Sub(a)
			}
		case 1:
			a = Int192{Lo: rng.Uint64(), Mid: rng.Uint64()}
			if rng.Intn(2) == 0 {
				a = Int192{}.Sub(a)
			}
		case 2:
			a = Int192{Lo: rng.Uint64(), Mid: rng.Uint64(), Hi: int64(rng.Uint64()) >> 2}
		case 3:
			// Random perfect square +/- small offset
			kHi := rng.Uint64() & ((1 << 31) - 1)
			kLo := rng.Uint64()
			kBig := new(big.Int).Lsh(new(big.Int).SetUint64(kHi), 64)
			kBig.Add(kBig, new(big.Int).SetUint64(kLo))
			sq := new(big.Int).Mul(kBig, kBig)
			sq.Add(sq, big.NewInt(int64(rng.Intn(3)-1)))
			if rng.Intn(2) == 0 {
				sq.Neg(sq)
			}
			a = bigToInt192(sq)
		}

		ba := int192ToBig(a)
		if got, want := a.SignedSqrt(), bigSignedSqrt(ba); got != want {
			t.Fatalf("iter %d: SignedSqrt(%s) = %q, want %q", i, ba.String(), got, want)
		}

		// Test AddInt128 (keep within Int192 range by using 190-bit a)
		if a.Hi > -(1<<62) && a.Hi < (1<<62) {
			sum := a.AddInt128(x)
			wantSum := new(big.Int).Add(ba, bx)
			if int192ToBig(sum).Cmp(wantSum) != 0 {
				t.Fatalf("iter %d: AddInt128 mismatch: got %s, want %s", i, int192ToBig(sum), wantSum)
			}
			diff := sum.Sub(a)
			if int192ToBig(diff).Cmp(bx) != 0 {
				t.Fatalf("iter %d: Sub mismatch: got %s, want %s", i, int192ToBig(diff), bx)
			}
			rebuilt := a.Add(diff)
			if rebuilt != sum {
				t.Fatalf("iter %d: Add mismatch: got %+v, want %+v", i, rebuilt, sum)
			}
		}
	}
}

func TestZeroAllocsInt192(t *testing.T) {
	in := []byte("-170141183460469231731687303715884105728")
	var buf [64]byte

	allocs := testing.AllocsPerRun(100, func() {
		v, ok := ParseCanonicalInt128(in)
		if !ok {
			t.Fatal("parse failed")
		}
		_ = AppendInt128(buf[:0], v)
	})
	if allocs != 0 {
		t.Fatalf("ParseCanonicalInt128/AppendInt128 allocs = %v, want 0", allocs)
	}

	v192 := Int192{Lo: 0x123456789abcdef0, Mid: 0xfedcba9876543210, Hi: -123456789}
	allocs = testing.AllocsPerRun(100, func() {
		_ = v192.AppendSignedSqrt(buf[:0])
	})
	if allocs != 0 {
		t.Fatalf("AppendSignedSqrt allocs = %v, want 0", allocs)
	}
}
