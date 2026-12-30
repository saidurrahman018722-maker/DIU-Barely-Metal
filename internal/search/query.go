package search

import (
	"bytes"
	"slices"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
	"barelymetal/internal/store"
	"barelymetal/internal/validate"
)

const (
	streamMaxNeed         = 256
	streamSelectivityMult = 16
	heapMaxNeed           = 512
	singleUserTextCutoff  = 64
)

// QueryEngine executes structured, full-text, and hybrid /search/query requests
// over an immutable store.ReadIndexes snapshot and FTSEngine.
type QueryEngine struct {
	store *store.Store
	fts   *FTSEngine
}

// NewQueryEngine constructs a QueryEngine backed by s and fts.
func NewQueryEngine(s *store.Store, fts *FTSEngine) *QueryEngine {
	return &QueryEngine{
		store: s,
		fts:   fts,
	}
}

// ExecuteRaw parses rawQuery using ParseDynamicQuery and executes it.
func (qe *QueryEngine) ExecuteRaw(rawQuery []byte) (QueryResult, error) {
	q, err := ParseDynamicQuery(rawQuery)
	if err != nil {
		return QueryResult{}, err
	}
	return qe.Execute(&q)
}

func emptyQueryResult(q *DynamicQuery) QueryResult {
	res := QueryResult{
		Select:       q.Select,
		HasAggregate: q.AggregateSignedSqrt,
	}
	if q.AggregateSignedSqrt {
		res.Value = "0"
	}
	return res
}

type driverKind uint8

const (
	driverAll driverKind = iota
	driverSlice
	driverAgeCSR
	driverWebEntries
	driverTextIDs
)

type queryPlan struct {
	s  *store.Store
	ri *store.ReadIndexes
	q  *DynamicQuery

	// Column references cached for O(1) predicate evaluation & comparison.
	idToSlot    []uint32
	ageCol      []uint8
	signupCol   []uint32
	activeCol   []uint32
	balCol      []mathx.Int128
	deviceCol   []uint8
	statusCol   []uint8
	countryCol  []uint16
	currencyCol []uint16
	languageCol []uint16
	timezoneCol []uint16
	cityRawCol  []uint32
	cityCICol   []uint32
	occCICol    []uint32
	compCICol   []uint32

	// Resolved filter IDs & bounds.
	countryID  uint16
	currencyID uint16
	languageID uint16
	timezoneID uint16
	cityCI     uint32
	occCI      uint32
	compCI     uint32

	webHash    uint64
	webEntries []store.WebsiteHashEntry

	hasAge bool
	minAge uint8
	maxAge uint8

	hasBal bool
	minBal mathx.Int128
	maxBal mathx.Int128

	hasSignup  bool
	signupFrom uint32
	signupTo   uint32
	signupSlice []uint32

	hasActive   bool
	activeFrom  uint32
	activeTo    uint32
	activeSlice []uint32

	balSlice    []uint32
	prefixSlice []uint32

	// Text matching state.
	qToks             [][]byte
	maxDists          []int
	textIDs           []uint32
	useTextBinSearch  bool
	useSingleUserText bool
	tokBuf            [128]byte
	rawUser           model.UserRaw
}

