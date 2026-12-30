package store

import (
	"bytes"
	"slices"

	"barelymetal/internal/mathx"
)

// CSRIndex is a pointer-free Compressed Sparse Row inverted index mapping
// a dense integer key in [0, numBuckets) to a sorted slice of user IDs (id ASC).
type CSRIndex struct {
	Offsets []uint32
	IDs     []uint32
}

// Bucket returns the slice of user IDs (sorted id ASC) for key, or nil if key
// is out of range or has no entries.
func (c *CSRIndex) Bucket(key uint32) []uint32 {
	if c == nil || uint64(key)+1 >= uint64(len(c.Offsets)) {
		return nil
	}
	start := c.Offsets[key]
	end := c.Offsets[key+1]
	if start >= end {
		return nil
	}
	return c.IDs[start:end]
}

// BucketLen returns the number of user IDs in the bucket for key.
func (c *CSRIndex) BucketLen(key uint32) int {
	if c == nil || uint64(key)+1 >= uint64(len(c.Offsets)) {
		return 0
	}
	start := c.Offsets[key]
	end := c.Offsets[key+1]
	if start >= end {
		return 0
	}
	return int(end - start)
}

// WebsiteHashEntry maps a non-empty website's FNV-1a-64 hash to a user ID.
// Pointer-free (noscan).
type WebsiteHashEntry struct {
	Hash uint64
	ID   uint32
}

// ReadIndexes holds immutable, pointer-free (noscan) read-optimized indexes
// built from the Store's columnar state.
type ReadIndexes struct {
	UserCount uint32

	// Categorical CSRs (each bucket sorted strictly id ASC).
	CountryCSR      CSRIndex
	CurrencyCSR     CSRIndex
	LanguageCSR     CSRIndex
	TimezoneCSR     CSRIndex
	DeviceCSR       CSRIndex
	StatusCSR       CSRIndex
	CityCICSR       CSRIndex
	OccupationCICSR CSRIndex
	CompanyCICSR    CSRIndex
	AgeCSR          CSRIndex // buckets 0..99

	// Sorted order arrays (len UserCount, sorted by (key ASC, id ASC)).
	SignupEpochOrder []uint32
	LastActiveOrder  []uint32
	BalanceOrder     []uint32
	UsernameOrder    []uint32

	// Sort rank arrays:
	// String columns: len MaxUsers+1, indexed by user ID (0-based rank).
	UsernameRank []uint32
	EmailRank    []uint32
	FullNameRank []uint32

	// Categorical columns: dict-indexed (len == dict.Count()), indexed by rawID.
	CountryRank       []uint32
	CurrencyRank      []uint32
	LanguageRank      []uint32
	TimezoneRank      []uint32
	CityRawRank       []uint32
	OccupationRawRank []uint32
	CompanyRawRank    []uint32

	// Website lookup:
	// WebsiteHashes is sorted by (Hash ASC, ID ASC) for all non-empty websites.
	WebsiteHashes []WebsiteHashEntry
	// EmptyWebsiteIDs is sorted id ASC for all users with website == "".
	EmptyWebsiteIDs []uint32
}

const (
	numDeviceBuckets = 4
	numStatusBuckets = 4
	numAgeBuckets    = 100 // ages 0..99
)

