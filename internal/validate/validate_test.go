package validate

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
)

const referenceUserJSON = `{
	"id": 48213,
	"username": "nova_k7",
	"email": "nova.k7@example.com",
	"full_name": "Nova Karim",
	"country_code": "BD",
	"city": "Dhaka",
	"age": 27,
	"signup_epoch": 1735689600,
	"last_active_epoch": 1767225600,
	"balance": "125000",
	"currency_code": "BDT",
	"bio": "hello, world",
	"website": "https://nova.example.com",
	"occupation": "Software Engineer",
	"company": "Nova Labs",
	"language_code": "en",
	"timezone": "Asia/Dhaka",
	"referral_code": "Q7ZK3M9A",
	"device_type": "desktop",
	"account_status": "active"
}`

type kvPair struct {
	key string
	val string // raw JSON value literal
}

func baseUserPairs() []kvPair {
	return []kvPair{
		{"id", "48213"},
		{"username", `"nova_k7"`},
		{"email", `"nova.k7@example.com"`},
		{"full_name", `"Nova Karim"`},
		{"country_code", `"BD"`},
		{"city", `"Dhaka"`},
		{"age", "27"},
		{"signup_epoch", "1735689600"},
		{"last_active_epoch", "1767225600"},
		{"balance", `"125000"`},
		{"currency_code", `"BDT"`},
		{"bio", `"hello, world"`},
		{"website", `"https://nova.example.com"`},
		{"occupation", `"Software Engineer"`},
		{"company", `"Nova Labs"`},
		{"language_code", `"en"`},
		{"timezone", `"Asia/Dhaka"`},
		{"referral_code", `"Q7ZK3M9A"`},
		{"device_type", `"desktop"`},
		{"account_status", `"active"`},
	}
}

func buildJSON(pairs []kvPair) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		b.WriteString(p.key)
		b.WriteString(`":`)
		b.WriteString(p.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func withOverride(key, rawVal string) []byte {
	pairs := baseUserPairs()
	for i := range pairs {
		if pairs[i].key == key {
			pairs[i].val = rawVal
			return buildJSON(pairs)
		}
	}
	pairs = append(pairs, kvPair{key, rawVal})
	return buildJSON(pairs)
}

func TestReferenceUserParseHashScoreAndRoundTrip(t *testing.T) {
	var u model.UserRaw
	if err := ParseAndValidateUserJSON([]byte(referenceUserJSON), &u); err != nil {
		t.Fatalf("ParseAndValidateUserJSON(reference) failed: %v", err)
	}

	if u.Version != 0 {
		t.Fatalf("Version = %d, want 0", u.Version)
	}

	const wantHash uint64 = 0x6d18578149795fc1
	gotHash := model.FNV1a64Canonical(&u)
	if gotHash != wantHash {
		t.Fatalf("FNV1a64Canonical = 0x%016x, want 0x%016x", gotHash, wantHash)
	}

	const wantScore uint32 = 4289308473
	gotScore := mathx.ComputeScore(gotHash, 123456789)
	if gotScore != wantScore {
		t.Fatalf("ComputeScore = %d, want %d", gotScore, wantScore)
	}

	// Round-trip through AppendUserJSON: strip ,"version":0 and re-parse.
	serialized := model.AppendUserJSON(nil, &u)
	const versionSuffix = `,"version":0}`
	if !bytes.HasSuffix(serialized, []byte(versionSuffix)) {
		t.Fatalf("serialized JSON missing version suffix: %s", serialized)
	}
	withoutVersion := append(append([]byte(nil), serialized[:len(serialized)-len(versionSuffix)]...), '}')

	var u2 model.UserRaw
	if err := ParseAndValidateUserJSON(withoutVersion, &u2); err != nil {
		t.Fatalf("re-parse of AppendUserJSON failed: %v\njson: %s", err, withoutVersion)
	}
	if u2 != u {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", u2, u)
	}
	serialized2 := model.AppendUserJSON(nil, &u2)
	if !bytes.Equal(serialized, serialized2) {
		t.Fatalf("AppendUserJSON not identical after round-trip:\n1: %s\n2: %s", serialized, serialized2)
	}
}

func TestEscapedKeyName(t *testing.T) {
	// Valid JSON escape in key: "\u0069d" == "id".
	pairs := baseUserPairs()
	pairs[0].key = `\u0069d`
	var u model.UserRaw
	if err := ParseAndValidateUserJSON(buildJSON(pairs), &u); err != nil {
		t.Fatalf("escaped key \\u0069d failed: %v", err)
	}
	if u.ID != 48213 {
		t.Fatalf("ID = %d, want 48213", u.ID)
	}
}

func TestOversizedBody413BeforeParsing(t *testing.T) {
	base := buildJSON(baseUserPairs())
	if len(base) >= MaxUserBodyBytes {
		t.Fatalf("base JSON unexpectedly large: %d", len(base))
	}

	// Exactly 4096 bytes (padded with trailing spaces) -> MUST SUCCEED.
	exact4096 := append(append([]byte(nil), base...), bytes.Repeat([]byte(" "), MaxUserBodyBytes-len(base))...)
	if len(exact4096) != MaxUserBodyBytes {
		t.Fatalf("exact4096 len = %d", len(exact4096))
	}
	var u model.UserRaw
	if err := ParseAndValidateUserJSON(exact4096, &u); err != nil {
		t.Fatalf("4096-byte valid JSON failed: %v", err)
	}

	// 4097 bytes of valid JSON -> ErrBodyTooLarge.
	over4097Valid := append(append([]byte(nil), exact4096...), ' ')
	if err := ParseAndValidateUserJSON(over4097Valid, &u); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("4097-byte valid JSON = %v, want ErrBodyTooLarge", err)
	}

	// 4097 bytes of MALFORMED garbage -> MUST STILL return ErrBodyTooLarge (413 BEFORE parse!).
	over4097Garbage := bytes.Repeat([]byte("{"), MaxUserBodyBytes+1)
	sentinel := u
	if err := ParseAndValidateUserJSON(over4097Garbage, &u); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("4097-byte malformed body = %v, want ErrBodyTooLarge", err)
	}
	if u != sentinel {
		t.Fatalf("dst was mutated on ErrBodyTooLarge")
	}
}

