package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
)

func makeTestUser(id uint32) model.UserRaw {
	return model.UserRaw{
		ID:              id,
		Username:        fmt.Sprintf("user_%06d", id),
		Email:           fmt.Sprintf("user_%06d@example.com", id),
		FullName:        fmt.Sprintf("User %06d", id),
		CountryCode:     "BD",
		City:            "Dhaka",
		Age:             uint8(13 + (id % 87)),
		SignupEpoch:     1700000000 + id*10,
		LastActiveEpoch: 1750000000 + id*10,
		Balance:         mathx.Int128{Lo: uint64(id) * 100, Hi: 0},
		CurrencyCode:    "BDT",
		Bio:             "test bio",
		Website:         fmt.Sprintf("https://u%d.example.com", id),
		Occupation:      "Engineer",
		Company:         "Acme Corp",
		LanguageCode:    "en",
		Timezone:        "Asia/Dhaka",
		ReferralCode:    fmt.Sprintf("RF%06d", id),
		DeviceType:      uint8(id % 4),
		AccountStatus:   uint8((id / 4) % 4),
		Version:         0,
	}
}

func referenceUser48213() model.UserRaw {
	return model.UserRaw{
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
		DeviceType:      model.DeviceDesktop,
		AccountStatus:   model.StatusActive,
		Version:         0,
	}
}

func int128ToBigInt(v mathx.Int128) *big.Int {
	// Two's complement: Hi * 2^64 + Lo.
	hi := new(big.Int).SetInt64(v.Hi)
	hi.Lsh(hi, 64)
	lo := new(big.Int).SetUint64(v.Lo)
	return hi.Add(hi, lo)
}

func bigSignedSqrt(sum *big.Int) string {
	sign := sum.Sign()
	if sign == 0 {
		return "0"
	}
	abs := new(big.Int).Abs(sum)
	root := new(big.Int).Sqrt(abs)
	if sign < 0 {
		return "-" + root.String()
	}
	return root.String()
}

