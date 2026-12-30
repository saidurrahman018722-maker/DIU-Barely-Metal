package search

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"slices"
	"strings"
	"testing"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
	"barelymetal/internal/store"
	"barelymetal/internal/validate"
)

func TestParseDynamicQueryValidation(t *testing.T) {
	// Empty query defaults.
	q, err := ParseDynamicQuery(nil)
	if err != nil {
		t.Fatalf("empty query failed: %v", err)
	}
	if q.Sort != validate.SortID || q.Order != OrderAsc || q.Limit != DefaultQueryLimit ||
		q.Offset != 0 || q.Select != SelectIDs || q.AggregateSignedSqrt {
		t.Fatalf("unexpected defaults: %+v", q)
	}

	// fuzzy=0 without text is explicitly allowed per §4.5.
	q, err = ParseDynamicQuery([]byte("fuzzy=0"))
	if err != nil {
		t.Fatalf("fuzzy=0 without text should be allowed, got: %v", err)
	}
	if !q.HasFuzzy || q.Fuzzy != 0 || q.HasText {
		t.Fatalf("unexpected fuzzy=0 parse result: %+v", q)
	}

	// Error matrix.
	cases := []struct {
		name string
		raw  string
		want error
	}{
		{"unknown_param", "foo=bar", ErrUnknownParam},
		{"unknown_param_mixed", "filter_country=US&unknown=1", ErrUnknownParam},
		{"duplicate_param", "limit=10&limit=20", ErrDuplicateParam},
		{"duplicate_filter", "filter_country=US&filter_country=BD", ErrDuplicateParam},
		{"missing_equals", "filter_country", ErrInvalidParam},
		{"empty_segment_double_amp", "limit=10&&offset=0", ErrInvalidParam},
		{"empty_segment_leading_amp", "&limit=10", ErrInvalidParam},
		{"empty_segment_trailing_amp", "limit=10&", ErrInvalidParam},
		{"invalid_pct_hex", "filter_city=Dh%ZZka", ErrInvalidParam},
		{"truncated_pct_hex", "filter_city=Dh%2", ErrInvalidParam},
		{"control_char_nul", "filter_city=Dh%00ka", ErrInvalidParam},
		{"control_char_us", "filter_city=Dh%1Fka", ErrInvalidParam},
		{"control_char_del", "filter_city=Dh%7Fka", ErrInvalidParam},
		{"invalid_utf8", "filter_city=%FF%FE", ErrInvalidParam},
		{"fuzzy1_without_text", "fuzzy=1", ErrFuzzyWithoutText},
		{"fuzzy2_without_text", "fuzzy=2", ErrFuzzyWithoutText},
		{"fuzzy_out_of_range", "text=engineer&fuzzy=3", ErrInvalidFuzzy},
		{"aggregate_with_count", "select=count&aggregate=signed_sqrt", ErrAggregateWithCount},
		{"aggregate_invalid", "aggregate=sum", ErrInvalidParam},
		{"select_count_invalid_sort", "select=count&sort=nonexistent", ErrInvalidParam},
		{"select_count_invalid_order", "select=count&order=up", ErrInvalidParam},
		{"select_count_invalid_limit_zero", "select=count&limit=0", ErrInvalidLimit},
		{"select_count_invalid_limit_high", "select=count&limit=101", ErrInvalidLimit},
		{"select_count_invalid_offset", "select=count&offset=1000000", ErrInvalidParam},
		{"min_age_low", "filter_min_age=12", ErrInvalidParam},
		{"max_age_high", "filter_max_age=100", ErrInvalidParam},
		{"age_leading_zero", "filter_min_age=013", ErrInvalidParam},
		{"epoch_from_high", "filter_epoch_from=4102448801", ErrInvalidParam},
		{"active_to_high", "filter_active_to=4102448801", ErrInvalidParam},
		{"balance_plus_sign", "filter_min_balance=+10", ErrInvalidParam},
		{"balance_neg_zero", "filter_min_balance=-0", ErrInvalidParam},
		{"balance_leading_zero", "filter_max_balance=01", ErrInvalidParam},
		{"balance_overflow", "filter_max_balance=170141183460469231731687303715884105728", ErrInvalidParam},
		{"limit_zero", "limit=0", ErrInvalidLimit},
		{"limit_101", "limit=101", ErrInvalidLimit},
		{"limit_leading_zero", "limit=01", ErrInvalidLimit},
		{"offset_negative", "offset=-1", ErrInvalidParam},
		{"offset_too_large", "offset=1000000", ErrInvalidParam},
		{"device_invalid", "filter_device=smartwatch", ErrInvalidParam},
		{"status_invalid", "filter_status=banned", ErrInvalidParam},
		{"select_invalid", "select=summary", ErrInvalidParam},
		{"stopword_only_text", "text=the+and+of+with", ErrNoQueryTokens},
		{"empty_text", "text=", ErrNoQueryTokens},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDynamicQuery([]byte(tc.raw))
			if !errors.Is(err, tc.want) {
				t.Fatalf("ParseDynamicQuery(%q): got err=%v, want %v", tc.raw, err, tc.want)
			}
		})
	}

	// ParseStrictQueryUint64 sanity checks.
	if v, ok := ParseStrictQueryUint64([]byte("0"), 0, 10); !ok || v != 0 {
		t.Fatalf("ParseStrictQueryUint64(0) = (%d, %v)", v, ok)
	}
	if _, ok := ParseStrictQueryUint64([]byte("00"), 0, 10); ok {
		t.Fatalf("ParseStrictQueryUint64(00) should fail")
	}
	if _, ok := ParseStrictQueryUint64([]byte("01"), 0, 10); ok {
		t.Fatalf("ParseStrictQueryUint64(01) should fail")
	}
	if _, ok := ParseStrictQueryUint64([]byte("+1"), 0, 10); ok {
		t.Fatalf("ParseStrictQueryUint64(+1) should fail")
	}
	if v, ok := ParseStrictQueryUint64([]byte("4102448800"), 0, validate.MaxEpoch); !ok || v != validate.MaxEpoch {
		t.Fatalf("ParseStrictQueryUint64(MaxEpoch) = (%d, %v)", v, ok)
	}
}

