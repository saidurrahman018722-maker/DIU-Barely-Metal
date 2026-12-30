package search

import "bytes"

// vocabStore is a pointer-free (noscan) flat vocabulary arena with an
// open-addressing hash table storing tokID+1 (0 == empty) at <= 65% load.
type vocabStore struct {
	bytes  []byte   // contiguous UTF-8/ASCII token bytes
	spans  []uint64 // indexed by tokID: (off << 24) | len
	hashes []uint64 // indexed by tokID: FNV-1a-64 hash
	table  []uint32 // open-addr hash table storing tokID + 1 (0 == empty)
}

func newVocabStore() vocabStore {
	return vocabStore{
		bytes:  make([]byte, 0, 8192),
		spans:  make([]uint64, 0, 512),
		hashes: make([]uint64, 0, 512),
		table:  make([]uint32, 1024),
	}
}

func (vs *vocabStore) count() int {
	return len(vs.spans)
}

func (vs *vocabStore) tokenBytes(id uint32) []byte {
	span := vs.spans[id]
	off := span >> 24
	n := span & 0xFFFFFF
	return vs.bytes[off : off+n]
}

func (vs *vocabStore) grow() {
	newCap := len(vs.table) * 2
	if newCap < 1024 {
		newCap = 1024
	}
	newTable := make([]uint32, newCap)
	mask := uint64(newCap - 1)
	for id, h := range vs.hashes {
		slot := h & mask
		for newTable[slot] != 0 {
			slot = (slot + 1) & mask
		}
		newTable[slot] = uint32(id) + 1
	}
	vs.table = newTable
}

func (vs *vocabStore) intern(tok []byte) uint32 {
	if len(vs.table) == 0 || (len(vs.spans)+1)*100 > len(vs.table)*65 {
		vs.grow()
	}
	h := fnv64Slice(tok)
	mask := uint64(len(vs.table) - 1)
	slot := h & mask
	for {
		entry := vs.table[slot]
		if entry == 0 {
			id := uint32(len(vs.spans))
			off := uint64(len(vs.bytes))
			vs.bytes = append(vs.bytes, tok...)
			vs.spans = append(vs.spans, (off<<24)|uint64(len(tok)&0xFFFFFF))
			vs.hashes = append(vs.hashes, h)
			vs.table[slot] = id + 1
			return id
		}
		id := entry - 1
		if vs.hashes[id] == h && bytes.Equal(vs.tokenBytes(id), tok) {
			return id
		}
		slot = (slot + 1) & mask
	}
}

func (vs *vocabStore) lookup(tok []byte) (uint32, bool) {
	if len(vs.table) == 0 {
		return 0, false
	}
	h := fnv64Slice(tok)
	mask := uint64(len(vs.table) - 1)
	slot := h & mask
	for {
		entry := vs.table[slot]
		if entry == 0 {
			return 0, false
		}
		id := entry - 1
		if vs.hashes[id] == h && bytes.Equal(vs.tokenBytes(id), tok) {
			return id, true
		}
		slot = (slot + 1) & mask
	}
}

func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// makePartKey mixes targetLen, partIdx, and fnv64Slice(sub) into a non-zero
// 64-bit partition key (0 is reserved as the empty-slot sentinel).
func makePartKey(targetLen int, partIdx int, sub []byte) uint64 {
	h := fnv64Slice(sub)
	meta := (uint64(targetLen) << 4) | uint64(partIdx&0xF)
	k := mix64(h ^ mix64(meta+0x9e3779b97f4a7c15))
	if k == 0 {
		return 1
	}
	return k
}

// partHashCSR is a pointer-free (noscan) open-addressing hash table mapping
// uint64 partition keys to contiguous [start, start+count) slices in tokIDs.
type partHashCSR struct {
	keys    []uint64 // 0 == empty sentinel
	offsets []uint32 // start offset in tokIDs
	counts  []uint32 // bucket length in tokIDs
	tokIDs  []uint32 // flat contiguous vocab token IDs
}

func (p *partHashCSR) lookup(key uint64) []uint32 {
	n := len(p.keys)
	if n == 0 {
		return nil
	}
	mask := uint64(n - 1)
	slot := mix64(key) & mask
	for {
		k := p.keys[slot]
		if k == 0 {
			return nil
		}
		if k == key {
			off := p.offsets[slot]
			cnt := p.counts[slot]
			return p.tokIDs[off : off+cnt]
		}
		slot = (slot + 1) & mask
	}
}

