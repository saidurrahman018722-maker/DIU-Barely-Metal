package validate

import (
	"math"
	"unicode/utf8"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
)

const (
	fieldID = iota
	fieldUsername
	fieldEmail
	fieldFullName
	fieldCountryCode
	fieldCity
	fieldAge
	fieldSignupEpoch
	fieldLastActiveEpoch
	fieldBalance
	fieldCurrencyCode
	fieldBio
	fieldWebsite
	fieldOccupation
	fieldCompany
	fieldLanguageCode
	fieldTimezone
	fieldReferralCode
	fieldDeviceType
	fieldAccountStatus
	numSchemaFields
)

const allFieldsMask uint32 = (1 << numSchemaFields) - 1

const (
	strUsername = iota
	strEmail
	strFullName
	strCountryCode
	strCity
	strCurrencyCode
	strBio
	strWebsite
	strOccupation
	strCompany
	strLanguageCode
	strTimezone
	strReferralCode
	numStringFields
)

// ParseAndValidateUserJSON strictly parses a single RFC 8259 JSON object
// representing a user record and validates all 20 schema fields.
//
// Guarantees:
//   - Enforces len(body) <= MaxUserBodyBytes (413) before any parsing.
//   - Zero heap allocations on any error path; leaves dst untouched on error.
//   - Single heap allocation on success for all 13 string fields combined.
func ParseAndValidateUserJSON(body []byte, dst *model.UserRaw) error {
	if len(body) > MaxUserBodyBytes {
		return ErrBodyTooLarge
	}
	if dst == nil {
		return ErrInvalidField
	}

	n := len(body)
	pos := skipJSONWhitespace(body, 0)
	if pos >= n || body[pos] != '{' {
		return ErrMalformedJSON
	}
	pos = skipJSONWhitespace(body, pos+1)
	if pos >= n {
		return ErrMalformedJSON
	}

	var seen uint32
	var scratch [MaxUserBodyBytes]byte
	scratchPos := 0
	var spans [numStringFields][2]int

	var (
		id              uint32
		age             uint8
		signupEpoch     uint32
		lastActiveEpoch uint32
		balance         mathx.Int128
		deviceType      uint8
		accountStatus   uint8
	)

	if body[pos] == '}' {
		pos = skipJSONWhitespace(body, pos+1)
		if pos != n {
			return ErrMalformedJSON
		}
		return ErrMissingField
	}

	var keyBuf [32]byte

	for {
		if pos >= n || body[pos] != '"' {
			return ErrMalformedJSON
		}
		keyLen, keyOverflow, nextPos, err := unescapeJSONKey(body, pos, keyBuf[:])
		if err != nil {
			return err
		}
		pos = nextPos
		if keyOverflow {
			return ErrUnknownField
		}

		fIdx := lookupFieldIndex(keyBuf[:keyLen])
		if fIdx < 0 {
			return ErrUnknownField
		}
		bit := uint32(1) << uint(fIdx)
		if seen&bit != 0 {
			return ErrDuplicateField
		}
		seen |= bit

		pos = skipJSONWhitespace(body, pos)
		if pos >= n || body[pos] != ':' {
			return ErrMalformedJSON
		}
		pos = skipJSONWhitespace(body, pos+1)
		if pos >= n {
			return ErrMalformedJSON
		}

		switch fIdx {
		case fieldID:
			v, np, err := parseJSONUintField(body, pos, MinUserID, MaxUserID)
			if err != nil {
				return err
			}
			if !ValidateID(v) {
				return ErrInvalidField
			}
			id = uint32(v)
			pos = np

		case fieldAge:
			v, np, err := parseJSONUintField(body, pos, MinAge, MaxAge)
			if err != nil {
				return err
			}
			if !ValidateAge(v) {
				return ErrInvalidField
			}
			age = uint8(v)
			pos = np

		case fieldSignupEpoch:
			v, np, err := parseJSONUintField(body, pos, MinEpoch, MaxEpoch)
			if err != nil {
				return err
			}
			if !ValidateEpoch(v) {
				return ErrInvalidField
			}
			signupEpoch = uint32(v)
			pos = np

		case fieldLastActiveEpoch:
			v, np, err := parseJSONUintField(body, pos, MinEpoch, MaxEpoch)
			if err != nil {
				return err
			}
			if !ValidateEpoch(v) {
				return ErrInvalidField
			}
			lastActiveEpoch = uint32(v)
			pos = np

		case fieldBalance:
			val, np, err := parseJSONStringValue(body, pos, scratch[scratchPos:])
			if err != nil {
				return err
			}
			bVal, ok := mathx.ParseCanonicalInt128(val)
			if !ok {
				return ErrInvalidField
			}
			balance = bVal
			pos = np

		case fieldDeviceType:
			val, np, err := parseJSONStringValue(body, pos, scratch[scratchPos:])
			if err != nil {
				return err
			}
			dt, ok := model.ParseDeviceType(val)
			if !ok {
				return ErrInvalidField
			}
			deviceType = dt
			pos = np

		case fieldAccountStatus:
			val, np, err := parseJSONStringValue(body, pos, scratch[scratchPos:])
			if err != nil {
				return err
			}
			st, ok := model.ParseAccountStatus(val)
			if !ok {
				return ErrInvalidField
			}
			accountStatus = st
			pos = np

		default:
			val, np, err := parseJSONStringValue(body, pos, scratch[scratchPos:])
			if err != nil {
				return err
			}
			var sIdx int
			var valid bool
			switch fIdx {
			case fieldUsername:
				sIdx, valid = strUsername, ValidateUsername(val)
			case fieldEmail:
				sIdx, valid = strEmail, ValidateEmail(val)
			case fieldFullName:
				sIdx, valid = strFullName, ValidateFullName(val)
			case fieldCountryCode:
				sIdx, valid = strCountryCode, ValidateCountryCode(val)
			case fieldCity:
				sIdx, valid = strCity, ValidateCity(val)
			case fieldCurrencyCode:
				sIdx, valid = strCurrencyCode, ValidateCurrencyCode(val)
			case fieldBio:
				sIdx, valid = strBio, ValidateBio(val)
			case fieldWebsite:
				sIdx, valid = strWebsite, ValidateWebsite(val)
			case fieldOccupation:
				sIdx, valid = strOccupation, ValidateOccupation(val)
			case fieldCompany:
				sIdx, valid = strCompany, ValidateCompany(val)
			case fieldLanguageCode:
				sIdx, valid = strLanguageCode, ValidateLanguageCode(val)
			case fieldTimezone:
				sIdx, valid = strTimezone, ValidateTimezone(val)
			case fieldReferralCode:
				sIdx, valid = strReferralCode, ValidateReferralCode(val)
			}
			if !valid {
				return ErrInvalidField
			}
			spans[sIdx] = [2]int{scratchPos, scratchPos + len(val)}
			scratchPos += len(val)
			pos = np
		}

		pos = skipJSONWhitespace(body, pos)
		if pos >= n {
			return ErrMalformedJSON
		}
		if body[pos] == ',' {
			pos = skipJSONWhitespace(body, pos+1)
			if pos >= n || body[pos] == '}' {
				return ErrMalformedJSON
			}
			continue
		}
		if body[pos] == '}' {
			pos++
			break
		}
		return ErrMalformedJSON
	}

	pos = skipJSONWhitespace(body, pos)
	if pos != n {
		return ErrMalformedJSON
	}
	if seen != allFieldsMask {
		return ErrMissingField
	}

	// Single heap allocation for all 13 string fields combined.
	packed := string(scratch[:scratchPos])

	dst.ID = id
	dst.Username = packed[spans[strUsername][0]:spans[strUsername][1]]
	dst.Email = packed[spans[strEmail][0]:spans[strEmail][1]]
	dst.FullName = packed[spans[strFullName][0]:spans[strFullName][1]]
	dst.CountryCode = packed[spans[strCountryCode][0]:spans[strCountryCode][1]]
	dst.City = packed[spans[strCity][0]:spans[strCity][1]]
	dst.Age = age
	dst.SignupEpoch = signupEpoch
	dst.LastActiveEpoch = lastActiveEpoch
	dst.Balance = balance
	dst.CurrencyCode = packed[spans[strCurrencyCode][0]:spans[strCurrencyCode][1]]
	dst.Bio = packed[spans[strBio][0]:spans[strBio][1]]
	dst.Website = packed[spans[strWebsite][0]:spans[strWebsite][1]]
	dst.Occupation = packed[spans[strOccupation][0]:spans[strOccupation][1]]
	dst.Company = packed[spans[strCompany][0]:spans[strCompany][1]]
	dst.LanguageCode = packed[spans[strLanguageCode][0]:spans[strLanguageCode][1]]
	dst.Timezone = packed[spans[strTimezone][0]:spans[strTimezone][1]]
	dst.ReferralCode = packed[spans[strReferralCode][0]:spans[strReferralCode][1]]
	dst.DeviceType = deviceType
	dst.AccountStatus = accountStatus
	dst.Version = 0

	return nil
}

