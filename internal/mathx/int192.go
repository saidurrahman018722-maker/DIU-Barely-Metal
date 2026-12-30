package mathx

import (
	"math"
	"math/bits"
	"strconv"
)

// Int128 is a signed 128-bit two's-complement integer (pointer-free / noscan).
type Int128 struct {
	Lo uint64
	Hi int64
}

// Int192 is a signed 192-bit two's-complement integer (pointer-free / noscan).
// Holds sums of up to 1,000,000 Int128 values (~148 bits) without overflow.
type Int192 struct {
	Lo  uint64
	Mid uint64
	Hi  int64
}

var (
	MinInt128 = Int128{Lo: 0, Hi: -1 << 63}
	MaxInt128 = Int128{Lo: ^uint64(0), Hi: 1<<63 - 1}
)

// ParseCanonicalInt128 parses a strict canonical base-10 decimal integer in
// [-2^127, 2^127-1]: "0" or optional '-' followed by [1-9][0-9]*.
// Rejects "", "-0", "+0", "+1", "00", "01", "-01", whitespace, floats,
// scientific notation, and out-of-range values. Zero heap allocations.
func ParseCanonicalInt128(b []byte) (Int128, bool) {
	n := len(b)
	if n == 0 {
		return Int128{}, false
	}
	if n == 1 {
		c := b[0]
		if c < '0' || c > '9' {
			return Int128{}, false
		}
		return Int128{Lo: uint64(c - '0'), Hi: 0}, true
	}

	neg := false
	i := 0
	if b[0] == '-' {
		neg = true
		i = 1
	}
	if i >= n {
		return Int128{}, false
	}
	// Since n > 1 (or neg with at least 1 digit), leading digit must be '1'..'9'.
	first := b[i]
	if first < '1' || first > '9' {
		return Int128{}, false
	}
	digits := n - i
	if digits > 39 {
		return Int128{}, false
	}

	var hi, lo uint64
	if digits <= 19 {
		// Any 19-digit base-10 number <= 9,999,999,999,999,999,999 < 2^64-1.
		lo = uint64(first - '0')
		for j := i + 1; j < n; j++ {
			c := b[j]
			if c < '0' || c > '9' {
				return Int128{}, false
			}
			lo = lo*10 + uint64(c-'0')
		}
	} else {
		// First 19 digits fit in uint64 without overflow.
		end19 := i + 19
		lo = uint64(first - '0')
		for j := i + 1; j < end19; j++ {
			c := b[j]
			if c < '0' || c > '9' {
				return Int128{}, false
			}
			lo = lo*10 + uint64(c-'0')
		}
		for j := end19; j < n; j++ {
			c := b[j]
			if c < '0' || c > '9' {
				return Int128{}, false
			}
			c1, lo1 := bits.Mul64(lo, 10)
			c2, hi1 := bits.Mul64(hi, 10)
			if c2 != 0 {
				return Int128{}, false
			}
			lo2, carry := bits.Add64(lo1, uint64(c-'0'), 0)
			hi2, carry2 := bits.Add64(hi1, c1, carry)
			if carry2 != 0 {
				return Int128{}, false
			}
			hi, lo = hi2, lo2
		}
	}

	const signBit uint64 = 1 << 63
	if !neg {
		if hi >= signBit {
			return Int128{}, false
		}
		return Int128{Lo: lo, Hi: int64(hi)}, true
	}

	if hi > signBit || (hi == signBit && lo != 0) {
		return Int128{}, false
	}
	nlo, borrow := bits.Sub64(0, lo, 0)
	nhi, _ := bits.Sub64(0, hi, borrow)
	return Int128{Lo: nlo, Hi: int64(nhi)}, true
}

// AppendInt128 appends the canonical base-10 decimal representation of v to dst.
func AppendInt128(dst []byte, v Int128) []byte {
	if v.Hi == 0 && v.Lo == 0 {
		return append(dst, '0')
	}
	var hi, lo uint64
	if v.Hi < 0 {
		dst = append(dst, '-')
		var borrow uint64
		lo, borrow = bits.Sub64(0, v.Lo, 0)
		hi, _ = bits.Sub64(0, uint64(v.Hi), borrow)
	} else {
		lo = v.Lo
		hi = uint64(v.Hi)
	}
	return appendUint128(dst, hi, lo)
}

