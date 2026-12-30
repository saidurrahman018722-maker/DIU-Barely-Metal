package search

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// Validation errors returned by search operations (mapped to HTTP 400).
var (
	ErrNoQueryTokens = errors.New("search: no query tokens remain after tokenization and stopword removal")
	ErrInvalidFuzzy  = errors.New("search: fuzzy must be 0, 1, or 2")
	ErrInvalidLimit  = errors.New("search: limit must be in [1, 100]")
)

const (
	fnvOffset64 = 14695981039346656037
	fnvPrime64  = 1099511628211

	walBinaryHeaderSize = 36
	walBinaryStrCount   = 13
)

// fnv64Slice computes the FNV-1a 64-bit hash of b with zero allocations.
func fnv64Slice(b []byte) uint64 {
	var h uint64 = fnvOffset64
	for _, c := range b {
		h ^= uint64(c)
		h *= fnvPrime64
	}
	return h
}

// IsStopword reports whether a lowercased ASCII token is one of the §4.4 stopwords.
// Zero-allocation switch by length 1..4.
func IsStopword(tok []byte) bool {
	switch len(tok) {
	case 1:
		return tok[0] == 'a'
	case 2:
		a, b := tok[0], tok[1]
		switch a {
		case 'a':
			return b == 'n' || b == 't' // "an", "at"
		case 'b':
			return b == 'y' // "by"
		case 'i':
			return b == 's' || b == 'n' // "is", "in"
		case 'o':
			return b == 'f' || b == 'n' // "of", "on"
		case 't':
			return b == 'o' // "to"
		}
	case 3:
		a, b, c := tok[0], tok[1], tok[2]
		return (a == 't' && b == 'h' && c == 'e') || // "the"
			(a == 'a' && b == 'n' && c == 'd') || // "and"
			(a == 'f' && b == 'o' && c == 'r') // "for"
	case 4:
		a, b, c, d := tok[0], tok[1], tok[2], tok[3]
		return (a == 'w' && b == 'i' && c == 't' && d == 'h') || // "with"
			(a == 'f' && b == 'r' && c == 'o' && d == 'm') || // "from"
			(a == 't' && b == 'h' && c == 'i' && d == 's') || // "this"
			(a == 't' && b == 'h' && c == 'a' && d == 't') // "that"
	}
	return false
}

func isAlnumASCII(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// ForEachToken streams maximal runs of [a-z0-9] after ASCII-lowercasing ('A'..'Z' -> 'a'..'z').
// Every other byte (including punctuation, whitespace, and non-ASCII UTF-8 bytes >= 0x80)
// is treated as a separator. Stopwords are skipped.
// Lowercased tokens are written into buf (caller-supplied scratch buffer) to avoid allocations.
func ForEachToken(src []byte, buf []byte, fn func(tok []byte)) {
	n := len(src)
	i := 0
	for i < n {
		for i < n && !isAlnumASCII(src[i]) {
			i++
		}
		if i >= n {
			break
		}
		tok := buf[:0]
		for i < n {
			c := src[i]
			if c >= 'A' && c <= 'Z' {
				tok = append(tok, c+('a'-'A'))
			} else if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
				tok = append(tok, c)
			} else {
				break
			}
			i++
		}
		if cap(tok) > cap(buf) {
			buf = tok
		}
		if !IsStopword(tok) {
			fn(tok)
		}
	}
}

// TokenizeDistinct tokenizes q, drops stopwords, and returns deduplicated tokens
// in order of first appearance. Returns ErrNoQueryTokens if no tokens remain.
func TokenizeDistinct(q []byte) ([][]byte, error) {
	var stackBuf [64]byte
	var arena []byte
	var out [][]byte
	var seen map[string]struct{}

	ForEachToken(q, stackBuf[:], func(tok []byte) {
		if seen != nil {
			if _, ok := seen[string(tok)]; ok {
				return
			}
		} else {
			for _, prev := range out {
				if bytes.Equal(prev, tok) {
					return
				}
			}
			if len(out) >= 32 {
				seen = make(map[string]struct{}, 64)
				for _, prev := range out {
					seen[string(prev)] = struct{}{}
				}
			}
		}

		if arena == nil {
			arena = make([]byte, 0, len(q))
		}
		start := len(arena)
		arena = append(arena, tok...)
		end := len(arena)
		copied := arena[start:end:end]
		out = append(out, copied)
		if seen != nil {
			seen[string(copied)] = struct{}{}
		}
	})

	if len(out) == 0 {
		return nil, ErrNoQueryTokens
	}
	return out, nil
}

