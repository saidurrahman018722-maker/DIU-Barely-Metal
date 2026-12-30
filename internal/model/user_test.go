package model

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"barelymetal/internal/mathx"
)

func referenceUser() UserRaw {
	return UserRaw{
		ID:              48213,
		Username:        "nova_k7",
		Email:           "nova.k7@example.com",
		FullName:        "Nova Karim",
		CountryCode:     "BD",
		City:            "Dhaka",
		Age:             27,
		SignupEpoch:     1735689600,
		LastActiveEpoch: 1767225600,
		Balance:         mathx.Int128{Lo: 125000, Hi: 0},
		CurrencyCode:    "BDT",
		Bio:             "hello, world",
		Website:         "https://nova.example.com",
		Occupation:      "Software Engineer",
		Company:         "Nova Labs",
		LanguageCode:    "en",
		Timezone:        "Asia/Dhaka",
		ReferralCode:    "Q7ZK3M9A",
		DeviceType:      DeviceDesktop,
		AccountStatus:   StatusActive,
		Version:         0,
	}
}

func TestReferenceVectorFNVAndScore(t *testing.T) {
	u := referenceUser()

	const wantHash uint64 = 0x6d18578149795fc1
	const salt uint64 = 123456789
	const wantScore uint32 = 4289308473

	gotHash := FNV1a64Canonical(&u)
	if gotHash != wantHash {
		t.Fatalf("FNV1a64Canonical() = 0x%016x, want 0x%016x", gotHash, wantHash)
	}

	gotScore := mathx.ComputeScore(gotHash, salt)
	if gotScore != wantScore {
		t.Fatalf("ComputeScore(0x%016x, %d) = %d, want %d", gotHash, salt, gotScore, wantScore)
	}

	// Version must NOT affect FNV1a64Canonical.
	u.Version = 99
	gotHashV99 := FNV1a64Canonical(&u)
	if gotHashV99 != wantHash {
		t.Fatalf("FNV1a64Canonical() with Version=99 = 0x%016x, want 0x%016x", gotHashV99, wantHash)
	}
}

func TestEnums(t *testing.T) {
	deviceCases := []struct {
		tok  string
		want uint8
	}{
		{"mobile", DeviceMobile},
		{"desktop", DeviceDesktop},
		{"tablet", DeviceTablet},
		{"api", DeviceAPI},
	}
	for _, tc := range deviceCases {
		got, ok := ParseDeviceType([]byte(tc.tok))
		if !ok || got != tc.want {
			t.Fatalf("ParseDeviceType(%q) = (%d, %v), want (%d, true)", tc.tok, got, ok, tc.want)
		}
		if s := DeviceTypeString(tc.want); s != tc.tok {
			t.Fatalf("DeviceTypeString(%d) = %q, want %q", tc.want, s, tc.tok)
		}
	}
	for _, bad := range []string{"", "Mobile", "DESKTOP", "web", "mobile "} {
		if _, ok := ParseDeviceType([]byte(bad)); ok {
			t.Fatalf("ParseDeviceType(%q) unexpectedly succeeded", bad)
		}
	}
	if s := DeviceTypeString(4); s != "" {
		t.Fatalf("DeviceTypeString(4) = %q, want empty", s)
	}

	statusCases := []struct {
		tok  string
		want uint8
	}{
		{"active", StatusActive},
		{"pending", StatusPending},
		{"suspended", StatusSuspended},
		{"closed", StatusClosed},
	}
	for _, tc := range statusCases {
		got, ok := ParseAccountStatus([]byte(tc.tok))
		if !ok || got != tc.want {
			t.Fatalf("ParseAccountStatus(%q) = (%d, %v), want (%d, true)", tc.tok, got, ok, tc.want)
		}
		if s := AccountStatusString(tc.want); s != tc.tok {
			t.Fatalf("AccountStatusString(%d) = %q, want %q", tc.want, s, tc.tok)
		}
	}
	for _, bad := range []string{"", "Active", "CLOSED", "deleted", "active\n"} {
		if _, ok := ParseAccountStatus([]byte(bad)); ok {
			t.Fatalf("ParseAccountStatus(%q) unexpectedly succeeded", bad)
		}
	}
	if s := AccountStatusString(4); s != "" {
		t.Fatalf("AccountStatusString(4) = %q, want empty", s)
	}
}