// Execute runs a parsed DynamicQuery using the cost-based query planner:
//   - Zero-match short-circuiting & O(1) unfiltered count
//   - Strategy 1: O(1) point-lookup fast path (filter_email / filter_referral)
//   - Strategy 2: Early-terminating sort-order streaming (exact tie-break id ASC)
//   - Strategy 3: Lowest-cardinality driver + O(1) columnar predicates + exact Top-K
func (qe *QueryEngine) Execute(q *DynamicQuery) (QueryResult, error) {
	if q == nil {
		return QueryResult{}, ErrInvalidParam
	}

	// Defensive validation for direct programmatic Execute callers.
	if q.Fuzzy < 0 || q.Fuzzy > 2 {
		return QueryResult{}, ErrInvalidFuzzy
	}
	if q.Fuzzy != 0 && !q.HasText {
		return QueryResult{}, ErrFuzzyWithoutText
	}
	if q.AggregateSignedSqrt && q.Select == SelectCount {
		return QueryResult{}, ErrAggregateWithCount
	}
	if q.Limit < MinQueryLimit || q.Limit > MaxQueryLimit {
		return QueryResult{}, ErrInvalidLimit
	}
	if q.Offset < 0 || q.Offset > MaxQueryOffset {
		return QueryResult{}, ErrInvalidParam
	}

	var qToks [][]byte
	var maxDists []int
	if q.HasText {
		var err error
		qToks, err = TokenizeDistinct(q.Text)
		if err != nil {
			return QueryResult{}, err
		}
		maxDists = make([]int, len(qToks))
		for i, qt := range qToks {
			maxDists[i] = FuzzyMaxDist(q.Fuzzy, len(qt))
		}
	}

	if qe == nil || qe.store == nil {
		return emptyQueryResult(q), nil
	}

	s := qe.store
	ri := s.ReadIndexes()
	if ri == nil || ri.UserCount == 0 {
		return emptyQueryResult(q), nil
	}

	// Check inverted ranges immediately before any index lookups.
	hasAge := q.HasMinAge || q.HasMaxAge
	minAge := uint8(validate.MinAge)
	maxAge := uint8(validate.MaxAge)
	if q.HasMinAge {
		minAge = q.MinAge
	}
	if q.HasMaxAge {
		maxAge = q.MaxAge
	}
	if hasAge && minAge > maxAge {
		return emptyQueryResult(q), nil
	}

	hasBal := q.HasMinBalance || q.HasMaxBalance
	minBal := mathx.MinInt128
	maxBal := mathx.MaxInt128
	if q.HasMinBalance {
		minBal = q.MinBalance
	}
	if q.HasMaxBalance {
		maxBal = q.MaxBalance
	}
	if hasBal && minBal.Cmp(maxBal) > 0 {
		return emptyQueryResult(q), nil
	}

	hasSignup := q.HasEpochFrom || q.HasEpochTo
	signupFrom := uint32(0)
	signupTo := uint32(validate.MaxEpoch + 1)
	if q.HasEpochFrom {
		signupFrom = q.EpochFrom
	}
	if q.HasEpochTo {
		signupTo = q.EpochTo
	}
	if hasSignup && signupFrom >= signupTo {
		return emptyQueryResult(q), nil
	}

	hasActive := q.HasActiveFrom || q.HasActiveTo
	activeFrom := uint32(0)
	activeTo := uint32(validate.MaxEpoch + 1)
	if q.HasActiveFrom {
		activeFrom = q.ActiveFrom
	}
	if q.HasActiveTo {
		activeTo = q.ActiveTo
	}
	if hasActive && activeFrom >= activeTo {
		return emptyQueryResult(q), nil
	}

	p := queryPlan{
		s:           s,
		ri:          ri,
		q:           q,
		idToSlot:    s.ColumnIDToSlot(),
		ageCol:      s.ColumnAge(),
		signupCol:   s.ColumnSignupEpoch(),
		activeCol:   s.ColumnLastActiveEpoch(),
		balCol:      s.ColumnBalance(),
		deviceCol:   s.ColumnDeviceType(),
		statusCol:   s.ColumnAccountStatus(),
		countryCol:  s.ColumnCountry(),
		currencyCol: s.ColumnCurrency(),
		languageCol: s.ColumnLanguage(),
		timezoneCol: s.ColumnTimezone(),
		cityRawCol:  s.ColumnCityRaw(),
		cityCICol:   s.ColumnCityCI(),
		occCICol:    s.ColumnOccupationCI(),
		compCICol:   s.ColumnCompanyCI(),
		hasAge:      hasAge,
		minAge:      minAge,
		maxAge:      maxAge,
		hasBal:      hasBal,
		minBal:      minBal,
		maxBal:      maxBal,
		hasSignup:   hasSignup,
		signupFrom:  signupFrom,
		signupTo:    signupTo,
		hasActive:   hasActive,
		activeFrom:  activeFrom,
		activeTo:    activeTo,
		qToks:       qToks,
		maxDists:    maxDists,
	}

	// Track active filters and smallest non-text candidate set.
	activeNonTextFilters := 0
	bestKind := driverAll
	bestCount := int(ri.UserCount)
	var bestSlice []uint32
	bestSortedByID := false

	considerSlice := func(sl []uint32, sortedByID bool) {
		if bestKind == driverAll || len(sl) < bestCount {
			bestKind = driverSlice
			bestCount = len(sl)
			bestSlice = sl
			bestSortedByID = sortedByID
		}
	}

	// Unique point lookups (Strategy 1).
	var pointID uint32
	hasPoint := false
	if q.HasEmail {
		id, ok := s.LookupEmailCI(q.FilterEmail)
		if !ok {
			return emptyQueryResult(q), nil
		}
		pointID = id
		hasPoint = true
	}
	if q.HasReferral {
		id, ok := s.LookupReferral(q.FilterReferral)
		if !ok {
			return emptyQueryResult(q), nil
		}
		if hasPoint && id != pointID {
			return emptyQueryResult(q), nil
		}
		pointID = id
		hasPoint = true
	}

	// Resolve categorical exact dicts.
	if q.HasCountry {
		activeNonTextFilters++
		cid, ok := s.CountryDict().LookupExact(q.FilterCountry)
		if !ok {
			return emptyQueryResult(q), nil
		}
		b := ri.CountryCSR.Bucket(cid)
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		p.countryID = uint16(cid)
		considerSlice(b, true)
	}
	if q.HasCurrency {
		activeNonTextFilters++
		cid, ok := s.CurrencyDict().LookupExact(q.FilterCurrency)
		if !ok {
			return emptyQueryResult(q), nil
		}
		b := ri.CurrencyCSR.Bucket(cid)
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		p.currencyID = uint16(cid)
		considerSlice(b, true)
	}
	if q.HasLanguage {
		activeNonTextFilters++
		cid, ok := s.LanguageDict().LookupExact(q.FilterLanguage)
		if !ok {
			return emptyQueryResult(q), nil
		}
		b := ri.LanguageCSR.Bucket(cid)
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		p.languageID = uint16(cid)
		considerSlice(b, true)
	}
	if q.HasTimezone {
		activeNonTextFilters++
		cid, ok := s.TimezoneDict().LookupExact(q.FilterTimezone)
		if !ok {
			return emptyQueryResult(q), nil
		}
		b := ri.TimezoneCSR.Bucket(cid)
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		p.timezoneID = uint16(cid)
		considerSlice(b, true)
	}

	// Resolve categorical case-insensitive dicts.
	if q.HasCity {
		activeNonTextFilters++
		cid, ok := s.CityDict().LookupCI(q.FilterCity)
		if !ok {
			return emptyQueryResult(q), nil
		}
		b := ri.CityCICSR.Bucket(cid)
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		p.cityCI = cid
		considerSlice(b, true)
	}
	if q.HasOccupation {
		activeNonTextFilters++
		cid, ok := s.OccupationDict().LookupCI(q.FilterOccupation)
		if !ok {
			return emptyQueryResult(q), nil
		}
		b := ri.OccupationCICSR.Bucket(cid)
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		p.occCI = cid
		considerSlice(b, true)
	}
	if q.HasCompany {
		activeNonTextFilters++
		cid, ok := s.CompanyDict().LookupCI(q.FilterCompany)
		if !ok {
			return emptyQueryResult(q), nil
		}
		b := ri.CompanyCICSR.Bucket(cid)
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		p.compCI = cid
		considerSlice(b, true)
	}

	// Resolve enum filters.
	if q.HasDevice {
		activeNonTextFilters++
		b := ri.DeviceCSR.Bucket(uint32(q.FilterDevice))
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		considerSlice(b, true)
	}
	if q.HasStatus {
		activeNonTextFilters++
		b := ri.StatusCSR.Bucket(uint32(q.FilterStatus))
		if len(b) == 0 {
			return emptyQueryResult(q), nil
		}
		considerSlice(b, true)
	}

	// Resolve website filter.
	if q.HasWebsite {
		activeNonTextFilters++
		h := s.HashWebsite(q.FilterWebsite)
		p.webHash = h
		if h == 0 {
			if len(ri.EmptyWebsiteIDs) == 0 {
				return emptyQueryResult(q), nil
			}
			considerSlice(ri.EmptyWebsiteIDs, true)
		} else {
			entries := ri.LookupWebsiteCandidates(h)
			if len(entries) == 0 {
				return emptyQueryResult(q), nil
			}
			p.webEntries = entries
			if bestKind == driverAll || len(entries) < bestCount {
				bestKind = driverWebEntries
				bestCount = len(entries)
				bestSlice = nil
				bestSortedByID = true
			}
		}
	}

	// Resolve prefix filter.
	if q.HasPrefix {
		activeNonTextFilters++
		sl := ri.PrefixRange(s, q.FilterPrefix)
		if len(sl) == 0 {
			return emptyQueryResult(q), nil
		}
		p.prefixSlice = sl
		considerSlice(sl, false)
	}

	// Resolve age range.
	if hasAge {
		activeNonTextFilters++
		ageCount := 0
		for a := uint32(minAge); a <= uint32(maxAge); a++ {
			ageCount += ri.AgeCSR.BucketLen(a)
		}
		if ageCount == 0 {
			return emptyQueryResult(q), nil
		}
		if bestKind == driverAll || ageCount < bestCount {
			bestKind = driverAgeCSR
			bestCount = ageCount
			bestSlice = nil
			bestSortedByID = false
		}
	}

	// Resolve balance range.
	if hasBal {
		activeNonTextFilters++
		sl := ri.BalanceRange(s, minBal, maxBal)
		if len(sl) == 0 {
			return emptyQueryResult(q), nil
		}
		p.balSlice = sl
		considerSlice(sl, false)
	}

	// Resolve half-open epoch ranges.
	if hasSignup {
		activeNonTextFilters++
		sl := ri.SignupEpochRange(s, signupFrom, signupTo)
		if len(sl) == 0 {
			return emptyQueryResult(q), nil
		}
		p.signupSlice = sl
		considerSlice(sl, false)
	}
	if hasActive {
		activeNonTextFilters++
		sl := ri.LastActiveRange(s, activeFrom, activeTo)
		if len(sl) == 0 {
			return emptyQueryResult(q), nil
		}
		p.activeSlice = sl
		considerSlice(sl, false)
	}

	// Strategy 1: O(1) Point-Lookup Fast Path (HasEmail || HasReferral).
	if hasPoint {
		if pointID == 0 || int(pointID) >= len(p.idToSlot) || p.idToSlot[pointID] == store.AbsentSlot {
			return emptyQueryResult(q), nil
		}
		if !p.matchColumnar(pointID) {
			return emptyQueryResult(q), nil
		}
		rawLoaded := false
		if q.HasWebsite && p.webHash != 0 {
			ok, err := s.GetUserRawByID(pointID, &p.rawUser)
			if err != nil {
				return QueryResult{}, err
			}
			if !ok || p.rawUser.Website != string(q.FilterWebsite) {
				return emptyQueryResult(q), nil
			}
			rawLoaded = true
		}
		if q.HasText {
			ok, err := p.textMatchSingleUser(pointID, rawLoaded)
			if err != nil {
				return QueryResult{}, err
			}
			if !ok {
				return emptyQueryResult(q), nil
			}
		}
		if q.Select == SelectCount {
			return QueryResult{Select: SelectCount, Count: 1}, nil
		}
		if q.Offset > 0 {
			return emptyQueryResult(q), nil
		}
		return p.finalizePage([]uint32{pointID}), nil
	}

	// O(1) zero-filter count fast path.
	if activeNonTextFilters == 0 && !q.HasText && q.Select == SelectCount {
		return QueryResult{Select: SelectCount, Count: ri.UserCount}, nil
	}

	need := q.Offset + q.Limit

	// Strategy 2: Early-Terminating Sort-Order Streaming.
	if q.Select != SelectCount && !q.HasText && need <= streamMaxNeed && bestCount > need*streamSelectivityMult {
		if res, handled, err := p.tryStreamSortOrder(need, bestKind, bestSlice, bestSortedByID); handled || err != nil {
			return res, err
		}
	}

	// Strategy 3: Lowest-Cardinality Driver + O(1) Columnar Predicates + Exact Top-K.
	if q.HasText {
		if qe.fts == nil || (bestKind != driverAll && bestCount <= singleUserTextCutoff) {
			p.useSingleUserText = true
		} else {
			textIDs, err := qe.fts.MatchDocIDs(q.Text, q.Fuzzy, nil)
			if err != nil {
				return QueryResult{}, err
			}
			if len(textIDs) == 0 {
				return emptyQueryResult(q), nil
			}
			if bestKind == driverAll || len(textIDs) < bestCount {
				bestKind = driverTextIDs
				bestCount = len(textIDs)
				bestSlice = textIDs
			} else {
				p.textIDs = textIDs
				p.useTextBinSearch = true
			}
		}
	}

	if bestKind == driverAll {
		bestSlice = ri.UsernameOrder
	}

	if q.Select == SelectCount {
		var total uint32
		err := p.forEachDriverCandidate(bestKind, bestSlice, func(id uint32) error {
			ok, err := p.matchCandidate(id)
			if err != nil {
				return err
			}
			if ok {
				total++
			}
			return nil
		})
		if err != nil {
			return QueryResult{}, err
		}
		return QueryResult{Select: SelectCount, Count: total}, nil
	}

	// SelectIDs / SelectFull: bounded worst-at-root heap when need <= 512, else collect + sort.
	if need <= heapMaxNeed {
		h := make([]uint32, 0, min(need, bestCount))
		err := p.forEachDriverCandidate(bestKind, bestSlice, func(id uint32) error {
			ok, err := p.matchCandidate(id)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			h = p.heapPushTopK(h, id, need)
			return nil
		})
		if err != nil {
			return QueryResult{}, err
		}
		if len(h) <= q.Offset {
			return emptyQueryResult(q), nil
		}
		slices.SortFunc(h, p.cmpIDs)
		end := min(len(h), need)
		page := make([]uint32, end-q.Offset)
		copy(page, h[q.Offset:end])
		return p.finalizePage(page), nil
	}

	matched := make([]uint32, 0, min(bestCount, 1024))
	err := p.forEachDriverCandidate(bestKind, bestSlice, func(id uint32) error {
		ok, err := p.matchCandidate(id)
		if err != nil {
			return err
		}
		if ok {
			matched = append(matched, id)
		}
		return nil
	})
	if err != nil {
		return QueryResult{}, err
	}
	if len(matched) <= q.Offset {
		return emptyQueryResult(q), nil
	}
	slices.SortFunc(matched, p.cmpIDs)
	end := min(len(matched), need)
	page := make([]uint32, end-q.Offset)
	copy(page, matched[q.Offset:end])
	return p.finalizePage(page), nil
}

