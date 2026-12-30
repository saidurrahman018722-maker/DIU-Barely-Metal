package validate

import (
	"errors"
	"unicode"
	"unicode/utf8"
)

// Validation bounds and size limits.
const (
	MaxUserBodyBytes = 4096

	MinUserID uint64 = 1
	MaxUserID uint64 = 1_000_000

	MinAge uint64 = 13
	MaxAge uint64 = 99

	MinEpoch uint64 = 0
	MaxEpoch uint64 = 4_102_448_800 // exact rulebook §4.1 upper bound

	MinFileBytes     = 4096
	MaxFileBytes     = 262144
	MaxFileNameBytes = 255

	cityAllowSpace = true // GOLDEN-SERVER SYNC
)

// Sentinel validation errors.
var (
	ErrBodyTooLarge   = errors.New("validate: request body too large")
	ErrMalformedJSON  = errors.New("validate: malformed JSON")
	ErrInvalidField   = errors.New("validate: invalid field value")
	ErrMissingField   = errors.New("validate: missing required field")
	ErrUnknownField   = errors.New("validate: unknown field")
	ErrDuplicateField = errors.New("validate: duplicate field")
	ErrControlChar    = errors.New("validate: prohibited control character")
)

// ASCII character class bitmasks for zero-allocation byte lookup.
const (
	clsLower    uint16 = 1 << iota // a-z
	clsUpper                       // A-Z
	clsDigit                       // 0-9
	clsHex                         // 0-9 A-F a-f
	clsUser                        // a-z 0-9 _
	clsEmailL                      // A-Z a-z 0-9 . _ % + -
	clsHost                        // A-Z a-z 0-9 -
	clsCity                        // A-Z a-z ' -
	clsTZ                          // A-Z a-z 0-9 _ + -
	clsOccASCII                    // A-Z a-z 0-9 space . , ' - / & + ( )
	clsURLTail                     // RFC 3986 safe path/query/fragment chars (excluding %)

	clsAlpha = clsLower | clsUpper
	clsAlnum = clsAlpha | clsDigit
)

var asciiTable [256]uint16

func init() {
	for c := 'a'; c <= 'z'; c++ {
		asciiTable[c] |= clsLower | clsUser | clsEmailL | clsHost | clsCity | clsTZ | clsOccASCII | clsURLTail
	}
	for c := 'A'; c <= 'Z'; c++ {
		asciiTable[c] |= clsUpper | clsEmailL | clsHost | clsCity | clsTZ | clsOccASCII | clsURLTail
	}
	for c := '0'; c <= '9'; c++ {
		asciiTable[c] |= clsDigit | clsHex | clsUser | clsEmailL | clsHost | clsTZ | clsOccASCII | clsURLTail
	}
	for c := 'a'; c <= 'f'; c++ {
		asciiTable[c] |= clsHex
	}
	for c := 'A'; c <= 'F'; c++ {
		asciiTable[c] |= clsHex
	}

	asciiTable['_'] |= clsUser | clsEmailL | clsTZ | clsURLTail
	asciiTable['.'] |= clsEmailL | clsOccASCII | clsURLTail
	asciiTable['%'] |= clsEmailL
	asciiTable['+'] |= clsEmailL | clsTZ | clsOccASCII | clsURLTail
	asciiTable['-'] |= clsEmailL | clsHost | clsCity | clsTZ | clsOccASCII | clsURLTail
	asciiTable['\''] |= clsCity | clsOccASCII

	// Remaining occupation/company ASCII punctuation & space.
	for _, c := range []byte{' ', ',', '/', '&', '(', ')'} {
		asciiTable[c] |= clsOccASCII
	}

	// Remaining RFC 3986 safe path/query/fragment chars (explicitly excluding
	// control chars, whitespace, < > " ' ` { } | ^ \ [ ] and non-ASCII).
	for _, c := range []byte{'~', '/', '?', '#', ':', '@', '&', '=', '$', ',', '!', '*', '(', ')', ';'} {
		asciiTable[c] |= clsURLTail
	}
}

// HasControlChar returns true if b contains any ASCII control byte (< 0x20 or == 0x7F).
func HasControlChar(b []byte) bool {
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c < 0x20 || c == 0x7F {
			return true
		}
	}
	return false
}