func TestUserRawPool(t *testing.T) {
	// ReleaseUserRaw(nil) must not panic.
	ReleaseUserRaw(nil)

	u := AcquireUserRaw()
	*u = referenceUser()
	u.Version = 42
	ReleaseUserRaw(u)

	// Immediately after release, the struct fields must be zeroed.
	if *u != (UserRaw{}) {
		t.Fatalf("ReleaseUserRaw did not zero struct: %+v", *u)
	}
}

type jsonUserView struct {
	ID              uint32 `json:"id"`
	Username        string `json:"username"`
	Email           string `json:"email"`
	FullName        string `json:"full_name"`
	CountryCode     string `json:"country_code"`
	City            string `json:"city"`
	Age             uint8  `json:"age"`
	SignupEpoch     uint32 `json:"signup_epoch"`
	LastActiveEpoch uint32 `json:"last_active_epoch"`
	Balance         string `json:"balance"`
	CurrencyCode    string `json:"currency_code"`
	Bio             string `json:"bio"`
	Website         string `json:"website"`
	Occupation      string `json:"occupation"`
	Company         string `json:"company"`
	LanguageCode    string `json:"language_code"`
	Timezone        string `json:"timezone"`
	ReferralCode    string `json:"referral_code"`
	DeviceType      string `json:"device_type"`
	AccountStatus   string `json:"account_status"`
	Version         uint32 `json:"version"`
}

func TestBinaryAndJSONRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		user UserRaw
	}{
		{
			name: "reference_user",
			user: referenceUser(),
		},
		{
			name: "awkward_strings_and_min_int128",
			user: UserRaw{
				ID:              1,
				Username:        `user"with\slash`,
				Email:           `a+b&c<d>@example.com`,
				FullName:        `O'Reilly <script>alert("xss")</script>`,
				CountryCode:     "BD",
				City:            "ঢাকা 🚀 日本語 café",
				Age:             0,
				SignupEpoch:     0,
				LastActiveEpoch: 4294967295,
				Balance:         mathx.MinInt128,
				CurrencyCode:    "USD",
				Bio:             "DROP TABLE users;--\nline2\t\x00\x1f\"\\",
				Website:         "https://example.com/?a=1&b=2&c=<tag>'q'",
				Occupation:      `Engineer \ Architect`,
				Company:         `Acme "Rocket" & Co.`,
				LanguageCode:    "bn",
				Timezone:        "Asia/Dhaka",
				ReferralCode:    "REF_001",
				DeviceType:      DeviceAPI,
				AccountStatus:   StatusSuspended,
				Version:         7,
			},
		},
		{
			name: "empty_optional_fields_and_max_int128",
			user: UserRaw{
				ID:              ^uint32(0),
				Username:        "min_fields",
				Email:           "min@example.com",
				FullName:        "Min",
				CountryCode:     "US",
				City:            "NY",
				Age:             120,
				SignupEpoch:     1000,
				LastActiveEpoch: 2000,
				Balance:         mathx.MaxInt128,
				CurrencyCode:    "EUR",
				Bio:             "",
				Website:         "",
				Occupation:      "",
				Company:         "",
				LanguageCode:    "en",
				Timezone:        "UTC",
				ReferralCode:    "",
				DeviceType:      DeviceTablet,
				AccountStatus:   StatusClosed,
				Version:         999999,
			},
		},
		{
			name: "negative_one_balance_mobile_pending",
			user: UserRaw{
				ID:              42,
				Username:        "neg_one",
				Email:           "neg@example.com",
				FullName:        "Neg One",
				CountryCode:     "GB",
				City:            "London",
				Age:             33,
				SignupEpoch:     1700000000,
				LastActiveEpoch: 1700000001,
				Balance:         mathx.Int128{Lo: ^uint64(0), Hi: -1},
				CurrencyCode:    "GBP",
				Bio:             "plain bio",
				Website:         "https://example.org",
				Occupation:      "Tester",
				Company:         "Test Co",
				LanguageCode:    "en",
				Timezone:        "Europe/London",
				ReferralCode:    "ABCD1234",
				DeviceType:      DeviceMobile,
				AccountStatus:   StatusPending,
				Version:         1,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := EncodeBinary(nil, &tc.user)

			// Verify DecodeBinary round-trip and buffer-reuse safety.
			binCopy := append([]byte(nil), bin...)
			var decoded UserRaw
			if err := DecodeBinary(binCopy, &decoded); err != nil {
				t.Fatalf("DecodeBinary failed: %v", err)
			}
			// Mutate source buffer after decoding; decoded strings must stay intact.
			for i := range binCopy {
				binCopy[i] ^= 0xFF
			}
			if decoded != tc.user {
				t.Fatalf("decoded mismatch:\ngot:  %+v\nwant: %+v", decoded, tc.user)
			}

			// Verify AppendUserJSON == AppendUserJSONFromBinary byte-for-byte.
			jsonFromStruct := AppendUserJSON(nil, &tc.user)
			jsonFromBin, err := AppendUserJSONFromBinary(nil, bin)
			if err != nil {
				t.Fatalf("AppendUserJSONFromBinary failed: %v", err)
			}
			if !bytes.Equal(jsonFromStruct, jsonFromBin) {
				t.Fatalf("JSON mismatch:\nstruct: %s\nbinary: %s", jsonFromStruct, jsonFromBin)
			}

			// Verify no HTML escaping of <, >, &, ' in raw JSON output.
			rawJSON := string(jsonFromStruct)
			if strings.Contains(rawJSON, `\u003c`) || strings.Contains(rawJSON, `\u003e`) || strings.Contains(rawJSON, `\u0026`) {
				t.Fatalf("JSON unexpectedly HTML-escaped characters: %s", rawJSON)
			}
			if strings.Contains(tc.user.FullName, "<script>") && !strings.Contains(rawJSON, "<script>") {
				t.Fatalf("expected raw <script> in JSON, got: %s", rawJSON)
			}
			if strings.Contains(tc.user.City, "ঢাকা 🚀 日本語 café") && !strings.Contains(rawJSON, "ঢাকা 🚀 日本語 café") {
				t.Fatalf("expected raw UTF-8/emoji in JSON, got: %s", rawJSON)
			}

			// Verify standard encoding/json parses it cleanly and matches every field.
			var parsed jsonUserView
			if err := json.Unmarshal(jsonFromStruct, &parsed); err != nil {
				t.Fatalf("json.Unmarshal failed: %v\njson: %s", err, jsonFromStruct)
			}
			wantBalance := string(mathx.AppendInt128(nil, tc.user.Balance))
			if parsed.ID != tc.user.ID ||
				parsed.Username != tc.user.Username ||
				parsed.Email != tc.user.Email ||
				parsed.FullName != tc.user.FullName ||
				parsed.CountryCode != tc.user.CountryCode ||
				parsed.City != tc.user.City ||
				parsed.Age != tc.user.Age ||
				parsed.SignupEpoch != tc.user.SignupEpoch ||
				parsed.LastActiveEpoch != tc.user.LastActiveEpoch ||
				parsed.Balance != wantBalance ||
				parsed.CurrencyCode != tc.user.CurrencyCode ||
				parsed.Bio != tc.user.Bio ||
				parsed.Website != tc.user.Website ||
				parsed.Occupation != tc.user.Occupation ||
				parsed.Company != tc.user.Company ||
				parsed.LanguageCode != tc.user.LanguageCode ||
				parsed.Timezone != tc.user.Timezone ||
				parsed.ReferralCode != tc.user.ReferralCode ||
				parsed.DeviceType != DeviceTypeString(tc.user.DeviceType) ||
				parsed.AccountStatus != AccountStatusString(tc.user.AccountStatus) ||
				parsed.Version != tc.user.Version {
				t.Fatalf("parsed JSON mismatch:\ngot:  %+v\nwant: %+v", parsed, tc.user)
			}
		})
	}
}