func TestMalformedJSON(t *testing.T) {
	valid := string(buildJSON(baseUserPairs()))
	cases := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"whitespace_only", "   \t\r\n  "},
		{"truncated_open", "{"},
		{"truncated_mid", valid[:len(valid)/2]},
		{"trailing_comma", valid[:len(valid)-1] + ",}"},
		{"trailing_garbage", valid + " extra"},
		{"trailing_number", valid + " 123"},
		{"unquoted_key", `{id: 1}`},
		{"missing_colon", `{"id" 1}`},
		{"missing_comma", `{"id": 1 "age": 27}`},
		{"array_root", `[]`},
		{"null_root", `null`},
		{"string_root", `"hello"`},
		{"number_root", `123`},
		{"bool_root", `true`},
		{"lone_high_surrogate", string(withOverride("bio", `"\uD800"`))},
		{"lone_low_surrogate", string(withOverride("bio", `"\uDC00"`))},
		{"high_surrogate_followed_by_non_low", string(withOverride("bio", `"\uD800\u0041"`))},
		{"bad_escape_x", string(withOverride("bio", `"\x41"`))},
		{"bad_unicode_hex", string(withOverride("bio", `"\u123G"`))},
		{"truncated_unicode_escape", string(withOverride("bio", `"\u12"`))},
		{"raw_newline_in_string", string(withOverride("bio", "\"line1\nline2\""))},
		{"raw_tab_in_string", string(withOverride("bio", "\"a\tb\""))},
		{"raw_nul_in_string", string(withOverride("bio", "\"a\x00b\""))},
		{"invalid_utf8_in_string", string(withOverride("bio", "\"bad\xffutf8\""))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dst model.UserRaw
			dst.ID = 999
			err := ParseAndValidateUserJSON([]byte(tc.body), &dst)
			if !errors.Is(err, ErrMalformedJSON) {
				t.Fatalf("ParseAndValidateUserJSON(%s) = %v, want ErrMalformedJSON", tc.name, err)
			}
			if dst.ID != 999 {
				t.Fatalf("dst was mutated on error")
			}
		})
	}
}

func TestMissingRequiredFields(t *testing.T) {
	// Empty object -> ErrMissingField.
	var dst model.UserRaw
	if err := ParseAndValidateUserJSON([]byte(`{}`), &dst); !errors.Is(err, ErrMissingField) {
		t.Fatalf("empty object = %v, want ErrMissingField", err)
	}

	base := baseUserPairs()
	if len(base) != 20 {
		t.Fatalf("expected 20 base fields, got %d", len(base))
	}
	for omit := 0; omit < len(base); omit++ {
		name := base[omit].key
		t.Run("omit_"+name, func(t *testing.T) {
			subset := make([]kvPair, 0, len(base)-1)
			subset = append(subset, base[:omit]...)
			subset = append(subset, base[omit+1:]...)
			var u model.UserRaw
			u.ID = 777
			err := ParseAndValidateUserJSON(buildJSON(subset), &u)
			if !errors.Is(err, ErrMissingField) {
				t.Fatalf("omitting %q: got %v, want ErrMissingField", name, err)
			}
			if u.ID != 777 {
				t.Fatalf("dst was mutated on ErrMissingField")
			}
		})
	}
}