// IsValidUTF8NoControl validates that b is valid UTF-8 and contains no control
// characters (< 0x20 or == 0x7F), returning the Unicode rune count on success.
func IsValidUTF8NoControl(b []byte) (runeCount int, ok bool) {
	i := 0
	n := len(b)
	for i < n {
		c := b[i]
		if c < 0x80 {
			if c < 0x20 || c == 0x7F {
				return 0, false
			}
			runeCount++
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			return 0, false
		}
		runeCount++
		i += size
	}
	return runeCount, true
}

// ValidateID checks that v is within [MinUserID, MaxUserID].
func ValidateID(v uint64) bool {
	return v >= MinUserID && v <= MaxUserID
}

// ValidateUsername checks 6..20 bytes matching ^[a-z0-9_]+$.
func ValidateUsername(b []byte) bool {
	if len(b) < 6 || len(b) > 20 {
		return false
	}
	for i := 0; i < len(b); i++ {
		if asciiTable[b[i]]&clsUser == 0 {
			return false
		}
	}
	return true
}

// ValidateEmail checks an email address.
// GOLDEN-SERVER SYNC: 5..64 bytes, printable ASCII no whitespace/control/injection chars,
// exactly one @, non-empty local part ([A-Za-z0-9._%+\-], starts/ends [A-Za-z0-9], no ..),
// domain part >= 3 bytes with at least one ., dot-separated non-empty labels
// ([A-Za-z0-9\-], start/end [A-Za-z0-9]), TLD >= 2 ASCII letters [A-Za-z].
func ValidateEmail(b []byte) bool {
	n := len(b)
	if n < 5 || n > 64 {
		return false
	}

	at := -1
	for i := 0; i < n; i++ {
		if b[i] == '@' {
			if at != -1 {
				return false // multiple '@'
			}
			at = i
		}
	}
	if at <= 0 {
		return false // missing '@' or empty local part
	}

	local := b[:at]
	domain := b[at+1:]
	if len(domain) < 3 {
		return false
	}

	// Local part: starts/ends with [A-Za-z0-9], chars in [A-Za-z0-9._%+-], no "..".
	if asciiTable[local[0]]&clsAlnum == 0 || asciiTable[local[len(local)-1]]&clsAlnum == 0 {
		return false
	}
	var prev byte
	for i := 0; i < len(local); i++ {
		c := local[i]
		if asciiTable[c]&clsEmailL == 0 {
			return false
		}
		if c == '.' && prev == '.' {
			return false
		}
		prev = c
	}

	// Domain part: dot-separated non-empty labels, at least one '.',
	// each label [A-Za-z0-9-] starting/ending [A-Za-z0-9], TLD >= 2 [A-Za-z].
	dotCount := 0
	labelStart := 0
	for i := 0; i <= len(domain); i++ {
		if i == len(domain) || domain[i] == '.' {
			labelLen := i - labelStart
			if labelLen == 0 {
				return false // leading '.', trailing '.', or ".."
			}
			if asciiTable[domain[labelStart]]&clsAlnum == 0 || asciiTable[domain[i-1]]&clsAlnum == 0 {
				return false
			}
			if i == len(domain) {
				// Final label (TLD): at least 2 ASCII letters.
				if dotCount == 0 || labelLen < 2 {
					return false
				}
				for j := labelStart; j < i; j++ {
					if asciiTable[domain[j]]&clsAlpha == 0 {
						return false
					}
				}
			} else {
				dotCount++
			}
			labelStart = i + 1
			continue
		}
		if asciiTable[domain[i]]&clsHost == 0 {
			return false
		}
	}
	return dotCount >= 1
}

// ValidateFullName checks 1..40 Unicode runes, valid UTF-8, no control chars.
// Quotes, backslashes, < >, SQL keywords, and non-ASCII UTF-8 are accepted.
func ValidateFullName(b []byte) bool {
	if len(b) == 0 || len(b) > 40*utf8.UTFMax {
		return false
	}
	n, ok := IsValidUTF8NoControl(b)
	return ok && n >= 1 && n <= 40
}

// ValidateCountryCode checks exact 2 bytes matching ^[A-Z]{2}$.
func ValidateCountryCode(b []byte) bool {
	return len(b) == 2 &&
		asciiTable[b[0]]&clsUpper != 0 &&
		asciiTable[b[1]]&clsUpper != 0
}

// ValidateCity checks a city name.
// GOLDEN-SERVER SYNC: 1..40 bytes, ^[A-Za-z][A-Za-z'\- ]*$ (space controlled by cityAllowSpace).
func ValidateCity(b []byte) bool {
	if len(b) < 1 || len(b) > 40 {
		return false
	}
	if asciiTable[b[0]]&clsAlpha == 0 {
		return false
	}
	for i := 1; i < len(b); i++ {
		c := b[i]
		if asciiTable[c]&clsCity != 0 || (cityAllowSpace && c == ' ') {
			continue
		}
		return false
	}
	return true
}

