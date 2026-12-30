package search

import (
	"errors"
	"strconv"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
	"barelymetal/internal/store"
	"barelymetal/internal/validate"
)

// Sentinel errors returned by ParseDynamicQuery (all map to HTTP 400).
var (
	ErrUnknownParam       = errors.New("search: unknown query parameter")
	ErrDuplicateParam     = errors.New("search: duplicate query parameter")
	ErrInvalidParam       = errors.New("search: invalid query parameter")
	ErrFuzzyWithoutText   = errors.New("search: fuzzy > 0 requires text parameter")
	ErrAggregateWithCount = errors.New("search: aggregate=signed_sqrt is not allowed with select=count")
)

// SelectMode controls the response shape of /search/query.
type SelectMode uint8

const (
	SelectIDs   SelectMode = 0
	SelectCount SelectMode = 1
	SelectFull  SelectMode = 2
)

// SortOrder controls primary sort direction (tie-break is always id ASC except
// when Sort == validate.SortID && Order == OrderDesc).
type SortOrder uint8

const (
	OrderAsc  SortOrder = 0
	OrderDesc SortOrder = 1
)

// Query bounds and validation flags.
const (
	DefaultQueryLimit = 50
	MinQueryLimit     = 1
	MaxQueryLimit     = 100
	MaxQueryOffset    = 999_999
	// GOLDEN-SERVER SYNC: reject unknown enum values in filter_device / filter_status as 400
	StrictFilterEnumValidation = true
)

// DynamicQuery holds the strictly validated, parsed parameters of /search/query.
type DynamicQuery struct {
	HasCountry          bool
	FilterCountry       []byte
	HasCity             bool
	FilterCity          []byte
	HasCurrency         bool
	FilterCurrency      []byte
	HasLanguage         bool
	FilterLanguage      []byte
	HasTimezone         bool
	FilterTimezone      []byte
	HasDevice           bool
	FilterDevice        uint8
	HasStatus           bool
	FilterStatus        uint8
	HasReferral         bool
	FilterReferral      []byte
	HasEmail            bool
	FilterEmail         []byte
	HasWebsite          bool
	FilterWebsite       []byte
	HasPrefix           bool
	FilterPrefix        []byte
	HasOccupation       bool
	FilterOccupation    []byte
	HasCompany          bool
	FilterCompany       []byte
	HasText             bool
	Text                []byte
	HasFuzzy            bool
	Fuzzy               int
	HasMinAge           bool
	MinAge              uint8
	HasMaxAge           bool
	MaxAge              uint8
	HasMinBalance       bool
	MinBalance          mathx.Int128
	HasMaxBalance       bool
	MaxBalance          mathx.Int128
	HasEpochFrom        bool
	EpochFrom           uint32
	HasEpochTo          bool
	EpochTo             uint32
	HasActiveFrom       bool
	ActiveFrom          uint32
	HasActiveTo         bool
	ActiveTo            uint32
	Sort                validate.SortField
	Order               SortOrder
	Limit               int
	Offset              int
	Select              SelectMode
	AggregateSignedSqrt bool
}

// QueryResult holds the executed result of /search/query.
type QueryResult struct {
	Select       SelectMode
	Count        uint32
	IDs          []uint32
	HasAggregate bool
	Value        string // canonical signed_sqrt decimal ("0" when empty page + aggregate)
}

// Bit positions for the 29 supported /search/query parameters.
const (
	paramFilterCountry uint32 = 1 << iota
	paramFilterCity
	paramFilterCurrency
	paramFilterLanguage
	paramFilterTimezone
	paramFilterDevice
	paramFilterStatus
	paramFilterReferral
	paramFilterEmail
	paramFilterWebsite
	paramFilterPrefix
	paramFilterOccupation
	paramFilterCompany
	paramText
	paramFuzzy
	paramFilterMinAge
	paramFilterMaxAge
	paramFilterMinBalance
	paramFilterMaxBalance
	paramFilterEpochFrom
	paramFilterEpochTo
	paramFilterActiveFrom
	paramFilterActiveTo
	paramSort
	paramOrder
	paramLimit
	paramOffset
	paramSelect
	paramAggregate
)