func TestUnknownExtraFields(t *testing.T) {
	cases := []struct {
		name string
		key  string
		val  string
	}{
		{"extra_field", "extra", "1"},
		{"client_supplied_version", "version", "0"},
		{"client_supplied_version_nonzero", "version", "42"},
		{"very_long_unknown_key", strings.Repeat("k", 64), `"x"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := withOverride(tc.key, tc.val)
			var u model.UserRaw
			if err := ParseAndValidateUserJSON(body, &u); !errors.Is(err, ErrUnknownField) {
				t.Fatalf("extra field %q: got %v, want ErrUnknownField", tc.key, err)
			}
		})
	}
}

func TestDuplicateFields(t *testing.T) {
	pairs := append(baseUserPairs(), kvPair{"id", "2"})
	var u model.UserRaw
	if err := ParseAndValidateUserJSON(buildJSON(pairs), &u); !errors.Is(err, ErrDuplicateField) {
		t.Fatalf("duplicate id: got %v, want ErrDuplicateField", err)
	}

	// Duplicate via unicode escape: "id" and "\u0069d".
	pairsEsc := append(baseUserPairs(), kvPair{`\u0069d`, "2"})
	if err := ParseAndValidateUserJSON(buildJSON(pairsEsc), &u); !errors.Is(err, ErrDuplicateField) {
		t.Fatalf("duplicate escaped id: got %v, want ErrDuplicateField", err)
	}
}

func TestWrongJSONTypes(t *testing.T) {
	cases := []struct {
		name string
		key  string
		val  string
	}{
		{"bool_for_age", "age", "true"},
		{"false_for_age", "age", "false"},
		{"float_for_age", "age", "27.5"},
		{"string_for_age", "age", `"27"`},
		{"null_for_age", "age", "null"},
		{"array_for_age", "age", "[27]"},
		{"object_for_age", "age", "{}"},
		{"number_for_balance", "balance", "125000"},
		{"null_for_balance", "balance", "null"},
		{"int_for_username", "username", "12345"},
		{"null_for_bio", "bio", "null"},
		{"bool_for_bio", "bio", "false"},
		{"array_for_bio", "bio", "[]"},
		{"object_for_bio", "bio", "{}"},
		{"int_for_device_type", "device_type", "1"},
		{"null_for_account_status", "account_status", "null"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var u model.UserRaw
			if err := ParseAndValidateUserJSON(withOverride(tc.key, tc.val), &u); !errors.Is(err, ErrInvalidField) {
				t.Fatalf("%s (%s=%s): got %v, want ErrInvalidField", tc.name, tc.key, tc.val, err)
			}
		})
	}
}

func TestExactJSONUint64AcceptedAndRejected(t *testing.T) {
	// Direct unit tests for ParseExactJSONUint64.
	accept := []struct {
		raw  string
		min  uint64
		max  uint64
		want uint64
	}{
		{"0", 0, 10, 0},
		{"0.0", 0, 10, 0},
		{"0.0000", 0, 10, 0},
		{"0e999", 0, 10, 0},
		{"0e-999", 0, 10, 0},
		{"27.0", MinAge, MaxAge, 27},
		{"1e3", MinUserID, MaxUserID, 1000},
		{"1.5e2", MinUserID, MaxUserID, 150},
		{"1500e-2", MinEpoch, MaxEpoch, 15},
		{"0.00001e6", MinUserID, MaxUserID, 10},
		{"18446744073709551615", 0, math.MaxUint64, math.MaxUint64},
		{"18446744073709551615.0", 0, math.MaxUint64, math.MaxUint64},
		{"1.8446744073709551615e19", 0, math.MaxUint64, math.MaxUint64},
	}
	for _, tc := range accept {
		got, ok := ParseExactJSONUint64([]byte(tc.raw), tc.min, tc.max)
		if !ok || got != tc.want {
			t.Fatalf("ParseExactJSONUint64(%q, %d, %d) = (%d, %v), want (%d, true)", tc.raw, tc.min, tc.max, got, ok, tc.want)
		}
	}

	reject := []string{
		"",
		"27.5",
		"1e-1",
		"1e999999999999",
		"1e999999999999999999999999",
		"01",
		"-01",
		"27.",
		".5",
		"+27",
		"-1",
		"-0",
		"-0.0",
		"1e100",
		"1e",
		"1e+",
		"1e-",
		"18446744073709551616", // MaxUint64 + 1
		"99999999999999999999", // 20 digits > MaxUint64
	}
	for _, raw := range reject {
		if got, ok := ParseExactJSONUint64([]byte(raw), 0, math.MaxUint64); ok {
			t.Fatalf("ParseExactJSONUint64(%q) unexpectedly succeeded with %d", raw, got)
		}
	}

	// Integration through ParseAndValidateUserJSON.
	validSci := []struct {
		key  string
		raw  string
		want uint64
	}{
		{"age", "27.0", 27},
		{"id", "1e3", 1000},
		{"id", "1.5e2", 150},
		{"signup_epoch", "0.0", 0},
		{"signup_epoch", "1500e-2", 15},
		{"id", "0.00001e6", 10},
	}
	for _, tc := range validSci {
		var u model.UserRaw
		if err := ParseAndValidateUserJSON(withOverride(tc.key, tc.raw), &u); err != nil {
			t.Fatalf("ParseAndValidateUserJSON(%s=%s) failed: %v", tc.key, tc.raw, err)
		}
		var got uint64
		switch tc.key {
		case "id":
			got = uint64(u.ID)
		case "age":
			got = uint64(u.Age)
		case "signup_epoch":
			got = uint64(u.SignupEpoch)
		}
		if got != tc.want {
			t.Fatalf("%s=%s parsed as %d, want %d", tc.key, tc.raw, got, tc.want)
		}
	}

	invalidNums := []string{"27.5", "1e-1", "1e999999999999", "01", "27.", ".5", "+27", "-1", "-0", "1e100"}
	for _, raw := range invalidNums {
		var u model.UserRaw
		if err := ParseAndValidateUserJSON(withOverride("age", raw), &u); err == nil {
			t.Fatalf("age=%s unexpectedly accepted", raw)
		}
	}
}

func TestOutOfRangeValues(t *testing.T) {
	cases := []struct {
		name string
		key  string
		val  string
	}{
		{"id_zero", "id", "0"},
		{"id_over_max", "id", "1000001"},
		{"age_under_min", "age", "12"},
		{"age_over_max", "age", "100"},
		{"signup_epoch_over_max", "signup_epoch", "4102448801"},
		{"last_active_epoch_over_max", "last_active_epoch", "4102448801"},
		{"balance_2_pow_127", "balance", `"170141183460469231731687303715884105728"`},
		{"balance_neg_2_pow_127_minus_1", "balance", `"-170141183460469231731687303715884105729"`},
		{"balance_neg_zero", "balance", `"-0"`},
		{"balance_plus_one", "balance", `"+1"`},
		{"balance_leading_zero", "balance", `"01"`},
		{"balance_float", "balance", `"12.5"`},
		{"device_type_invalid", "device_type", `"smartwatch"`},
		{"account_status_invalid", "account_status", `"deleted"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var u model.UserRaw
			if err := ParseAndValidateUserJSON(withOverride(tc.key, tc.val), &u); !errors.Is(err, ErrInvalidField) {
				t.Fatalf("%s (%s=%s): got %v, want ErrInvalidField", tc.name, tc.key, tc.val, err)
			}
		})
	}
}

