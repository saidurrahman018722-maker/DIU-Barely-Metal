package validate

import (
	"bytes"
	"strings"
	"testing"
)

func TestControlCharHelpers(t *testing.T) {
	// All control bytes 0x00..0x1F and 0x7F must be detected.
	for b := 0; b < 0x20; b++ {
		in := []byte{'a', byte(b), 'z'}
		if !HasControlChar(in) {
			t.Fatalf("HasControlChar(%q) = false, want true", in)
		}
		if _, ok := IsValidUTF8NoControl(in); ok {
			t.Fatalf("IsValidUTF8NoControl(%q) = ok, want false", in)
		}
	}
	del := []byte{'a', 0x7F, 'z'}
	if !HasControlChar(del) {
		t.Fatalf("HasControlChar(0x7F) = false, want true")
	}
	if _, ok := IsValidUTF8NoControl(del); ok {
		t.Fatalf("IsValidUTF8NoControl(0x7F) = ok, want false")
	}

	// Printable ASCII 0x20..0x7E must pass.
	var printable []byte
	for b := byte(0x20); b <= 0x7E; b++ {
		printable = append(printable, b)
	}
	if HasControlChar(printable) {
		t.Fatalf("HasControlChar(printable ASCII) = true, want false")
	}
	if n, ok := IsValidUTF8NoControl(printable); !ok || n != len(printable) {
		t.Fatalf("IsValidUTF8NoControl(printable) = (%d, %v), want (%d, true)", n, ok, len(printable))
	}

	// Valid multi-byte UTF-8 (Bengali + emoji).
	utf8Str := []byte("ঢাকা🚀")
	if HasControlChar(utf8Str) {
		t.Fatalf("HasControlChar(valid UTF-8) = true, want false")
	}
	if n, ok := IsValidUTF8NoControl(utf8Str); !ok || n != 5 {
		t.Fatalf("IsValidUTF8NoControl(%q) = (%d, %v), want (5, true)", utf8Str, n, ok)
	}

	// Invalid UTF-8 sequences.
	invalidUTF8 := [][]byte{
		{0xFF},
		{0xC0, 0xAF},
		{0xE2, 0x82},
		{0xED, 0xA0, 0x80}, // UTF-16 surrogate in UTF-8
		{'a', 0x80, 'b'},
	}
	for _, tc := range invalidUTF8 {
		if _, ok := IsValidUTF8NoControl(tc); ok {
			t.Fatalf("IsValidUTF8NoControl(%x) = ok, want false", tc)
		}
	}
}

func TestValidateNumericBounds(t *testing.T) {
	// ValidateID: 1..1_000_000
	if ValidateID(0) {
		t.Error("ValidateID(0) = true, want false")
	}
	if !ValidateID(1) {
		t.Error("ValidateID(1) = false, want true")
	}
	if !ValidateID(1_000_000) {
		t.Error("ValidateID(1_000_000) = false, want true")
	}
	if ValidateID(1_000_001) {
		t.Error("ValidateID(1_000_001) = true, want false")
	}

	// ValidateAge: 13..99
	if ValidateAge(12) {
		t.Error("ValidateAge(12) = true, want false")
	}
	if !ValidateAge(13) {
		t.Error("ValidateAge(13) = false, want true")
	}
	if !ValidateAge(99) {
		t.Error("ValidateAge(99) = false, want true")
	}
	if ValidateAge(100) {
		t.Error("ValidateAge(100) = true, want false")
	}

	// ValidateEpoch: 0..4_102_448_800
	if !ValidateEpoch(0) {
		t.Error("ValidateEpoch(0) = false, want true")
	}
	if !ValidateEpoch(4_102_448_800) {
		t.Error("ValidateEpoch(4_102_448_800) = false, want true")
	}
	if ValidateEpoch(4_102_448_801) {
		t.Error("ValidateEpoch(4_102_448_801) = true, want false")
	}
}