func TestBinaryCorruptAndTruncatedInputs(t *testing.T) {
	u := referenceUser()
	valid := EncodeBinary(nil, &u)

	// Nil destination must return ErrNilUser.
	if err := DecodeBinary(valid, nil); !errors.Is(err, ErrNilUser) {
		t.Fatalf("DecodeBinary(valid, nil) = %v, want ErrNilUser", err)
	}

	// Every truncated prefix 0..len(valid)-1 must fail cleanly without panicking.
	for cut := 0; cut < len(valid); cut++ {
		var dst UserRaw
		if err := DecodeBinary(valid[:cut], &dst); !errors.Is(err, ErrTruncatedBinary) {
			t.Fatalf("DecodeBinary(valid[:%d]) = %v, want ErrTruncatedBinary", cut, err)
		}
		prefix := []byte("keep:")
		out, err := AppendUserJSONFromBinary(prefix, valid[:cut])
		if !errors.Is(err, ErrTruncatedBinary) {
			t.Fatalf("AppendUserJSONFromBinary(valid[:%d]) = %v, want ErrTruncatedBinary", cut, err)
		}
		if string(out) != "keep:" {
			t.Fatalf("AppendUserJSONFromBinary mutated dst on error: %q", out)
		}
	}

	// Trailing extra byte must return ErrTrailingBinaryData.
	withExtra := append(append([]byte(nil), valid...), 0x00)
	var dst UserRaw
	if err := DecodeBinary(withExtra, &dst); !errors.Is(err, ErrTrailingBinaryData) {
		t.Fatalf("DecodeBinary(trailing) = %v, want ErrTrailingBinaryData", err)
	}
	if _, err := AppendUserJSONFromBinary(nil, withExtra); !errors.Is(err, ErrTrailingBinaryData) {
		t.Fatalf("AppendUserJSONFromBinary(trailing) = %v, want ErrTrailingBinaryData", err)
	}

	// Corrupt enum and reserved header bytes must return ErrInvalidBinaryField.
	corruptHeaderCases := []struct {
		name string
		idx  int
		val  byte
	}{
		{"invalid_device_type_4", 5, 4},
		{"invalid_device_type_255", 5, 255},
		{"invalid_account_status_4", 6, 4},
		{"invalid_account_status_255", 6, 255},
		{"nonzero_reserved_byte", 7, 1},
	}
	for _, tc := range corruptHeaderCases {
		t.Run(tc.name, func(t *testing.T) {
			bad := append([]byte(nil), valid...)
			bad[tc.idx] = tc.val
			var out UserRaw
			if err := DecodeBinary(bad, &out); !errors.Is(err, ErrInvalidBinaryField) {
				t.Fatalf("DecodeBinary(%s) = %v, want ErrInvalidBinaryField", tc.name, err)
			}
			if _, err := AppendUserJSONFromBinary(nil, bad); !errors.Is(err, ErrInvalidBinaryField) {
				t.Fatalf("AppendUserJSONFromBinary(%s) = %v, want ErrInvalidBinaryField", tc.name, err)
			}
		})
	}

	// Inflated string length (0xFFFF) must return ErrTruncatedBinary without panic.
	badLen := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint16(badLen[binaryHeaderSize:binaryHeaderSize+2], 0xFFFF)
	if err := DecodeBinary(badLen, &dst); !errors.Is(err, ErrTruncatedBinary) {
		t.Fatalf("DecodeBinary(bad string len) = %v, want ErrTruncatedBinary", err)
	}
	if _, err := AppendUserJSONFromBinary(nil, badLen); !errors.Is(err, ErrTruncatedBinary) {
		t.Fatalf("AppendUserJSONFromBinary(bad string len) = %v, want ErrTruncatedBinary", err)
	}
}