// String returns the canonical base-10 decimal representation of v.
func (v Int128) String() string {
	var buf [40]byte
	return string(AppendInt128(buf[:0], v))
}

// appendUint128 appends the base-10 decimal representation of unsigned (hi, lo) to dst.
func appendUint128(dst []byte, hi, lo uint64) []byte {
	if hi == 0 {
		return strconv.AppendUint(dst, lo, 10)
	}
	const e19 uint64 = 10000000000000000000
	// Divide (hi, lo) by 10^19.
	qHi, rHi := bits.Div64(0, hi, e19)
	qLo, rem0 := bits.Div64(rHi, lo, e19)
	if qHi == 0 && qLo < e19 {
		dst = strconv.AppendUint(dst, qLo, 10)
		return appendFixed19(dst, rem0)
	}
	// Divide (qHi, qLo) by 10^19 again. Max uint128 / 10^38 <= 3.
	_, r2Hi := bits.Div64(0, qHi, e19)
	q2Lo, rem1 := bits.Div64(r2Hi, qLo, e19)
	dst = strconv.AppendUint(dst, q2Lo, 10)
	dst = appendFixed19(dst, rem1)
	return appendFixed19(dst, rem0)
}

func appendFixed19(dst []byte, v uint64) []byte {
	var buf [19]byte
	for i := 18; i >= 0; i-- {
		q := v / 10
		buf[i] = byte('0' + (v - q*10))
		v = q
	}
	return append(dst, buf[:]...)
}

// Cmp compares v and other and returns -1 if v < other, 0 if v == other, +1 if v > other.
func (v Int128) Cmp(other Int128) int {
	if v.Hi < other.Hi {
		return -1
	}
	if v.Hi > other.Hi {
		return 1
	}
	if v.Lo < other.Lo {
		return -1
	}
	if v.Lo > other.Lo {
		return 1
	}
	return 0
}

// AddInt128 adds a sign-extended Int128 to s.
func (s Int192) AddInt128(x Int128) Int192 {
	xExt := uint64(x.Hi >> 63)
	lo, c1 := bits.Add64(s.Lo, x.Lo, 0)
	mid, c2 := bits.Add64(s.Mid, uint64(x.Hi), c1)
	hi, _ := bits.Add64(uint64(s.Hi), xExt, c2)
	return Int192{Lo: lo, Mid: mid, Hi: int64(hi)}
}

// Add returns a + b.
func (a Int192) Add(b Int192) Int192 {
	lo, c1 := bits.Add64(a.Lo, b.Lo, 0)
	mid, c2 := bits.Add64(a.Mid, b.Mid, c1)
	hi, _ := bits.Add64(uint64(a.Hi), uint64(b.Hi), c2)
	return Int192{Lo: lo, Mid: mid, Hi: int64(hi)}
}

// Sub returns a - b.
func (a Int192) Sub(b Int192) Int192 {
	lo, b1 := bits.Sub64(a.Lo, b.Lo, 0)
	mid, b2 := bits.Sub64(a.Mid, b.Mid, b1)
	hi, _ := bits.Sub64(uint64(a.Hi), uint64(b.Hi), b2)
	return Int192{Lo: lo, Mid: mid, Hi: int64(hi)}
}

// IsZero reports whether a == 0.
func (a Int192) IsZero() bool {
	return a.Lo == 0 && a.Mid == 0 && a.Hi == 0
}

// IsNeg reports whether a < 0.
func (a Int192) IsNeg() bool {
	return a.Hi < 0
}

