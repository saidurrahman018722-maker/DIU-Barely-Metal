package store

import (
	"bytes"
	"encoding/binary"
	"slices"

	"barelymetal/internal/mathx"
)

const (
	initialDictCap    = 64
	initialU64MapCap  = 1024
	maxLoadFactorNum  = 65
	maxLoadFactorDen  = 100
)

// fnv64Bytes computes the 64-bit FNV-1a hash of b.
func fnv64Bytes(b []byte) uint64 {
	h := mathx.FNVOffset64
	for _, c := range b {
		h ^= uint64(c)
		h *= mathx.FNVPrime64
	}
	return h
}

// fnv64LowerASCII computes the 64-bit FNV-1a hash of b with ASCII A-Z folded to a-z.
func fnv64LowerASCII(b []byte) uint64 {
	h := mathx.FNVOffset64
	for _, c := range b {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		h ^= uint64(c)
		h *= mathx.FNVPrime64
	}
	return h
}

// hashWebsite returns 0 for empty "" and non-zero FNV-1a-64 (mapping 0 -> 1)
// for non-empty website strings so 0 unambiguously means empty website.
func hashWebsite(b []byte) uint64 {
	if len(b) == 0 {
		return 0
	}
	h := fnv64Bytes(b)
	if h == 0 {
		return 1
	}
	return h
}

// packReferralCode packs an 8-byte ^[A-Z0-9]{8}$ referral code directly into a uint64.
func packReferralCode(b []byte) uint64 {
	if len(b) == 8 {
		return binary.LittleEndian.Uint64(b)
	}
	var tmp [8]byte
	copy(tmp[:], b)
	return binary.LittleEndian.Uint64(tmp[:])
}