// ParseExactJSONUint64 parses a strict RFC 8259 JSON number token representing
// an exact mathematical unsigned integer in [minVal, maxVal] with zero float64
// precision loss and zero heap allocations.
//
// Accepts exact integers in decimal or scientific notation (e.g. "27", "27.0",
// "1e3", "1.5e2", "0.0", "1500e-2", "0.00001e6"). Rejects negative numbers
// (including "-0"), leading zeros ("01"), trailing/leading dots ("27.", ".5"),
// leading plus ("+27"), non-zero fractional parts ("27.5", "1e-1"), overflow,
// and out-of-range values.
func ParseExactJSONUint64(raw []byte, minVal, maxVal uint64) (uint64, bool) {
	n := len(raw)
	if n == 0 {
		return 0, false
	}

	i := 0
	neg := false
	if raw[i] == '-' {
		neg = true
		i++
	}
	if i >= n {
		return 0, false
	}

	// Integer part: "0" or [1-9][0-9]*
	intStart := i
	if raw[i] == '0' {
		i++
		if i < n && raw[i] >= '0' && raw[i] <= '9' {
			return 0, false
		}
	} else if raw[i] >= '1' && raw[i] <= '9' {
		i++
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	} else {
		return 0, false
	}
	intEnd := i

	// Optional fraction part: "." [0-9]+
	fracStart, fracEnd := i, i
	if i < n && raw[i] == '.' {
		i++
		fracStart = i
		if i >= n || raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		fracEnd = i
	}

	// Optional exponent part: [eE] [+-]? [0-9]+
	var parsedExp int64
	if i < n && (raw[i] == 'e' || raw[i] == 'E') {
		i++
		expNeg := false
		if i < n && (raw[i] == '+' || raw[i] == '-') {
			expNeg = raw[i] == '-'
			i++
		}
		if i >= n || raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
		const maxExpClamp int64 = 1_000_000
		for i < n && raw[i] >= '0' && raw[i] <= '9' {
			if parsedExp < maxExpClamp {
				parsedExp = parsedExp*10 + int64(raw[i]-'0')
				if parsedExp > maxExpClamp {
					parsedExp = maxExpClamp
				}
			}
			i++
		}
		if expNeg {
			parsedExp = -parsedExp
		}
	}

	if i != n {
		return 0, false
	}
	if neg {
		return 0, false
	}

	intLen := intEnd - intStart
	fracLen := fracEnd - fracStart
	totalLen := intLen + fracLen

	firstNonZero := -1
	for k := 0; k < totalLen; k++ {
		if digitAt(raw, intStart, intLen, fracStart, k) != '0' {
			firstNonZero = k
			break
		}
	}
	if firstNonZero < 0 {
		// Mathematically zero (e.g. 0, 0.0, 0e999).
		if minVal == 0 {
			return 0, true
		}
		return 0, false
	}

	lastNonZero := firstNonZero
	for k := totalLen - 1; k > firstNonZero; k-- {
		if digitAt(raw, intStart, intLen, fracStart, k) != '0' {
			lastNonZero = k
			break
		}
	}

	sigLen := lastNonZero - firstNonZero + 1
	trailingZeros := (totalLen - 1) - lastNonZero
	effectiveExp := parsedExp - int64(fracLen) + int64(trailingZeros)
	if effectiveExp < 0 {
		return 0, false
	}
	if int64(sigLen)+effectiveExp > 20 {
		return 0, false
	}

	var val uint64
	for k := firstNonZero; k <= lastNonZero; k++ {
		d := uint64(digitAt(raw, intStart, intLen, fracStart, k) - '0')
		if val > (math.MaxUint64-d)/10 {
			return 0, false
		}
		val = val*10 + d
	}
	for e := int64(0); e < effectiveExp; e++ {
		if val > math.MaxUint64/10 {
			return 0, false
		}
		val *= 10
	}

	if val < minVal || val > maxVal {
		return 0, false
	}
	return val, true
}