// AppendSignedSqrt appends the exact canonical decimal string of
// sign(a) * floor(sqrt(|a|)) to dst with zero heap allocations.
func (a Int192) AppendSignedSqrt(dst []byte) []byte {
	if a.Lo == 0 && a.Mid == 0 && a.Hi == 0 {
		return append(dst, '0')
	}
	var hi, mid, lo uint64
	if a.Hi < 0 {
		dst = append(dst, '-')
		var b1, b2 uint64
		lo, b1 = bits.Sub64(0, a.Lo, 0)
		mid, b2 = bits.Sub64(0, a.Mid, b1)
		hi, _ = bits.Sub64(0, uint64(a.Hi), b2)
	} else {
		lo = a.Lo
		mid = a.Mid
		hi = uint64(a.Hi)
	}
	rHi, rLo := sqrtU192(hi, mid, lo)
	return appendUint128(dst, rHi, rLo)
}

// SignedSqrt returns the exact canonical decimal string of sign(a) * floor(sqrt(|a|)).
func (a Int192) SignedSqrt() string {
	var buf [32]byte
	return string(a.AppendSignedSqrt(buf[:0]))
}

// sqrtU192 computes exact floor(sqrt(a)) for unsigned 192-bit a = (hi, mid, lo).
// For |Int192| <= 2^191, the result is < 2^96 and fits in uint128 (rHi, rLo).
func sqrtU192(hi, mid, lo uint64) (rHi, rLo uint64) {
	if hi == 0 && mid == 0 {
		if lo == 0 {
			return 0, 0
		}
		if lo >= 0xfffffffe00000001 {
			return 0, 0xffffffff
		}
		r := uint64(math.Sqrt(float64(lo)))
		if r > 0xffffffff {
			r = 0xffffffff
		}
		for r*r > lo {
			r--
		}
		for (r+1)*(r+1) <= lo {
			r++
		}
		return 0, r
	}

	// Determine exact bit length of (hi, mid, lo), which is in [65, 192].
	var bitLen int
	if hi != 0 {
		bitLen = 128 + bits.Len64(hi)
	} else {
		bitLen = 64 + bits.Len64(mid)
	}

	// Shift right by an even number of bits so the top 63 or 64 bits sit in top64.
	shift := (bitLen - 64 + 1) &^ 1 // even, in [2, 128]
	top64 := shrU192To64(hi, mid, lo, uint(shift))
	// Seed s >= ceil(sqrt(top64)) so r >= ceil(sqrt(a)).
	s := uint64(math.Sqrt(float64(top64))) + 2
	halfShift := uint(shift >> 1) // in [1, 64]
	if halfShift == 64 {
		rHi = s
		rLo = 0
	} else {
		rLo = s << halfShift
		rHi = s >> (64 - halfShift)
	}

	// Exact Newton-Raphson in integer arithmetic: r = (r + floor(a/r)) / 2.
	for {
		qHi, qLo := divU192ByU128(hi, mid, lo, rHi, rLo)
		sumLo, c1 := bits.Add64(rLo, qLo, 0)
		sumHi, c2 := bits.Add64(rHi, qHi, c1)
		nextHi := (c2 << 63) | (sumHi >> 1)
		nextLo := (sumHi << 63) | (sumLo >> 1)
		if nextHi > rHi || (nextHi == rHi && nextLo >= rLo) {
			break
		}
		rHi, rLo = nextHi, nextLo
	}

	// Exact final verification and adjustment: ensure r^2 <= a < (r+1)^2.
	for cmpSqU128WithU192(rHi, rLo, hi, mid, lo) > 0 {
		var borrow uint64
		rLo, borrow = bits.Sub64(rLo, 1, 0)
		rHi -= borrow
	}
	for {
		nLo, carry := bits.Add64(rLo, 1, 0)
		nHi := rHi + carry
		if cmpSqU128WithU192(nHi, nLo, hi, mid, lo) > 0 {
			break
		}
		rHi, rLo = nHi, nLo
	}
	return rHi, rLo
}

func shrU192To64(hi, mid, lo uint64, shift uint) uint64 {
	if shift >= 128 {
		return hi >> (shift - 128)
	}
	if shift >= 64 {
		s := shift - 64
		if s == 0 {
			return mid
		}
		return (mid >> s) | (hi << (64 - s))
	}
	if shift == 0 {
		return lo
	}
	return (lo >> shift) | (mid << (64 - shift))
}