// lowerASCIIInto writes the ASCII-lowercased copy of src into dst (using dst's
// backing array when cap(dst) >= len(src)) and returns the resulting slice.
func lowerASCIIInto(dst, src []byte) []byte {
	n := len(src)
	if cap(dst) < n {
		dst = make([]byte, n)
	} else {
		dst = dst[:n]
	}
	for i := 0; i < n; i++ {
		c := src[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst[i] = c
	}
	return dst
}

// equalFoldASCII reports whether a and b are equal under ASCII case-folding.
func equalFoldASCII(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca := a[i]
		cb := b[i]
		if ca == cb {
			continue
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// mixU64 mixes a 64-bit key for uniform open-addressing hash distribution.
func mixU64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

// StringDict is a pointer-free interning dictionary backed by flat byte arenas
// and open-addressing hash tables.
type StringDict struct {
	caseInsensitive bool

	rawBytes  []byte
	rawSpan   []uint64 // packs (off << 24) | len
	rawHashes []uint64
	rawTable  []uint32 // stores rawID + 1; 0 == empty slot

	ciBytes  []byte
	ciSpan   []uint64 // packs (off << 24) | len
	ciHashes []uint64
	ciTable  []uint32 // stores ciID + 1; 0 == empty slot
}

// NewStringDict creates a new pointer-free StringDict.
func NewStringDict(caseInsensitive bool) *StringDict {
	d := &StringDict{
		caseInsensitive: caseInsensitive,
		rawTable:        make([]uint32, initialDictCap),
	}
	if caseInsensitive {
		d.ciTable = make([]uint32, initialDictCap)
	}
	return d
}

// Intern interns raw into the exact arena (and the ASCII-lowercased arena when
// caseInsensitive is true). When !caseInsensitive, ciID == rawID.
func (d *StringDict) Intern(raw []byte) (rawID uint32, ciID uint32) {
	rawID = d.internRaw(raw)
	if !d.caseInsensitive {
		return rawID, rawID
	}
	var stackBuf [256]byte
	lower := lowerASCIIInto(stackBuf[:0], raw)
	ciID = d.internCI(lower)
	return rawID, ciID
}

func (d *StringDict) internRaw(raw []byte) uint32 {
	h := fnv64Bytes(raw)
	mask := uint64(len(d.rawTable) - 1)
	slot := h & mask
	for {
		entry := d.rawTable[slot]
		if entry == 0 {
			break
		}
		id := entry - 1
		if d.rawHashes[id] == h && bytes.Equal(d.RawBytes(id), raw) {
			return id
		}
		slot = (slot + 1) & mask
	}

	if (len(d.rawSpan)+1)*maxLoadFactorDen > len(d.rawTable)*maxLoadFactorNum {
		d.growRawTable()
		mask = uint64(len(d.rawTable) - 1)
		slot = h & mask
		for d.rawTable[slot] != 0 {
			slot = (slot + 1) & mask
		}
	}

	id := uint32(len(d.rawSpan))
	off := uint64(len(d.rawBytes))
	d.rawBytes = append(d.rawBytes, raw...)
	d.rawSpan = append(d.rawSpan, (off<<24)|uint64(len(raw)))
	d.rawHashes = append(d.rawHashes, h)
	d.rawTable[slot] = id + 1
	return id
}

func (d *StringDict) internCI(lower []byte) uint32 {
	h := fnv64Bytes(lower)
	mask := uint64(len(d.ciTable) - 1)
	slot := h & mask
	for {
		entry := d.ciTable[slot]
		if entry == 0 {
			break
		}
		id := entry - 1
		if d.ciHashes[id] == h {
			span := d.ciSpan[id]
			off := span >> 24
			n := span & 0xFFFFFF
			if bytes.Equal(d.ciBytes[off:off+n], lower) {
				return id
			}
		}
		slot = (slot + 1) & mask
	}

	if (len(d.ciSpan)+1)*maxLoadFactorDen > len(d.ciTable)*maxLoadFactorNum {
		d.growCITable()
		mask = uint64(len(d.ciTable) - 1)
		slot = h & mask
		for d.ciTable[slot] != 0 {
			slot = (slot + 1) & mask
		}
	}

	id := uint32(len(d.ciSpan))
	off := uint64(len(d.ciBytes))
	d.ciBytes = append(d.ciBytes, lower...)
	d.ciSpan = append(d.ciSpan, (off<<24)|uint64(len(lower)))
	d.ciHashes = append(d.ciHashes, h)
	d.ciTable[slot] = id + 1
	return id
}

func (d *StringDict) growRawTable() {
	newCap := len(d.rawTable) * 2
	if newCap < initialDictCap {
		newCap = initialDictCap
	}
	newTable := make([]uint32, newCap)
	mask := uint64(newCap - 1)
	for id, h := range d.rawHashes {
		slot := h & mask
		for newTable[slot] != 0 {
			slot = (slot + 1) & mask
		}
		newTable[slot] = uint32(id) + 1
	}
	d.rawTable = newTable
}

func (d *StringDict) growCITable() {
	newCap := len(d.ciTable) * 2
	if newCap < initialDictCap {
		newCap = initialDictCap
	}
	newTable := make([]uint32, newCap)
	mask := uint64(newCap - 1)
	for id, h := range d.ciHashes {
		slot := h & mask
		for newTable[slot] != 0 {
			slot = (slot + 1) & mask
		}
		newTable[slot] = uint32(id) + 1
	}
	d.ciTable = newTable
}

// LookupExact looks up the exact byte slice b and returns its rawID.
func (d *StringDict) LookupExact(b []byte) (uint32, bool) {
	if len(d.rawSpan) == 0 {
		return 0, false
	}
	h := fnv64Bytes(b)
	mask := uint64(len(d.rawTable) - 1)
	slot := h & mask
	for {
		entry := d.rawTable[slot]
		if entry == 0 {
			return 0, false
		}
		id := entry - 1
		if d.rawHashes[id] == h && bytes.Equal(d.RawBytes(id), b) {
			return id, true
		}
		slot = (slot + 1) & mask
	}
}

// LookupCI ASCII-lowercases b into a stack buffer and returns its ciID.
// If the dictionary is not case-insensitive, it falls back to LookupExact.
func (d *StringDict) LookupCI(b []byte) (uint32, bool) {
	if !d.caseInsensitive {
		return d.LookupExact(b)
	}
	if len(d.ciSpan) == 0 {
		return 0, false
	}
	var stackBuf [256]byte
	lower := lowerASCIIInto(stackBuf[:0], b)
	h := fnv64Bytes(lower)
	mask := uint64(len(d.ciTable) - 1)
	slot := h & mask
	for {
		entry := d.ciTable[slot]
		if entry == 0 {
			return 0, false
		}
		id := entry - 1
		if d.ciHashes[id] == h {
			span := d.ciSpan[id]
			off := span >> 24
			n := span & 0xFFFFFF
			if bytes.Equal(d.ciBytes[off:off+n], lower) {
				return id, true
			}
		}
		slot = (slot + 1) & mask
	}
}

// RawBytes returns the exact raw bytes for rawID.
func (d *StringDict) RawBytes(rawID uint32) []byte {
	if int(rawID) >= len(d.rawSpan) {
		return nil
	}
	span := d.rawSpan[rawID]
	off := span >> 24
	n := span & 0xFFFFFF
	return d.rawBytes[off : off+n]
}

// Count returns the number of distinct exact raw entries.
func (d *StringDict) Count() int {
	return len(d.rawSpan)
}

// CICount returns the number of distinct case-insensitive entries (or Count() if !caseInsensitive).
func (d *StringDict) CICount() int {
	if !d.caseInsensitive {
		return len(d.rawSpan)
	}
	return len(d.ciSpan)
}

// BuildBytewiseRanks returns a slice of length Count() where ranks[rawID] is
// rawID's 0-based bytewise UTF-8 lexicographical sort rank (bytes.Compare).
func (d *StringDict) BuildBytewiseRanks() []uint32 {
	n := len(d.rawSpan)
	if n == 0 {
		return nil
	}
	order := make([]uint32, n)
	for i := 0; i < n; i++ {
		order[i] = uint32(i)
	}
	slices.SortFunc(order, func(a, b uint32) int {
		return bytes.Compare(d.RawBytes(a), d.RawBytes(b))
	})
	ranks := make([]uint32, n)
	for rank, id := range order {
		ranks[id] = uint32(rank)
	}
	return ranks
}

// Reset clears all entries in the dictionary.
func (d *StringDict) Reset() {
	d.rawBytes = d.rawBytes[:0]
	d.rawSpan = d.rawSpan[:0]
	d.rawHashes = d.rawHashes[:0]
	d.rawTable = make([]uint32, initialDictCap)
	if d.caseInsensitive {
		d.ciBytes = d.ciBytes[:0]
		d.ciSpan = d.ciSpan[:0]
		d.ciHashes = d.ciHashes[:0]
		d.ciTable = make([]uint32, initialDictCap)
	}
}

// u64HashMap is a pointer-free open-addressing hash map from uint64 to non-zero uint32.
// A zero value in vals indicates an empty slot (all stored user IDs are in [1, MaxUsers]).
type u64HashMap struct {
	keys  []uint64
	vals  []uint32
	count int
}

func newU64HashMap(initialCap int) u64HashMap {
	capPow2 := initialU64MapCap
	for capPow2 < initialCap {
		capPow2 <<= 1
	}
	return u64HashMap{
		keys: make([]uint64, capPow2),
		vals: make([]uint32, capPow2),
	}
}

func (m *u64HashMap) get(key uint64) (uint32, bool) {
	if m.count == 0 || len(m.keys) == 0 {
		return 0, false
	}
	mask := uint64(len(m.keys) - 1)
	slot := mixU64(key) & mask
	for {
		v := m.vals[slot]
		if v == 0 {
			return 0, false
		}
		if m.keys[slot] == key {
			return v, true
		}
		slot = (slot + 1) & mask
	}
}

func (m *u64HashMap) put(key uint64, val uint32) {
	if val == 0 {
		panic("store: u64HashMap does not permit zero value")
	}
	if len(m.keys) == 0 {
		*m = newU64HashMap(initialU64MapCap)
	}
	if (m.count+1)*maxLoadFactorDen > len(m.keys)*maxLoadFactorNum {
		m.grow()
	}
	mask := uint64(len(m.keys) - 1)
	slot := mixU64(key) & mask
	for {
		v := m.vals[slot]
		if v == 0 {
			m.keys[slot] = key
			m.vals[slot] = val
			m.count++
			return
		}
		if m.keys[slot] == key {
			m.vals[slot] = val
			return
		}
		slot = (slot + 1) & mask
	}
}

func (m *u64HashMap) grow() {
	newCap := len(m.keys) * 2
	if newCap < initialU64MapCap {
		newCap = initialU64MapCap
	}
	newKeys := make([]uint64, newCap)
	newVals := make([]uint32, newCap)
	mask := uint64(newCap - 1)
	for i, v := range m.vals {
		if v == 0 {
			continue
		}
		k := m.keys[i]
		slot := mixU64(k) & mask
		for newVals[slot] != 0 {
			slot = (slot + 1) & mask
		}
		newKeys[slot] = k
		newVals[slot] = v
	}
	m.keys = newKeys
	m.vals = newVals
}

func (m *u64HashMap) reset() {
	*m = newU64HashMap(initialU64MapCap)
}