func TestValidateUsername(t *testing.T) {
	valid := []string{
		"abc123",                   // exact min 6
		"user_name_0123456789",     // exact max 20
		"______",                   // 6 underscores
		"012345",                   // 6 digits
	}
	for _, s := range valid {
		if !ValidateUsername([]byte(s)) {
			t.Errorf("ValidateUsername(%q) = false, want true", s)
		}
	}

	invalid := []string{
		"",
		"abc12",                     // min-1 (5)
		"user_name_01234567890",     // max+1 (21)
		"User_123",                  // uppercase
		"user-123",                  // hyphen
		"user.123",                  // dot
		"user 123",                  // space
		"admin'--",                  // SQL injection
		"<script>",                  // XSS
		"user\x0012",                // control char
		"user\x7f12",                // DEL
		"юзер12",                    // non-ASCII
	}
	for _, s := range invalid {
		if ValidateUsername([]byte(s)) {
			t.Errorf("ValidateUsername(%q) = true, want false", s)
		}
	}
}

func TestValidateEmail(t *testing.T) {
	maxEmail := strings.Repeat("a", 50) + "@example.co.uk" // 50 + 14 = 64
	overEmail := maxEmail + "a"                              // 65

	valid := []string{
		"a@b.cd",
		"alice.smith+tag_1%x-y@sub-1.example.com",
		"User01@Example.ORG",
		maxEmail,
	}
	for _, s := range valid {
		if !ValidateEmail([]byte(s)) {
			t.Errorf("ValidateEmail(%q) = false, want true", s)
		}
	}

	invalid := []string{
		"",
		"a@b.c",                          // TLD < 2
		"a@bc",                           // no dot in domain
		"a@b.12",                         // non-alpha TLD
		overEmail,                        // 65 bytes (max+1)
		"a@@b.cd",                        // double @
		"@b.cd",                          // empty local
		"a@.cd",                          // leading dot in domain
		"a@b.cd.",                        // trailing dot in domain
		"a@b..cd",                        // empty domain label
		".a@b.cd",                        // leading dot in local
		"a.@b.cd",                        // trailing dot in local
		"a..b@c.cd",                      // consecutive dots in local
		"-a@b.cd",                        // leading hyphen in local
		"a-@b.cd",                        // trailing hyphen in local
		"a@-b.cd",                        // leading hyphen in label
		"a@b-.cd",                        // trailing hyphen in label
		"a@b_c.cd",                       // underscore in domain
		"a b@c.cd",                       // space
		"a';DROP@b.cd",                   // SQL injection
		"<script>@b.cd",                  // XSS
		"a@b.cd\n",                       // control char
		"a@b.cd\x7f",                     // DEL
		"alíce@b.cd",                     // non-ASCII
	}
	for _, s := range invalid {
		if ValidateEmail([]byte(s)) {
			t.Errorf("ValidateEmail(%q) = true, want false", s)
		}
	}
}

func TestValidateFullNameAndBio(t *testing.T) {
	// Exact rune boundaries with multi-byte UTF-8 (40 runes of 3-byte Bengali = 120 bytes).
	bn40 := strings.Repeat("ক", 40)
	bn41 := strings.Repeat("ক", 41)
	emoji40 := strings.Repeat("🚀", 40) // 160 bytes, 40 runes
	emoji41 := strings.Repeat("🚀", 41) // 164 bytes, 41 runes

	awkwardLegal := []string{
		"A",
		`O'Brien "The Boss" \ Jr.`,
		`<script>alert(1)</script>`,
		`'; DROP TABLE users;--`,
		"রহিম উদ্দিন 🚀",
		bn40,
		emoji40,
	}
	for _, s := range awkwardLegal {
		if !ValidateFullName([]byte(s)) {
			t.Errorf("ValidateFullName(%q) = false, want true", s)
		}
		if !ValidateBio([]byte(s)) {
			t.Errorf("ValidateBio(%q) = false, want true", s)
		}
	}

	// Empty: rejected for full_name, accepted for bio.
	if ValidateFullName([]byte("")) {
		t.Error("ValidateFullName(\"\") = true, want false")
	}
	if !ValidateBio([]byte("")) {
		t.Error("ValidateBio(\"\") = false, want true")
	}

	// Rune overflow.
	if ValidateFullName([]byte(bn41)) {
		t.Error("ValidateFullName(41 Bengali runes) = true, want false")
	}
	if ValidateFullName([]byte(emoji41)) {
		t.Error("ValidateFullName(41 emoji runes) = true, want false")
	}
	if !ValidateBio([]byte(strings.Repeat("🚀", 120))) {
		t.Error("ValidateBio(120 emoji runes) = false, want true")
	}
	if ValidateBio([]byte(strings.Repeat("🚀", 121))) {
		t.Error("ValidateBio(121 emoji runes) = true, want false")
	}

	// Control characters and invalid UTF-8 rejected in both.
	bad := [][]byte{
		{'a', 0x00, 'b'},
		{'a', '\n', 'b'},
		{'a', '\r', 'b'},
		{'a', '\t', 'b'},
		{'a', 0x1F, 'b'},
		{'a', 0x7F, 'b'},
		{0xFF, 0xFE},
	}
	for _, tc := range bad {
		if ValidateFullName(tc) {
			t.Errorf("ValidateFullName(%x) = true, want false", tc)
		}
		if ValidateBio(tc) {
			t.Errorf("ValidateBio(%x) = true, want false", tc)
		}
	}
}