func digitAt(raw []byte, intStart, intLen, fracStart, k int) byte {
	if k < intLen {
		return raw[intStart+k]
	}
	return raw[fracStart+(k-intLen)]
}

func skipJSONWhitespace(b []byte, pos int) int {
	for pos < len(b) {
		switch b[pos] {
		case ' ', '\t', '\n', '\r':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func lookupFieldIndex(key []byte) int {
	switch string(key) {
	case "id":
		return fieldID
	case "username":
		return fieldUsername
	case "email":
		return fieldEmail
	case "full_name":
		return fieldFullName
	case "country_code":
		return fieldCountryCode
	case "city":
		return fieldCity
	case "age":
		return fieldAge
	case "signup_epoch":
		return fieldSignupEpoch
	case "last_active_epoch":
		return fieldLastActiveEpoch
	case "balance":
		return fieldBalance
	case "currency_code":
		return fieldCurrencyCode
	case "bio":
		return fieldBio
	case "website":
		return fieldWebsite
	case "occupation":
		return fieldOccupation
	case "company":
		return fieldCompany
	case "language_code":
		return fieldLanguageCode
	case "timezone":
		return fieldTimezone
	case "referral_code":
		return fieldReferralCode
	case "device_type":
		return fieldDeviceType
	case "account_status":
		return fieldAccountStatus
	default:
		return -1
	}
}

func parseJSONUintField(body []byte, pos int, minVal, maxVal uint64) (uint64, int, error) {
	c := body[pos]
	if c == '"' || c == 't' || c == 'f' || c == 'n' || c == '[' || c == '{' {
		return 0, pos, ErrInvalidField
	}
	if c != '-' && c != '+' && c != '.' && (c < '0' || c > '9') {
		return 0, pos, ErrMalformedJSON
	}
	start := pos
	for pos < len(body) {
		ch := body[pos]
		if ch == ',' || ch == '}' || ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			break
		}
		pos++
	}
	v, ok := ParseExactJSONUint64(body[start:pos], minVal, maxVal)
	if !ok {
		return 0, pos, ErrInvalidField
	}
	return v, pos, nil
}

func parseJSONStringValue(body []byte, pos int, dst []byte) ([]byte, int, error) {
	c := body[pos]
	if c != '"' {
		if c == '-' || (c >= '0' && c <= '9') || c == 't' || c == 'f' || c == 'n' || c == '[' || c == '{' {
			return nil, pos, ErrInvalidField
		}
		return nil, pos, ErrMalformedJSON
	}
	outLen, nextPos, err := unescapeJSONString(body, pos, dst)
	if err != nil {
		return nil, nextPos, err
	}
	val := dst[:outLen]
	if !utf8.Valid(val) {
		return nil, nextPos, ErrMalformedJSON
	}
	if hasControlChar(val) {
		return nil, nextPos, ErrControlChar
	}
	return val, nextPos, nil
}

func hasControlChar(b []byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] < 0x20 || b[i] == 0x7F {
			return true
		}
	}
	return false
}