func nextPow2(v int) int {
	p := 16
	for p < v {
		p <<= 1
	}
	return p
}

// buildPartHashCSR builds a pointer-free CSR partition index in O(V) time.
// numParts must be 2 (d1, minLen=3) or 3 (d2, minLen=5).
func buildPartHashCSR(vs *vocabStore, numParts int, minLen int) partHashCSR {
	vCount := vs.count()
	qualifying := 0
	for id := 0; id < vCount; id++ {
		if len(vs.tokenBytes(uint32(id))) >= minLen {
			qualifying++
		}
	}
	if qualifying == 0 {
		return partHashCSR{}
	}

	totalEntries := qualifying * numParts
	// Size table so load factor is <= 60% even if every partition key is unique.
	tableSize := nextPow2((totalEntries*100)/60 + 1)
	keys := make([]uint64, tableSize)
	counts := make([]uint32, tableSize)
	mask := uint64(tableSize - 1)

	// Pass 1: count occurrences per partition key.
	for id := 0; id < vCount; id++ {
		tok := vs.tokenBytes(uint32(id))
		l := len(tok)
		if l < minLen {
			continue
		}
		if numParts == 2 {
			mid := l / 2
			k0 := makePartKey(l, 0, tok[:mid])
			k1 := makePartKey(l, 1, tok[mid:])
			insertPartCount(keys, counts, mask, k0)
			insertPartCount(keys, counts, mask, k1)
		} else {
			b1 := l / 3
			b2 := (2 * l) / 3
			k0 := makePartKey(l, 0, tok[:b1])
			k1 := makePartKey(l, 1, tok[b1:b2])
			k2 := makePartKey(l, 2, tok[b2:])
			insertPartCount(keys, counts, mask, k0)
			insertPartCount(keys, counts, mask, k1)
			insertPartCount(keys, counts, mask, k2)
		}
	}

	// Prefix sums for CSR offsets.
	offsets := make([]uint32, tableSize)
	var total uint32
	for i, c := range counts {
		if c > 0 {
			offsets[i] = total
			total += c
		}
	}
	tokIDs := make([]uint32, total)

	// Pass 2: scatter tokIDs into their contiguous CSR ranges.
	for id := 0; id < vCount; id++ {
		tok := vs.tokenBytes(uint32(id))
		l := len(tok)
		if l < minLen {
			continue
		}
		tid := uint32(id)
		if numParts == 2 {
			mid := l / 2
			scatterPart(keys, offsets, tokIDs, mask, makePartKey(l, 0, tok[:mid]), tid)
			scatterPart(keys, offsets, tokIDs, mask, makePartKey(l, 1, tok[mid:]), tid)
		} else {
			b1 := l / 3
			b2 := (2 * l) / 3
			scatterPart(keys, offsets, tokIDs, mask, makePartKey(l, 0, tok[:b1]), tid)
			scatterPart(keys, offsets, tokIDs, mask, makePartKey(l, 1, tok[b1:b2]), tid)
			scatterPart(keys, offsets, tokIDs, mask, makePartKey(l, 2, tok[b2:]), tid)
		}
	}

	// Restore starting offsets after pass-2 increments.
	for i, c := range counts {
		if c > 0 {
			offsets[i] -= c
		}
	}

	return partHashCSR{
		keys:    keys,
		offsets: offsets,
		counts:  counts,
		tokIDs:  tokIDs,
	}
}

func insertPartCount(keys []uint64, counts []uint32, mask uint64, key uint64) {
	slot := mix64(key) & mask
	for {
		k := keys[slot]
		if k == 0 {
			keys[slot] = key
			counts[slot] = 1
			return
		}
		if k == key {
			counts[slot]++
			return
		}
		slot = (slot + 1) & mask
	}
}

func scatterPart(keys []uint64, offsets []uint32, tokIDs []uint32, mask uint64, key uint64, tokID uint32) {
	slot := mix64(key) & mask
	for keys[slot] != key {
		slot = (slot + 1) & mask
	}
	pos := offsets[slot]
	tokIDs[pos] = tokID
	offsets[slot] = pos + 1
}