func TestValidateFixedCodeFields(t *testing.T) {
	// CountryCode: ^[A-Z]{2}$
	if !ValidateCountryCode([]byte("BD")) || !ValidateCountryCode([]byte("US")) {
		t.Error("ValidateCountryCode valid failed")
	}
	for _, s := range []string{"", "B", "BDA", "bd", "B1", "B ", "B\x00"} {
		if ValidateCountryCode([]byte(s)) {
			t.Errorf("ValidateCountryCode(%q) = true, want false", s)
		}
	}

	// CurrencyCode: ^[A-Z]{3}$
	if !ValidateCurrencyCode([]byte("BDT")) || !ValidateCurrencyCode([]byte("USD")) {
		t.Error("ValidateCurrencyCode valid failed")
	}
	for _, s := range []string{"", "US", "USDT", "usd", "US1", "US ", "U\x00D"} {
		if ValidateCurrencyCode([]byte(s)) {
			t.Errorf("ValidateCurrencyCode(%q) = true, want false", s)
		}
	}

	// LanguageCode: ^[a-z]{2}$
	if !ValidateLanguageCode([]byte("bn")) || !ValidateLanguageCode([]byte("en")) {
		t.Error("ValidateLanguageCode valid failed")
	}
	for _, s := range []string{"", "e", "eng", "EN", "e1", "e ", "e\x00"} {
		if ValidateLanguageCode([]byte(s)) {
			t.Errorf("ValidateLanguageCode(%q) = true, want false", s)
		}
	}

	// ReferralCode: ^[A-Z0-9]{8}$
	if !ValidateReferralCode([]byte("REF01234")) || !ValidateReferralCode([]byte("ABCDEFGH")) {
		t.Error("ValidateReferralCode valid failed")
	}
	for _, s := range []string{"", "REF0123", "REF012345", "ref01234", "REF-1234", "REF_1234", "REF'1234", "REF\x001234"} {
		if ValidateReferralCode([]byte(s)) {
			t.Errorf("ValidateReferralCode(%q) = true, want false", s)
		}
	}
}

func TestValidateCity(t *testing.T) {
	valid := []string{
		"A",                       // exact min 1
		"Dhaka",
		"New York",
		"Cox's Bazar",
		"Saint-Denis",
		strings.Repeat("a", 40),   // exact max 40
	}
	for _, s := range valid {
		if !ValidateCity([]byte(s)) {
			t.Errorf("ValidateCity(%q) = false, want true", s)
		}
	}

	invalid := []string{
		"",
		strings.Repeat("a", 41),   // max+1
		" Dhaka",                  // leading space
		"-Dhaka",                  // leading hyphen
		"'Dhaka",                  // leading apostrophe
		"Dhaka1",                  // digit
		"Dhaka; DROP TABLE",       // SQL injection
		"Dhaka=1",                 // '='
		"<script>",                // XSS
		"Dhaka\n",                 // control char
		"Dhaka\x7f",               // DEL
		"ঢাকা",                    // non-ASCII
	}
	for _, s := range invalid {
		if ValidateCity([]byte(s)) {
			t.Errorf("ValidateCity(%q) = true, want false", s)
		}
	}
}