func TestReferenceVector48213(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	ref := referenceUser48213()
	if err := s.InsertUser(&ref); err != nil {
		t.Fatalf("InsertUser(48213) failed: %v", err)
	}

	const salt uint64 = 123456789
	const wantScore uint32 = 4289308473
	gotScore, ok := s.ComputeUserScore(48213, salt)
	if !ok {
		t.Fatalf("ComputeUserScore(48213) ok=false, want true")
	}
	if gotScore != wantScore {
		t.Fatalf("ComputeUserScore(48213, %d) = %d, want %d", salt, gotScore, wantScore)
	}
	if _, ok := s.ComputeUserScore(999999, salt); ok {
		t.Fatalf("ComputeUserScore(999999) unexpectedly returned ok=true")
	}

	wantJSON := model.AppendUserJSON(nil, &ref)
	gotJSON, found, err := s.GetUserJSONByID(48213, nil)
	if err != nil || !found {
		t.Fatalf("GetUserJSONByID(48213) = (found=%v, err=%v), want (true, nil)", found, err)
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("GetUserJSONByID mismatch:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
	}
	if !bytes.Contains(gotJSON, []byte(`"version":0`)) {
		t.Fatalf("expected \"version\":0 in JSON: %s", gotJSON)
	}

	// Verify caller-provided buffer reuse works identically.
	prealloc := make([]byte, 0, 2048)
	gotJSON2, found2, err2 := s.GetUserJSONByID(48213, prealloc)
	if err2 != nil || !found2 || !bytes.Equal(gotJSON2, wantJSON) {
		t.Fatalf("GetUserJSONByID(prealloc) failed: found=%v err=%v", found2, err2)
	}

	// Verify GetUserRawByID matches all 20 fields + version.
	var decoded model.UserRaw
	foundRaw, err := s.GetUserRawByID(48213, &decoded)
	if err != nil || !foundRaw {
		t.Fatalf("GetUserRawByID(48213) = (found=%v, err=%v)", foundRaw, err)
	}
	if decoded != ref {
		t.Fatalf("GetUserRawByID mismatch:\ngot:  %+v\nwant: %+v", decoded, ref)
	}
}

func TestConcurrentInsert200GoroutinesWithDuplicates(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	// Phase 1: Insert 200 unique users with shuffled IDs concurrently.
	const numUnique = 200
	shuffledIDs := make([]uint32, numUnique)
	for i := 0; i < numUnique; i++ {
		// Deterministic permutation spanning [1, 1_000_000].
		shuffledIDs[i] = uint32(((i*7919 + 104729) % 900000) + 1)
	}

	// Build a work queue containing:
	// - 1 unique insert per ID (200)
	// - 50 duplicate ID attempts (different username/email/referral)
	// - 50 duplicate username attempts (different id/email/referral)
	// - 50 duplicate email case-variant attempts (different id/username/referral)
	// - 50 duplicate referral_code attempts (different id/username/email)
	//
	// First insert a base batch of 50 users so duplicate-key attempts against
	// them are guaranteed to conflict regardless of scheduling order, while also
	// racing 200 goroutines inserting both new unique users and duplicate-key
	// conflicts simultaneously.
	const baseCount = 50
	for i := 0; i < baseCount; i++ {
		u := makeTestUser(shuffledIDs[i])
		if err := s.InsertUser(&u); err != nil {
			t.Fatalf("base InsertUser(%d) failed: %v", u.ID, err)
		}
	}

	type workItem struct {
		user       model.UserRaw
		wantDup    bool
		conflictOn string
	}

	var items []workItem
	// Remaining 150 unique users.
	for i := baseCount; i < numUnique; i++ {
		items = append(items, workItem{
			user:    makeTestUser(shuffledIDs[i]),
			wantDup: false,
		})
	}
	// Duplicate ID against base users.
	for i := 0; i < 25; i++ {
		dup := makeTestUser(910000 + uint32(i))
		dup.ID = shuffledIDs[i]
		items = append(items, workItem{user: dup, wantDup: true, conflictOn: "id"})
	}
	// Duplicate Username against base users.
	for i := 0; i < 25; i++ {
		dup := makeTestUser(920000 + uint32(i))
		dup.Username = fmt.Sprintf("user_%06d", shuffledIDs[i])
		items = append(items, workItem{user: dup, wantDup: true, conflictOn: "username"})
	}
	// Duplicate Email (case-variant UPPERCASE) against base users.
	for i := 0; i < 25; i++ {
		dup := makeTestUser(930000 + uint32(i))
		dup.Email = fmt.Sprintf("USER_%06d@EXAMPLE.COM", shuffledIDs[i])
		items = append(items, workItem{user: dup, wantDup: true, conflictOn: "email_ci"})
	}
	// Duplicate ReferralCode against base users.
	for i := 0; i < 25; i++ {
		dup := makeTestUser(940000 + uint32(i))
		dup.ReferralCode = fmt.Sprintf("RF%06d", shuffledIDs[i])
		items = append(items, workItem{user: dup, wantDup: true, conflictOn: "referral_code"})
	}

	// Also race 20 goroutines on the EXACT SAME new ID/username/email/referral
	// to test intra-batch duplicate detection inside writerLoop.
	const raceCount = 20
	raceUser := makeTestUser(950001)
	var raceSuccess atomic.Int32
	var raceDup atomic.Int32

	// Launch 200+ concurrent goroutines all starting at the same barrier.
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	var errCh = make(chan error, len(items)+raceCount)

	for _, it := range items {
		wg.Add(1)
		go func(item workItem) {
			defer wg.Done()
			<-startCh
			u := item.user
			err := s.InsertUser(&u)
			if item.wantDup {
				if !errors.Is(err, ErrDuplicate) {
					errCh <- fmt.Errorf("duplicate(%s, id=%d): got %v, want ErrDuplicate", item.conflictOn, u.ID, err)
				}
			} else {
				if err != nil {
					errCh <- fmt.Errorf("unique(id=%d): unexpected err %v", u.ID, err)
				}
			}
		}(it)
	}

	for i := 0; i < raceCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			u := raceUser
			err := s.InsertUser(&u)
			if err == nil {
				raceSuccess.Add(1)
			} else if errors.Is(err, ErrDuplicate) {
				raceDup.Add(1)
			} else {
				errCh <- fmt.Errorf("race insert unexpected err: %v", err)
			}
		}()
	}

	close(startCh)
	wg.Wait()
	close(errCh)

	for e := range errCh {
		t.Error(e)
	}
	if raceSuccess.Load() != 1 || raceDup.Load() != raceCount-1 {
		t.Fatalf("intra-batch race: success=%d dup=%d, want 1 and %d",
			raceSuccess.Load(), raceDup.Load(), raceCount-1)
	}

	wantTotal := uint32(numUnique + 1)
	if got := s.Count(); got != wantTotal {
		t.Fatalf("Count() = %d, want %d", got, wantTotal)
	}

	// Verify every unique user exists and no rejected duplicate ID was stored.
	for _, id := range shuffledIDs {
		if !s.Exists(id) {
			t.Fatalf("expected user %d to exist", id)
		}
	}
	if !s.Exists(raceUser.ID) {
		t.Fatalf("expected raceUser %d to exist", raceUser.ID)
	}
	for i := uint32(0); i < 25; i++ {
		if s.Exists(920000+i) || s.Exists(930000+i) || s.Exists(940000+i) {
			t.Fatalf("rejected duplicate user unexpectedly stored at offset %d", i)
		}
	}
}

func TestRestartPersistenceAndCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	// Insert in deliberately non-sorted ID order with mixed +/- balances.
	users := []model.UserRaw{
		makeTestUser(50000),
		makeTestUser(12),
		referenceUser48213(),
		makeTestUser(999999),
		makeTestUser(7),
	}
	users[0].Balance = mathx.Int128{Lo: 10000, Hi: 0}
	users[1].Balance = mathx.Int128{Lo: ^uint64(0) - 4999, Hi: -1} // -5000
	users[3].Balance = mathx.MaxInt128
	users[4].Balance = mathx.MinInt128

	for i := range users {
		if err := s.InsertUser(&users[i]); err != nil {
			t.Fatalf("InsertUser(%d) failed: %v", users[i].ID, err)
		}
	}

	// Capture SignedSqrtRange for all ranges before shutdown.
	type rngCheck struct {
		from, to uint32
		want     string
	}
	var checks []rngCheck
	for from := uint32(0); from < uint32(len(users)); from++ {
		for to := from; to < uint32(len(users)); to++ {
			got, err := s.SignedSqrtRange(from, to)
			if err != nil {
				t.Fatalf("SignedSqrtRange(%d,%d) failed: %v", from, to, err)
			}
			checks = append(checks, rngCheck{from: from, to: to, want: got})
		}
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	walPath := filepath.Join(dir, "users.wal")
	infoBefore, err := os.Stat(walPath)
	if err != nil {
		t.Fatalf("Stat(users.wal) failed: %v", err)
	}
	goodSize := infoBefore.Size()

	// Append a CRC-corrupted WAL frame followed by truncated partial frame bytes.
	ghost := makeTestUser(777777)
	ghostBin := model.EncodeBinary(nil, &ghost)
	crcTable := crc32.MakeTable(crc32.Castagnoli)
	badCRC := crc32.Checksum(ghostBin, crcTable) ^ 0xDEADBEEF

	var corruptTail []byte
	var hdr [12]byte
	binary.LittleEndian.PutUint32(hdr[0:4], 0x424D5531) // "BMU1"
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(ghostBin)))
	binary.LittleEndian.PutUint32(hdr[8:12], badCRC)
	corruptTail = append(corruptTail, hdr[:]...)
	corruptTail = append(corruptTail, ghostBin...)
	// Also append partial truncated frame (7 bytes).
	corruptTail = append(corruptTail, 0x31, 0x55, 0x4D, 0x42, 0x40, 0x00, 0x00)

	f, err := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		t.Fatalf("OpenFile(users.wal) failed: %v", err)
	}
	if _, err := f.Write(corruptTail); err != nil {
		f.Close()
		t.Fatalf("Write corrupt tail failed: %v", err)
	}
	f.Close()

	// Reopen and verify exact recovery + clean truncation of corrupt tail.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("Re-Open after corruption failed: %v", err)
	}
	defer s2.Close()

	if got := s2.Count(); got != uint32(len(users)) {
		t.Fatalf("recovered Count() = %d, want %d", got, len(users))
	}
	if s2.Exists(ghost.ID) {
		t.Fatalf("corrupt ghost user %d should not exist after recovery", ghost.ID)
	}

	infoAfter, err := os.Stat(walPath)
	if err != nil {
		t.Fatalf("Stat(users.wal) after recovery failed: %v", err)
	}
	if infoAfter.Size() != goodSize {
		t.Fatalf("WAL size after recovery = %d, want truncated to %d", infoAfter.Size(), goodSize)
	}

	// Verify exact 20-field JSON & raw recovery for every committed user.
	for i := range users {
		wantJSON := model.AppendUserJSON(nil, &users[i])
		gotJSON, found, err := s2.GetUserJSONByID(users[i].ID, nil)
		if err != nil || !found {
			t.Fatalf("recovered GetUserJSONByID(%d): found=%v err=%v", users[i].ID, found, err)
		}
		if !bytes.Equal(gotJSON, wantJSON) {
			t.Fatalf("recovered JSON mismatch for id=%d:\ngot:  %s\nwant: %s", users[i].ID, gotJSON, wantJSON)
		}
		var gotRaw model.UserRaw
		foundRaw, err := s2.GetUserRawByID(users[i].ID, &gotRaw)
		if err != nil || !foundRaw || gotRaw != users[i] {
			t.Fatalf("recovered Raw mismatch for id=%d: found=%v err=%v got=%+v", users[i].ID, foundRaw, err, gotRaw)
		}
	}

	// Verify exact insertion-order SignedSqrtRange preserved across restart.
	for _, c := range checks {
		got, err := s2.SignedSqrtRange(c.from, c.to)
		if err != nil {
			t.Fatalf("recovered SignedSqrtRange(%d,%d) failed: %v", c.from, c.to, err)
		}
		if got != c.want {
			t.Fatalf("recovered SignedSqrtRange(%d,%d) = %q, want %q", c.from, c.to, got, c.want)
		}
	}

	// Verify new inserts after recovery still work cleanly.
	afterUser := makeTestUser(888888)
	if err := s2.InsertUser(&afterUser); err != nil {
		t.Fatalf("InsertUser after recovery failed: %v", err)
	}
	if s2.Count() != uint32(len(users)+1) {
		t.Fatalf("Count after post-recovery insert = %d, want %d", s2.Count(), len(users)+1)
	}
}

