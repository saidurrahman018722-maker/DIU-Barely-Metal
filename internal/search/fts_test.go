package search

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
	"barelymetal/internal/store"
)

// standardLevenshtein is a full O(len(a)*len(b)) DP oracle for testing.
func standardLevenshtein(a, b []byte) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		ai := a[i-1]
		for j := 1; j <= lb; j++ {
			cost := 1
			if ai == b[j-1] {
				cost = 0
			}
			v := prev[j] + 1
			if ins := curr[j-1] + 1; ins < v {
				v = ins
			}
			if sub := prev[j-1] + cost; sub < v {
				v = sub
			}
			curr[j] = v
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func TestTokenizerAndStopwords(t *testing.T) {
	// 1. ASCII lowercasing and alphanumeric runs.
	got, err := TokenizeDistinct([]byte("Hello WORLD 123 goLang99"))
	if err != nil {
		t.Fatalf("TokenizeDistinct failed: %v", err)
	}
	want := []string{"hello", "world", "123", "golang99"}
	if len(got) != len(want) {
		t.Fatalf("got %d tokens (%q), want %d (%q)", len(got), got, len(want), want)
	}
	for i := range want {
		if string(got[i]) != want[i] {
			t.Fatalf("token[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// 2. Non-ASCII UTF-8 bytes act as separators.
	got, err = TokenizeDistinct([]byte("café-naïve—résumé日本語Test1"))
	if err != nil {
		t.Fatalf("TokenizeDistinct non-ASCII failed: %v", err)
	}
	wantNonASCII := []string{"caf", "na", "ve", "r", "sum", "test1"}
	if len(got) != len(wantNonASCII) {
		t.Fatalf("non-ASCII got %q, want %q", got, wantNonASCII)
	}
	for i := range wantNonASCII {
		if string(got[i]) != wantNonASCII[i] {
			t.Fatalf("non-ASCII token[%d] = %q, want %q", i, got[i], wantNonASCII[i])
		}
	}

	// 3. All stopwords dropped; stopword-only query returns ErrNoQueryTokens.
	stopwords := []string{
		"a", "an", "and", "at", "by", "for", "from", "in",
		"is", "of", "on", "that", "the", "this", "to", "with",
	}
	for _, sw := range stopwords {
		if !IsStopword([]byte(sw)) {
			t.Fatalf("expected %q to be a stopword", sw)
		}
		if _, err := TokenizeDistinct([]byte(sw)); !errors.Is(err, ErrNoQueryTokens) {
			t.Fatalf("stopword %q: got err=%v, want ErrNoQueryTokens", sw, err)
		}
	}
	allSW := strings.Join(stopwords, " ") + " THE AND WITH FROM"
	if _, err := TokenizeDistinct([]byte(allSW)); !errors.Is(err, ErrNoQueryTokens) {
		t.Fatalf("all-stopword query: got err=%v, want ErrNoQueryTokens", err)
	}

	// Empty and punctuation/non-ASCII-only queries.
	for _, emptyQ := range []string{"", "   \t\n  ", "!!!---...", "日本語🚀"} {
		if _, err := TokenizeDistinct([]byte(emptyQ)); !errors.Is(err, ErrNoQueryTokens) {
			t.Fatalf("empty query %q: got err=%v, want ErrNoQueryTokens", emptyQ, err)
		}
	}

	// 4. Duplicate query tokens deduplicated in order of first appearance.
	got, err = TokenizeDistinct([]byte("The Go go GO and rust RUST with go"))
	if err != nil {
		t.Fatalf("dedup failed: %v", err)
	}
	wantDedup := []string{"go", "rust"}
	if len(got) != len(wantDedup) || string(got[0]) != "go" || string(got[1]) != "rust" {
		t.Fatalf("dedup got %q, want %q", got, wantDedup)
	}
}

func TestFuzzyExhaustiveLevenshteinOracle20K(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	const alphabet = "abcdefgh01"
	const targetVocab = 20000

	vs := newVocabStore()
	tokens := make([][]byte, 0, targetVocab)

	// Seed targeted boundary-length tokens (lengths 1..8) and close clusters.
	seedWords := []string{
		"a", "x", "ab", "abc", "abd", "abcd", "abce", "abcf",
		"nova", "novak", "novas", "nove", "novax",
		"alpha", "aloha", "alphas", "alphab",
		"abcdef", "abcdeg", "abxdef", "abcdefg", "abcxefg", "abxxefg",
		"engineer", "engineers", "enginer", "enginner", "angineer",
	}
	for _, w := range seedWords {
		b := []byte(w)
		id := vs.intern(b)
		if int(id) == len(tokens) {
			tokens = append(tokens, b)
		}
	}

	// Generate 20,000 diverse synthetic tokens of lengths 1..25 (heavy weight on 3..8).
	for vs.count() < targetVocab {
		var l int
		r := rng.Intn(10)
		if r < 6 {
			l = 3 + rng.Intn(6) // 3..8 boundary lengths
		} else {
			l = 1 + rng.Intn(25) // 1..25
		}
		buf := make([]byte, l)
		// Mix random strings and 1-2 edit mutations of existing tokens for rich fuzzy hits.
		if len(tokens) > 20 && rng.Intn(3) == 0 {
			base := tokens[rng.Intn(len(tokens))]
			buf = mutateBytes(rng, base, 1+rng.Intn(2), alphabet)
			if len(buf) == 0 {
				continue
			}
		} else {
			for i := range buf {
				buf[i] = alphabet[rng.Intn(len(alphabet))]
			}
		}
		id := vs.intern(buf)
		if int(id) == len(tokens) {
			tokens = append(tokens, buf)
		}
	}

	fi := buildFuzzyIndex(&vs)
	vocabGen := make([]uint16, vs.count())
	var curGen uint16

	// Build 320 diverse queries covering lengths 1..25, exact hits, 1-edit, 2-edit, 3-edit, and misses.
	queries := make([][]byte, 0, 320)
	for _, w := range seedWords {
		queries = append(queries, []byte(w))
	}
	for len(queries) < 320 {
		switch len(queries) % 4 {
		case 0:
			// Exact existing token
			queries = append(queries, tokens[rng.Intn(len(tokens))])
		case 1:
			// 1-edit mutation of an existing token
			base := tokens[rng.Intn(len(tokens))]
			m := mutateBytes(rng, base, 1, alphabet)
			if len(m) > 0 {
				queries = append(queries, m)
			}
		case 2:
			// 2-edit mutation of an existing token
			base := tokens[rng.Intn(len(tokens))]
			m := mutateBytes(rng, base, 2, alphabet)
			if len(m) > 0 {
				queries = append(queries, m)
			}
		case 3:
			// Random length 1..25
			l := 1 + rng.Intn(25)
			q := make([]byte, l)
			for i := range q {
				q[i] = alphabet[rng.Intn(len(alphabet))]
			}
			queries = append(queries, q)
		}
	}

	var dst []uint32
	for _, fuzzy := range []int{0, 1, 2} {
		for qi, q := range queries {
			curGen++
			if curGen == 0 {
				clear(vocabGen)
				curGen = 1
			}
			dst = fi.expandToken(&vs, q, fuzzy, vocabGen, curGen, dst[:0])
			slices.Sort(dst)

			// Verify no duplicate IDs returned.
			for i := 1; i < len(dst); i++ {
				if dst[i] == dst[i-1] {
					t.Fatalf("fuzzy=%d q=%q: duplicate tokID %d returned", fuzzy, q, dst[i])
				}
			}

			// Brute-force standard DP Levenshtein oracle over all 20,000 tokens.
			maxDist := FuzzyMaxDist(fuzzy, len(q))
			var wantIDs []uint32
			for id, tok := range tokens {
				if standardLevenshtein(q, tok) <= maxDist {
					wantIDs = append(wantIDs, uint32(id))
				}
			}

			if !slices.Equal(dst, wantIDs) {
				// Report first false negative or false positive clearly.
				t.Fatalf("fuzzy=%d qi=%d q=%q (len=%d maxDist=%d): got %d matches, want %d matches (got=%v want=%v)",
					fuzzy, qi, q, len(q), maxDist, len(dst), len(wantIDs), dst, wantIDs)
			}
		}
	}
}

func mutateBytes(rng *rand.Rand, src []byte, edits int, alphabet string) []byte {
	cur := append([]byte(nil), src...)
	for e := 0; e < edits; e++ {
		op := rng.Intn(3)
		switch {
		case op == 0 && len(cur) > 0: // substitute
			pos := rng.Intn(len(cur))
			cur[pos] = alphabet[rng.Intn(len(alphabet))]
		case op == 1 && len(cur) > 1: // delete
			pos := rng.Intn(len(cur))
			cur = append(cur[:pos], cur[pos+1:]...)
		default: // insert
			pos := rng.Intn(len(cur) + 1)
			c := alphabet[rng.Intn(len(alphabet))]
			cur = append(cur, 0)
			copy(cur[pos+1:], cur[pos:])
			cur[pos] = c
		}
	}
	return cur
}

func makeTestUser(id uint32, fullName, bio, occupation, company string, bal mathx.Int128) *model.UserRaw {
	return &model.UserRaw{
		ID:              id,
		Username:        fmt.Sprintf("user_%06d", id),
		Email:           fmt.Sprintf("user_%06d@example.com", id),
		FullName:        fullName,
		CountryCode:     "US",
		City:            "Austin",
		Age:             uint8(20 + (id % 50)),
		SignupEpoch:     1700000000 + id,
		LastActiveEpoch: 1700100000 + id,
		Balance:         bal,
		CurrencyCode:    "USD",
		Bio:             bio,
		Website:         "",
		Occupation:      occupation,
		Company:         company,
		LanguageCode:    "en",
		Timezone:        "UTC",
		ReferralCode:    fmt.Sprintf("R%07d", id),
		DeviceType:      model.DeviceDesktop,
		AccountStatus:   model.StatusActive,
		Version:         1,
	}
}

func mustParseInt128(t *testing.T, s string) mathx.Int128 {
	t.Helper()
	v, ok := mathx.ParseCanonicalInt128([]byte(s))
	if !ok {
		t.Fatalf("failed to parse Int128 %q", s)
	}
	return v
}

// oracleSearch performs a brute-force full-scan oracle over users matching the exact
// §4.4 tokenization, deduplication, fuzzy matching (no double counting), (tf DESC, id ASC)
// ranking, and Int192 signed_sqrt semantics.
func oracleSearch(users []*model.UserRaw, q []byte, limit int, fuzzy int) (TextSearchResult, []uint32, error) {
	if fuzzy < 0 || fuzzy > 2 {
		return TextSearchResult{}, nil, ErrInvalidFuzzy
	}
	if limit < MinTextLimit || limit > MaxTextLimit {
		return TextSearchResult{}, nil, ErrInvalidLimit
	}
	qToks, err := TokenizeDistinct(q)
	if err != nil {
		return TextSearchResult{}, nil, err
	}

	type hit struct {
		id  uint32
		tf  int
		bal mathx.Int128
	}
	var hits []hit
	var tokBuf [128]byte

	for _, u := range users {
		// Count per-doc TF across all 4 indexed fields (clamped to 255 per distinct token).
		docCounts := make(map[string]int)
		countField := func(s string) {
			ForEachToken([]byte(s), tokBuf[:], func(tok []byte) {
				docCounts[string(tok)]++
			})
		}
		countField(u.FullName)
		countField(u.Bio)
		countField(u.Occupation)
		countField(u.Company)
		for k, v := range docCounts {
			if v > 255 {
				docCounts[k] = 255
			}
		}

		// Every query token q_i must match at least one distinct doc token within FuzzyMaxDist.
		// Each matched distinct doc token contributes its TF ONCE (no double-counting).
		allMatched := true
		matchedDocToks := make(map[string]struct{})
		for _, qt := range qToks {
			maxD := FuzzyMaxDist(fuzzy, len(qt))
			qHit := false
			for dt := range docCounts {
				if standardLevenshtein(qt, []byte(dt)) <= maxD {
					qHit = true
					matchedDocToks[dt] = struct{}{}
				}
			}
			if !qHit {
				allMatched = false
				break
			}
		}
		if !allMatched {
			continue
		}

		totalTF := 0
		for dt := range matchedDocToks {
			totalTF += docCounts[dt]
		}
		hits = append(hits, hit{id: u.ID, tf: totalTF, bal: u.Balance})
	}

	if len(hits) == 0 {
		return TextSearchResult{Value: "0"}, nil, nil
	}

	allIDs := make([]uint32, len(hits))
	for i, h := range hits {
		allIDs[i] = h.id
	}
	slices.Sort(allIDs)

	slices.SortFunc(hits, func(a, b hit) int {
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

	take := min(limit, len(hits))
	resIDs := make([]uint32, take)
	var sum mathx.Int192
	for i := 0; i < take; i++ {
		resIDs[i] = hits[i].id
		sum = sum.AddInt128(hits[i].bal)
	}
	return TextSearchResult{
		IDs:   resIDs,
		Value: sum.SignedSqrt(),
	}, allIDs, nil
}

func TestFTSSearchAndMatchOracle500Users(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer s.Close()

	rng := rand.New(rand.NewSource(1337))
	vocabPool := []string{
		"nova", "novak", "novas", "alpha", "aloha", "beta", "gamma",
		"engineer", "enginer", "architect", "distributed", "systems",
		"database", "storage", "golang", "rust", "kernel", "network",
		"cloud", "quantum", "robotics", "neural", "compiler", "runtime",
		"acme", "vertex", "horizon", "nebula", "pulsar", "quasar",
	}
	hugeBalances := []string{
		"0",
		"1",
		"-1",
		"999999999999999999999999999999",
		"-999999999999999999999999999999",
		"17014118346046923173168730371588410572",
		"-17014118346046923173168730371588410572",
		"1234567890123456789012345",
		"-98765432109876543210987",
		"42000000",
		"-42000000",
	}

	users := make([]*model.UserRaw, 0, 500)

	// Dedicated deterministic users for tricky edge cases:
	// 1-4: Overlapping fuzzy matches ("nova" vs "novak") to verify NO double-counting of TF.
	users = append(users,
		makeTestUser(1, "Nova Star", "nova builds systems", "engineer", "Acme", mustParseInt128(t, "1000000000000000000000000")),
		makeTestUser(2, "Novak Star", "novak nova builds", "engineer", "Acme", mustParseInt128(t, "-400000000000000000000000")),
		makeTestUser(3, "Nova Novak", "novak novak nova", "enginer", "Acme", mustParseInt128(t, "900000000000000000000000")),
		makeTestUser(4, "Novas Team", "novas", "engineer", "Acme", mustParseInt128(t, "-250000000000000000000000")),
	)

	// 5-6: Long query (k > 8 and k = 70) users.
	longTokens := make([]string, 72)
	for i := range longTokens {
		longTokens[i] = fmt.Sprintf("kw%03d", i)
	}
	users = append(users,
		makeTestUser(5, strings.Join(longTokens[:20], " "), strings.Join(longTokens[20:50], " "), strings.Join(longTokens[50:62], " "), strings.Join(longTokens[62:72], " "), mustParseInt128(t, "12345678901234567890123456789")),
		makeTestUser(6, strings.Join(longTokens[:20], " "), strings.Join(longTokens[20:50], " ")+" kw000 kw001", strings.Join(longTokens[50:62], " "), strings.Join(longTokens[62:72], " "), mustParseInt128(t, "-9876543210987654321098765432")),
	)

	// 7..500: Diverse users with non-sequential IDs and varied TFs/tie-breaks.
	for i := 7; i <= 500; i++ {
		id := uint32(i*3 + 10)
		pick := func(n int) string {
			parts := make([]string, n)
			for j := range parts {
				parts[j] = vocabPool[rng.Intn(len(vocabPool))]
			}
			return strings.Join(parts, " ")
		}
		bal := mustParseInt128(t, hugeBalances[rng.Intn(len(hugeBalances))])
		u := makeTestUser(id, pick(2), pick(5)+" the and with "+pick(3), pick(2), pick(2), bal)
		users = append(users, u)
	}

	for _, u := range users {
		if err := s.InsertUser(u); err != nil {
			t.Fatalf("InsertUser(%d) failed: %v", u.ID, err)
		}
	}

	eng, err := NewFTSEngine(s)
	if err != nil {
		t.Fatalf("NewFTSEngine failed: %v", err)
	}
	if eng.VocabCount() == 0 {
		t.Fatalf("expected non-zero VocabCount")
	}

	q10 := strings.Join(longTokens[:10], " ")
	q70 := strings.Join(longTokens[:70], " ")

	testCases := []struct {
		q     string
		limit int
		fuzzy int
	}{
		{"nova", 10, 0},
		{"nova", 10, 1},
		{"nova novak", 10, 1}, // overlapping fuzzy match: NO double-counting!
		{"nova novak", 2, 1},
		{"engineer", 5, 0},
		{"engineer", 25, 1},
		{"enginer", 20, 1},
		{"enginer", 20, 2},
		{"distributed systems", 15, 0},
		{"distributd systms", 15, 2},
		{"alpha acme engineer", 10, 0},
		{"aloha acme enginer", 10, 1},
		{"quantum neural robotics", 50, 2},
		{"nonexistenttokenxyz", 10, 0},
		{"nonexistenttokenxyz", 10, 2},
		{"nova nonexistenttokenxyz", 10, 1},
		{q10, 10, 0},  // k = 10 > 8
		{q10, 10, 1},  // k = 10 > 8 fuzzy
		{q70, 10, 0},  // k = 70 > 64 (multi-word bitset)
		{q70, 1, 0},   // k = 70 with limit = 1 (tie-break / top-1)
		{"The NOVA and the ACME", 100, 0},
		{"café-nova—acme", 100, 0},
	}

	for _, tc := range testCases {
		wantRes, wantIDs, wantErr := oracleSearch(users, []byte(tc.q), tc.limit, tc.fuzzy)
		if wantErr != nil {
			t.Fatalf("oracle failed for %+v: %v", tc, wantErr)
		}

		gotRes, err := eng.SearchText([]byte(tc.q), tc.limit, tc.fuzzy)
		if err != nil {
			t.Fatalf("SearchText(%q, %d, %d) error: %v", tc.q, tc.limit, tc.fuzzy, err)
		}
		if !slices.Equal(gotRes.IDs, wantRes.IDs) || gotRes.Value != wantRes.Value {
			t.Fatalf("SearchText(%q, %d, %d):\ngot  IDs=%v Value=%q\nwant IDs=%v Value=%q",
				tc.q, tc.limit, tc.fuzzy, gotRes.IDs, gotRes.Value, wantRes.IDs, wantRes.Value)
		}

		gotIDs, err := eng.MatchDocIDs([]byte(tc.q), tc.fuzzy, nil)
		if err != nil {
			t.Fatalf("MatchDocIDs(%q, %d) error: %v", tc.q, tc.fuzzy, err)
		}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("MatchDocIDs(%q, %d):\ngot  %v\nwant %v", tc.q, tc.fuzzy, gotIDs, wantIDs)
		}
		if !slices.IsSorted(gotIDs) {
			t.Fatalf("MatchDocIDs(%q, %d) not sorted ASC: %v", tc.q, tc.fuzzy, gotIDs)
		}
	}
}

func TestFTSZipfianHighDFConsistency(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer s.Close()

	// Insert HighDFThreshold + 50 users sharing token "common", with varied TFs.
	const total = HighDFThreshold + 50
	users := make([]*model.UserRaw, 0, total)
	for i := 1; i <= total; i++ {
		id := uint32(i)
		var bio string
		switch {
		case i%1000 == 0:
			bio = "common common common common" // tf = 5 (with occupation)
		case i%200 == 0:
			bio = "common common" // tf = 3
		default:
			bio = "ordinary" // tf = 1
		}
		u := makeTestUser(id, "User", bio, "common", "Corp", mathx.Int128{Lo: uint64(i * 100)})
		users = append(users, u)
	}

	// Insert concurrently so store's group-commit batches fsyncs cleanly.
	const workers = 32
	errCh := make(chan error, total)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(start int) {
			defer wg.Done()
			for idx := start; idx < total; idx += workers {
				if err := s.InsertUser(users[idx]); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("InsertUser failed: %v", err)
	}

	eng, err := NewFTSEngine(s)
	if err != nil {
		t.Fatalf("NewFTSEngine failed: %v", err)
	}
	idx, err := eng.CurrentIndex()
	if err != nil {
		t.Fatalf("CurrentIndex failed: %v", err)
	}
	tid, ok := idx.vs.lookup([]byte("common"))
	if !ok {
		t.Fatalf("token 'common' not found in vocab")
	}
	if idx.topIndex[tid] < 0 {
		t.Fatalf("expected 'common' (df=%d >= %d) to have Zipfian topIndex >= 0", total, HighDFThreshold)
	}

	for _, limit := range []int{1, 10, 50, 100} {
		wantRes, wantIDs, err := oracleSearch(users, []byte("common"), limit, 0)
		if err != nil {
			t.Fatalf("oracle failed: %v", err)
		}
		gotRes, err := eng.SearchText([]byte("common"), limit, 0)
		if err != nil {
			t.Fatalf("SearchText(common, %d, 0) failed: %v", limit, err)
		}
		if !slices.Equal(gotRes.IDs, wantRes.IDs) || gotRes.Value != wantRes.Value {
			t.Fatalf("HighDF limit=%d:\ngot  IDs=%v Value=%q\nwant IDs=%v Value=%q",
				limit, gotRes.IDs, gotRes.Value, wantRes.IDs, wantRes.Value)
		}
		if limit == 10 {
			gotIDs, err := eng.MatchDocIDs([]byte("common"), 0, nil)
			if err != nil {
				t.Fatalf("MatchDocIDs(common) failed: %v", err)
			}
			if !slices.Equal(gotIDs, wantIDs) {
				t.Fatalf("HighDF MatchDocIDs len=%d, want len=%d", len(gotIDs), len(wantIDs))
			}
		}
	}
}

func TestFTSLazyRebuildAndFlushSync(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer s.Close()

	// Empty store initialization.
	eng, err := NewFTSEngine(s)
	if err != nil {
		t.Fatalf("NewFTSEngine on empty store failed: %v", err)
	}
	if eng.VocabCount() != 0 {
		t.Fatalf("expected VocabCount=0 on empty store, got %d", eng.VocabCount())
	}
	res, err := eng.SearchText([]byte("nebula"), 10, 0)
	if err != nil || len(res.IDs) != 0 || res.Value != "0" {
		t.Fatalf("empty SearchText = (%+v, %v), want empty & Value='0'", res, err)
	}
	ids, err := eng.MatchDocIDs([]byte("nebula"), 0, nil)
	if err != nil || len(ids) != 0 {
		t.Fatalf("empty MatchDocIDs = (%v, %v), want empty", ids, err)
	}

	// Insert user 1 -> FTSEngine must lazily rebuild and see it automatically.
	if err := s.InsertUser(makeTestUser(1, "Ada Lovelace", "nebula engine", "mathematician", "Analytical", mathx.Int128{Lo: 100})); err != nil {
		t.Fatalf("InsertUser(1) failed: %v", err)
	}
	res, err = eng.SearchText([]byte("nebula"), 10, 0)
	if err != nil || !slices.Equal(res.IDs, []uint32{1}) || res.Value != "10" {
		t.Fatalf("after insert 1: got (%+v, %v), want IDs=[1] Value='10'", res, err)
	}

	// Insert user 2 -> FTSEngine must lazily rebuild again.
	if err := s.InsertUser(makeTestUser(2, "Grace Hopper", "nebula nebula compiler", "admiral", "Navy", mathx.Int128{Lo: 300})); err != nil {
		t.Fatalf("InsertUser(2) failed: %v", err)
	}
	res, err = eng.SearchText([]byte("nebula"), 10, 0)
	if err != nil || !slices.Equal(res.IDs, []uint32{2, 1}) || res.Value != "20" {
		t.Fatalf("after insert 2: got (%+v, %v), want IDs=[2,1] Value='20'", res, err)
	}

	// Flush store -> FTSEngine must reset cleanly.
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	if eng.VocabCount() != 0 {
		t.Fatalf("expected VocabCount=0 after Flush, got %d", eng.VocabCount())
	}
	res, err = eng.SearchText([]byte("nebula"), 10, 0)
	if err != nil || len(res.IDs) != 0 || res.Value != "0" {
		t.Fatalf("after Flush: got (%+v, %v), want empty & Value='0'", res, err)
	}

	// Insert new user after Flush -> FTSEngine indexes cleanly.
	if err := s.InsertUser(makeTestUser(9, "Alan Turing", "enigma cipher", "cryptanalyst", "Bletchley", mathx.Int128{Lo: 81})); err != nil {
		t.Fatalf("InsertUser(9) after Flush failed: %v", err)
	}
	res, err = eng.SearchText([]byte("enigma"), 10, 0)
	if err != nil || !slices.Equal(res.IDs, []uint32{9}) || res.Value != "9" {
		t.Fatalf("after post-Flush insert: got (%+v, %v), want IDs=[9] Value='9'", res, err)
	}
}

func TestFTSValidationErrors(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer s.Close()

	eng, err := NewFTSEngine(s)
	if err != nil {
		t.Fatalf("NewFTSEngine failed: %v", err)
	}

	// Invalid fuzzy values.
	for _, f := range []int{-1, 3, 99} {
		if _, err := eng.SearchText([]byte("hello"), 10, f); !errors.Is(err, ErrInvalidFuzzy) {
			t.Fatalf("SearchText fuzzy=%d: got %v, want ErrInvalidFuzzy", f, err)
		}
		if _, err := eng.MatchDocIDs([]byte("hello"), f, nil); !errors.Is(err, ErrInvalidFuzzy) {
			t.Fatalf("MatchDocIDs fuzzy=%d: got %v, want ErrInvalidFuzzy", f, err)
		}
	}

	// Invalid limit values.
	for _, l := range []int{-5, 0, 101, 1000} {
		if _, err := eng.SearchText([]byte("hello"), l, 0); !errors.Is(err, ErrInvalidLimit) {
			t.Fatalf("SearchText limit=%d: got %v, want ErrInvalidLimit", l, err)
		}
	}

	// Stopword-only / empty query -> ErrNoQueryTokens.
	for _, q := range []string{"", "   ", "the and of with", "!!!"} {
		if _, err := eng.SearchText([]byte(q), 10, 0); !errors.Is(err, ErrNoQueryTokens) {
			t.Fatalf("SearchText q=%q: got %v, want ErrNoQueryTokens", q, err)
		}
		if _, err := eng.MatchDocIDs([]byte(q), 0, nil); !errors.Is(err, ErrNoQueryTokens) {
			t.Fatalf("MatchDocIDs q=%q: got %v, want ErrNoQueryTokens", q, err)
		}
	}
}

func TestFTSUint16GenWrapAround(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer s.Close()

	for i := 1; i <= 5; i++ {
		bio := "alpha beta"
		if i%2 == 0 {
			bio = "alpha gamma"
		}
		if err := s.InsertUser(makeTestUser(uint32(i), "User", bio, "dev", "Corp", mathx.Int128{Lo: 100})); err != nil {
			t.Fatalf("InsertUser(%d) failed: %v", i, err)
		}
	}

	eng, err := NewFTSEngine(s)
	if err != nil {
		t.Fatalf("NewFTSEngine failed: %v", err)
	}
	idx, err := eng.CurrentIndex()
	if err != nil {
		t.Fatalf("CurrentIndex failed: %v", err)
	}

	// Force all scratch slots right up against uint16 wrap-around (65534 -> 65535 -> 0 -> 1).
	slots := make([]*searchScratch, 0, ScratchPoolSize)
	for i := 0; i < ScratchPoolSize; i++ {
		sc := idx.acquireScratch()
		sc.curDocGen = 65534
		sc.curVocabGen = 65534
		for j := range sc.docGen {
			sc.docGen[j] = 1 // stale generation 1 that MUST be cleared on wrap!
		}
		for j := range sc.vocabGen {
			sc.vocabGen[j] = 1
		}
		slots = append(slots, sc)
	}
	for _, sc := range slots {
		idx.releaseScratch(sc)
	}

	// Run enough queries to cross 65535 -> 0 -> 1 across all slots.
	for iter := 0; iter < 16; iter++ {
		res, err := eng.SearchText([]byte("alpha beta"), 10, 1)
		if err != nil {
			t.Fatalf("iter %d SearchText failed: %v", iter, err)
		}
		want := []uint32{1, 3, 5}
		if !slices.Equal(res.IDs, want) {
			t.Fatalf("iter %d wrap-around: got IDs=%v, want %v", iter, res.IDs, want)
		}
	}
}

func TestExtractWALTextFieldsRoundTrip(t *testing.T) {
	u := makeTestUser(42, "Jane Doe", "Systems engineer", "Staff Engineer", "BarelyMetal", mathx.Int128{Lo: 500})
	bin := model.EncodeBinary(nil, u)
	fn, bio, occ, comp, ok := ExtractWALTextFields(bin)
	if !ok {
		t.Fatalf("ExtractWALTextFields returned ok=false")
	}
	if !bytes.Equal(fn, []byte(u.FullName)) ||
		!bytes.Equal(bio, []byte(u.Bio)) ||
		!bytes.Equal(occ, []byte(u.Occupation)) ||
		!bytes.Equal(comp, []byte(u.Company)) {
		t.Fatalf("ExtractWALTextFields mismatch: got (%q, %q, %q, %q)", fn, bio, occ, comp)
	}
}