// fuzzyIndex holds pointer-free Pigeonhole partition CSR indexes for edit
// distances 1 (2-part over L >= 3) and 2 (3-part over L >= 5).
type fuzzyIndex struct {
	d1 partHashCSR
	d2 partHashCSR
}

func buildFuzzyIndex(vs *vocabStore) fuzzyIndex {
	return fuzzyIndex{
		d1: buildPartHashCSR(vs, 2, 3),
		d2: buildPartHashCSR(vs, 3, 5),
	}
}

// expandToken appends all vocabulary token IDs within FuzzyMaxDist(fuzzy, len(q))
// of q to dst, using vocabGen/curGen for zero-alloc deduplication.
func (fi *fuzzyIndex) expandToken(vs *vocabStore, q []byte, fuzzy int, vocabGen []uint16, curGen uint16, dst []uint32) []uint32 {
	maxDist := FuzzyMaxDist(fuzzy, len(q))
	if maxDist == 0 {
		if id, ok := vs.lookup(q); ok {
			dst = append(dst, id)
		}
		return dst
	}

	lq := len(q)

	if maxDist == 1 {
		minLt := lq - 1
		if minLt < 3 {
			minLt = 3
		}
		maxLt := lq + 1
		for lt := minLt; lt <= maxLt; lt++ {
			d := lq - lt
			var shiftBuf [2]int
			var shifts []int
			switch d {
			case 0:
				shiftBuf[0] = 0
				shifts = shiftBuf[:1]
			case 1:
				shiftBuf[0], shiftBuf[1] = 0, 1
				shifts = shiftBuf[:2]
			case -1:
				shiftBuf[0], shiftBuf[1] = -1, 0
				shifts = shiftBuf[:2]
			}

			mid := lt / 2
			starts := [2]int{0, mid}
			lens := [2]int{mid, lt - mid}

			for p := 0; p < 2; p++ {
				sp := starts[p]
				lp := lens[p]
				for _, delta := range shifts {
					pos := sp + delta
					if pos < 0 || pos+lp > lq {
						continue
					}
					bucket := fi.d1.lookup(makePartKey(lt, p, q[pos:pos+lp]))
					for _, tokID := range bucket {
						if vocabGen[tokID] == curGen {
							continue
						}
						t := vs.tokenBytes(tokID)
						if len(t) != lt {
							continue
						}
						vocabGen[tokID] = curGen
						if LevenshteinBounded(q, t, 1) <= 1 {
							dst = append(dst, tokID)
						}
					}
				}
			}
		}
		return dst
	}

	// maxDist == 2
	minLt := lq - 2
	if minLt < 5 {
		minLt = 5
	}
	maxLt := lq + 2
	for lt := minLt; lt <= maxLt; lt++ {
		d := lq - lt
		var shiftBuf [3]int
		var shifts []int
		switch d {
		case 0:
			shiftBuf[0], shiftBuf[1], shiftBuf[2] = -1, 0, 1
			shifts = shiftBuf[:3]
		case 1:
			shiftBuf[0], shiftBuf[1] = 0, 1
			shifts = shiftBuf[:2]
		case -1:
			shiftBuf[0], shiftBuf[1] = -1, 0
			shifts = shiftBuf[:2]
		case 2:
			shiftBuf[0], shiftBuf[1], shiftBuf[2] = 0, 1, 2
			shifts = shiftBuf[:3]
		case -2:
			shiftBuf[0], shiftBuf[1], shiftBuf[2] = -2, -1, 0
			shifts = shiftBuf[:3]
		}

		b1 := lt / 3
		b2 := (2 * lt) / 3
		starts := [3]int{0, b1, b2}
		lens := [3]int{b1, b2 - b1, lt - b2}

		for p := 0; p < 3; p++ {
			sp := starts[p]
			lp := lens[p]
			for _, delta := range shifts {
				pos := sp + delta
				if pos < 0 || pos+lp > lq {
					continue
				}
				bucket := fi.d2.lookup(makePartKey(lt, p, q[pos:pos+lp]))
				for _, tokID := range bucket {
					if vocabGen[tokID] == curGen {
						continue
					}
					t := vs.tokenBytes(tokID)
					if len(t) != lt {
						continue
					}
					vocabGen[tokID] = curGen
					if LevenshteinBounded(q, t, 2) <= 2 {
						dst = append(dst, tokID)
					}
				}
			}
		}
	}
	return dst
}