func TestShuffledInsertionOrderSignedSqrtRange(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	// Empty store must return ErrInvalidRange for any query.
	if _, err := s.SignedSqrtRange(0, 0); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("empty SignedSqrtRange(0,0) = %v, want ErrInvalidRange", err)
	}

	neg := func(v uint64) mathx.Int128 {
		// -v in two's complement (v > 0).
		return mathx.Int128{Lo: ^v + 1, Hi: -1}
	}
	pos := func(v uint64) mathx.Int128 {
		return mathx.Int128{Lo: v, Hi: 0}
	}

	entries := []struct {
		id  uint32
		bal mathx.Int128
	}{
		{900001, mathx.MaxInt128},
		{15, neg(99)},
		{400000, pos(100)},
		{2, mathx.MinInt128},
		{750000, pos(99)},
		{33, neg(100)},
		{1000000, mathx.MaxInt128},
		{1, mathx.Int128{Lo: 0, Hi: 0}},
		{654321, neg(1)},
		{12345, pos(1)},
	}

	bigBals := make([]*big.Int, len(entries))
	for i, e := range entries {
		u := makeTestUser(e.id)
		u.Balance = e.bal
		if err := s.InsertUser(&u); err != nil {
			t.Fatalf("InsertUser(%d) failed: %v", e.id, err)
		}
		bigBals[i] = int128ToBigInt(e.bal)
	}

	n := uint32(len(entries))
	for from := uint32(0); from < n; from++ {
		for to := from; to < n; to++ {
			sum := new(big.Int)
			for k := from; k <= to; k++ {
				sum.Add(sum, bigBals[k])
			}
			want := bigSignedSqrt(sum)
			got, err := s.SignedSqrtRange(from, to)
			if err != nil {
				t.Fatalf("SignedSqrtRange(%d,%d) err = %v", from, to, err)
			}
			if got != want {
				t.Fatalf("SignedSqrtRange(%d,%d) = %q, want %q (sum=%s)", from, to, got, want, sum.String())
			}
		}
	}

	// Invalid bounds must return ErrInvalidRange.
	invalidBounds := [][2]uint32{
		{2, 1},
		{0, n},
		{n, n},
		{5, 4},
		{100, 200},
	}
	for _, b := range invalidBounds {
		if _, err := s.SignedSqrtRange(b[0], b[1]); !errors.Is(err, ErrInvalidRange) {
			t.Fatalf("SignedSqrtRange(%d,%d) = %v, want ErrInvalidRange", b[0], b[1], err)
		}
	}
}

func assertSortedStrictAsc(t *testing.T, name string, ids []uint32) {
	t.Helper()
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("%s not strictly sorted id ASC at index %d: %v", name, i, ids)
		}
	}
}