func makeQueryTestUsers(n int, seed int64) []*model.UserRaw {
	rng := rand.New(rand.NewSource(seed))

	countries := []string{"US", "BD", "GB", "DE", "JP", "CA"}
	currencies := []string{"USD", "BDT", "GBP", "EUR", "JPY"}
	languages := []string{"en", "bn", "de", "ja", "fr"}
	timezones := []string{"UTC", "Asia/Dhaka", "America/New_York", "Europe/Berlin", "Asia/Tokyo"}
	cities := []string{"Dhaka", "DHAKA", "dhaka", "Austin", "AUSTIN", "New York", "Berlin", "Tokyo"}
	occupations := []string{
		"Software Engineer", "software engineer", "Data Scientist",
		"Product Manager", "DevOps Engineer", "Systems Architect",
	}
	companies := []string{"Acme Corp", "ACME CORP", "Globex", "Initech", "BareMetal Labs", ""}
	websites := []string{
		"",
		"",
		"https://shared.example.org/profile",
		"https://acme.example.com/team",
		"http://dhaka.example.net:8080/u",
	}
	bioWords := []string{
		"golang", "systems", "engineer", "kernel", "database", "search",
		"distributed", "storage", "compiler", "network", "dhaka", "metal",
		"the", "and", "with", "from", "cloud", "rust", "index", "query",
	}
	fullNames := []string{
		"Alice Rahman", "Bob Ahmed", "Carol Khan", "David Smith",
		"Eve Tanaka", "Frank Weber", "Grace Chen", "Heidi Novak",
	}
	prefixBases := []string{"alpha", "beta", "gamma", "delta", "omega"}

	hugeBalances := []string{
		"0",
		"1",
		"-1",
		"100000000000000000000000000000",
		"-100000000000000000000000000000",
		"9999999999999999999999999999999999",
		"-9999999999999999999999999999999999",
		"42424242424242424242",
		"-42424242424242424242",
	}
	edgeEpochs := []uint32{
		0,
		1,
		1700000000,
		1700000001,
		1700000500,
		1700001000,
		uint32(validate.MaxEpoch - 1),
		uint32(validate.MaxEpoch),
	}

	users := make([]*model.UserRaw, 0, n)
	for i := 0; i < n; i++ {
		// Non-contiguous IDs to test sparse ID spaces cleanly.
		id := uint32(i*3 + 1)
		prefix := prefixBases[i%len(prefixBases)]
		username := fmt.Sprintf("%s_%06d", prefix, id)

		// Mixed-case email.
		email := fmt.Sprintf("User_%06d@Example.COM", id)
		if i%2 == 0 {
			email = fmt.Sprintf("user_%06d@example.com", id)
		}

		// Edge ages 13 and 99 plus duplicate ages.
		var age uint8
		switch i % 20 {
		case 0:
			age = 13
		case 1:
			age = 99
		default:
			age = uint8(13 + rng.Intn(87))
		}

		// Edge epochs & duplicates.
		var signupEpoch, activeEpoch uint32
		if i < len(edgeEpochs)*2 {
			signupEpoch = edgeEpochs[i%len(edgeEpochs)]
			activeEpoch = edgeEpochs[(i+3)%len(edgeEpochs)]
		} else {
			signupEpoch = edgeEpochs[rng.Intn(len(edgeEpochs))]
			activeEpoch = edgeEpochs[rng.Intn(len(edgeEpochs))]
		}

		// Huge positive/negative Int128 balances & duplicates.
		var bal mathx.Int128
		if i%3 == 0 {
			balStr := hugeBalances[rng.Intn(len(hugeBalances))]
			v, ok := mathx.ParseCanonicalInt128([]byte(balStr))
			if !ok {
				panic("bad test balance: " + balStr)
			}
			bal = v
		} else {
			bal = mathx.Int128{Lo: uint64(rng.Int63()), Hi: int64(rng.Intn(201) - 100)}
		}

		// Bio with 3..6 random words.
		wCount := 3 + rng.Intn(4)
		words := make([]string, wCount)
		for w := 0; w < wCount; w++ {
			words[w] = bioWords[rng.Intn(len(bioWords))]
		}
		bio := strings.Join(words, " ")

		website := websites[rng.Intn(len(websites))]
		if i%17 == 0 {
			website = fmt.Sprintf("https://unique-%d.example.com/p", id)
		}

		u := &model.UserRaw{
			ID:              id,
			Username:        username,
			Email:           email,
			FullName:        fullNames[rng.Intn(len(fullNames))],
			CountryCode:     countries[rng.Intn(len(countries))],
			City:            cities[rng.Intn(len(cities))],
			Age:             age,
			SignupEpoch:     signupEpoch,
			LastActiveEpoch: activeEpoch,
			Balance:         bal,
			CurrencyCode:    currencies[rng.Intn(len(currencies))],
			Bio:             bio,
			Website:         website,
			Occupation:      occupations[rng.Intn(len(occupations))],
			Company:         companies[rng.Intn(len(companies))],
			LanguageCode:    languages[rng.Intn(len(languages))],
			Timezone:        timezones[rng.Intn(len(timezones))],
			ReferralCode:    fmt.Sprintf("R%07d", id),
			DeviceType:      uint8(rng.Intn(4)),
			AccountStatus:   uint8(rng.Intn(4)),
			Version:         1,
		}
		users = append(users, u)
	}
	return users
}

func oracleASCIIEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func oracleTextMatches(u *model.UserRaw, qToks [][]byte, fuzzy int) bool {
	var docToks [][]byte
	var buf [64]byte
	collect := func(s string) {
		ForEachToken([]byte(s), buf[:0], func(tok []byte) {
			docToks = append(docToks, append([]byte(nil), tok...))
		})
	}
	collect(u.FullName)
	collect(u.Bio)
	collect(u.Occupation)
	collect(u.Company)

	for _, qt := range qToks {
		maxDist := FuzzyMaxDist(fuzzy, len(qt))
		matched := false
		for _, dt := range docToks {
			if standardLevenshtein(qt, dt) <= maxDist {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func oracleExecute(users []*model.UserRaw, q *DynamicQuery) QueryResult {
	var qToks [][]byte
	if q.HasText {
		var err error
		qToks, err = TokenizeDistinct(q.Text)
		if err != nil {
			panic("oracle received invalid text: " + err.Error())
		}
	}

	var matched []*model.UserRaw
	for _, u := range users {
		if q.HasCountry && u.CountryCode != string(q.FilterCountry) {
			continue
		}
		if q.HasCity && !oracleASCIIEqualFold(u.City, string(q.FilterCity)) {
			continue
		}
		if q.HasCurrency && u.CurrencyCode != string(q.FilterCurrency) {
			continue
		}
		if q.HasLanguage && u.LanguageCode != string(q.FilterLanguage) {
			continue
		}
		if q.HasTimezone && u.Timezone != string(q.FilterTimezone) {
			continue
		}
		if q.HasDevice && u.DeviceType != q.FilterDevice {
			continue
		}
		if q.HasStatus && u.AccountStatus != q.FilterStatus {
			continue
		}
		if q.HasReferral && u.ReferralCode != string(q.FilterReferral) {
			continue
		}
		if q.HasEmail && !oracleASCIIEqualFold(u.Email, string(q.FilterEmail)) {
			continue
		}
		if q.HasWebsite && u.Website != string(q.FilterWebsite) {
			continue
		}
		if q.HasPrefix && !strings.HasPrefix(u.Username, string(q.FilterPrefix)) {
			continue
		}
		if q.HasOccupation && !oracleASCIIEqualFold(u.Occupation, string(q.FilterOccupation)) {
			continue
		}
		if q.HasCompany && !oracleASCIIEqualFold(u.Company, string(q.FilterCompany)) {
			continue
		}
		if q.HasMinAge && u.Age < q.MinAge {
			continue
		}
		if q.HasMaxAge && u.Age > q.MaxAge {
			continue
		}
		if q.HasMinBalance && u.Balance.Cmp(q.MinBalance) < 0 {
			continue
		}
		if q.HasMaxBalance && u.Balance.Cmp(q.MaxBalance) > 0 {
			continue
		}
		if q.HasEpochFrom && u.SignupEpoch < q.EpochFrom {
			continue
		}
		if q.HasEpochTo && u.SignupEpoch >= q.EpochTo {
			continue
		}
		if q.HasActiveFrom && u.LastActiveEpoch < q.ActiveFrom {
			continue
		}
		if q.HasActiveTo && u.LastActiveEpoch >= q.ActiveTo {
			continue
		}
		if q.HasText && !oracleTextMatches(u, qToks, q.Fuzzy) {
			continue
		}
		matched = append(matched, u)
	}

	if q.Select == SelectCount {
		return QueryResult{
			Select: SelectCount,
			Count:  uint32(len(matched)),
		}
	}

	slices.SortFunc(matched, func(a, b *model.UserRaw) int {
		if a.ID == b.ID {
			return 0
		}
		var c int
		switch q.Sort {
		case validate.SortID:
			if a.ID < b.ID {
				c = -1
			} else {
				c = 1
			}
			if q.Order == OrderDesc {
				return -c
			}
			return c
		case validate.SortUsername:
			c = bytes.Compare([]byte(a.Username), []byte(b.Username))
		case validate.SortEmail:
			c = bytes.Compare([]byte(a.Email), []byte(b.Email))
		case validate.SortFullName:
			c = bytes.Compare([]byte(a.FullName), []byte(b.FullName))
		case validate.SortCountryCode:
			c = bytes.Compare([]byte(a.CountryCode), []byte(b.CountryCode))
		case validate.SortCity:
			c = bytes.Compare([]byte(a.City), []byte(b.City))
		case validate.SortAge:
			c = cmpUint8(a.Age, b.Age)
		case validate.SortSignupEpoch:
			c = cmpUint32(a.SignupEpoch, b.SignupEpoch)
		case validate.SortLastActiveEpoch:
			c = cmpUint32(a.LastActiveEpoch, b.LastActiveEpoch)
		case validate.SortBalance:
			c = a.Balance.Cmp(b.Balance)
		case validate.SortCurrencyCode:
			c = bytes.Compare([]byte(a.CurrencyCode), []byte(b.CurrencyCode))
		case validate.SortLanguageCode:
			c = bytes.Compare([]byte(a.LanguageCode), []byte(b.LanguageCode))
		case validate.SortTimezone:
			c = bytes.Compare([]byte(a.Timezone), []byte(b.Timezone))
		}
		if c != 0 {
			if q.Order == OrderDesc {
				return -c
			}
			return c
		}
		if a.ID < b.ID {
			return -1
		}
		return 1
	})

	res := QueryResult{
		Select:       q.Select,
		HasAggregate: q.AggregateSignedSqrt,
	}
	if q.Offset >= len(matched) {
		if q.AggregateSignedSqrt {
			res.Value = "0"
		}
		return res
	}
	end := min(len(matched), q.Offset+q.Limit)
	page := matched[q.Offset:end]
	res.IDs = make([]uint32, len(page))
	var sum mathx.Int192
	for i, u := range page {
		res.IDs[i] = u.ID
		sum = sum.AddInt128(u.Balance)
	}
	if q.AggregateSignedSqrt {
		res.Value = sum.SignedSqrt()
	}
	return res
}

func TestQueryEngine1000RandomOracle(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer s.Close()

	users := makeQueryTestUsers(500, 42)
	for _, u := range users {
		if err := s.InsertUser(u); err != nil {
			t.Fatalf("InsertUser(%d): %v", u.ID, err)
		}
	}

	fts, err := NewFTSEngine(s)
	if err != nil {
		t.Fatalf("NewFTSEngine: %v", err)
	}
	qe := NewQueryEngine(s, fts)

	rng := rand.New(rand.NewSource(1337))
	allSorts := []validate.SortField{
		validate.SortID,
		validate.SortUsername,
		validate.SortEmail,
		validate.SortFullName,
		validate.SortCountryCode,
		validate.SortCity,
		validate.SortAge,
		validate.SortSignupEpoch,
		validate.SortLastActiveEpoch,
		validate.SortBalance,
		validate.SortCurrencyCode,
		validate.SortLanguageCode,
		validate.SortTimezone,
	}
	countries := []string{"US", "BD", "GB", "DE", "JP", "ZZ"}
	cities := []string{"dhaka", "DHAKA", "Austin", "new york", "Berlin", "Atlantis"}
	currencies := []string{"USD", "BDT", "GBP", "EUR", "XXX"}
	languages := []string{"en", "bn", "de", "ja", "zz"}
	timezones := []string{"UTC", "Asia/Dhaka", "America/New_York", "Mars/Olympus"}
	occupations := []string{"software engineer", "DATA SCIENTIST", "DevOps Engineer", "Wizard"}
	companies := []string{"acme corp", "GLOBEX", "", "NoSuchCo"}
	prefixes := []string{"alpha", "beta_", "gamma_000", "zzz"}
	websites := []string{"", "https://shared.example.org/profile", "https://acme.example.com/team", "https://missing.example.com"}
	textQueries := []string{
		"golang",
		"systems engineer",
		"golng",
		"distributd storag",
		"alice dhaka",
		"the kernel and rust",
		"nonexistentword",
	}
	epochs := []uint32{0, 1, 1700000000, 1700000500, 1700001000, uint32(validate.MaxEpoch)}
	balBounds := []string{
		"-9999999999999999999999999999999999",
		"-100000000000000000000000000000",
		"-1",
		"0",
		"1",
		"100000000000000000000000000000",
		"9999999999999999999999999999999999",
	}

	const numQueries = 1000
	for qi := 0; qi < numQueries; qi++ {
		q := DynamicQuery{
			Sort:   allSorts[rng.Intn(len(allSorts))],
			Order:  SortOrder(rng.Intn(2)),
			Limit:  1 + rng.Intn(100),
			Offset: rng.Intn(601),
			Select: SelectMode(rng.Intn(3)),
		}
		if q.Offset > 20 && rng.Intn(3) != 0 {
			// Bias most queries toward smaller offsets so Strategy 2 and non-empty pages get heavy coverage.
			q.Offset = rng.Intn(20)
		}
		if q.Select != SelectCount && rng.Intn(2) == 0 {
			q.AggregateSignedSqrt = true
		}

		// Pick 0..5 random non-text filters.
		numFilters := rng.Intn(6)
		perm := rng.Perm(17)
		for f := 0; f < numFilters; f++ {
			switch perm[f] {
			case 0:
				q.HasCountry = true
				q.FilterCountry = []byte(countries[rng.Intn(len(countries))])
			case 1:
				q.HasCity = true
				q.FilterCity = []byte(cities[rng.Intn(len(cities))])
			case 2:
				q.HasCurrency = true
				q.FilterCurrency = []byte(currencies[rng.Intn(len(currencies))])
			case 3:
				q.HasLanguage = true
				q.FilterLanguage = []byte(languages[rng.Intn(len(languages))])
			case 4:
				q.HasTimezone = true
				q.FilterTimezone = []byte(timezones[rng.Intn(len(timezones))])
			case 5:
				q.HasDevice = true
				q.FilterDevice = uint8(rng.Intn(4))
			case 6:
				q.HasStatus = true
				q.FilterStatus = uint8(rng.Intn(4))
			case 7:
				q.HasOccupation = true
				q.FilterOccupation = []byte(occupations[rng.Intn(len(occupations))])
			case 8:
				q.HasCompany = true
				q.FilterCompany = []byte(companies[rng.Intn(len(companies))])
			case 9:
				q.HasPrefix = true
				q.FilterPrefix = []byte(prefixes[rng.Intn(len(prefixes))])
			case 10:
				q.HasWebsite = true
				q.FilterWebsite = []byte(websites[rng.Intn(len(websites))])
			case 11:
				if rng.Intn(2) == 0 {
					q.HasMinAge = true
					q.MinAge = uint8(13 + rng.Intn(87))
				}
				if rng.Intn(2) == 0 || !q.HasMinAge {
					q.HasMaxAge = true
					q.MaxAge = uint8(13 + rng.Intn(87))
				}
			case 12:
				if rng.Intn(2) == 0 {
					q.HasMinBalance = true
					q.MinBalance, _ = mathx.ParseCanonicalInt128([]byte(balBounds[rng.Intn(len(balBounds))]))
				}
				if rng.Intn(2) == 0 || !q.HasMinBalance {
					q.HasMaxBalance = true
					q.MaxBalance, _ = mathx.ParseCanonicalInt128([]byte(balBounds[rng.Intn(len(balBounds))]))
				}
			case 13:
				if rng.Intn(2) == 0 {
					q.HasEpochFrom = true
					q.EpochFrom = epochs[rng.Intn(len(epochs))]
				}
				if rng.Intn(2) == 0 || !q.HasEpochFrom {
					q.HasEpochTo = true
					q.EpochTo = epochs[rng.Intn(len(epochs))]
				}
			case 14:
				if rng.Intn(2) == 0 {
					q.HasActiveFrom = true
					q.ActiveFrom = epochs[rng.Intn(len(epochs))]
				}
				if rng.Intn(2) == 0 || !q.HasActiveFrom {
					q.HasActiveTo = true
					q.ActiveTo = epochs[rng.Intn(len(epochs))]
				}
			case 15:
				// Point lookup by email (sometimes matching existing user with flipped case, sometimes missing).
				q.HasEmail = true
				if rng.Intn(4) == 0 {
					q.FilterEmail = []byte("nobody@example.com")
				} else {
					u := users[rng.Intn(len(users))]
					q.FilterEmail = []byte(strings.ToUpper(u.Email))
				}
			case 16:
				// Point lookup by referral.
				q.HasReferral = true
				if rng.Intn(4) == 0 {
					q.FilterReferral = []byte("ZZZZZZZZ")
				} else {
					u := users[rng.Intn(len(users))]
					q.FilterReferral = []byte(u.ReferralCode)
				}
			}
		}

		// Optional text + fuzzy.
		if rng.Intn(4) == 0 {
			q.HasText = true
			q.Text = []byte(textQueries[rng.Intn(len(textQueries))])
			q.HasFuzzy = true
			q.Fuzzy = rng.Intn(3)
		}

		got, err := qe.Execute(&q)
		if err != nil {
			t.Fatalf("query #%d Execute failed: %v (q=%+v)", qi, err, q)
		}
		want := oracleExecute(users, &q)

		if got.Select != want.Select || got.Count != want.Count ||
			got.HasAggregate != want.HasAggregate || got.Value != want.Value ||
			!slices.Equal(got.IDs, want.IDs) {
			t.Fatalf("query #%d mismatch:\n  q=%+v\n  got =%+v\n  want=%+v", qi, q, got, want)
		}
	}
}

func TestQueryEngineTargetedSemantics(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer s.Close()

	bal100, _ := mathx.ParseCanonicalInt128([]byte("100"))
	balNeg100, _ := mathx.ParseCanonicalInt128([]byte("-100"))
	bal500, _ := mathx.ParseCanonicalInt128([]byte("500"))

	// Insert 40 users with deliberate duplicate keys and boundary values so both
	// Strategy 2 (limit=2 -> need*16=32 < 40) and Strategy 3 are exercised.
	for i := 1; i <= 40; i++ {
		id := uint32(i * 10)
		city := "Dhaka"
		if i%3 == 0 {
			city = "DHAKA"
		} else if i%3 == 1 {
			city = "dhaka"
		}
		fullName := "Same Name"
		if i > 20 {
			fullName = "Zed Name"
		}
		age := uint8(30)
		if i > 20 {
			age = 50
		}
		signup := uint32(1700000000)
		if i == 1 {
			signup = 0
		} else if i == 40 {
			signup = uint32(validate.MaxEpoch)
		} else if i > 20 {
			signup = 1700000500
		}
		active := uint32(1700000100)
		if i == 2 {
			active = 0
		} else if i == 39 {
			active = uint32(validate.MaxEpoch)
		} else if i > 20 {
			active = 1700000600
		}
		bal := bal100
		if i > 20 {
			bal = bal500
		} else if i%2 == 0 {
			bal = balNeg100
		}
		website := ""
		if i%4 == 0 {
			website = "https://tie.example.com/page"
		}

		u := &model.UserRaw{
			ID:              id,
			Username:        fmt.Sprintf("user_%06d", id),
			Email:           fmt.Sprintf("User_%06d@Example.COM", id),
			FullName:        fullName,
			CountryCode:     "BD",
			City:            city,
			Age:             age,
			SignupEpoch:     signup,
			LastActiveEpoch: active,
			Balance:         bal,
			CurrencyCode:    "BDT",
			Bio:             "golang engineer in dhaka",
			Website:         website,
			Occupation:      "Software Engineer",
			Company:         "Acme Corp",
			LanguageCode:    "bn",
			Timezone:        "Asia/Dhaka",
			ReferralCode:    fmt.Sprintf("A%07d", id),
			DeviceType:      model.DeviceDesktop,
			AccountStatus:   model.StatusActive,
			Version:         1,
		}
		if err := s.InsertUser(u); err != nil {
			t.Fatalf("InsertUser(%d): %v", id, err)
		}
	}

	fts, err := NewFTSEngine(s)
	if err != nil {
		t.Fatalf("NewFTSEngine: %v", err)
	}
	qe := NewQueryEngine(s, fts)

	// 1. order=desc with equal primary keys MUST tie-break by id ASC!
	// With 40 users and limit=2, need=2 -> need*16=32 < 40, triggering Strategy 2
	// for age, balance, signup_epoch, last_active_epoch!
	tieChecks := []struct {
		name    string
		raw     string
		wantIDs []uint32
	}{
		// Age 50 belongs to i=21..40 (IDs 210, 220, ..., 400). DESC ties id ASC -> 210, 220.
		{"age_desc_tie_id_asc", "sort=age&order=desc&limit=2", []uint32{210, 220}},
		// Balance 500 belongs to i=21..40 (IDs 210, 220, ...). DESC ties id ASC -> 210, 220.
		{"balance_desc_tie_id_asc", "sort=balance&order=desc&limit=2", []uint32{210, 220}},
		// SignupEpoch: i=40 has MaxEpoch (400), then i=21..39 have 1700000500 (210, 220, ...).
		{"signup_desc_tie_id_asc", "sort=signup_epoch&order=desc&limit=3", []uint32{400, 210, 220}},
		// LastActiveEpoch: i=39 has MaxEpoch (390), then i=21..38,40 have 1700000600 (210, 220, ...).
		{"active_desc_tie_id_asc", "sort=last_active_epoch&order=desc&limit=3", []uint32{390, 210, 220}},
		// FullName: "Zed Name" belongs to i=21..40 (IDs 210, 220, ...). DESC ties id ASC -> 210, 220.
		{"full_name_desc_tie_id_asc", "sort=full_name&order=desc&limit=2", []uint32{210, 220}},
		// City bytewise UTF-8: "dhaka" > "Dhaka" > "DHAKA". "dhaka" is i=1,4,7,... (IDs 10, 40, ...).
		{"city_desc_tie_id_asc", "sort=city&order=desc&limit=2", []uint32{10, 40}},
		// City bytewise UTF-8 ASC: "DHAKA" < "Dhaka" < "dhaka". "DHAKA" is i=3,6,... (IDs 30, 60, ...).
		{"city_asc_bytewise", "sort=city&order=asc&limit=2", []uint32{30, 60}},
		// sort=id&order=desc: id itself is primary -> 400, 390, 380!
		{"id_desc", "sort=id&order=desc&limit=3", []uint32{400, 390, 380}},
	}
	for _, tc := range tieChecks {
		t.Run(tc.name, func(t *testing.T) {
			res, err := qe.ExecuteRaw([]byte(tc.raw))
			if err != nil {
				t.Fatalf("ExecuteRaw(%q): %v", tc.raw, err)
			}
			if !slices.Equal(res.IDs, tc.wantIDs) {
				t.Fatalf("ExecuteRaw(%q): got IDs=%v, want %v", tc.raw, res.IDs, tc.wantIDs)
			}
		})
	}

	// 2. Half-open [from, to) epoch boundaries.
	t.Run("half_open_epochs", func(t *testing.T) {
		// filter_epoch_from=MaxEpoch (only from) must include user 400.
		res, err := qe.ExecuteRaw([]byte(fmt.Sprintf("filter_epoch_from=%d", validate.MaxEpoch)))
		if err != nil || !slices.Equal(res.IDs, []uint32{400}) {
			t.Fatalf("from=MaxEpoch: got (%v, %v), want [400]", res.IDs, err)
		}
		// filter_epoch_to=0 -> empty [0, 0).
		res, err = qe.ExecuteRaw([]byte("filter_epoch_to=0"))
		if err != nil || len(res.IDs) != 0 {
			t.Fatalf("to=0: got (%v, %v), want []", res.IDs, err)
		}
		// filter_epoch_to=1 -> only user 10 (signup_epoch == 0).
		res, err = qe.ExecuteRaw([]byte("filter_epoch_to=1"))
		if err != nil || !slices.Equal(res.IDs, []uint32{10}) {
			t.Fatalf("to=1: got (%v, %v), want [10]", res.IDs, err)
		}
		// filter_epoch_from=1700000000&filter_epoch_to=1700000000 -> empty.
		res, err = qe.ExecuteRaw([]byte("filter_epoch_from=1700000000&filter_epoch_to=1700000000"))
		if err != nil || len(res.IDs) != 0 {
			t.Fatalf("from==to: got (%v, %v), want []", res.IDs, err)
		}
		// filter_active_from=MaxEpoch -> user 390.
		res, err = qe.ExecuteRaw([]byte(fmt.Sprintf("filter_active_from=%d", validate.MaxEpoch)))
		if err != nil || !slices.Equal(res.IDs, []uint32{390}) {
			t.Fatalf("active_from=MaxEpoch: got (%v, %v), want [390]", res.IDs, err)
		}
		// filter_active_to=1 -> only user 20 (last_active_epoch == 0).
		res, err = qe.ExecuteRaw([]byte("filter_active_to=1"))
		if err != nil || !slices.Equal(res.IDs, []uint32{20}) {
			t.Fatalf("active_to=1: got (%v, %v), want [20]", res.IDs, err)
		}
	})

	// 3. Case-insensitive filters (city, email, occupation, company).
	t.Run("case_insensitive_filters", func(t *testing.T) {
		res, err := qe.ExecuteRaw([]byte("filter_city=dHaKa&filter_occupation=SOFTWARE+ENGINEER&filter_company=acme+corp&select=count"))
		if err != nil || res.Count != 40 {
			t.Fatalf("CI filter count: got (%d, %v), want 40", res.Count, err)
		}
		res, err = qe.ExecuteRaw([]byte("filter_email=user_000010@example.com&aggregate=signed_sqrt"))
		if err != nil || !slices.Equal(res.IDs, []uint32{10}) || res.Value != "10" {
			t.Fatalf("CI email lookup: got (%+v, %v), want IDs=[10] Value=10", res, err)
		}
	})

	// 4. Offset > matchCount with aggregate=signed_sqrt -> "value":"0".
	t.Run("offset_past_end_aggregate_zero", func(t *testing.T) {
		res, err := qe.ExecuteRaw([]byte("filter_country=BD&offset=500&aggregate=signed_sqrt"))
		if err != nil {
			t.Fatalf("ExecuteRaw: %v", err)
		}
		if len(res.IDs) != 0 || !res.HasAggregate || res.Value != "0" {
			t.Fatalf("offset > matchCount: got %+v", res)
		}
		// Also point-lookup with offset=1 + aggregate=signed_sqrt -> "value":"0".
		res, err = qe.ExecuteRaw([]byte("filter_referral=A0000010&offset=1&aggregate=signed_sqrt"))
		if err != nil {
			t.Fatalf("ExecuteRaw point offset=1: %v", err)
		}
		if len(res.IDs) != 0 || !res.HasAggregate || res.Value != "0" {
			t.Fatalf("point offset=1: got %+v", res)
		}
	})

	// 5. AppendQueryResultJSON & AppendTextSearchResultJSON shape checks via encoding/json.
	t.Run("json_encoders", func(t *testing.T) {
		// SelectCount
		cntRes, err := qe.ExecuteRaw([]byte("select=count"))
		if err != nil {
			t.Fatalf("select=count: %v", err)
		}
		rawCount, err := AppendQueryResultJSON(nil, s, &cntRes)
		if err != nil {
			t.Fatalf("AppendQueryResultJSON(count): %v", err)
		}
		var countObj map[string]any
		if err := json.Unmarshal(rawCount, &countObj); err != nil {
			t.Fatalf("unmarshal count JSON %s: %v", rawCount, err)
		}
		if len(countObj) != 1 || countObj["count"] != float64(40) {
			t.Fatalf("unexpected count JSON: %s", rawCount)
		}

		// SelectIDs with aggregate=signed_sqrt
		idsRes, err := qe.ExecuteRaw([]byte("sort=id&order=asc&limit=2&aggregate=signed_sqrt"))
		if err != nil {
			t.Fatalf("select=ids: %v", err)
		}
		rawIDs, err := AppendQueryResultJSON(nil, s, &idsRes)
		if err != nil {
			t.Fatalf("AppendQueryResultJSON(ids): %v", err)
		}
		var idsObj struct {
			IDs   []uint32 `json:"ids"`
			Value string   `json:"value"`
		}
		if err := json.Unmarshal(rawIDs, &idsObj); err != nil {
			t.Fatalf("unmarshal ids JSON %s: %v", rawIDs, err)
		}
		// User 10 (+100) + User 20 (-100) = 0 -> signed_sqrt = "0"
		if !slices.Equal(idsObj.IDs, []uint32{10, 20}) || idsObj.Value != "0" {
			t.Fatalf("unexpected ids JSON: %s", rawIDs)
		}

		// SelectFull with aggregate=signed_sqrt
		fullRes, err := qe.ExecuteRaw([]byte("filter_website=" + url.QueryEscape("https://tie.example.com/page") + "&limit=2&select=full&aggregate=signed_sqrt"))
		if err != nil {
			t.Fatalf("select=full: %v", err)
		}
		rawFull, err := AppendQueryResultJSON(nil, s, &fullRes)
		if err != nil {
			t.Fatalf("AppendQueryResultJSON(full): %v", err)
		}
		var fullObj struct {
			Users []struct {
				ID      uint32 `json:"id"`
				Website string `json:"website"`
			} `json:"users"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal(rawFull, &fullObj); err != nil {
			t.Fatalf("unmarshal full JSON %s: %v", rawFull, err)
		}
		if len(fullObj.Users) != 2 || fullObj.Users[0].ID != 40 || fullObj.Users[1].ID != 80 ||
			fullObj.Users[0].Website != "https://tie.example.com/page" {
			t.Fatalf("unexpected full JSON: %s", rawFull)
		}
		// User 40 (-100) + User 80 (-100) = -200 -> floor(sqrt(200))=14 -> "-14"
		if fullObj.Value != "-14" {
			t.Fatalf("unexpected full value: got %q, want -14 (json=%s)", fullObj.Value, rawFull)
		}

		// AppendTextSearchResultJSON (non-empty and empty)
		tsRes, err := fts.SearchText([]byte("golang dhaka"), 3, 0)
		if err != nil {
			t.Fatalf("SearchText: %v", err)
		}
		rawTS := AppendTextSearchResultJSON(nil, &tsRes)
		var tsObj struct {
			IDs   []uint32 `json:"ids"`
			Value string   `json:"value"`
		}
		if err := json.Unmarshal(rawTS, &tsObj); err != nil {
			t.Fatalf("unmarshal text search JSON %s: %v", rawTS, err)
		}
		if !slices.Equal(tsObj.IDs, tsRes.IDs) || tsObj.Value != tsRes.Value {
			t.Fatalf("text search JSON mismatch: %s", rawTS)
		}

		rawEmptyTS := AppendTextSearchResultJSON(nil, &TextSearchResult{Value: "0"})
		if string(rawEmptyTS) != `{"ids":[],"value":"0"}` {
			t.Fatalf("empty text search JSON = %s", rawEmptyTS)
		}
	})
}