func TestControlCharsRejected(t *testing.T) {
	escapes := []struct {
		name string
		val  string
	}{
		{"nul", `"hello\u0000world"`},
		{"newline", `"hello\nworld"`},
		{"tab", `"hello\tworld"`},
		{"cr", `"hello\rworld"`},
		{"unit_sep_001f", `"hello\u001fworld"`},
		{"del_007f", `"hello\u007fworld"`},
		{"raw_del_0x7f", "\"hello\x7fworld\""},
	}

	for _, field := range []string{"full_name", "bio"} {
		for _, tc := range escapes {
			t.Run(field+"_"+tc.name, func(t *testing.T) {
				var u model.UserRaw
				if err := ParseAndValidateUserJSON(withOverride(field, tc.val), &u); !errors.Is(err, ErrControlChar) {
					t.Fatalf("%s=%s: got %v, want ErrControlChar", field, tc.val, err)
				}
			})
		}
	}
}

func TestAwkwardButLegalTextRoundTrip(t *testing.T) {
	cases := []struct {
		name     string
		field    string
		jsonVal  string
		wantText string
	}{
		{"quotes_and_backslashes", "bio", `"say \"hi\" \\ path"`, `say "hi" \ path`},
		{"xss_script_full_name", "full_name", `"<script>alert(1)</script>"`, `<script>alert(1)</script>`},
		{"sql_injection_bio", "bio", `"'; DROP TABLE users;--"`, `'; DROP TABLE users;--`},
		{"bengali_and_raw_emoji", "full_name", `"নোভা করিম 🚀"`, "নোভা করিম 🚀"},
		{"surrogate_pair_rocket_bio", "bio", `"launch \uD83D\uDE80 now"`, "launch 🚀 now"},
		{"bengali_and_surrogate_pair", "bio", `"ঢাকা \uD83D\uDE80 বাংলাদেশ"`, "ঢাকা 🚀 বাংলাদেশ"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var u model.UserRaw
			if err := ParseAndValidateUserJSON(withOverride(tc.field, tc.jsonVal), &u); err != nil {
				t.Fatalf("ParseAndValidateUserJSON(%s=%s) failed: %v", tc.field, tc.jsonVal, err)
			}
			got := u.Bio
			if tc.field == "full_name" {
				got = u.FullName
			}
			if got != tc.wantText {
				t.Fatalf("got %q, want %q", got, tc.wantText)
			}

			// Round-trip through AppendUserJSON -> strip version -> re-parse.
			serialized := model.AppendUserJSON(nil, &u)
			const versionSuffix = `,"version":0}`
			withoutVersion := append(append([]byte(nil), serialized[:len(serialized)-len(versionSuffix)]...), '}')

			var u2 model.UserRaw
			if err := ParseAndValidateUserJSON(withoutVersion, &u2); err != nil {
				t.Fatalf("round-trip re-parse failed: %v\njson: %s", err, withoutVersion)
			}
			if u2 != u {
				t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", u2, u)
			}
		})
	}
}