func TestCSRAndReadIndexes(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	// Verify empty ReadIndexes behaves safely with zero panics.
	emptyRI := s.ReadIndexes()
	if emptyRI == nil || emptyRI.UserCount != 0 {
		t.Fatalf("empty ReadIndexes = %+v, want non-nil UserCount=0", emptyRI)
	}
	if emptyRI.AgeCSR.Bucket(25) != nil || emptyRI.AgeCSR.BucketLen(25) != 0 {
		t.Fatalf("empty AgeCSR.Bucket(25) expected nil/0")
	}
	if emptyRI.PrefixRange(s, []byte("a")) != nil {
		t.Fatalf("empty PrefixRange expected nil")
	}
	if emptyRI.SignupEpochRange(s, 0, 100) != nil || emptyRI.LastActiveRange(s, 0, 100) != nil {
		t.Fatalf("empty epoch range expected nil")
	}
	if emptyRI.BalanceRange(s, mathx.MinInt128, mathx.MaxInt128) != nil {
		t.Fatalf("empty BalanceRange expected nil")
	}
	if emptyRI.LookupWebsiteCandidates(12345) != nil {
		t.Fatalf("empty LookupWebsiteCandidates expected nil")
	}

	// Insert diverse users in shuffled ID order.
	neg50 := mathx.Int128{Lo: ^uint64(50) + 1, Hi: -1}
	users := []model.UserRaw{
		{
			ID: 500, Username: "alpha_02", Email: "b@example.com", FullName: "Bob",
			CountryCode: "US", City: "Dhaka", Age: 25,
			SignupEpoch: 2000, LastActiveEpoch: 5000, Balance: mathx.Int128{Lo: 100, Hi: 0},
			CurrencyCode: "USD", Bio: "", Website: "https://shared.example.com",
			Occupation: "Engineer", Company: "Acme", LanguageCode: "en",
			Timezone: "UTC", ReferralCode: "AAAA0001",
			DeviceType: model.DeviceDesktop, AccountStatus: model.StatusActive,
		},
		{
			ID: 100, Username: "alpha_01", Email: "a@example.com", FullName: "Alice",
			CountryCode: "BD", City: "DHAKA", Age: 25,
			SignupEpoch: 1000, LastActiveEpoch: 5000, Balance: mathx.Int128{Lo: 100, Hi: 0},
			CurrencyCode: "BDT", Bio: "", Website: "",
			Occupation: "ENGINEER", Company: "ACME", LanguageCode: "bn",
			Timezone: "Asia/Dhaka", ReferralCode: "AAAA0002",
			DeviceType: model.DeviceMobile, AccountStatus: model.StatusPending,
		},
		{
			ID: 300, Username: "alpha_99", Email: "c@example.com", FullName: "Bob",
			CountryCode: "BD", City: "dhaka", Age: 40,
			SignupEpoch: 2000, LastActiveEpoch: 6000, Balance: neg50,
			CurrencyCode: "BDT", Bio: "", Website: "https://shared.example.com",
			Occupation: "Designer", Company: "", LanguageCode: "en",
			Timezone: "Asia/Dhaka", ReferralCode: "AAAA0003",
			DeviceType: model.DeviceTablet, AccountStatus: model.StatusSuspended,
		},
		{
			ID: 50, Username: "beta_001", Email: "d@example.com", FullName: "Charlie",
			CountryCode: "GB", City: "London", Age: 99,
			SignupEpoch: 3000, LastActiveEpoch: 7000, Balance: mathx.MaxInt128,
			CurrencyCode: "GBP", Bio: "", Website: "https://unique.example.com",
			Occupation: "engineer", Company: "acme", LanguageCode: "en",
			Timezone: "Europe/London", ReferralCode: "AAAA0004",
			DeviceType: model.DeviceAPI, AccountStatus: model.StatusClosed,
		},
		{
			ID: 200, Username: "zz_user1", Email: "e@example.com", FullName: "Zed",
			CountryCode: "US", City: "New York", Age: 13,
			SignupEpoch: 1500, LastActiveEpoch: 4000, Balance: mathx.MinInt128,
			CurrencyCode: "USD", Bio: "", Website: "",
			Occupation: "Manager", Company: "Beta", LanguageCode: "fr",
			Timezone: "America/New_York", ReferralCode: "AAAA0005",
			DeviceType: model.DeviceMobile, AccountStatus: model.StatusActive,
		},
	}

	for i := range users {
		if err := s.InsertUser(&users[i]); err != nil {
			t.Fatalf("InsertUser(%d) failed: %v", users[i].ID, err)
		}
	}

	ri := s.ReadIndexes()
	if ri.UserCount != uint32(len(users)) {
		t.Fatalf("UserCount = %d, want %d", ri.UserCount, len(users))
	}

	// 1. Verify every CSR bucket across all 10 CSRs is strictly sorted id ASC.
	checkCSR := func(name string, csr *CSRIndex) {
		t.Helper()
		total := 0
		for k := uint32(0); k+1 < uint32(len(csr.Offsets)); k++ {
			b := csr.Bucket(k)
			if len(b) != csr.BucketLen(k) {
				t.Fatalf("%s bucket %d len mismatch: %d vs %d", name, k, len(b), csr.BucketLen(k))
			}
			assertSortedStrictAsc(t, fmt.Sprintf("%s[%d]", name, k), b)
			total += len(b)
		}
		if total != len(users) {
			t.Fatalf("%s total entries = %d, want %d", name, total, len(users))
		}
		// Out-of-bounds key must safely return nil/0.
		if csr.Bucket(999999) != nil || csr.BucketLen(999999) != 0 {
			t.Fatalf("%s out-of-bounds Bucket(999999) expected nil/0", name)
		}
	}
	checkCSR("CountryCSR", &ri.CountryCSR)
	checkCSR("CurrencyCSR", &ri.CurrencyCSR)
	checkCSR("LanguageCSR", &ri.LanguageCSR)
	checkCSR("TimezoneCSR", &ri.TimezoneCSR)
	checkCSR("DeviceCSR", &ri.DeviceCSR)
	checkCSR("StatusCSR", &ri.StatusCSR)
	checkCSR("CityCICSR", &ri.CityCICSR)
	checkCSR("OccupationCICSR", &ri.OccupationCICSR)
	checkCSR("CompanyCICSR", &ri.CompanyCICSR)
	checkCSR("AgeCSR", &ri.AgeCSR)

	// Verify AgeCSR bucket 25 has [100, 500].
	if got := ri.AgeCSR.Bucket(25); !slices.Equal(got, []uint32{100, 500}) {
		t.Fatalf("AgeCSR.Bucket(25) = %v, want [100 500]", got)
	}

	// 2. Verify CI CSR grouping vs bytewise UTF-8 raw rank.
	dhakaCI, ok := s.cityDict.LookupCI([]byte("dHaKa"))
	if !ok {
		t.Fatalf("cityDict.LookupCI(dHaKa) not found")
	}
	if got := ri.CityCICSR.Bucket(dhakaCI); !slices.Equal(got, []uint32{100, 300, 500}) {
		t.Fatalf("CityCICSR(dhaka) = %v, want [100 300 500]", got)
	}
	engCI, ok := s.occupationDict.LookupCI([]byte("engineer"))
	if !ok {
		t.Fatalf("occupationDict.LookupCI(engineer) not found")
	}
	if got := ri.OccupationCICSR.Bucket(engCI); !slices.Equal(got, []uint32{50, 100, 500}) {
		t.Fatalf("OccupationCICSR(engineer) = %v, want [50 100 500]", got)
	}
	acmeCI, ok := s.companyDict.LookupCI([]byte("acme"))
	if !ok {
		t.Fatalf("companyDict.LookupCI(acme) not found")
	}
	if got := ri.CompanyCICSR.Bucket(acmeCI); !slices.Equal(got, []uint32{50, 100, 500}) {
		t.Fatalf("CompanyCICSR(acme) = %v, want [50 100 500]", got)
	}

	// Bytewise UTF-8 rank: "DHAKA" < "Dhaka" < "London" < "New York" < "dhaka".
	rawDHAKA, ok1 := s.cityDict.LookupExact([]byte("DHAKA"))
	rawDhaka, ok2 := s.cityDict.LookupExact([]byte("Dhaka"))
	rawLower, ok3 := s.cityDict.LookupExact([]byte("dhaka"))
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("cityDict.LookupExact failed: %v %v %v", ok1, ok2, ok3)
	}
	if !(ri.CityRawRank[rawDHAKA] < ri.CityRawRank[rawDhaka] && ri.CityRawRank[rawDhaka] < ri.CityRawRank[rawLower]) {
		t.Fatalf("CityRawRank bytewise order violated: DHAKA=%d Dhaka=%d dhaka=%d",
			ri.CityRawRank[rawDHAKA], ri.CityRawRank[rawDhaka], ri.CityRawRank[rawLower])
	}

	// 3. Verify sorted order arrays and tie-breaking (key ASC, id ASC).
	// SignupEpoch: 100(1000), 200(1500), 300(2000), 500(2000), 50(3000)
	if !slices.Equal(ri.SignupEpochOrder, []uint32{100, 200, 300, 500, 50}) {
		t.Fatalf("SignupEpochOrder = %v, want [100 200 300 500 50]", ri.SignupEpochOrder)
	}
	// LastActive: 200(4000), 100(5000), 500(5000), 300(6000), 50(7000)
	if !slices.Equal(ri.LastActiveOrder, []uint32{200, 100, 500, 300, 50}) {
		t.Fatalf("LastActiveOrder = %v, want [200 100 500 300 50]", ri.LastActiveOrder)
	}
	// Balance: 200(MinInt128), 300(-50), 100(100), 500(100), 50(MaxInt128)
	if !slices.Equal(ri.BalanceOrder, []uint32{200, 300, 100, 500, 50}) {
		t.Fatalf("BalanceOrder = %v, want [200 300 100 500 50]", ri.BalanceOrder)
	}
	// Username: 100(alpha_01), 500(alpha_02), 300(alpha_99), 50(beta_001), 200(zz_user1)
	if !slices.Equal(ri.UsernameOrder, []uint32{100, 500, 300, 50, 200}) {
		t.Fatalf("UsernameOrder = %v, want [100 500 300 50 200]", ri.UsernameOrder)
	}

	// Verify FullNameRank assigns equal rank to equal FullNames ("Bob" for IDs 300 and 500).
	if ri.FullNameRank[300] != ri.FullNameRank[500] {
		t.Fatalf("equal FullName 'Bob' got different ranks: 300->%d 500->%d",
			ri.FullNameRank[300], ri.FullNameRank[500])
	}
	if !(ri.FullNameRank[100] < ri.FullNameRank[300] && ri.FullNameRank[300] < ri.FullNameRank[50] && ri.FullNameRank[50] < ri.FullNameRank[200]) {
		t.Fatalf("FullNameRank order invalid: Alice=%d Bob=%d Charlie=%d Zed=%d",
			ri.FullNameRank[100], ri.FullNameRank[300], ri.FullNameRank[50], ri.FullNameRank[200])
	}

	// 4. Verify PrefixRange.
	if got := ri.PrefixRange(s, []byte("alpha_")); !slices.Equal(got, []uint32{100, 500, 300}) {
		t.Fatalf("PrefixRange(alpha_) = %v, want [100 500 300]", got)
	}
	if got := ri.PrefixRange(s, []byte("alpha_0")); !slices.Equal(got, []uint32{100, 500}) {
		t.Fatalf("PrefixRange(alpha_0) = %v, want [100 500]", got)
	}
	if got := ri.PrefixRange(s, []byte("beta")); !slices.Equal(got, []uint32{50}) {
		t.Fatalf("PrefixRange(beta) = %v, want [50]", got)
	}
	if got := ri.PrefixRange(s, []byte("zzz")); got != nil {
		t.Fatalf("PrefixRange(zzz) = %v, want nil", got)
	}
	if got := ri.PrefixRange(s, nil); len(got) != len(users) {
		t.Fatalf("PrefixRange(nil) len = %d, want %d", len(got), len(users))
	}

	// 5. Verify half-open [from, to) SignupEpochRange and LastActiveRange.
	if got := ri.SignupEpochRange(s, 1000, 2000); !slices.Equal(got, []uint32{100, 200}) {
		t.Fatalf("SignupEpochRange[1000,2000) = %v, want [100 200]", got)
	}
	if got := ri.SignupEpochRange(s, 2000, 2001); !slices.Equal(got, []uint32{300, 500}) {
		t.Fatalf("SignupEpochRange[2000,2001) = %v, want [300 500]", got)
	}
	if got := ri.SignupEpochRange(s, 2000, 2000); got != nil {
		t.Fatalf("SignupEpochRange[2000,2000) = %v, want nil", got)
	}
	if got := ri.LastActiveRange(s, 5000, 7000); !slices.Equal(got, []uint32{100, 500, 300}) {
		t.Fatalf("LastActiveRange[5000,7000) = %v, want [100 500 300]", got)
	}

	// 6. Verify inclusive [minBal, maxBal] BalanceRange.
	if got := ri.BalanceRange(s, neg50, mathx.Int128{Lo: 100, Hi: 0}); !slices.Equal(got, []uint32{300, 100, 500}) {
		t.Fatalf("BalanceRange[-50,100] = %v, want [300 100 500]", got)
	}
	if got := ri.BalanceRange(s, mathx.MinInt128, mathx.MaxInt128); !slices.Equal(got, []uint32{200, 300, 100, 500, 50}) {
		t.Fatalf("BalanceRange[Min,Max] = %v, want [200 300 100 500 50]", got)
	}
	if got := ri.BalanceRange(s, mathx.Int128{Lo: 100, Hi: 0}, neg50); got != nil {
		t.Fatalf("BalanceRange[100,-50] = %v, want nil", got)
	}

	// 7. Verify WebsiteHashes, LookupWebsiteCandidates, and EmptyWebsiteIDs.
	if !slices.Equal(ri.EmptyWebsiteIDs, []uint32{100, 200}) {
		t.Fatalf("EmptyWebsiteIDs = %v, want [100 200]", ri.EmptyWebsiteIDs)
	}
	sharedHash := s.HashWebsite([]byte("https://shared.example.com"))
	sharedCands := ri.LookupWebsiteCandidates(sharedHash)
	if len(sharedCands) != 2 || sharedCands[0].ID != 300 || sharedCands[1].ID != 500 {
		t.Fatalf("LookupWebsiteCandidates(shared) = %+v, want IDs [300 500]", sharedCands)
	}
	if got := ri.LookupWebsiteCandidates(0); got != nil {
		t.Fatalf("LookupWebsiteCandidates(0) = %+v, want nil", got)
	}
	if got := ri.LookupWebsiteCandidates(s.HashWebsite([]byte("https://missing.example.com"))); got != nil {
		t.Fatalf("LookupWebsiteCandidates(missing) = %+v, want nil", got)
	}
}