// unescapeJSONKey unescapes a JSON string key starting at body[pos] == '"'
// into dst. If the key is valid JSON but longer than len(dst), overflow is true.
func unescapeJSONKey(body []byte, pos int, dst []byte) (outLen int, overflow bool, nextPos int, err error) {
	pos++ // skip opening '"'
	n := len(body)
	var rbuf [4]byte

	for pos < n {
		c := body[pos]
		if c == '"' {
			if !overflow && !utf8.Valid(dst[:outLen]) {
				return 0, false, pos, ErrMalformedJSON
			}
			return outLen, overflow, pos + 1, nil
		}
		if c < 0x20 {
			return 0, false, pos, ErrMalformedJSON
		}
		if c != '\\' {
			if outLen < len(dst) {
				dst[outLen] = c
				outLen++
			} else {
				overflow = true
			}
			pos++
			continue
		}
		pos++
		if pos >= n {
			return 0, false, pos, ErrMalformedJSON
		}
		esc := body[pos]
		pos++
		var decoded byte
		switch esc {
		case '"', '\\', '/':
			decoded = esc
		case 'b':
			decoded = '\b'
		case 'f':
			decoded = '\f'
		case 'n':
			decoded = '\n'
		case 'r':
			decoded = '\r'
		case 't':
			decoded = '\t'
		case 'u':
			r, np, err := parseJSONUnicodeEscape(body, pos)
			if err != nil {
				return 0, false, pos, err
			}
			pos = np
			rl := utf8.EncodeRune(rbuf[:], r)
			if outLen+rl <= len(dst) {
				copy(dst[outLen:], rbuf[:rl])
				outLen += rl
			} else {
				overflow = true
			}
			continue
		default:
			return 0, false, pos, ErrMalformedJSON
		}
		if outLen < len(dst) {
			dst[outLen] = decoded
			outLen++
		} else {
			overflow = true
		}
	}
	return 0, false, pos, ErrMalformedJSON
}