// ValidateAge checks that v is within [MinAge, MaxAge].
func ValidateAge(v uint64) bool {
	return v >= MinAge && v <= MaxAge
}

// ValidateEpoch checks that v is within [MinEpoch, MaxEpoch].
func ValidateEpoch(v uint64) bool {
	return v >= MinEpoch && v <= MaxEpoch
}

// ValidateCurrencyCode checks exact 3 bytes matching ^[A-Z]{3}$.
func ValidateCurrencyCode(b []byte) bool {
	return len(b) == 3 &&
		asciiTable[b[0]]&clsUpper != 0 &&
		asciiTable[b[1]]&clsUpper != 0 &&
		asciiTable[b[2]]&clsUpper != 0
}

// ValidateBio checks 0..120 Unicode runes (empty allowed), valid UTF-8, no control chars.
// Quotes, backslashes, < >, SQL keywords, and non-ASCII UTF-8 are accepted.
func ValidateBio(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if len(b) > 120*utf8.UTFMax {
		return false
	}
	n, ok := IsValidUTF8NoControl(b)
	return ok && n <= 120
}

// ValidateWebsite checks an optional HTTP/HTTPS URL.
// GOLDEN-SERVER SYNC: 0..120 bytes; empty "" is valid; otherwise starts with
// http:// or https://, no control/whitespace/<>"'`{}|^/non-ASCII, valid host
// with at least one . (no empty labels .., optional :port in 1..65535), RFC 3986
// safe path/query/fragment chars.
func ValidateWebsite(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if len(b) > 120 {
		return false
	}

	var rest []byte
	if len(b) > 7 &&
		b[0] == 'h' && b[1] == 't' && b[2] == 't' && b[3] == 'p' &&
		b[4] == ':' && b[5] == '/' && b[6] == '/' {
		rest = b[7:]
	} else if len(b) > 8 &&
		b[0] == 'h' && b[1] == 't' && b[2] == 't' && b[3] == 'p' && b[4] == 's' &&
		b[5] == ':' && b[6] == '/' && b[7] == '/' {
		rest = b[8:]
	} else {
		return false
	}

	// Split authority from path/query/fragment.
	authEnd := len(rest)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '/' || c == '?' || c == '#' {
			authEnd = i
			break
		}
	}
	authority := rest[:authEnd]
	tail := rest[authEnd:]
	if len(authority) == 0 {
		return false
	}

	// Split optional :port from host.
	host := authority
	colonIdx := -1
	for i := 0; i < len(authority); i++ {
		if authority[i] == ':' {
			if colonIdx != -1 {
				return false // multiple colons
			}
			colonIdx = i
		}
	}
	if colonIdx != -1 {
		host = authority[:colonIdx]
		port := authority[colonIdx+1:]
		if len(port) == 0 || len(port) > 5 || port[0] == '0' {
			return false
		}
		var portNum uint32
		for i := 0; i < len(port); i++ {
			c := port[i]
			if c < '0' || c > '9' {
				return false
			}
			portNum = portNum*10 + uint32(c-'0')
		}
		if portNum < 1 || portNum > 65535 {
			return false
		}
	}
	if len(host) < 3 {
		return false
	}

	// Validate host labels: at least one '.', no empty labels, each [A-Za-z0-9-]
	// starting and ending with [A-Za-z0-9].
	dotCount := 0
	labelStart := 0
	for i := 0; i <= len(host); i++ {
		if i == len(host) || host[i] == '.' {
			if i == labelStart {
				return false
			}
			if asciiTable[host[labelStart]]&clsAlnum == 0 || asciiTable[host[i-1]]&clsAlnum == 0 {
				return false
			}
			if i < len(host) {
				dotCount++
			}
			labelStart = i + 1
			continue
		}
		if asciiTable[host[i]]&clsHost == 0 {
			return false
		}
	}
	if dotCount == 0 {
		return false
	}

	// Validate path/query/fragment tail.
	for i := 0; i < len(tail); i++ {
		c := tail[i]
		if c == '%' {
			if i+2 >= len(tail) ||
				asciiTable[tail[i+1]]&clsHex == 0 ||
				asciiTable[tail[i+2]]&clsHex == 0 {
				return false
			}
			i += 2
			continue
		}
		if asciiTable[c]&clsURLTail == 0 {
			return false
		}
	}
	return true
}