// buildReadIndexes constructs a fresh, immutable ReadIndexes snapshot from s.
// Caller MUST hold s.mu.RLock() (or have exclusive access during Open/Flush).
func (s *Store) buildReadIndexes() *ReadIndexes {
	ri := &ReadIndexes{}
	n := int(s.count.Load())
	if n == 0 {
		return ri
	}

	// Collect all present user IDs in strictly ascending order (1..MaxUsers).
	// Scanning allIDs in subsequent passes guarantees O(N) counting-sort CSR
	// buckets that are automatically sorted id ASC with zero per-bucket sorts.
	idToSlot := s.idToSlot
	allIDs := make([]uint32, 0, n)
	for id := 1; id <= MaxUsers; id++ {
		if idToSlot[id] != AbsentSlot {
			allIDs = append(allIDs, uint32(id))
		}
	}
	n = len(allIDs)
	ri.UserCount = uint32(n)
	if n == 0 {
		return ri
	}

	// Build categorical CSRs (all buckets strictly id ASC).
	if s.countryDict != nil {
		ri.CountryCSR = buildCSRU16(allIDs, s.country, s.countryDict.Count())
		ri.CountryRank = s.countryDict.BuildBytewiseRanks()
	}
	if s.currencyDict != nil {
		ri.CurrencyCSR = buildCSRU16(allIDs, s.currency, s.currencyDict.Count())
		ri.CurrencyRank = s.currencyDict.BuildBytewiseRanks()
	}
	if s.languageDict != nil {
		ri.LanguageCSR = buildCSRU16(allIDs, s.language, s.languageDict.Count())
		ri.LanguageRank = s.languageDict.BuildBytewiseRanks()
	}
	if s.timezoneDict != nil {
		ri.TimezoneCSR = buildCSRU16(allIDs, s.timezone, s.timezoneDict.Count())
		ri.TimezoneRank = s.timezoneDict.BuildBytewiseRanks()
	}

	ri.DeviceCSR = buildCSRU8(allIDs, s.deviceType, numDeviceBuckets)
	ri.StatusCSR = buildCSRU8(allIDs, s.accountStatus, numStatusBuckets)
	ri.AgeCSR = buildCSRU8(allIDs, s.age, numAgeBuckets)

	if s.cityDict != nil {
		ri.CityCICSR = buildCSRU32(allIDs, s.cityCI, s.cityDict.CICount())
		ri.CityRawRank = s.cityDict.BuildBytewiseRanks()
	}
	if s.occupationDict != nil {
		ri.OccupationCICSR = buildCSRU32(allIDs, s.occupationCI, s.occupationDict.CICount())
		ri.OccupationRawRank = s.occupationDict.BuildBytewiseRanks()
	}
	if s.companyDict != nil {
		ri.CompanyCICSR = buildCSRU32(allIDs, s.companyCI, s.companyDict.CICount())
		ri.CompanyRawRank = s.companyDict.BuildBytewiseRanks()
	}

	// Build sorted numeric order arrays using stable LSD radix sort over allIDs
	// (which is already id ASC), guaranteeing (key ASC, id ASC) tie-breaking.
	scratch := make([]uint32, n)
	ri.SignupEpochOrder, scratch = radixSortUint32(allIDs, s.signupEpoch, scratch)
	ri.LastActiveOrder, scratch = radixSortUint32(allIDs, s.lastActiveEpoch, scratch)
	ri.BalanceOrder, _ = radixSortInt128(allIDs, s.balance, scratch)

	// Build bytewise UTF-8 string orders & 0-based sort rank arrays.
	ri.UsernameOrder = sortStringOrder(allIDs, s.usernameBytes, s.usernameSpan)
	ri.UsernameRank = buildStringRank(ri.UsernameOrder, s.usernameBytes, s.usernameSpan)

	emailOrder := sortStringOrder(allIDs, s.emailBytes, s.emailSpan)
	ri.EmailRank = buildStringRank(emailOrder, s.emailBytes, s.emailSpan)

	fullNameOrder := sortStringOrder(allIDs, s.fullNameBytes, s.fullNameSpan)
	ri.FullNameRank = buildStringRank(fullNameOrder, s.fullNameBytes, s.fullNameSpan)

	// Build website lookup structures.
	websiteHash := s.websiteHash
	emptyCount := 0
	for _, id := range allIDs {
		if websiteHash[id] == 0 {
			emptyCount++
		}
	}
	nonEmptyCount := n - emptyCount
	if emptyCount > 0 {
		ri.EmptyWebsiteIDs = make([]uint32, 0, emptyCount)
	}
	if nonEmptyCount > 0 {
		ri.WebsiteHashes = make([]WebsiteHashEntry, 0, nonEmptyCount)
	}
	for _, id := range allIDs {
		h := websiteHash[id]
		if h == 0 {
			ri.EmptyWebsiteIDs = append(ri.EmptyWebsiteIDs, id)
		} else {
			ri.WebsiteHashes = append(ri.WebsiteHashes, WebsiteHashEntry{Hash: h, ID: id})
		}
	}
	if len(ri.WebsiteHashes) > 1 {
		slices.SortFunc(ri.WebsiteHashes, func(a, b WebsiteHashEntry) int {
			if a.Hash < b.Hash {
				return -1
			}
			if a.Hash > b.Hash {
				return 1
			}
			if a.ID < b.ID {
				return -1
			}
			if a.ID > b.ID {
				return 1
			}
			return 0
		})
	}

	return ri
}