// ParseStrictQueryUint64 parses a canonical base-10 unsigned integer ("0" or
// [1-9][0-9]*) within [minVal, maxVal]. Rejects empty strings, leading zeros
// (e.g. "013"), signs ('+', '-'), whitespace, floats, and overflow. Zero allocs.
func ParseStrictQueryUint64(b []byte, minVal, maxVal uint64) (uint64, bool) {
	n := len(b)
	if n == 0 {
		return 0, false
	}
	if n == 1 {
		c := b[0]
		if c < '0' || c > '9' {
			return 0, false
		}
		v := uint64(c - '0')
		return v, v >= minVal && v <= maxVal
	}
	if b[0] < '1' || b[0] > '9' {
		return 0, false
	}

	const (
		maxDiv10 = ^uint64(0) / 10
		maxMod10 = ^uint64(0) % 10
	)

	var v uint64
	for i := 0; i < n; i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > maxDiv10 || (v == maxDiv10 && d > maxMod10) {
			return 0, false
		}
		v = v*10 + d
	}
	if v < minVal || v > maxVal {
		return 0, false
	}
	return v, true
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// decodeQueryComponent decodes URL query percent-encoding ('+' -> ' ', '%XX' -> byte).
// Returns src directly without allocating when no '%' or '+' is present.
// Returns (nil, false) on any malformed '%' escape.
func decodeQueryComponent(src []byte) ([]byte, bool) {
	needsDecode := false
	for i := 0; i < len(src); i++ {
		if src[i] == '%' || src[i] == '+' {
			needsDecode = true
			break
		}
	}
	if !needsDecode {
		return src, true
	}

	out := make([]byte, 0, len(src))
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch c {
		case '+':
			out = append(out, ' ')
		case '%':
			if i+2 >= len(src) {
				return nil, false
			}
			hi, ok1 := hexNibble(src[i+1])
			lo, ok2 := hexNibble(src[i+2])
			if !ok1 || !ok2 {
				return nil, false
			}
			out = append(out, (hi<<4)|lo)
			i += 2
		default:
			out = append(out, c)
		}
	}
	return out, true
}