func (p *queryPlan) forEachDriverCandidate(kind driverKind, sl []uint32, fn func(id uint32) error) error {
	switch kind {
	case driverAgeCSR:
		for a := uint32(p.minAge); a <= uint32(p.maxAge); a++ {
			for _, id := range p.ri.AgeCSR.Bucket(a) {
				if err := fn(id); err != nil {
					return err
				}
			}
		}
		return nil
	case driverWebEntries:
		for _, e := range p.webEntries {
			if err := fn(e.ID); err != nil {
				return err
			}
		}
		return nil
	default:
		for _, id := range sl {
			if err := fn(id); err != nil {
				return err
			}
		}
		return nil
	}
}

// matchColumnar evaluates all active O(1) columnar predicates for id.
func (p *queryPlan) matchColumnar(id uint32) bool {
	q := p.q
	if q.HasCountry && p.countryCol[id] != p.countryID {
		return false
	}
	if q.HasCity && p.cityCICol[id] != p.cityCI {
		return false
	}
	if q.HasCurrency && p.currencyCol[id] != p.currencyID {
		return false
	}
	if q.HasLanguage && p.languageCol[id] != p.languageID {
		return false
	}
	if q.HasTimezone && p.timezoneCol[id] != p.timezoneID {
		return false
	}
	if q.HasDevice && p.deviceCol[id] != q.FilterDevice {
		return false
	}
	if q.HasStatus && p.statusCol[id] != q.FilterStatus {
		return false
	}
	if q.HasOccupation && p.occCICol[id] != p.occCI {
		return false
	}
	if q.HasCompany && p.compCICol[id] != p.compCI {
		return false
	}
	if p.hasAge {
		a := p.ageCol[id]
		if a < p.minAge || a > p.maxAge {
			return false
		}
	}
	if p.hasSignup {
		e := p.signupCol[id]
		if e < p.signupFrom || e >= p.signupTo {
			return false
		}
	}
	if p.hasActive {
		e := p.activeCol[id]
		if e < p.activeFrom || e >= p.activeTo {
			return false
		}
	}
	if p.hasBal {
		b := p.balCol[id]
		if b.Cmp(p.minBal) < 0 || b.Cmp(p.maxBal) > 0 {
			return false
		}
	}
	if q.HasWebsite && p.s.WebsiteHashOf(id) != p.webHash {
		return false
	}
	if q.HasPrefix && !bytes.HasPrefix(p.s.UsernameBytes(id), q.FilterPrefix) {
		return false
	}
	return true
}