// FuzzyMaxDist returns the maximum allowed Levenshtein edit distance for a query
// token of length tokenLen at the given fuzzy level (0, 1, or 2).
func FuzzyMaxDist(fuzzy int, tokenLen int) int {
	switch fuzzy {
	case 1:
		if tokenLen <= 3 {
			return 0
		}
		return 1
	case 2:
		if tokenLen <= 3 {
			return 0
		}
		if tokenLen <= 6 {
			return 1
		}
		return 2
	default:
		return 0
	}
}

// LevenshteinBounded computes the exact Levenshtein edit distance between a and b
// if it is <= maxDist, or returns maxDist+1 otherwise.
// Uses a banded DP of width 2*maxDist+1 on the stack (zero heap allocations for
// maxDist <= 32) and works for arbitrary byte slice lengths including > 64.
func LevenshteinBounded(a, b []byte, maxDist int) int {
	if maxDist < 0 {
		return maxDist + 1
	}
	la, lb := len(a), len(b)
	diff := la - lb
	if diff < 0 {
		diff = -diff
	}
	if diff > maxDist {
		return maxDist + 1
	}
	if maxDist == 0 {
		if bytes.Equal(a, b) {
			return 0
		}
		return 1
	}
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}

	width := 2*maxDist + 1
	inf := maxDist + 1

	var prevStack [65]int
	var currStack [65]int
	var prev, curr []int
	if width <= len(prevStack) {
		prev = prevStack[:width]
		curr = currStack[:width]
	} else {
		prev = make([]int, width)
		curr = make([]int, width)
	}

	// Row i = 0: diagonal index d = j - i + maxDist => j = d - maxDist.
	for d := 0; d < width; d++ {
		j := d - maxDist
		if j < 0 || j > lb {
			prev[d] = inf
		} else {
			prev[d] = j
		}
	}

	for i := 1; i <= la; i++ {
		ai := a[i-1]
		rowMin := inf
		for d := 0; d < width; d++ {
			j := i + d - maxDist
			if j < 0 || j > lb {
				curr[d] = inf
				continue
			}
			if j == 0 {
				curr[d] = i
				if i < rowMin {
					rowMin = i
				}
				continue
			}

			// Substitution / match from (i-1, j-1) -> same diagonal d.
			cost := prev[d]
			if ai != b[j-1] {
				cost++
			}
			// Deletion from (i-1, j) -> diagonal d+1 in prev.
			if d+1 < width {
				del := prev[d+1] + 1
				if del < cost {
					cost = del
				}
			}
			// Insertion from (i, j-1) -> diagonal d-1 in curr.
			if d > 0 {
				ins := curr[d-1] + 1
				if ins < cost {
					cost = ins
				}
			}
			curr[d] = cost
			if cost < rowMin {
				rowMin = cost
			}
		}
		if rowMin > maxDist {
			return inf
		}
		prev, curr = curr, prev
	}

	ans := prev[lb-la+maxDist]
	if ans > maxDist {
		return inf
	}
	return ans
}

// ExtractWALTextFields parses a compact binary WAL payload (as produced by
// model.EncodeBinary) with zero allocations and strict bounds checks, returning
// the FullName (idx 2), Bio (idx 6), Occupation (idx 8), and Company (idx 9)
// byte slices.
func ExtractWALTextFields(binPayload []byte) (fullName, bio, occupation, company []byte, ok bool) {
	n := len(binPayload)
	if n < walBinaryHeaderSize {
		return nil, nil, nil, nil, false
	}
	off := walBinaryHeaderSize
	for i := 0; i < walBinaryStrCount; i++ {
		if off+2 > n {
			return nil, nil, nil, nil, false
		}
		strLen := int(binary.LittleEndian.Uint16(binPayload[off : off+2]))
		off += 2
		if off+strLen > n {
			return nil, nil, nil, nil, false
		}
		switch i {
		case 2:
			fullName = binPayload[off : off+strLen]
		case 6:
			bio = binPayload[off : off+strLen]
		case 8:
			occupation = binPayload[off : off+strLen]
		case 9:
			company = binPayload[off : off+strLen]
		}
		off += strLen
	}
	if off != n {
		return nil, nil, nil, nil, false
	}
	return fullName, bio, occupation, company, true
}