// ParseDynamicQuery strictly parses and validates a raw URL query byte slice
// for /search/query according to the §4.5 contract.
func ParseDynamicQuery(rawQuery []byte) (DynamicQuery, error) {
	q := DynamicQuery{
		Sort:   validate.SortID,
		Order:  OrderAsc,
		Limit:  DefaultQueryLimit,
		Offset: 0,
		Select: SelectIDs,
	}
	if len(rawQuery) == 0 {
		return q, nil
	}

	var seen uint32
	start := 0
	for {
		end := start
		for end < len(rawQuery) && rawQuery[end] != '&' {
			end++
		}
		seg := rawQuery[start:end]
		if len(seg) == 0 {
			return DynamicQuery{}, ErrInvalidParam
		}

		eq := -1
		for i := 0; i < len(seg); i++ {
			if seg[i] == '=' {
				eq = i
				break
			}
		}
		if eq <= 0 {
			return DynamicQuery{}, ErrInvalidParam
		}

		key, ok := decodeQueryComponent(seg[:eq])
		if !ok {
			return DynamicQuery{}, ErrInvalidParam
		}
		val, ok := decodeQueryComponent(seg[eq+1:])
		if !ok {
			return DynamicQuery{}, ErrInvalidParam
		}
		if _, ok := validate.IsValidUTF8NoControl(val); !ok {
			return DynamicQuery{}, ErrInvalidParam
		}

		switch string(key) {
		case "filter_country":
			if seen&paramFilterCountry != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterCountry
			q.HasCountry = true
			q.FilterCountry = val

		case "filter_city":
			if seen&paramFilterCity != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterCity
			q.HasCity = true
			q.FilterCity = val

		case "filter_currency":
			if seen&paramFilterCurrency != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterCurrency
			q.HasCurrency = true
			q.FilterCurrency = val

		case "filter_language":
			if seen&paramFilterLanguage != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterLanguage
			q.HasLanguage = true
			q.FilterLanguage = val

		case "filter_timezone":
			if seen&paramFilterTimezone != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterTimezone
			q.HasTimezone = true
			q.FilterTimezone = val

		case "filter_device":
			if seen&paramFilterDevice != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterDevice
			dev, ok := model.ParseDeviceType(val)
			if !ok {
				if StrictFilterEnumValidation {
					return DynamicQuery{}, ErrInvalidParam
				}
				q.HasDevice = true
				q.FilterDevice = 0xFF
			} else {
				q.HasDevice = true
				q.FilterDevice = dev
			}

		case "filter_status":
			if seen&paramFilterStatus != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterStatus
			st, ok := model.ParseAccountStatus(val)
			if !ok {
				if StrictFilterEnumValidation {
					return DynamicQuery{}, ErrInvalidParam
				}
				q.HasStatus = true
				q.FilterStatus = 0xFF
			} else {
				q.HasStatus = true
				q.FilterStatus = st
			}

		case "filter_referral":
			if seen&paramFilterReferral != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterReferral
			q.HasReferral = true
			q.FilterReferral = val

		case "filter_email":
			if seen&paramFilterEmail != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterEmail
			q.HasEmail = true
			q.FilterEmail = val

		case "filter_website":
			if seen&paramFilterWebsite != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterWebsite
			q.HasWebsite = true
			q.FilterWebsite = val

		case "filter_prefix":
			if seen&paramFilterPrefix != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterPrefix
			q.HasPrefix = true
			q.FilterPrefix = val

		case "filter_occupation":
			if seen&paramFilterOccupation != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterOccupation
			q.HasOccupation = true
			q.FilterOccupation = val

		case "filter_company":
			if seen&paramFilterCompany != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterCompany
			q.HasCompany = true
			q.FilterCompany = val

		case "text":
			if seen&paramText != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramText
			if _, err := TokenizeDistinct(val); err != nil {
				return DynamicQuery{}, err
			}
			q.HasText = true
			q.Text = val

		case "fuzzy":
			if seen&paramFuzzy != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFuzzy
			if len(val) != 1 || val[0] < '0' || val[0] > '2' {
				return DynamicQuery{}, ErrInvalidFuzzy
			}
			q.HasFuzzy = true
			q.Fuzzy = int(val[0] - '0')

		case "filter_min_age":
			if seen&paramFilterMinAge != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterMinAge
			v, ok := ParseStrictQueryUint64(val, validate.MinAge, validate.MaxAge)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.HasMinAge = true
			q.MinAge = uint8(v)

		case "filter_max_age":
			if seen&paramFilterMaxAge != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterMaxAge
			v, ok := ParseStrictQueryUint64(val, validate.MinAge, validate.MaxAge)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.HasMaxAge = true
			q.MaxAge = uint8(v)

		case "filter_min_balance":
			if seen&paramFilterMinBalance != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterMinBalance
			bal, ok := mathx.ParseCanonicalInt128(val)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.HasMinBalance = true
			q.MinBalance = bal

		case "filter_max_balance":
			if seen&paramFilterMaxBalance != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterMaxBalance
			bal, ok := mathx.ParseCanonicalInt128(val)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.HasMaxBalance = true
			q.MaxBalance = bal

		case "filter_epoch_from":
			if seen&paramFilterEpochFrom != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterEpochFrom
			v, ok := ParseStrictQueryUint64(val, validate.MinEpoch, validate.MaxEpoch)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.HasEpochFrom = true
			q.EpochFrom = uint32(v)

		case "filter_epoch_to":
			if seen&paramFilterEpochTo != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterEpochTo
			v, ok := ParseStrictQueryUint64(val, validate.MinEpoch, validate.MaxEpoch)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.HasEpochTo = true
			q.EpochTo = uint32(v)

		case "filter_active_from":
			if seen&paramFilterActiveFrom != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterActiveFrom
			v, ok := ParseStrictQueryUint64(val, validate.MinEpoch, validate.MaxEpoch)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.HasActiveFrom = true
			q.ActiveFrom = uint32(v)

		case "filter_active_to":
			if seen&paramFilterActiveTo != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramFilterActiveTo
			v, ok := ParseStrictQueryUint64(val, validate.MinEpoch, validate.MaxEpoch)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.HasActiveTo = true
			q.ActiveTo = uint32(v)

		case "sort":
			if seen&paramSort != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramSort
			sf, ok := validate.ParseSortField(val)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.Sort = sf

		case "order":
			if seen&paramOrder != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramOrder
			switch string(val) {
			case "asc":
				q.Order = OrderAsc
			case "desc":
				q.Order = OrderDesc
			default:
				return DynamicQuery{}, ErrInvalidParam
			}

		case "limit":
			if seen&paramLimit != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramLimit
			v, ok := ParseStrictQueryUint64(val, MinQueryLimit, MaxQueryLimit)
			if !ok {
				return DynamicQuery{}, ErrInvalidLimit
			}
			q.Limit = int(v)

		case "offset":
			if seen&paramOffset != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramOffset
			v, ok := ParseStrictQueryUint64(val, 0, MaxQueryOffset)
			if !ok {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.Offset = int(v)

		case "select":
			if seen&paramSelect != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramSelect
			switch string(val) {
			case "ids":
				q.Select = SelectIDs
			case "count":
				q.Select = SelectCount
			case "full":
				q.Select = SelectFull
			default:
				return DynamicQuery{}, ErrInvalidParam
			}

		case "aggregate":
			if seen&paramAggregate != 0 {
				return DynamicQuery{}, ErrDuplicateParam
			}
			seen |= paramAggregate
			if string(val) != "signed_sqrt" {
				return DynamicQuery{}, ErrInvalidParam
			}
			q.AggregateSignedSqrt = true

		default:
			return DynamicQuery{}, ErrUnknownParam
		}

		if end == len(rawQuery) {
			break
		}
		start = end + 1
	}

	if q.Fuzzy != 0 && !q.HasText {
		return DynamicQuery{}, ErrFuzzyWithoutText
	}
	if q.AggregateSignedSqrt && q.Select == SelectCount {
		return DynamicQuery{}, ErrAggregateWithCount
	}

	return q, nil
}

// AppendTextSearchResultJSON serializes res to canonical JSON without reflection:
// {"ids":[1,2],"value":"10"} (empty: {"ids":[],"value":"0"}).
func AppendTextSearchResultJSON(dst []byte, res *TextSearchResult) []byte {
	dst = append(dst, `{"ids":[`...)
	if res != nil {
		for i, id := range res.IDs {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendUint(dst, uint64(id), 10)
		}
	}
	dst = append(dst, `],"value":"`...)
	if res != nil && len(res.Value) > 0 {
		dst = append(dst, res.Value...)
	} else {
		dst = append(dst, '0')
	}
	dst = append(dst, `"}`...)
	return dst
}

// AppendQueryResultJSON serializes res to canonical JSON without reflection:
//   - SelectCount: {"count":N}
//   - SelectIDs:   {"ids":[...]} or {"ids":[...],"value":"..."} when res.HasAggregate
//   - SelectFull:  {"users":[{...},...]} or {"users":[...],"value":"..."} when res.HasAggregate
func AppendQueryResultJSON(dst []byte, s *store.Store, res *QueryResult) ([]byte, error) {
	if res == nil {
		return append(dst, `{"ids":[]}`...), nil
	}

	switch res.Select {
	case SelectCount:
		dst = append(dst, `{"count":`...)
		dst = strconv.AppendUint(dst, uint64(res.Count), 10)
		dst = append(dst, '}')
		return dst, nil

	case SelectIDs:
		dst = append(dst, `{"ids":[`...)
		for i, id := range res.IDs {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendUint(dst, uint64(id), 10)
		}
		dst = append(dst, ']')
		if res.HasAggregate {
			dst = append(dst, `,"value":"`...)
			if len(res.Value) > 0 {
				dst = append(dst, res.Value...)
			} else {
				dst = append(dst, '0')
			}
			dst = append(dst, '"')
		}
		dst = append(dst, '}')
		return dst, nil

	case SelectFull:
		dst = append(dst, `{"users":[`...)
		if len(res.IDs) > 0 {
			if s == nil {
				return dst, store.ErrNotFound
			}
			for i, id := range res.IDs {
				if i > 0 {
					dst = append(dst, ',')
				}
				var found bool
				var err error
				dst, found, err = s.GetUserJSONByID(id, dst)
				if err != nil {
					return dst, err
				}
				if !found {
					return dst, store.ErrNotFound
				}
			}
		}
		dst = append(dst, ']')
		if res.HasAggregate {
			dst = append(dst, `,"value":"`...)
			if len(res.Value) > 0 {
				dst = append(dst, res.Value...)
			} else {
				dst = append(dst, '0')
			}
			dst = append(dst, '"')
		}
		dst = append(dst, '}')
		return dst, nil

	default:
		return dst, ErrInvalidParam
	}
}