// ValidateOccupation checks a non-empty occupation string.
// GOLDEN-SERVER SYNC: 1..40 Unicode runes, valid UTF-8, no control chars;
// name-like charset allowing Unicode letters, digits, space ' ', and
// . , ' - / & + ( ) (must contain at least one letter/digit; strictly rejects
// SQL/XSS injection chars ";<>\=$`{}[]*?%|~^@#!:` and control chars).
func ValidateOccupation(b []byte) bool {
	if len(b) == 0 || len(b) > 40*utf8.UTFMax {
		return false
	}
	runes := 0
	hasAlnum := false
	i := 0
	for i < len(b) {
		c := b[i]
		if c < 0x80 {
			m := asciiTable[c]
			if m&clsOccASCII == 0 {
				return false
			}
			if m&clsAlnum != 0 {
				hasAlnum = true
			}
			runes++
			if runes > 40 {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			return false
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlnum = true
		} else if !unicode.IsMark(r) {
			return false
		}
		runes++
		if runes > 40 {
			return false
		}
		i += size
	}
	return runes >= 1 && hasAlnum
}

// ValidateCompany checks an optional company name.
// GOLDEN-SERVER SYNC: 0..40 Unicode runes; empty "" allowed, otherwise same
// name-like charset as ValidateOccupation.
func ValidateCompany(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	return ValidateOccupation(b)
}

// ValidateLanguageCode checks exact 2 bytes matching ^[a-z]{2}$.
func ValidateLanguageCode(b []byte) bool {
	return len(b) == 2 &&
		asciiTable[b[0]]&clsLower != 0 &&
		asciiTable[b[1]]&clsLower != 0
}

// ValidateTimezone checks a timezone identifier.
// GOLDEN-SERVER SYNC: 3..32 bytes, ^[A-Za-z][A-Za-z0-9_+\-]*(/[A-Za-z0-9_+\-]+)*$
// (e.g. UTC, Asia/Dhaka, America/Argentina/Buenos_Aires, Etc/GMT+6; rejects
// leading/trailing /, //, .., spaces, control chars).
func ValidateTimezone(b []byte) bool {
	n := len(b)
	if n < 3 || n > 32 {
		return false
	}
	if asciiTable[b[0]]&clsAlpha == 0 {
		return false
	}
	for i := 1; i < n; i++ {
		c := b[i]
		if c == '/' {
			if i == n-1 || b[i-1] == '/' {
				return false
			}
			continue
		}
		if asciiTable[c]&clsTZ == 0 {
			return false
		}
	}
	return true
}

// ValidateReferralCode checks exact 8 bytes matching ^[A-Z0-9]{8}$.
func ValidateReferralCode(b []byte) bool {
	if len(b) != 8 {
		return false
	}
	for i := 0; i < 8; i++ {
		if asciiTable[b[i]]&(clsUpper|clsDigit) == 0 {
			return false
		}
	}
	return true
}

// ValidateFileName checks §4.6 file metadata name: 1..255 bytes, no control
// chars (< 0x20 or == 0x7F). Metadata only (so '/' or '..' are legal).
func ValidateFileName(b []byte) bool {
	if len(b) < 1 || len(b) > MaxFileNameBytes {
		return false
	}
	return !HasControlChar(b)
}

// SortField identifies a supported /search/query sort column.
// GOLDEN-SERVER SYNC
type SortField uint8

const (
	SortID SortField = iota
	SortUsername
	SortEmail
	SortFullName
	SortCountryCode
	SortCity
	SortAge
	SortSignupEpoch
	SortLastActiveEpoch
	SortBalance
	SortCurrencyCode
	SortLanguageCode
	SortTimezone
)

// ParseSortField parses a /search/query sort field name without allocating.
// GOLDEN-SERVER SYNC
func ParseSortField(b []byte) (SortField, bool) {
	switch string(b) {
	case "id":
		return SortID, true
	case "username":
		return SortUsername, true
	case "email":
		return SortEmail, true
	case "full_name":
		return SortFullName, true
	case "country_code":
		return SortCountryCode, true
	case "city":
		return SortCity, true
	case "age":
		return SortAge, true
	case "signup_epoch":
		return SortSignupEpoch, true
	case "last_active_epoch":
		return SortLastActiveEpoch, true
	case "balance":
		return SortBalance, true
	case "currency_code":
		return SortCurrencyCode, true
	case "language_code":
		return SortLanguageCode, true
	case "timezone":
		return SortTimezone, true
	default:
		return 0, false
	}
}