func buildCSRU8(allIDs []uint32, col []uint8, numBuckets int) CSRIndex {
	if numBuckets <= 0 || len(allIDs) == 0 {
		return CSRIndex{}
	}
	offsets := make([]uint32, numBuckets+1)
	for _, id := range allIDs {
		k := int(col[id])
		if k < numBuckets {
			offsets[k+1]++
		}
	}
	for i := 1; i <= numBuckets; i++ {
		offsets[i] += offsets[i-1]
	}
	ids := make([]uint32, offsets[numBuckets])
	cursor := make([]uint32, numBuckets)
	copy(cursor, offsets[:numBuckets])
	for _, id := range allIDs {
		k := int(col[id])
		if k < numBuckets {
			ids[cursor[k]] = id
			cursor[k]++
		}
	}
	return CSRIndex{Offsets: offsets, IDs: ids}
}

func buildCSRU16(allIDs []uint32, col []uint16, numBuckets int) CSRIndex {
	if numBuckets <= 0 || len(allIDs) == 0 {
		return CSRIndex{}
	}
	offsets := make([]uint32, numBuckets+1)
	for _, id := range allIDs {
		k := int(col[id])
		if k < numBuckets {
			offsets[k+1]++
		}
	}
	for i := 1; i <= numBuckets; i++ {
		offsets[i] += offsets[i-1]
	}
	ids := make([]uint32, offsets[numBuckets])
	cursor := make([]uint32, numBuckets)
	copy(cursor, offsets[:numBuckets])
	for _, id := range allIDs {
		k := int(col[id])
		if k < numBuckets {
			ids[cursor[k]] = id
			cursor[k]++
		}
	}
	return CSRIndex{Offsets: offsets, IDs: ids}
}

func buildCSRU32(allIDs []uint32, col []uint32, numBuckets int) CSRIndex {
	if numBuckets <= 0 || len(allIDs) == 0 {
		return CSRIndex{}
	}
	offsets := make([]uint32, numBuckets+1)
	for _, id := range allIDs {
		k := uint64(col[id])
		if k < uint64(numBuckets) {
			offsets[k+1]++
		}
	}
	for i := 1; i <= numBuckets; i++ {
		offsets[i] += offsets[i-1]
	}
	ids := make([]uint32, offsets[numBuckets])
	cursor := make([]uint32, numBuckets)
	copy(cursor, offsets[:numBuckets])
	for _, id := range allIDs {
		k := uint64(col[id])
		if k < uint64(numBuckets) {
			ids[cursor[k]] = id
			cursor[k]++
		}
	}
	return CSRIndex{Offsets: offsets, IDs: ids}
}

// radixSortUint32 performs a stable 4-pass 8-bit LSD radix sort of allIDs by
// col[id]. Because allIDs is sorted id ASC, equal keys remain sorted id ASC.
// Returns (sorted, reusableScratch) which never alias.
func radixSortUint32(allIDs []uint32, col []uint32, scratch []uint32) ([]uint32, []uint32) {
	n := len(allIDs)
	src := make([]uint32, n)
	copy(src, allIDs)
	tmp := scratch

	for pass := 0; pass < 4; pass++ {
		shift := uint(pass * 8)
		var counts [256]uint32
		for _, id := range src {
			counts[(col[id]>>shift)&0xFF]++
		}

		// Skip pass if all values fall into the same byte bucket.
		skip := false
		for i := 0; i < 256; i++ {
			if counts[i] == uint32(n) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}

		var sum uint32
		for i := 0; i < 256; i++ {
			c := counts[i]
			counts[i] = sum
			sum += c
		}
		for _, id := range src {
			b := (col[id] >> shift) & 0xFF
			tmp[counts[b]] = id
			counts[b]++
		}
		src, tmp = tmp, src
	}

	return src, tmp
}