func TestInjectionShapedStringsInConstrainedFieldsRejected(t *testing.T) {
	cases := []struct {
		field string
		val   string
	}{
		{"username", `"admin'; DROP TABLE users;--"`},
		{"username", `"<script>alert(1)</script>"`},
		{"email", `"a@b.com'; DROP TABLE users;--"`},
		{"city", `"Dhaka<script>"`},
		{"website", `"javascript:alert(1)"`},
		{"website", `"https://example.com/<script>"`},
		{"occupation", `"Engineer'; DROP TABLE"`},
		{"company", `"Labs<script>alert(1)</script>"`},
		{"timezone", `"Asia/Dhaka;rm -rf /"`},
		{"referral_code", `"Q7ZK;DROP"`},
	}

	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			var u model.UserRaw
			if err := ParseAndValidateUserJSON(withOverride(tc.field, tc.val), &u); !errors.Is(err, ErrInvalidField) {
				t.Fatalf("%s=%s: got %v, want ErrInvalidField", tc.field, tc.val, err)
			}
		})
	}
}

func TestAllocations(t *testing.T) {
	validBody := buildJSON(baseUserPairs())
	invalidCases := []struct {
		name string
		body []byte
	}{
		{"oversized", bytes.Repeat([]byte("a"), MaxUserBodyBytes+1)},
		{"malformed", []byte(`{"id": 1,}`)},
		{"unknown_field", withOverride("extra", "1")},
		{"duplicate_field", buildJSON(append(baseUserPairs(), kvPair{"id", "2"}))},
		{"missing_field", []byte(`{}`)},
		{"invalid_age", withOverride("age", "27.5")},
		{"control_char", withOverride("bio", `"bad\nline"`)},
	}

	for _, tc := range invalidCases {
		t.Run("zero_alloc_"+tc.name, func(t *testing.T) {
			var u model.UserRaw
			allocs := testing.AllocsPerRun(100, func() {
				_ = ParseAndValidateUserJSON(tc.body, &u)
			})
			if allocs != 0 {
				t.Fatalf("hostile input %s allocated %.1f times/op, want 0", tc.name, allocs)
			}
		})
	}

	t.Run("single_alloc_valid", func(t *testing.T) {
		var u model.UserRaw
		allocs := testing.AllocsPerRun(100, func() {
			if err := ParseAndValidateUserJSON(validBody, &u); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
		if allocs > 1 {
			t.Fatalf("valid input allocated %.1f times/op, want <= 1", allocs)
		}
	})
}