// cmpSqU128WithU192 compares (rHi, rLo)^2 against (a2, a1, a0).
// Returns -1 if r^2 < a, 0 if r^2 == a, +1 if r^2 > a.
func cmpSqU128WithU192(rHi, rLo, a2, a1, a0 uint64) int {
	p1, p0 := bits.Mul64(rLo, rLo)
	mHi, mLo := bits.Mul64(rLo, rHi)
	// 2 * (mHi, mLo)
	m2 := mHi >> 63
	m1 := (mHi << 1) | (mLo >> 63)
	m0 := mLo << 1

	h3, h2 := bits.Mul64(rHi, rHi)

	var c1, c2, c3 uint64
	p1, c1 = bits.Add64(p1, m0, 0)
	p2, c2 := bits.Add64(h2, m1, c1)
	p3, c3 := bits.Add64(h3, m2, c2)

	if p3 != 0 || c3 != 0 {
		return 1
	}
	if p2 != a2 {
		if p2 < a2 {
			return -1
		}
		return 1
	}
	if p1 != a1 {
		if p1 < a1 {
			return -1
		}
		return 1
	}
	if p0 != a0 {
		if p0 < a0 {
			return -1
		}
		return 1
	}
	return 0
}

// divU192ByU128 computes floor((a2, a1, a0) / (d1, d0)) assuming the quotient fits in uint128.
func divU192ByU128(a2, a1, a0, d1, d0 uint64) (q1, q0 uint64) {
	if d1 == 0 {
		_, rem := bits.Div64(0, a2, d0)
		q1, rem = bits.Div64(rem, a1, d0)
		q0, _ = bits.Div64(rem, a0, d0)
		return q1, q0
	}

	// Normalize divisor so top bit of v1 is 1.
	s := uint(bits.LeadingZeros64(d1))
	var v1, v0 uint64
	var u3, u2, u1, u0 uint64
	if s == 0 {
		v1, v0 = d1, d0
		u3, u2, u1, u0 = 0, a2, a1, a0
	} else {
		rs := 64 - s
		v1 = (d1 << s) | (d0 >> rs)
		v0 = d0 << s
		u3 = a2 >> rs
		u2 = (a2 << s) | (a1 >> rs)
		u1 = (a1 << s) | (a0 >> rs)
		u0 = a0 << s
	}

	var r1, r0 uint64
	q1, r1, r0 = div3By2(u3, u2, u1, v1, v0)
	q0, _, _ = div3By2(r1, r0, u0, v1, v0)
	return q1, q0
}

// div3By2 divides 3-limb (u2, u1, u0) by normalized 2-limb (v1, v0) where
// v1 >= 1<<63 and (u2, u1) < (v1, v0). Returns 1-limb quotient q and 2-limb remainder (r1, r0).
func div3By2(u2, u1, u0, v1, v0 uint64) (q, r1, r0 uint64) {
	if u2 >= v1 {
		q = ^uint64(0)
	} else {
		q, _ = bits.Div64(u2, u1, v1)
	}

	// Compute 3-limb product p = q * (v1, v0).
	p1a, p0 := bits.Mul64(v0, q)
	p2, p1b := bits.Mul64(v1, q)
	p1, c := bits.Add64(p1a, p1b, 0)
	p2 += c

	// Adjust q down at most twice until p <= u.
	for cmpU192(p2, p1, p0, u2, u1, u0) > 0 {
		q--
		var b1, b2 uint64
		p0, b1 = bits.Sub64(p0, v0, 0)
		p1, b2 = bits.Sub64(p1, v1, b1)
		p2 -= b2
	}

	// Remainder = u - p (top limb is 0).
	var b1 uint64
	r0, b1 = bits.Sub64(u0, p0, 0)
	r1, _ = bits.Sub64(u1, p1, b1)
	return q, r1, r0
}

func cmpU192(a2, a1, a0, b2, b1, b0 uint64) int {
	if a2 != b2 {
		if a2 < b2 {
			return -1
		}
		return 1
	}
	if a1 != b1 {
		if a1 < b1 {
			return -1
		}
		return 1
	}
	if a0 != b0 {
		if a0 < b0 {
			return -1
		}
		return 1
	}
	return 0
}