func TestFlushAndLazyEnsureIndexes(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	// Insert without restart; ReadIndexes() must rebuild lazily.
	u1 := makeTestUser(10)
	u2 := makeTestUser(20)
	if err := s.InsertUser(&u1); err != nil {
		t.Fatalf("InsertUser(10) failed: %v", err)
	}
	ri1 := s.ReadIndexes()
	if ri1.UserCount != 1 {
		t.Fatalf("ri1.UserCount = %d, want 1", ri1.UserCount)
	}

	// Subsequent insert marks indexesDirty -> next ReadIndexes() must see both.
	if err := s.InsertUser(&u2); err != nil {
		t.Fatalf("InsertUser(20) failed: %v", err)
	}
	ri2 := s.EnsureIndexes()
	if ri2.UserCount != 2 {
		t.Fatalf("ri2.UserCount = %d, want 2", ri2.UserCount)
	}
	if !slices.Equal(ri2.UsernameOrder, []uint32{10, 20}) {
		t.Fatalf("ri2.UsernameOrder = %v, want [10 20]", ri2.UsernameOrder)
	}

	// Flush resets count, WAL, unique maps, and ReadIndexes cleanly.
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	if s.Count() != 0 {
		t.Fatalf("Count after Flush = %d, want 0", s.Count())
	}
	if s.Exists(10) || s.Exists(20) {
		t.Fatalf("users still exist after Flush")
	}
	if _, found, err := s.GetUserJSONByID(10, nil); err != nil || found {
		t.Fatalf("GetUserJSONByID(10) after Flush = (found=%v, err=%v), want (false, nil)", found, err)
	}
	riAfterFlush := s.ReadIndexes()
	if riAfterFlush == nil || riAfterFlush.UserCount != 0 {
		t.Fatalf("ReadIndexes after Flush = %+v, want UserCount=0", riAfterFlush)
	}

	walInfo, err := os.Stat(filepath.Join(dir, "users.wal"))
	if err != nil {
		t.Fatalf("Stat(users.wal) after Flush failed: %v", err)
	}
	if walInfo.Size() != 0 {
		t.Fatalf("users.wal size after Flush = %d, want 0", walInfo.Size())
	}

	// Re-inserting the exact same user (same ID, username, email, referral) must succeed!
	if err := s.InsertUser(&u1); err != nil {
		t.Fatalf("re-InsertUser(10) after Flush failed: %v", err)
	}
	if s.Count() != 1 || s.ReadIndexes().UserCount != 1 {
		t.Fatalf("post-Flush insert not reflected: Count=%d ReadIndexes=%d",
			s.Count(), s.ReadIndexes().UserCount)
	}
}