// unescapeJSONString unescapes a JSON string starting at body[pos] == '"' into dst.
func unescapeJSONString(body []byte, pos int, dst []byte) (outLen int, nextPos int, err error) {
	pos++ // skip opening '"'
	n := len(body)
	var rbuf [4]byte

	for pos < n {
		c := body[pos]
		if c == '"' {
			return outLen, pos + 1, nil
		}
		if c < 0x20 {
			return 0, pos, ErrMalformedJSON
		}
		if c != '\\' {
			if outLen >= len(dst) {
				return 0, pos, ErrBodyTooLarge
			}
			dst[outLen] = c
			outLen++
			pos++
			continue
		}
		pos++
		if pos >= n {
			return 0, pos, ErrMalformedJSON
		}
		esc := body[pos]
		pos++
		var decoded byte
		switch esc {
		case '"', '\\', '/':
			decoded = esc
		case 'b':
			decoded = '\b'
		case 'f':
			decoded = '\f'
		case 'n':
			decoded = '\n'
		case 'r':
			decoded = '\r'
		case 't':
			decoded = '\t'
		case 'u':
			r, np, err := parseJSONUnicodeEscape(body, pos)
			if err != nil {
				return 0, pos, err
			}
			pos = np
			rl := utf8.EncodeRune(rbuf[:], r)
			if outLen+rl > len(dst) {
				return 0, pos, ErrBodyTooLarge
			}
			copy(dst[outLen:], rbuf[:rl])
			outLen += rl
			continue
		default:
			return 0, pos, ErrMalformedJSON
		}
		if outLen >= len(dst) {
			return 0, pos, ErrBodyTooLarge
		}
		dst[outLen] = decoded
		outLen++
	}
	return 0, pos, ErrMalformedJSON
}

// parseJSONUnicodeEscape parses 4 hex digits after "\u" and handles UTF-16
// surrogate pairs. Rejects lone/unpaired surrogates.
func parseJSONUnicodeEscape(body []byte, pos int) (rune, int, error) {
	r1, ok := parseHex4(body, pos)
	if !ok {
		return 0, pos, ErrMalformedJSON
	}
	pos += 4
	if r1 >= 0xDC00 && r1 <= 0xDFFF {
		// Lone low surrogate.
		return 0, pos, ErrMalformedJSON
	}
	if r1 >= 0xD800 && r1 <= 0xDBFF {
		// High surrogate must be followed by \uDC00..\uDFFF.
		if pos+6 > len(body) || body[pos] != '\\' || body[pos+1] != 'u' {
			return 0, pos, ErrMalformedJSON
		}
		r2, ok := parseHex4(body, pos+2)
		if !ok || r2 < 0xDC00 || r2 > 0xDFFF {
			return 0, pos, ErrMalformedJSON
		}
		pos += 6
		cp := 0x10000 + ((r1 - 0xD800) << 10) + (r2 - 0xDC00)
		return rune(cp), pos, nil
	}
	return rune(r1), pos, nil
}

func parseHex4(b []byte, pos int) (uint32, bool) {
	if pos+4 > len(b) {
		return 0, false
	}
	var v uint32
	for i := 0; i < 4; i++ {
		c := b[pos+i]
		var d uint32
		switch {
		case c >= '0' && c <= '9':
			d = uint32(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint32(c-'A') + 10
		default:
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}
