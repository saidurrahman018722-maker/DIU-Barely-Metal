package search

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"barelymetal/internal/mathx"
	"barelymetal/internal/store"
)

const (
	HighDFThreshold = 4096
	HighDFTopK      = 100
	ScratchPoolSize = 4
	MinTextLimit    = 1
	MaxTextLimit    = 100
)

// TextSearchResult holds the ranked document IDs and the exact signed_sqrt of
// the sum of balances over the returned IDs ("0" if empty).
type TextSearchResult struct {
	IDs   []uint32
	Value string
}

// searchScratch holds reusable per-query working buffers stored in FTSIndex's
// bounded scratch pool. All slices are pointer-free (noscan).
type searchScratch struct {
	docGen      []uint16
	docTF       []uint16
	docMask     []uint8
	vocabGen    []uint16
	curDocGen   uint16
	curVocabGen uint16
	matchedDocs []uint32
	expandedBuf []uint32
}

func (sc *searchScratch) nextDocGen() uint16 {
	sc.curDocGen++
	if sc.curDocGen == 0 {
		clear(sc.docGen)
		sc.curDocGen = 1
	}
	return sc.curDocGen
}

func (sc *searchScratch) nextVocabGen() uint16 {
	sc.curVocabGen++
	if sc.curVocabGen == 0 {
		clear(sc.vocabGen)
		sc.curVocabGen = 1
	}
	return sc.curVocabGen
}

// FTSIndex is an immutable, pointer-free (noscan) CSR inverted index with
// Zipfian top-100 impact slices, fuzzy expansion index, and bounded scratch pool.
type FTSIndex struct {
	docCount uint32
	maxDocID uint32

	vs    vocabStore
	fuzzy fuzzyIndex

	// CSR postings: each entry packs (id << 8) | uint32(tf), tf in [1, 255],
	// sorted strictly by id ASC within each token slice.
	postOffsets []uint32
	postings    []uint32

	// High-DF Zipfian top-100 impact slices:
	// topIndex[tokID] == -1 if df < HighDFThreshold, else index into topOffsets.
	// Each top slice stores up to HighDFTopK postings pre-sorted by (tf DESC, id ASC).
	topIndex    []int32
	topOffsets  []uint32
	topPostings []uint32

	scratchPool chan *searchScratch
}

func newEmptyFTSIndex() *FTSIndex {
	pool := make(chan *searchScratch, ScratchPoolSize)
	for i := 0; i < ScratchPoolSize; i++ {
		pool <- &searchScratch{}
	}
	return &FTSIndex{
		vs:          newVocabStore(),
		scratchPool: pool,
	}
}

func (idx *FTSIndex) acquireScratch() *searchScratch {
	return <-idx.scratchPool
}

func (idx *FTSIndex) releaseScratch(sc *searchScratch) {
	idx.scratchPool <- sc
}

func (idx *FTSIndex) tokenPostings(tokID uint32) []uint32 {
	start := idx.postOffsets[tokID]
	end := idx.postOffsets[tokID+1]
	return idx.postings[start:end]
}

var errStopPass2 = errors.New("search: stop pass 2")