// radixSortInt128 performs a stable 16-pass 8-bit LSD radix sort of allIDs by
// signed 128-bit balance col[id] using biased sign bit on the MSB pass.
// Because allIDs is sorted id ASC, equal balances remain sorted id ASC.
// Returns (sorted, reusableScratch) which never alias.
func radixSortInt128(allIDs []uint32, col []mathx.Int128, scratch []uint32) ([]uint32, []uint32) {
	n := len(allIDs)
	src := make([]uint32, n)
	copy(src, allIDs)
	tmp := scratch

	// Passes 0..7: Lo bytes (LSB to MSB).
	for pass := 0; pass < 8; pass++ {
		shift := uint(pass * 8)
		var counts [256]uint32
		for _, id := range src {
			counts[(col[id].Lo>>shift)&0xFF]++
		}
		skip := false
		for i := 0; i < 256; i++ {
			if counts[i] == uint32(n) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		var sum uint32
		for i := 0; i < 256; i++ {
			c := counts[i]
			counts[i] = sum
			sum += c
		}
		for _, id := range src {
			b := (col[id].Lo >> shift) & 0xFF
			tmp[counts[b]] = id
			counts[b]++
		}
		src, tmp = tmp, src
	}

	// Passes 8..14: Hi bytes 0..6 (unsigned order).
	for pass := 0; pass < 7; pass++ {
		shift := uint(pass * 8)
		var counts [256]uint32
		for _, id := range src {
			counts[(uint64(col[id].Hi)>>shift)&0xFF]++
		}
		skip := false
		for i := 0; i < 256; i++ {
			if counts[i] == uint32(n) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		var sum uint32
		for i := 0; i < 256; i++ {
			c := counts[i]
			counts[i] = sum
			sum += c
		}
		for _, id := range src {
			b := (uint64(col[id].Hi) >> shift) & 0xFF
			tmp[counts[b]] = id
			counts[b]++
		}
		src, tmp = tmp, src
	}

	// Pass 15: Hi top byte with sign bit flipped (^ 0x80) so negative < non-negative.
	{
		var counts [256]uint32
		for _, id := range src {
			counts[((uint64(col[id].Hi)>>56)^0x80)&0xFF]++
		}
		skip := false
		for i := 0; i < 256; i++ {
			if counts[i] == uint32(n) {
				skip = true
				break
			}
		}
		if !skip {
			var sum uint32
			for i := 0; i < 256; i++ {
				c := counts[i]
				counts[i] = sum
				sum += c
			}
			for _, id := range src {
				b := ((uint64(col[id].Hi) >> 56) ^ 0x80) & 0xFF
				tmp[counts[b]] = id
				counts[b]++
			}
			src, tmp = tmp, src
		}
	}

	return src, tmp
}

func spanBytes(arena []byte, spans []uint64, id uint32) []byte {
	sp := spans[id]
	off := sp >> 24
	length := sp & 0xFFFFFF
	return arena[off : off+length]
}

func sortStringOrder(allIDs []uint32, arena []byte, spans []uint64) []uint32 {
	order := make([]uint32, len(allIDs))
	copy(order, allIDs)
	slices.SortFunc(order, func(a, b uint32) int {
		if cmp := bytes.Compare(spanBytes(arena, spans, a), spanBytes(arena, spans, b)); cmp != 0 {
			return cmp
		}
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	})
	return order
}

// buildStringRank computes dense 0-based bytewise UTF-8 ranks indexed by user ID.
// Equal strings receive identical rank so both ASC and DESC sorts with id ASC
// tie-breaking behave consistently.
func buildStringRank(order []uint32, arena []byte, spans []uint64) []uint32 {
	ranks := make([]uint32, MaxUsers+1)
	if len(order) == 0 {
		return ranks
	}
	var rank uint32
	prevID := order[0]
	prevBytes := spanBytes(arena, spans, prevID)
	ranks[prevID] = 0
	for i := 1; i < len(order); i++ {
		id := order[i]
		curBytes := spanBytes(arena, spans, id)
		if !bytes.Equal(curBytes, prevBytes) {
			rank++
			prevBytes = curBytes
		}
		ranks[id] = rank
	}
	return ranks
}

// PrefixRange returns the exact contiguous subslice of ri.UsernameOrder whose
// username starts with bytewise prefix, using O(log N) binary search.
func (ri *ReadIndexes) PrefixRange(s *Store, prefix []byte) []uint32 {
	if ri == nil || s == nil || len(ri.UsernameOrder) == 0 {
		return nil
	}
	order := ri.UsernameOrder
	if len(prefix) == 0 {
		return order
	}

	n := len(order)
	// Lower bound: first index i with Username(order[i]) >= prefix.
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if bytes.Compare(s.UsernameBytes(order[mid]), prefix) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	start := lo
	if start >= n || !bytes.HasPrefix(s.UsernameBytes(order[start]), prefix) {
		return nil
	}

	// Upper bound: first index i in [start, n) whose Username no longer has prefix.
	lo, hi = start, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if bytes.HasPrefix(s.UsernameBytes(order[mid]), prefix) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if start >= lo {
		return nil
	}
	return order[start:lo]
}

// SignupEpochRange returns the exact contiguous subslice of ri.SignupEpochOrder
// with half-open bounds: from <= signup_epoch < to.
func (ri *ReadIndexes) SignupEpochRange(s *Store, from, to uint32) []uint32 {
	if ri == nil || s == nil || len(ri.SignupEpochOrder) == 0 || from >= to {
		return nil
	}
	return uint32HalfOpenRange(ri.SignupEpochOrder, s.signupEpoch, from, to)
}

// LastActiveRange returns the exact contiguous subslice of ri.LastActiveOrder
// with half-open bounds: from <= last_active_epoch < to.
func (ri *ReadIndexes) LastActiveRange(s *Store, from, to uint32) []uint32 {
	if ri == nil || s == nil || len(ri.LastActiveOrder) == 0 || from >= to {
		return nil
	}
	return uint32HalfOpenRange(ri.LastActiveOrder, s.lastActiveEpoch, from, to)
}

func uint32HalfOpenRange(order []uint32, col []uint32, from, to uint32) []uint32 {
	n := len(order)
	// Lower bound: first index with col[order[i]] >= from.
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if col[order[mid]] < from {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	start := lo

	// Upper bound: first index in [start, n) with col[order[i]] >= to.
	lo, hi = start, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if col[order[mid]] < to {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if start >= lo {
		return nil
	}
	return order[start:lo]
}

// BalanceRange returns the exact contiguous subslice of ri.BalanceOrder
// with inclusive bounds: minBal <= balance <= maxBal.
func (ri *ReadIndexes) BalanceRange(s *Store, minBal, maxBal mathx.Int128) []uint32 {
	if ri == nil || s == nil || len(ri.BalanceOrder) == 0 || minBal.Cmp(maxBal) > 0 {
		return nil
	}
	order := ri.BalanceOrder
	col := s.balance
	n := len(order)

	// Lower bound: first index with col[order[i]] >= minBal.
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if col[order[mid]].Cmp(minBal) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	start := lo

	// Upper bound: first index in [start, n) with col[order[i]] > maxBal.
	lo, hi = start, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if col[order[mid]].Cmp(maxBal) <= 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if start >= lo {
		return nil
	}
	return order[start:lo]
}

// LookupWebsiteCandidates returns all WebsiteHashEntry records matching hash
// (sorted by ID ASC) via O(log N) binary search on ri.WebsiteHashes.
// Callers querying empty websites (hash == 0) should use ri.EmptyWebsiteIDs.
func (ri *ReadIndexes) LookupWebsiteCandidates(hash uint64) []WebsiteHashEntry {
	if ri == nil || hash == 0 || len(ri.WebsiteHashes) == 0 {
		return nil
	}
	entries := ri.WebsiteHashes
	n := len(entries)

	// Lower bound: first index with entries[i].Hash >= hash.
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if entries[mid].Hash < hash {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	start := lo
	if start >= n || entries[start].Hash != hash {
		return nil
	}

	// Upper bound: first index in [start, n) with entries[i].Hash > hash.
	lo, hi = start, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if entries[mid].Hash <= hash {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return entries[start:lo]
}