func TestValidateWebsite(t *testing.T) {
	maxURL := "https://example.com/" + strings.Repeat("a", 100) // 20 + 100 = 120
	overURL := maxURL + "a"                                     // 121

	valid := []string{
		"",
		"http://example.com",
		"https://sub.example.co.uk:8443/path/to/page?a=1&b=2#top",
		"https://example.com:65535/users/@alice/profile?q=hello%20world",
		"http://a.b:1/~user/v1.2_beta(1)",
		maxURL,
	}
	for _, s := range valid {
		if !ValidateWebsite([]byte(s)) {
			t.Errorf("ValidateWebsite(%q) = false, want true", s)
		}
	}

	invalid := []string{
		overURL,
		"ftp://example.com",
		"javascript:alert(1)",
		"example.com",
		"http://",
		"https://localhost",                 // no dot in host
		"https://.example.com",              // leading dot
		"https://example.com.",              // trailing dot
		"https://a..b.com",                  // empty label
		"https://-a.com",                    // leading hyphen
		"https://a-.com",                    // trailing hyphen
		"https://example.com:0",             // port 0
		"https://example.com:080",           // leading zero port
		"https://example.com:65536",         // port > 65535
		"https://example.com:abc",           // non-numeric port
		"https://example.com/a b",           // space
		"https://example.com/<script>",      // < >
		`https://example.com/"x"`,           // quotes
		"https://example.com/'OR'1'='1",     // single quote
		"https://example.com/`id`",          // backtick
		"https://example.com/{x}",           // braces
		"https://example.com/a|b",           // pipe
		"https://example.com/a^b",           // caret
		`https://example.com/a\b`,           // backslash
		"https://example.com/%ZZ",           // bad percent-encoding
		"https://example.com/%2",            // truncated percent-encoding
		"https://example.com/a\x00b",        // control char
		"https://example.com/ঢাকা",          // non-ASCII
	}
	for _, s := range invalid {
		if ValidateWebsite([]byte(s)) {
			t.Errorf("ValidateWebsite(%q) = true, want false", s)
		}
	}
}

func TestValidateOccupationAndCompany(t *testing.T) {
	bn40 := strings.Repeat("ক", 40)
	bn41 := strings.Repeat("ক", 41)

	valid := []string{
		"A",
		"Software Engineer",
		"R&D Lead (C++/Go)",
		"VP, Product & Ops - Sr. Dev/Ops",
		"O'Brien's Bakery + Cafe",
		"সফটওয়্যার প্রকৌশলী",
		bn40,
	}
	for _, s := range valid {
		if !ValidateOccupation([]byte(s)) {
			t.Errorf("ValidateOccupation(%q) = false, want true", s)
		}
		if !ValidateCompany([]byte(s)) {
			t.Errorf("ValidateCompany(%q) = false, want true", s)
		}
	}

	// Empty: rejected for occupation, accepted for company.
	if ValidateOccupation([]byte("")) {
		t.Error("ValidateOccupation(\"\") = true, want false")
	}
	if !ValidateCompany([]byte("")) {
		t.Error("ValidateCompany(\"\") = false, want true")
	}

	invalid := []string{
		"   ",
		"---",
		"(&+)",
		bn41,
		strings.Repeat("a", 41),
		`Engineer; DROP TABLE`,
		`<script>alert(1)</script>`,
		`"Admin"`,
		`a\b`,
		`a=b`,
		`$HOME`,
		"`id`",
		`{a}`,
		`[a]`,
		`a*b`,
		`a?b`,
		`a%b`,
		`a|b`,
		`a~b`,
		`a^b`,
		`a@b`,
		`a#b`,
		`a!b`,
		`a:b`,
		"Eng\x00ineer",
		"Eng\nineer",
		"Eng\x7fineer",
		string([]byte{0xFF, 'a'}),
	}
	for _, s := range invalid {
		if ValidateOccupation([]byte(s)) {
			t.Errorf("ValidateOccupation(%q) = true, want false", s)
		}
		if ValidateCompany([]byte(s)) {
			t.Errorf("ValidateCompany(%q) = true, want false", s)
		}
	}
}