// BuildFTSIndex builds an immutable FTSIndex from s using a 2-pass WAL stream
// so peak build memory equals final index memory (no 2x temporary posting buffers).
func BuildFTSIndex(s *store.Store) (*FTSIndex, error) {
	if s == nil || s.Count() == 0 {
		return newEmptyFTSIndex(), nil
	}

	for attempt := 0; attempt < 4; attempt++ {
		if s.Count() == 0 {
			return newEmptyFTSIndex(), nil
		}

		vs := newVocabStore()
		docFreq := make([]uint32, 0, 4096)
		tokBuf := make([]byte, 0, 256)
		docTokIDs := make([]uint32, 0, 64)

		var docCount uint32
		var maxDocID uint32

		// Pass 1: intern vocabulary and compute exact document frequency per token.
		err := s.ForEachUserRecord(func(id uint32, binPayload []byte) error {
			fullName, bio, occupation, company, ok := ExtractWALTextFields(binPayload)
			if !ok {
				return nil
			}
			docCount++
			if id > maxDocID {
				maxDocID = id
			}

			docTokIDs = docTokIDs[:0]
			addTok := func(tok []byte) {
				tid := vs.intern(tok)
				docTokIDs = append(docTokIDs, tid)
			}
			ForEachToken(fullName, tokBuf, addTok)
			ForEachToken(bio, tokBuf, addTok)
			ForEachToken(occupation, tokBuf, addTok)
			ForEachToken(company, tokBuf, addTok)

			if len(docTokIDs) == 0 {
				return nil
			}
			if need := vs.count(); len(docFreq) < need {
				if cap(docFreq) < need {
					newCap := cap(docFreq) * 2
					if newCap < need {
						newCap = need
					}
					grown := make([]uint32, need, newCap)
					copy(grown, docFreq)
					docFreq = grown
				} else {
					docFreq = docFreq[:need]
				}
			}

			slices.Sort(docTokIDs)
			prev := docTokIDs[0]
			docFreq[prev]++
			for _, tid := range docTokIDs[1:] {
				if tid != prev {
					docFreq[tid]++
					prev = tid
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}

		vocabCount := vs.count()
		if docCount == 0 || vocabCount == 0 {
			return newEmptyFTSIndex(), nil
		}

		// Build exact CSR prefix sums and allocate final postings array once.
		postOffsets := make([]uint32, vocabCount+1)
		var totalPostings uint64
		for i := 0; i < vocabCount; i++ {
			postOffsets[i] = uint32(totalPostings)
			totalPostings += uint64(docFreq[i])
		}
		postOffsets[vocabCount] = uint32(totalPostings)

		postings := make([]uint32, totalPostings)
		cursor := make([]uint32, vocabCount)
		copy(cursor, postOffsets[:vocabCount])

		// Pass 2: stream WAL again, count per-doc TF across all 4 fields, and
		// scatter (id << 8) | uint32(tf) directly into final postings.
		var pass2Docs uint32
		err = s.ForEachUserRecord(func(id uint32, binPayload []byte) error {
			if pass2Docs == docCount {
				return errStopPass2
			}
			fullName, bio, occupation, company, ok := ExtractWALTextFields(binPayload)
			if !ok {
				return nil
			}
			pass2Docs++

			docTokIDs = docTokIDs[:0]
			lookupTok := func(tok []byte) {
				if tid, found := vs.lookup(tok); found {
					docTokIDs = append(docTokIDs, tid)
				}
			}
			ForEachToken(fullName, tokBuf, lookupTok)
			ForEachToken(bio, tokBuf, lookupTok)
			ForEachToken(occupation, tokBuf, lookupTok)
			ForEachToken(company, tokBuf, lookupTok)

			if len(docTokIDs) == 0 {
				return nil
			}

			slices.Sort(docTokIDs)
			for i := 0; i < len(docTokIDs); {
				tid := docTokIDs[i]
				j := i + 1
				for j < len(docTokIDs) && docTokIDs[j] == tid {
					j++
				}
				tf := j - i
				if tf > 255 {
					tf = 255
				}
				pos := cursor[tid]
				if pos < postOffsets[tid+1] {
					postings[pos] = (id << 8) | uint32(tf)
					cursor[tid] = pos + 1
				}
				i = j
			}
			return nil
		})
		if err != nil && !errors.Is(err, errStopPass2) {
			return nil, err
		}
		// If a concurrent Flush() truncated the WAL between Pass 1 and Pass 2, retry.
		if pass2Docs != docCount {
			continue
		}

		// Sort each token's posting list strictly by id ASC.
		for tid := 0; tid < vocabCount; tid++ {
			start := postOffsets[tid]
			end := postOffsets[tid+1]
			if end-start > 1 {
				slices.Sort(postings[start:end])
			}
		}

		// Build High-DF Zipfian top-100 impact slices pre-sorted by (tf DESC, id ASC).
		topIndex := make([]int32, vocabCount)
		numHighDF := 0
		for tid := 0; tid < vocabCount; tid++ {
			if postOffsets[tid+1]-postOffsets[tid] >= HighDFThreshold {
				topIndex[tid] = int32(numHighDF)
				numHighDF++
			} else {
				topIndex[tid] = -1
			}
		}

		var topOffsets []uint32
		var topPostings []uint32
		if numHighDF > 0 {
			topOffsets = make([]uint32, numHighDF+1)
			topPostings = make([]uint32, 0, numHighDF*HighDFTopK)
			heapBuf := make([]scoredDoc, 0, HighDFTopK)
			for tid := 0; tid < vocabCount; tid++ {
				tIdx := topIndex[tid]
				if tIdx < 0 {
					continue
				}
				topOffsets[tIdx] = uint32(len(topPostings))
				pSlice := postings[postOffsets[tid]:postOffsets[tid+1]]
				heapBuf = topKFromPostings(pSlice, HighDFTopK, heapBuf[:0])
				for _, sd := range heapBuf {
					topPostings = append(topPostings, (sd.id<<8)|uint32(sd.tf))
				}
			}
			topOffsets[numHighDF] = uint32(len(topPostings))
		}

		idx := &FTSIndex{
			docCount:    docCount,
			maxDocID:    maxDocID,
			vs:          vs,
			fuzzy:       buildFuzzyIndex(&vs),
			postOffsets: postOffsets,
			postings:    postings,
			topIndex:    topIndex,
			topOffsets:  topOffsets,
			topPostings: topPostings,
			scratchPool: make(chan *searchScratch, ScratchPoolSize),
		}

		scratchSize := int(maxDocID) + 1
		for i := 0; i < ScratchPoolSize; i++ {
			idx.scratchPool <- &searchScratch{
				docGen:      make([]uint16, scratchSize),
				docTF:       make([]uint16, scratchSize),
				docMask:     make([]uint8, scratchSize),
				vocabGen:    make([]uint16, vocabCount),
				matchedDocs: make([]uint32, 0, 256),
				expandedBuf: make([]uint32, 0, 64),
			}
		}

		return idx, nil
	}

	return newEmptyFTSIndex(), nil
}

// FTSEngine wraps *store.Store and automatically keeps its immutable *FTSIndex
// synchronized with store writes and Flush() via *store.ReadIndexes pointer identity.
type FTSEngine struct {
	store   *store.Store
	lastRI  atomic.Pointer[store.ReadIndexes]
	idx     atomic.Pointer[FTSIndex]
	buildMu sync.Mutex
}

// NewFTSEngine builds the initial FTSIndex for s's current ReadIndexes snapshot.
func NewFTSEngine(s *store.Store) (*FTSEngine, error) {
	ri := s.ReadIndexes()
	idx, err := BuildFTSIndex(s)
	if err != nil {
		return nil, err
	}
	e := &FTSEngine{store: s}
	e.idx.Store(idx)
	e.lastRI.Store(ri)
	return e, nil
}

// CurrentIndex returns the up-to-date immutable *FTSIndex, lazily rebuilding it
// whenever writes or Flush() have advanced s.ReadIndexes().
func (e *FTSEngine) CurrentIndex() (*FTSIndex, error) {
	ri := e.store.ReadIndexes()
	if e.lastRI.Load() == ri {
		if idx := e.idx.Load(); idx != nil {
			return idx, nil
		}
	}

	e.buildMu.Lock()
	defer e.buildMu.Unlock()

	ri = e.store.ReadIndexes()
	if e.lastRI.Load() == ri {
		if idx := e.idx.Load(); idx != nil {
			return idx, nil
		}
	}

	idx, err := BuildFTSIndex(e.store)
	if err != nil {
		return nil, err
	}
	e.idx.Store(idx)
	e.lastRI.Store(ri)
	return idx, nil
}

// VocabCount returns the number of distinct indexed tokens in the current index.
func (e *FTSEngine) VocabCount() int {
	idx, err := e.CurrentIndex()
	if err != nil || idx == nil {
		return 0
	}
	return idx.vs.count()
}

type scoredDoc struct {
	id uint32
	tf uint16
}

// scoredDocWorse returns true if a ranks strictly worse than b under (tf DESC, id ASC).
// Used as the min-heap comparator so h[0] is always the worst element in the top-K heap.
func scoredDocWorse(a, b scoredDoc) bool {
	if a.tf != b.tf {
		return a.tf < b.tf
	}
	return a.id > b.id
}

func heapSiftUp(h []scoredDoc, i int) {
	for i > 0 {
		parent := (i - 1) >> 1
		if !scoredDocWorse(h[i], h[parent]) {
			break
		}
		h[i], h[parent] = h[parent], h[i]
		i = parent
	}
}

func heapSiftDown(h []scoredDoc, i int) {
	n := len(h)
	for {
		left := (i << 1) + 1
		if left >= n {
			break
		}
		smallest := left
		if right := left + 1; right < n && scoredDocWorse(h[right], h[left]) {
			smallest = right
		}
		if !scoredDocWorse(h[smallest], h[i]) {
			break
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
}

func heapPushTopK(h []scoredDoc, cand scoredDoc, limit int) []scoredDoc {
	if len(h) < limit {
		h = append(h, cand)
		heapSiftUp(h, len(h)-1)
		return h
	}
	if scoredDocWorse(h[0], cand) {
		h[0] = cand
		heapSiftDown(h, 0)
	}
	return h
}

func sortScoredDocsDesc(h []scoredDoc) {
	slices.SortFunc(h, func(a, b scoredDoc) int {
		if a.tf != b.tf {
			if a.tf > b.tf {
				return -1
			}
			return 1
		}
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
}

func topKFromPostings(posts []uint32, limit int, h []scoredDoc) []scoredDoc {
	h = h[:0]
	for _, p := range posts {
		cand := scoredDoc{id: p >> 8, tf: uint16(p & 0xFF)}
		h = heapPushTopK(h, cand, limit)
	}
	sortScoredDocsDesc(h)
	return h
}

func binarySearchPosting(posts []uint32, targetID uint32) (uint16, bool) {
	lo, hi := 0, len(posts)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		midID := posts[mid] >> 8
		if midID < targetID {
			lo = mid + 1
		} else if midID > targetID {
			hi = mid
		} else {
			return uint16(posts[mid] & 0xFF), true
		}
	}
	return 0, false
}

type queryExpansion struct {
	start int
	end   int
	estDF uint64
}

type uniqueVocabTok struct {
	tokID   uint32
	df      uint32
	inSeed  bool
	mask8   uint8
	bigBits []uint64
}

// expandQuery expands all distinct query tokens into sc.expandedBuf and returns
// per-query-token spans sorted by estimated posting count ascending.
// Returns (nil, false) if any query token expands to zero vocabulary entries.
func (idx *FTSIndex) expandQuery(sc *searchScratch, qToks [][]byte, fuzzy int) ([]queryExpansion, bool) {
	k := len(qToks)
	exps := make([]queryExpansion, k)
	sc.expandedBuf = sc.expandedBuf[:0]

	for i, qt := range qToks {
		start := len(sc.expandedBuf)
		if fuzzy == 0 {
			if tid, ok := idx.vs.lookup(qt); ok {
				sc.expandedBuf = append(sc.expandedBuf, tid)
			}
		} else {
			vGen := sc.nextVocabGen()
			sc.expandedBuf = idx.fuzzy.expandToken(&idx.vs, qt, fuzzy, sc.vocabGen, vGen, sc.expandedBuf)
		}
		end := len(sc.expandedBuf)
		if start == end {
			return nil, false
		}
		var est uint64
		for _, tid := range sc.expandedBuf[start:end] {
			est += uint64(idx.postOffsets[tid+1] - idx.postOffsets[tid])
		}
		exps[i] = queryExpansion{start: start, end: end, estDF: est}
	}

	if k > 1 {
		slices.SortFunc(exps, func(a, b queryExpansion) int {
			if a.estDF < b.estDF {
				return -1
			}
			if a.estDF > b.estDF {
				return 1
			}
			return 0
		})
	}
	return exps, true
}

// buildUniqueVocab deduplicates U = union_i V_i and records all query indices i
// satisfied by each unique vocab token so its TF is counted at most once per doc.
func (idx *FTSIndex) buildUniqueVocab(sc *searchScratch, exps []queryExpansion, fuzzy int) []uniqueVocabTok {
	k := len(exps)
	words := 0
	if k > 8 {
		words = (k + 63) / 64
	}

	// Fast path for exact queries (fuzzy == 0): TokenizeDistinct already guarantees
	// all query tokens are distinct, so all exact vocab IDs are distinct.
	if fuzzy == 0 {
		u := make([]uniqueVocabTok, k)
		for qi, exp := range exps {
			tid := sc.expandedBuf[exp.start]
			df := idx.postOffsets[tid+1] - idx.postOffsets[tid]
			ut := uniqueVocabTok{
				tokID:  tid,
				df:     df,
				inSeed: qi == 0,
			}
			if k <= 8 {
				ut.mask8 = uint8(1) << uint(qi)
			} else {
				bits := make([]uint64, words)
				bits[qi>>6] = uint64(1) << uint(qi&63)
				ut.bigBits = bits
			}
			u[qi] = ut
		}
		return u
	}

	totalExpanded := len(sc.expandedBuf)
	u := make([]uniqueVocabTok, 0, totalExpanded)
	var tokToIdx map[uint32]int
	if totalExpanded > 32 {
		tokToIdx = make(map[uint32]int, totalExpanded)
	}

	for qi, exp := range exps {
		isSeed := qi == 0
		for _, tid := range sc.expandedBuf[exp.start:exp.end] {
			foundIdx := -1
			if tokToIdx != nil {
				if pos, ok := tokToIdx[tid]; ok {
					foundIdx = pos
				}
			} else {
				for j := range u {
					if u[j].tokID == tid {
						foundIdx = j
						break
					}
				}
			}

			if foundIdx >= 0 {
				if isSeed {
					u[foundIdx].inSeed = true
				}
				if k <= 8 {
					u[foundIdx].mask8 |= uint8(1) << uint(qi)
				} else {
					u[foundIdx].bigBits[qi>>6] |= uint64(1) << uint(qi&63)
				}
				continue
			}

			ut := uniqueVocabTok{
				tokID:  tid,
				df:     idx.postOffsets[tid+1] - idx.postOffsets[tid],
				inSeed: isSeed,
			}
			if k <= 8 {
				ut.mask8 = uint8(1) << uint(qi)
			} else {
				bits := make([]uint64, words)
				bits[qi>>6] = uint64(1) << uint(qi&63)
				ut.bigBits = bits
			}
			if tokToIdx != nil {
				tokToIdx[tid] = len(u)
			}
			u = append(u, ut)
		}
	}

	return u
}

// executeGeneralMatch evaluates a multi-token or fuzzy query against idx, leaving
// the exact matched doc IDs in sc.matchedDocs and their deduplicated TF sums in sc.docTF.
func (idx *FTSIndex) executeGeneralMatch(sc *searchScratch, exps []queryExpansion, fuzzy int) []uint32 {
	k := len(exps)
	u := idx.buildUniqueVocab(sc, exps, fuzzy)
	curGen := sc.nextDocGen()
	sc.matchedDocs = sc.matchedDocs[:0]

	if k <= 8 {
		// Phase 1: seed matchedDocs from all unique vocab tokens in the rarest query token V_0.
		for i := range u {
			if !u[i].inSeed {
				continue
			}
			mask := u[i].mask8
			posts := idx.tokenPostings(u[i].tokID)
			for _, p := range posts {
				id := p >> 8
				tf := uint16(p & 0xFF)
				if sc.docGen[id] != curGen {
					sc.docGen[id] = curGen
					sc.docTF[id] = tf
					sc.docMask[id] = mask
					sc.matchedDocs = append(sc.matchedDocs, id)
				} else {
					sc.docTF[id] += tf
					sc.docMask[id] |= mask
				}
			}
		}

		if len(sc.matchedDocs) == 0 {
			return nil
		}

		// Phase 2: intersect remaining unique vocab tokens U \ V_0.
		for i := range u {
			if u[i].inSeed {
				continue
			}
			mask := u[i].mask8
			posts := idx.tokenPostings(u[i].tokID)
			if len(sc.matchedDocs)*12 < len(posts) {
				for _, id := range sc.matchedDocs {
					if tf, ok := binarySearchPosting(posts, id); ok {
						sc.docTF[id] += tf
						sc.docMask[id] |= mask
					}
				}
			} else {
				for _, p := range posts {
					id := p >> 8
					if sc.docGen[id] == curGen {
						sc.docTF[id] += uint16(p & 0xFF)
						sc.docMask[id] |= mask
					}
				}
			}
		}

		// Phase 3: filter matchedDocs to those satisfying all k query tokens.
		fullMask := uint8((1 << uint(k)) - 1)
		n := 0
		for _, id := range sc.matchedDocs {
			if sc.docMask[id] == fullMask {
				sc.matchedDocs[n] = id
				n++
			}
		}
		sc.matchedDocs = sc.matchedDocs[:n]
		return sc.matchedDocs
	}

	// Arbitrary k > 8 path: exact per-doc bitset over all k query tokens.
	words := (k + 63) / 64
	docIdx := make(map[uint32]int, min(int(exps[0].estDF), int(idx.docCount)))
	bigMask := make([]uint64, 0, min(int(exps[0].estDF), int(idx.docCount))*words)

	// Phase 1: seed from V_0.
	for i := range u {
		if !u[i].inSeed {
			continue
		}
		bits := u[i].bigBits
		posts := idx.tokenPostings(u[i].tokID)
		for _, p := range posts {
			id := p >> 8
			tf := uint16(p & 0xFF)
			if sc.docGen[id] != curGen {
				sc.docGen[id] = curGen
				sc.docTF[id] = tf
				slot := len(sc.matchedDocs)
				sc.matchedDocs = append(sc.matchedDocs, id)
				docIdx[id] = slot
				bigMask = append(bigMask, bits...)
			} else {
				sc.docTF[id] += tf
				base := docIdx[id] * words
				for w := 0; w < words; w++ {
					bigMask[base+w] |= bits[w]
				}
			}
		}
	}

	if len(sc.matchedDocs) == 0 {
		return nil
	}

	// Phase 2: intersect U \ V_0.
	for i := range u {
		if u[i].inSeed {
			continue
		}
		bits := u[i].bigBits
		posts := idx.tokenPostings(u[i].tokID)
		if len(sc.matchedDocs)*12 < len(posts) {
			for slot, id := range sc.matchedDocs {
				if tf, ok := binarySearchPosting(posts, id); ok {
					sc.docTF[id] += tf
					base := slot * words
					for w := 0; w < words; w++ {
						bigMask[base+w] |= bits[w]
					}
				}
			}
		} else {
			for _, p := range posts {
				id := p >> 8
				if sc.docGen[id] == curGen {
					sc.docTF[id] += uint16(p & 0xFF)
					base := docIdx[id] * words
					for w := 0; w < words; w++ {
						bigMask[base+w] |= bits[w]
					}
				}
			}
		}
	}

	// Phase 3: filter to docs with all k bits set.
	fullWords := make([]uint64, words)
	for w := 0; w < words-1; w++ {
		fullWords[w] = ^uint64(0)
	}
	if rem := uint(k % 64); rem == 0 {
		fullWords[words-1] = ^uint64(0)
	} else {
		fullWords[words-1] = (uint64(1) << rem) - 1
	}

	n := 0
	for slot, id := range sc.matchedDocs {
		base := slot * words
		allSet := true
		for w := 0; w < words; w++ {
			if bigMask[base+w] != fullWords[w] {
				allSet = false
				break
			}
		}
		if allSet {
			sc.matchedDocs[n] = id
			n++
		}
	}
	sc.matchedDocs = sc.matchedDocs[:n]
	return sc.matchedDocs
}

// SearchText executes a full-text search returning up to limit user IDs ranked
// by (total TF DESC, id ASC) and the exact signed_sqrt of the balance sum over
// the returned IDs ("0" if no matches).
func (e *FTSEngine) SearchText(q []byte, limit int, fuzzy int) (TextSearchResult, error) {
	if fuzzy < 0 || fuzzy > 2 {
		return TextSearchResult{}, ErrInvalidFuzzy
	}
	if limit < MinTextLimit || limit > MaxTextLimit {
		return TextSearchResult{}, ErrInvalidLimit
	}

	qToks, err := TokenizeDistinct(q)
	if err != nil {
		return TextSearchResult{}, err
	}

	idx, err := e.CurrentIndex()
	if err != nil {
		return TextSearchResult{}, err
	}
	if idx.docCount == 0 || idx.vs.count() == 0 {
		return TextSearchResult{Value: "0"}, nil
	}

	// Fast path for single-token exact query without acquiring scratch pool.
	if len(qToks) == 1 && fuzzy == 0 {
		tid, ok := idx.vs.lookup(qToks[0])
		if !ok {
			return TextSearchResult{Value: "0"}, nil
		}
		return e.searchSingleToken(idx, tid, limit), nil
	}

	sc := idx.acquireScratch()
	defer idx.releaseScratch(sc)

	exps, ok := idx.expandQuery(sc, qToks, fuzzy)
	if !ok {
		return TextSearchResult{Value: "0"}, nil
	}

	// Single-token single-expansion fast path (also handles fuzzy queries that match 1 vocab token).
	if len(exps) == 1 && exps[0].end-exps[0].start == 1 {
		tid := sc.expandedBuf[exps[0].start]
		return e.searchSingleToken(idx, tid, limit), nil
	}

	matched := idx.executeGeneralMatch(sc, exps, fuzzy)
	if len(matched) == 0 {
		return TextSearchResult{Value: "0"}, nil
	}

	// Rank matched docs by (docTF DESC, id ASC) via min-heap of size limit.
	h := make([]scoredDoc, 0, min(limit, len(matched)))
	for _, id := range matched {
		h = heapPushTopK(h, scoredDoc{id: id, tf: sc.docTF[id]}, limit)
	}
	sortScoredDocsDesc(h)

	ids := make([]uint32, len(h))
	bal := e.store.ColumnBalance()
	var sum mathx.Int192
	for i, sd := range h {
		ids[i] = sd.id
		sum = sum.AddInt128(bal[sd.id])
	}
	return TextSearchResult{
		IDs:   ids,
		Value: sum.SignedSqrt(),
	}, nil
}

func (e *FTSEngine) searchSingleToken(idx *FTSIndex, tid uint32, limit int) TextSearchResult {
	bal := e.store.ColumnBalance()

	if tIdx := idx.topIndex[tid]; tIdx >= 0 && limit <= HighDFTopK {
		tStart := idx.topOffsets[tIdx]
		tEnd := idx.topOffsets[tIdx+1]
		topPosts := idx.topPostings[tStart:tEnd]
		take := min(limit, len(topPosts))
		if take == 0 {
			return TextSearchResult{Value: "0"}
		}
		ids := make([]uint32, take)
		var sum mathx.Int192
		for i := 0; i < take; i++ {
			id := topPosts[i] >> 8
			ids[i] = id
			sum = sum.AddInt128(bal[id])
		}
		return TextSearchResult{
			IDs:   ids,
			Value: sum.SignedSqrt(),
		}
	}

	posts := idx.tokenPostings(tid)
	if len(posts) == 0 {
		return TextSearchResult{Value: "0"}
	}
	h := topKFromPostings(posts, limit, make([]scoredDoc, 0, min(limit, len(posts))))
	ids := make([]uint32, len(h))
	var sum mathx.Int192
	for i, sd := range h {
		ids[i] = sd.id
		sum = sum.AddInt128(bal[sd.id])
	}
	return TextSearchResult{
		IDs:   ids,
		Value: sum.SignedSqrt(),
	}
}

// MatchDocIDs appends all user IDs matching q at fuzzy distance to dst, sorted
// strictly by id ASC (for Segment 6 /search/query?text=...&fuzzy=...).
func (e *FTSEngine) MatchDocIDs(q []byte, fuzzy int, dst []uint32) ([]uint32, error) {
	if fuzzy < 0 || fuzzy > 2 {
		return dst, ErrInvalidFuzzy
	}

	qToks, err := TokenizeDistinct(q)
	if err != nil {
		return dst, err
	}

	idx, err := e.CurrentIndex()
	if err != nil {
		return dst, err
	}
	if idx.docCount == 0 || idx.vs.count() == 0 {
		return dst, nil
	}

	// Single-token exact fast path: postings are already sorted strictly id ASC.
	if len(qToks) == 1 && fuzzy == 0 {
		tid, ok := idx.vs.lookup(qToks[0])
		if !ok {
			return dst, nil
		}
		posts := idx.tokenPostings(tid)
		dst = slices.Grow(dst, len(posts))
		for _, p := range posts {
			dst = append(dst, p>>8)
		}
		return dst, nil
	}

	sc := idx.acquireScratch()
	defer idx.releaseScratch(sc)

	exps, ok := idx.expandQuery(sc, qToks, fuzzy)
	if !ok {
		return dst, nil
	}

	// Single-token single-expansion fast path: postings are already sorted id ASC.
	if len(exps) == 1 && exps[0].end-exps[0].start == 1 {
		posts := idx.tokenPostings(sc.expandedBuf[exps[0].start])
		dst = slices.Grow(dst, len(posts))
		for _, p := range posts {
			dst = append(dst, p>>8)
		}
		return dst, nil
	}

	matched := idx.executeGeneralMatch(sc, exps, fuzzy)
	if len(matched) == 0 {
		return dst, nil
	}

	slices.Sort(matched)
	dst = append(dst, matched...)
	return dst, nil
}