// matchCandidate evaluates all columnar predicates, exact WAL website verification
// (only when HasWebsite && webHash != 0), and any required text predicate.
func (p *queryPlan) matchCandidate(id uint32) (bool, error) {
	if !p.matchColumnar(id) {
		return false, nil
	}
	if p.useTextBinSearch {
		if _, found := slices.BinarySearch(p.textIDs, id); !found {
			return false, nil
		}
	}
	rawLoaded := false
	if p.q.HasWebsite && p.webHash != 0 {
		ok, err := p.s.GetUserRawByID(id, &p.rawUser)
		if err != nil {
			return false, err
		}
		if !ok || p.rawUser.Website != string(p.q.FilterWebsite) {
			return false, nil
		}
		rawLoaded = true
	}
	if p.useSingleUserText {
		ok, err := p.textMatchSingleUser(id, rawLoaded)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// textMatchSingleUser checks whether user id's 4 text fields (FullName, Bio,
// Occupation, Company) satisfy all distinct query tokens in p.qToks under p.q.Fuzzy.
func (p *queryPlan) textMatchSingleUser(id uint32, rawLoaded bool) (bool, error) {
	if !rawLoaded {
		ok, err := p.s.GetUserRawByID(id, &p.rawUser)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}

	k := len(p.qToks)
	remaining := k
	var mask64 uint64
	var matchedSlice []bool
	if k > 64 {
		matchedSlice = make([]bool, k)
	}

	checkTok := func(dt []byte) {
		if remaining == 0 {
			return
		}
		for i := 0; i < k; i++ {
			if k <= 64 {
				if (mask64 & (uint64(1) << uint(i))) != 0 {
					continue
				}
			} else if matchedSlice[i] {
				continue
			}

			md := p.maxDists[i]
			var hit bool
			if md == 0 {
				hit = bytes.Equal(p.qToks[i], dt)
			} else {
				hit = LevenshteinBounded(p.qToks[i], dt, md) <= md
			}
			if hit {
				if k <= 64 {
					mask64 |= uint64(1) << uint(i)
				} else {
					matchedSlice[i] = true
				}
				remaining--
				if remaining == 0 {
					return
				}
			}
		}
	}

	ForEachToken([]byte(p.rawUser.FullName), p.tokBuf[:0], checkTok)
	if remaining > 0 {
		ForEachToken([]byte(p.rawUser.Bio), p.tokBuf[:0], checkTok)
	}
	if remaining > 0 {
		ForEachToken([]byte(p.rawUser.Occupation), p.tokBuf[:0], checkTok)
	}
	if remaining > 0 {
		ForEachToken([]byte(p.rawUser.Company), p.tokBuf[:0], checkTok)
	}
	return remaining == 0, nil
}

// tryStreamSortOrder executes Strategy 2 for supported sort fields, stopping
// immediately once offset+limit matching users have been found while strictly
// preserving (primaryKey ASC/DESC, id ASC) tie-breaking (or id DESC for SortID+OrderDesc).
func (p *queryPlan) tryStreamSortOrder(need int, bestKind driverKind, bestSlice []uint32, bestSortedByID bool) (QueryResult, bool, error) {
	q := p.q
	offset := q.Offset
	page := make([]uint32, 0, q.Limit)
	seen := 0

	visit := func(id uint32) (done bool, err error) {
		ok, err := p.matchCandidate(id)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		if seen >= offset {
			page = append(page, id)
		}
		seen++
		return seen == need, nil
	}

	switch q.Sort {
	case validate.SortID:
		if bestSortedByID {
			if bestKind == driverWebEntries {
				if q.Order == OrderAsc {
					for i := 0; i < len(p.webEntries); i++ {
						done, err := visit(p.webEntries[i].ID)
						if err != nil {
							return QueryResult{}, true, err
						}
						if done {
							break
						}
					}
				} else {
					for i := len(p.webEntries) - 1; i >= 0; i-- {
						done, err := visit(p.webEntries[i].ID)
						if err != nil {
							return QueryResult{}, true, err
						}
						if done {
							break
						}
					}
				}
			} else {
				if q.Order == OrderAsc {
					for i := 0; i < len(bestSlice); i++ {
						done, err := visit(bestSlice[i])
						if err != nil {
							return QueryResult{}, true, err
						}
						if done {
							break
						}
					}
				} else {
					for i := len(bestSlice) - 1; i >= 0; i-- {
						done, err := visit(bestSlice[i])
						if err != nil {
							return QueryResult{}, true, err
						}
						if done {
							break
						}
					}
				}
			}
		} else {
			if q.Order == OrderAsc {
				for id := 1; id <= store.MaxUsers; id++ {
					if p.idToSlot[id] == store.AbsentSlot {
						continue
					}
					done, err := visit(uint32(id))
					if err != nil {
						return QueryResult{}, true, err
					}
					if done {
						break
					}
				}
			} else {
				for id := store.MaxUsers; id >= 1; id-- {
					if p.idToSlot[id] == store.AbsentSlot {
						continue
					}
					done, err := visit(uint32(id))
					if err != nil {
						return QueryResult{}, true, err
					}
					if done {
						break
					}
				}
			}
		}

	case validate.SortAge:
		if q.Order == OrderAsc {
		ageAscLoop:
			for a := uint32(p.minAge); a <= uint32(p.maxAge); a++ {
				for _, id := range p.ri.AgeCSR.Bucket(a) {
					done, err := visit(id)
					if err != nil {
						return QueryResult{}, true, err
					}
					if done {
						break ageAscLoop
					}
				}
			}
		} else {
			// Walk ages DESC, walking each AgeCSR bucket FORWARD (id ASC) for (age DESC, id ASC).
		ageDescLoop:
			for a := int(p.maxAge); a >= int(p.minAge); a-- {
				for _, id := range p.ri.AgeCSR.Bucket(uint32(a)) {
					done, err := visit(id)
					if err != nil {
						return QueryResult{}, true, err
					}
					if done {
						break ageDescLoop
					}
				}
			}
		}

	case validate.SortSignupEpoch:
		sl := p.ri.SignupEpochOrder
		if p.hasSignup {
			sl = p.signupSlice
		}
		if q.Order == OrderAsc {
			for _, id := range sl {
				done, err := visit(id)
				if err != nil {
					return QueryResult{}, true, err
				}
				if done {
					break
				}
			}
		} else {
			// Walk backward by equal-key runs, iterating each run FORWARD (id ASC).
		signupDescLoop:
			for runEnd := len(sl) - 1; runEnd >= 0; {
				key := p.signupCol[sl[runEnd]]
				runStart := runEnd
				for runStart > 0 && p.signupCol[sl[runStart-1]] == key {
					runStart--
				}
				for i := runStart; i <= runEnd; i++ {
					done, err := visit(sl[i])
					if err != nil {
						return QueryResult{}, true, err
					}
					if done {
						break signupDescLoop
					}
				}
				runEnd = runStart - 1
			}
		}

	case validate.SortLastActiveEpoch:
		sl := p.ri.LastActiveOrder
		if p.hasActive {
			sl = p.activeSlice
		}
		if q.Order == OrderAsc {
			for _, id := range sl {
				done, err := visit(id)
				if err != nil {
					return QueryResult{}, true, err
				}
				if done {
					break
				}
			}
		} else {
			// Walk backward by equal-key runs, iterating each run FORWARD (id ASC).
		activeDescLoop:
			for runEnd := len(sl) - 1; runEnd >= 0; {
				key := p.activeCol[sl[runEnd]]
				runStart := runEnd
				for runStart > 0 && p.activeCol[sl[runStart-1]] == key {
					runStart--
				}
				for i := runStart; i <= runEnd; i++ {
					done, err := visit(sl[i])
					if err != nil {
						return QueryResult{}, true, err
					}
					if done {
						break activeDescLoop
					}
				}
				runEnd = runStart - 1
			}
		}

	case validate.SortBalance:
		sl := p.ri.BalanceOrder
		if p.hasBal {
			sl = p.balSlice
		}
		if q.Order == OrderAsc {
			for _, id := range sl {
				done, err := visit(id)
				if err != nil {
					return QueryResult{}, true, err
				}
				if done {
					break
				}
			}
		} else {
			// Walk backward by equal-key runs, iterating each run FORWARD (id ASC).
		balDescLoop:
			for runEnd := len(sl) - 1; runEnd >= 0; {
				key := p.balCol[sl[runEnd]]
				runStart := runEnd
				for runStart > 0 && p.balCol[sl[runStart-1]] == key {
					runStart--
				}
				for i := runStart; i <= runEnd; i++ {
					done, err := visit(sl[i])
					if err != nil {
						return QueryResult{}, true, err
					}
					if done {
						break balDescLoop
					}
				}
				runEnd = runStart - 1
			}
		}

	case validate.SortUsername:
		sl := p.ri.UsernameOrder
		if q.HasPrefix {
			sl = p.prefixSlice
		}
		if q.Order == OrderAsc {
			for _, id := range sl {
				done, err := visit(id)
				if err != nil {
					return QueryResult{}, true, err
				}
				if done {
					break
				}
			}
		} else {
			// Walk backward by equal-rank runs, iterating each run FORWARD (id ASC).
		userDescLoop:
			for runEnd := len(sl) - 1; runEnd >= 0; {
				key := p.ri.UsernameRank[sl[runEnd]]
				runStart := runEnd
				for runStart > 0 && p.ri.UsernameRank[sl[runStart-1]] == key {
					runStart--
				}
				for i := runStart; i <= runEnd; i++ {
					done, err := visit(sl[i])
					if err != nil {
						return QueryResult{}, true, err
					}
					if done {
						break userDescLoop
					}
				}
				runEnd = runStart - 1
			}
		}

	default:
		return QueryResult{}, false, nil
	}

	if len(page) == 0 {
		return emptyQueryResult(q), true, nil
	}
	return p.finalizePage(page), true, nil
}

func (p *queryPlan) finalizePage(page []uint32) QueryResult {
	res := QueryResult{
		Select:       p.q.Select,
		IDs:          page,
		HasAggregate: p.q.AggregateSignedSqrt,
	}
	if p.q.AggregateSignedSqrt {
		if len(page) == 0 {
			res.Value = "0"
		} else {
			var sum mathx.Int192
			for _, id := range page {
				sum = sum.AddInt128(p.balCol[id])
			}
			res.Value = sum.SignedSqrt()
		}
	}
	return res
}

func cmpUint8(a, b uint8) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cmpUint32(a, b uint32) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// cmpIDs defines the exact total order over user IDs for p.q.Sort and p.q.Order:
// direction applies to the primary sort key ONLY; ties ALWAYS break by id ASC
// (except SortID + OrderDesc where id itself is the primary key).
func (p *queryPlan) cmpIDs(a, b uint32) int {
	if a == b {
		return 0
	}
	var c int
	switch p.q.Sort {
	case validate.SortID:
		if a < b {
			c = -1
		} else {
			c = 1
		}
		if p.q.Order == OrderDesc {
			return -c
		}
		return c
	case validate.SortUsername:
		c = cmpUint32(p.ri.UsernameRank[a], p.ri.UsernameRank[b])
	case validate.SortEmail:
		c = cmpUint32(p.ri.EmailRank[a], p.ri.EmailRank[b])
	case validate.SortFullName:
		c = cmpUint32(p.ri.FullNameRank[a], p.ri.FullNameRank[b])
	case validate.SortCountryCode:
		c = cmpUint32(p.ri.CountryRank[p.countryCol[a]], p.ri.CountryRank[p.countryCol[b]])
	case validate.SortCity:
		c = cmpUint32(p.ri.CityRawRank[p.cityRawCol[a]], p.ri.CityRawRank[p.cityRawCol[b]])
	case validate.SortAge:
		c = cmpUint8(p.ageCol[a], p.ageCol[b])
	case validate.SortSignupEpoch:
		c = cmpUint32(p.signupCol[a], p.signupCol[b])
	case validate.SortLastActiveEpoch:
		c = cmpUint32(p.activeCol[a], p.activeCol[b])
	case validate.SortBalance:
		c = p.balCol[a].Cmp(p.balCol[b])
	case validate.SortCurrencyCode:
		c = cmpUint32(p.ri.CurrencyRank[p.currencyCol[a]], p.ri.CurrencyRank[p.currencyCol[b]])
	case validate.SortLanguageCode:
		c = cmpUint32(p.ri.LanguageRank[p.languageCol[a]], p.ri.LanguageRank[p.languageCol[b]])
	case validate.SortTimezone:
		c = cmpUint32(p.ri.TimezoneRank[p.timezoneCol[a]], p.ri.TimezoneRank[p.timezoneCol[b]])
	}
	if c != 0 {
		if p.q.Order == OrderDesc {
			return -c
		}
		return c
	}
	if a < b {
		return -1
	}
	return 1
}

// heapPushTopK maintains a bounded worst-at-root heap of size at most need,
// where h[0] is the worst (largest under cmpIDs) element in the current top-K.
func (p *queryPlan) heapPushTopK(h []uint32, cand uint32, need int) []uint32 {
	if len(h) < need {
		h = append(h, cand)
		p.heapSiftUp(h, len(h)-1)
		return h
	}
	if p.cmpIDs(cand, h[0]) < 0 {
		h[0] = cand
		p.heapSiftDown(h, 0)
	}
	return h
}

func (p *queryPlan) heapSiftUp(h []uint32, i int) {
	for i > 0 {
		parent := (i - 1) >> 1
		if p.cmpIDs(h[i], h[parent]) <= 0 {
			break
		}
		h[i], h[parent] = h[parent], h[i]
		i = parent
	}
}

func (p *queryPlan) heapSiftDown(h []uint32, i int) {
	n := len(h)
	for {
		left := (i << 1) + 1
		if left >= n {
			break
		}
		worst := left
		if right := left + 1; right < n && p.cmpIDs(h[right], h[left]) > 0 {
			worst = right
		}
		if p.cmpIDs(h[worst], h[i]) <= 0 {
			break
		}
		h[i], h[worst] = h[worst], h[i]
		i = worst
	}
}