func TestValidateTimezone(t *testing.T) {
	valid := []string{
		"UTC",                               // exact min 3
		"GMT",
		"Asia/Dhaka",
		"America/Argentina/Buenos_Aires",
		"Etc/GMT+6",
		"Etc/GMT-12",
		strings.Repeat("A", 32),             // exact max 32
	}
	for _, s := range valid {
		if !ValidateTimezone([]byte(s)) {
			t.Errorf("ValidateTimezone(%q) = false, want true", s)
		}
	}

	invalid := []string{
		"",
		"UT",                                // min-1 (2)
		strings.Repeat("A", 33),             // max+1 (33)
		"/UTC",                              // leading /
		"UTC/",                              // trailing /
		"Asia//Dhaka",                       // empty segment
		"Asia/../Dhaka",                     // dot-dot
		"123/456",                           // leading digit
		"Asia Dhaka",                        // space
		"UTC;DROP",                          // injection
		"UTC\n",                             // control char
		"UTC\x7f",                           // DEL
	}
	for _, s := range invalid {
		if ValidateTimezone([]byte(s)) {
			t.Errorf("ValidateTimezone(%q) = true, want false", s)
		}
	}
}

func TestValidateFileName(t *testing.T) {
	valid := [][]byte{
		[]byte("a"),
		[]byte("report.pdf"),
		[]byte("../../etc/passwd"), // legal as metadata string
		[]byte("/abs/path/file.bin"),
		bytes.Repeat([]byte("f"), 255),
		[]byte("নথি.txt"),
	}
	for _, tc := range valid {
		if !ValidateFileName(tc) {
			t.Errorf("ValidateFileName(%q) = false, want true", tc)
		}
	}

	invalid := [][]byte{
		{},
		bytes.Repeat([]byte("f"), 256),
		[]byte("bad\x00name"),
		[]byte("bad\rname"),
		[]byte("bad\nname"),
		[]byte("bad\tname"),
		[]byte("bad\x1fname"),
		[]byte("bad\x7fname"),
	}
	for _, tc := range invalid {
		if ValidateFileName(tc) {
			t.Errorf("ValidateFileName(%q) = true, want false", tc)
		}
	}
}

func TestParseSortField(t *testing.T) {
	want := []struct {
		name  string
		field SortField
	}{
		{"id", SortID},
		{"username", SortUsername},
		{"email", SortEmail},
		{"full_name", SortFullName},
		{"country_code", SortCountryCode},
		{"city", SortCity},
		{"age", SortAge},
		{"signup_epoch", SortSignupEpoch},
		{"last_active_epoch", SortLastActiveEpoch},
		{"balance", SortBalance},
		{"currency_code", SortCurrencyCode},
		{"language_code", SortLanguageCode},
		{"timezone", SortTimezone},
	}

	if SortID != 0 {
		t.Fatalf("SortID = %d, want 0", SortID)
	}
	if len(want) != 13 {
		t.Fatalf("expected 13 sort fields, got %d", len(want))
	}

	for _, tc := range want {
		got, ok := ParseSortField([]byte(tc.name))
		if !ok || got != tc.field {
			t.Errorf("ParseSortField(%q) = (%d, %v), want (%d, true)", tc.name, got, ok, tc.field)
		}
	}

	unknown := []string{
		"",
		"ID",
		"version",
		"bio",
		"website",
		"occupation",
		"company",
		"referral_code",
		"device_type",
		"account_status",
		"id; DROP TABLE",
	}
	for _, s := range unknown {
		if _, ok := ParseSortField([]byte(s)); ok {
			t.Errorf("ParseSortField(%q) = ok, want false", s)
		}
	}
}
