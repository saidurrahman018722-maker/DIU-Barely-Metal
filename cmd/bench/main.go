package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
)

const (
	maxSamples       = 10000
	maxSampledErrors = 10
	refUserID        = 48213
	refSalt          = uint64(123456789)
	refExpectedScore = uint32(4289308473)
	sloP99           = 100 * time.Millisecond
)

type config struct {
	baseURL        string
	users          int
	healthReqs     int
	concurrency    int
	p5Duration     time.Duration
	p5Warmup       time.Duration
	p6Files        int
	p6ConcDuration time.Duration
	container      string
	skipFlush      bool
	seed           int64
}

// rng64 is a fast, deterministic SplitMix64 PRNG.
type rng64 struct {
	state uint64
}

func newRNG(seed uint64) rng64 {
	if seed == 0 {
		seed = 0x9e3779b97f4a7c15
	}
	return rng64{state: seed}
}

func (r *rng64) next() uint64 {
	r.state += 0x9e3779b97f4a7c15
	z := r.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func (r *rng64) intn(n int) int {
	if n <= 1 {
		return 0
	}
	return int(r.next() % uint64(n))
}

// stageResult holds aggregated metrics for a benchmark stage.
type stageResult struct {
	name      string
	okCount   int64
	errCount  int64
	measured  time.Duration
	rps       float64
	p50       time.Duration
	p95       time.Duration
	p99       time.Duration
	passed    bool
	note      string
	errSample []string
}

type errCollector struct {
	mu   sync.Mutex
	errs []string
}

func (ec *errCollector) add(msg string) {
	ec.mu.Lock()
	if len(ec.errs) < maxSampledErrors {
		ec.errs = append(ec.errs, msg)
	}
	ec.mu.Unlock()
}

func (ec *errCollector) snapshot() []string {
	ec.mu.Lock()
	defer ec.mu.Unlock()
	out := make([]string, len(ec.errs))
	copy(out, ec.errs)
	return out
}

func percentile(sorted []int64, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p/100.0*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return time.Duration(sorted[idx])
}

func finalizeStage(name string, workerLat [][]int64, okCount, errCount int64, measured time.Duration, ec *errCollector, note string) stageResult {
	totalSamples := 0
	for _, s := range workerLat {
		totalSamples += len(s)
	}
	all := make([]int64, 0, totalSamples)
	for _, s := range workerLat {
		all = append(all, s...)
	}
	slices.Sort(all)

	var rps float64
	if measured > 0 {
		rps = float64(okCount) / measured.Seconds()
	}
	return stageResult{
		name:      name,
		okCount:   okCount,
		errCount:  errCount,
		measured:  measured,
		rps:       rps,
		p50:       percentile(all, 50),
		p95:       percentile(all, 95),
		p99:       percentile(all, 99),
		passed:    errCount == 0,
		note:      note,
		errSample: ec.snapshot(),
	}
}

type sampledUser struct {
	User model.UserRaw
	FNV  uint64
}

type userJSONResponse struct {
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

// Vocabulary and datasets for realistic, diverse 20-field user generation.
var (
	userPrefixes = []string{"usr", "dev", "ops", "alpha", "beta", "kilo", "zulu", "echo", "lima", "vega"}
	emailDomains = []string{"example.com", "barely.dev", "bench.io", "corp.net", "mail.org"}
	countries    = []string{"BD", "US", "GB", "DE", "JP", "SG", "CA", "AU", "IN", "FR"}
	cities       = []string{
		"Dhaka", "DHAKA", "dhaka", "New York", "Cox's Bazar",
		"San Francisco", "Saint-Denis", "London", "Tokyo", "Berlin",
		"Singapore", "Chittagong",
	}
	currencies = []string{"BDT", "USD", "EUR", "GBP", "JPY", "SGD", "CAD", "AUD", "INR"}
	languages  = []string{"en", "bn", "de", "fr", "ja", "es", "zh", "hi"}
	timezones  = []string{
		"Asia/Dhaka", "UTC", "America/New_York", "Europe/London",
		"Asia/Tokyo", "Europe/Berlin", "Asia/Singapore", "Etc/GMT+6",
	}
	occupations = []string{
		"Software Engineer", "Data Scientist", "Systems Architect", "DevOps Engineer",
		"Researcher", "Product Manager", "Database Admin", "Security Analyst",
		"ML Engineer", "Site Reliability", "Backend Developer", "Network Engineer",
	}
	companies = []string{
		"", "Nova Labs", "Barely Metal Inc", "Acme Corp", "Dhaka Tech",
		"Quantum Systems", "CloudScale Ltd", "ByteWorks", "Apex & Co.",
	}
	firstNames = []string{
		"Aarav", "Nusrat", "Tariq", "Elena", "Kenji", "Sadia", "Marcus", "Priya",
		"Liam", "Zara", "Rafiq", "Hana", "Omar", "Chloe", "Farhan", "Maya",
	}
	lastNames = []string{
		"Rahman", "Karim", "Patel", "Tanaka", "Smith", "Muller", "Ahmed", "Chen",
		"Islam", "Garcia", "Chowdhury", "Kim", "Hossain", "Novak",
	}
	awkwardNames = []string{
		`O'Brien "The Kid"`,
		`Alice \ Bob <tag>`,
		`DROP TABLE users`,
		`নুসরাত জাহান 🚀`,
		`Jean-Luc <script>`,
		`কামাল উদ্দিন ⚡`,
	}
	// Zipf-ordered vocabulary words (earlier words occur much more frequently).
	bioVocab = []string{
		"systems", "distributed", "golang", "database", "kernel", "network",
		"storage", "latency", "benchmark", "memory", "dhaka", "cloud",
		"compiler", "security", "search", "index", "binary", "stream",
		"vector", "crypto", "protocol", "engine", "runtime", "cache",
		"concurrency", "parser", "shard", "replica", "snapshot", "journal",
	}
	awkwardBios = []string{
		`Testing "quotes" & \backslashes\ with <script>alert(1)</script> in systems`,
		`'; DROP TABLE users; -- distributed database benchmark`,
		`বাংলাদেশ ঢাকা 🚀🔥 systems kernel network latency`,
		`Path C:\Users\Admin\data <xml>&amp; golang storage index`,
	}
	webPaths = []string{
		"", "/profile", "/blog/2026", "/projects?tab=code", "/about#bio",
	}
	sortFields = []string{
		"id", "username", "email", "full_name", "country_code", "city",
		"age", "signup_epoch", "last_active_epoch", "balance",
		"currency_code", "language_code", "timezone",
	}
	deviceStrings = []string{"mobile", "desktop", "tablet", "api"}
	statusStrings = []string{"active", "pending", "suspended", "closed"}
	fileNames     = []string{
		"report.bin",
		"../../etc/passwd",
		"../backup/snapshot_01.dat",
		"dir/sub/payload.bin",
		"data/2026/archive.tar",
		"a/../b/c/blob.raw",
	}
)

const base36Chars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"

func referralForID(prefix byte, id uint32) string {
	var buf [8]byte
	buf[0] = prefix
	v := uint64(id)
	for i := 7; i >= 1; i-- {
		buf[i] = base36Chars[v%36]
		v /= 36
	}
	return string(buf[:])
}

func makeReferenceUser() model.UserRaw {
	return model.UserRaw{
		ID:              refUserID,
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

func zipfWord(r *rng64) string {
	// Simple Zipf-like skew: quadratic bias toward lower indices.
	u := float64(r.next()&0xFFFFFF) / float64(1<<24)
	idx := int(u * u * float64(len(bioVocab)))
	if idx >= len(bioVocab) {
		idx = len(bioVocab) - 1
	}
	return bioVocab[idx]
}

func generateUser(id uint32, seed int64) model.UserRaw {
	if id == refUserID {
		return makeReferenceUser()
	}
	r := newRNG(uint64(seed) ^ (uint64(id) * 0x9e3779b97f4a7c15))

	pfx := userPrefixes[r.intn(len(userPrefixes))]
	username := fmt.Sprintf("%s_%07d", pfx, id)
	email := fmt.Sprintf("%s.%07d@%s", pfx, id, emailDomains[r.intn(len(emailDomains))])

	var fullName string
	if r.intn(100) < 15 {
		fullName = awkwardNames[r.intn(len(awkwardNames))]
	} else {
		fullName = firstNames[r.intn(len(firstNames))] + " " + lastNames[r.intn(len(lastNames))]
	}

	signup := uint32(1500000000 + r.intn(260000000))
	lastActive := signup + uint32(r.intn(50000000))

	// Diverse Int128 balances: huge positive, huge negative, medium, small, zero.
	var bal mathx.Int128
	switch r.intn(20) {
	case 0:
		bal = mathx.Int128{}
	case 1, 2, 3, 4, 5:
		// Huge positive (~124-bit)
		hi := int64(r.next() & ((1 << 60) - 1))
		if hi == 0 {
			hi = 1 << 40
		}
		bal = mathx.Int128{Lo: r.next(), Hi: hi}
	case 6, 7, 8, 9, 10:
		// Huge negative (~124-bit)
		hi := -int64(r.next() & ((1 << 60) - 1))
		if hi == 0 {
			hi = -(1 << 40)
		}
		bal = mathx.Int128{Lo: r.next(), Hi: hi}
	case 11, 12, 13, 14, 15:
		// Medium signed 64-bit
		v := int64(r.next()%2_000_000_000_000) - 1_000_000_000_000
		if v < 0 {
			bal = mathx.Int128{Lo: uint64(v), Hi: -1}
		} else {
			bal = mathx.Int128{Lo: uint64(v), Hi: 0}
		}
	default:
		// Small signed
		v := int64(r.next()%200_000) - 100_000
		if v < 0 {
			bal = mathx.Int128{Lo: uint64(v), Hi: -1}
		} else {
			bal = mathx.Int128{Lo: uint64(v), Hi: 0}
		}
	}

	var bio string
	rollBio := r.intn(100)
	if rollBio < 5 {
		bio = ""
	} else if rollBio < 20 {
		bio = awkwardBios[r.intn(len(awkwardBios))]
	} else {
		bio = zipfWord(&r) + " " + zipfWord(&r) + " " + zipfWord(&r) + " engineer"
	}

	var website string
	if r.intn(100) >= 10 {
		website = fmt.Sprintf("https://%s-%d.%s%s", pfx, id%10000, emailDomains[r.intn(len(emailDomains))], webPaths[r.intn(len(webPaths))])
	}

	return model.UserRaw{
		ID:              id,
		Username:        username,
		Email:           email,
		FullName:        fullName,
		CountryCode:     countries[r.intn(len(countries))],
		City:            cities[r.intn(len(cities))],
		Age:             uint8(13 + r.intn(87)),
		SignupEpoch:     signup,
		LastActiveEpoch: lastActive,
		Balance:         bal,
		CurrencyCode:    currencies[r.intn(len(currencies))],
		Bio:             bio,
		Website:         website,
		Occupation:      occupations[r.intn(len(occupations))],
		Company:         companies[r.intn(len(companies))],
		LanguageCode:    languages[r.intn(len(languages))],
		Timezone:        timezones[r.intn(len(timezones))],
		ReferralCode:    referralForID('R', id),
		DeviceType:      uint8(r.intn(4)),
		AccountStatus:   uint8(r.intn(4)),
		Version:         0,
	}
}

var versionZeroSuffix = []byte(`,"version":0}`)

// appendCreateUserJSON serializes u as a POST /users payload (exact 20 fields, no version).
func appendCreateUserJSON(dst []byte, u *model.UserRaw) []byte {
	dst = model.AppendUserJSON(dst, u)
	if bytes.HasSuffix(dst, versionZeroSuffix) {
		dst = dst[:len(dst)-len(versionZeroSuffix)]
		dst = append(dst, '}')
	}
	return dst
}

func int128ToBig(v mathx.Int128) *big.Int {
	res := new(big.Int).SetInt64(v.Hi)
	res.Lsh(res, 64)
	lo := new(big.Int).SetUint64(v.Lo)
	res.Add(res, lo)
	return res
}

func signedSqrtBig(s *big.Int) string {
	if s.Sign() == 0 {
		return "0"
	}
	abs := new(big.Int).Abs(s)
	root := new(big.Int).Sqrt(abs)
	if s.Sign() < 0 {
		return "-" + root.String()
	}
	return root.String()
}

func isCanonicalSignedDecimal(s string) bool {
	if len(s) == 0 {
		return false
	}
	if s == "0" {
		return true
	}
	i := 0
	if s[0] == '-' {
		i = 1
		if len(s) == 1 {
			return false
		}
	}
	if s[i] < '1' || s[i] > '9' {
		return false
	}
	for j := i + 1; j < len(s); j++ {
		if s[j] < '0' || s[j] > '9' {
			return false
		}
	}
	return true
}

func isLowerHex64(b []byte) bool {
	if len(b) != 64 {
		return false
	}
	for _, c := range b {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

type hostileCase struct {
	class      int // 1..9
	label      string
	body       []byte
	wantStatus int
}

// buildHostileCase constructs a deterministic hostile POST /users payload for class 1..9.
func buildHostileCase(class int, seq uint64, seedUser *model.UserRaw) hostileCase {
	// Unique non-colliding base fields for hostile probes (prefix "h_" and 'H' never used by valid users).
	hID := uint32(1_000_000)
	hUser := fmt.Sprintf("h_%010d", seq%10_000_000_000)
	hEmail := fmt.Sprintf("h.%010d@hostile.test", seq%10_000_000_000)
	hRef := referralForID('H', uint32(seq%1_000_000_000))

	baseUser := model.UserRaw{
		ID:              hID,
		Username:        hUser,
		Email:           hEmail,
		FullName:        "Hostile Probe",
		CountryCode:     "US",
		City:            "New York",
		Age:             30,
		SignupEpoch:     1700000000,
		LastActiveEpoch: 1700000100,
		Balance:         mathx.Int128{Lo: 100, Hi: 0},
		CurrencyCode:    "USD",
		Bio:             "probe",
		Website:         "https://probe.example.com",
		Occupation:      "Engineer",
		Company:         "Probe Inc",
		LanguageCode:    "en",
		Timezone:        "UTC",
		ReferralCode:    hRef,
		DeviceType:      model.DeviceAPI,
		AccountStatus:   model.StatusActive,
	}

	switch class {
	case 1:
		// Malformed JSON (400)
		variants := [][]byte{
			[]byte(`{"id":1,"username":`),
			[]byte(`{id:1,"username":"bad_json"}`),
			[]byte(`not-json-at-all`),
		}
		return hostileCase{
			class:      1,
			label:      "malformed-json",
			body:       variants[seq%uint64(len(variants))],
			wantStatus: http.StatusBadRequest,
		}

	case 2:
		// Missing required field (400)
		b := appendCreateUserJSON(nil, &baseUser)
		// Strip ,"account_status":"active"
		b = bytes.Replace(b, []byte(`,"account_status":"active"`), nil, 1)
		return hostileCase{
			class:      2,
			label:      "missing-field",
			body:       b,
			wantStatus: http.StatusBadRequest,
		}

	case 3:
		// Wrong JSON type: bool for age, float for age, JSON number for balance (400)
		b := appendCreateUserJSON(nil, &baseUser)
		switch seq % 3 {
		case 0:
			b = bytes.Replace(b, []byte(`"age":30`), []byte(`"age":true`), 1)
		case 1:
			b = bytes.Replace(b, []byte(`"age":30`), []byte(`"age":27.5`), 1)
		default:
			b = bytes.Replace(b, []byte(`"balance":"100"`), []byte(`"balance":100`), 1)
		}
		return hostileCase{
			class:      3,
			label:      "wrong-json-type",
			body:       b,
			wantStatus: http.StatusBadRequest,
		}

	case 4:
		// Out-of-range value: age=12, id=1000001, balance overflow (400)
		b := appendCreateUserJSON(nil, &baseUser)
		switch seq % 3 {
		case 0:
			b = bytes.Replace(b, []byte(`"age":30`), []byte(`"age":12`), 1)
		case 1:
			b = bytes.Replace(b, []byte(`"id":1000000`), []byte(`"id":1000001`), 1)
		default:
			b = bytes.Replace(b, []byte(`"balance":"100"`), []byte(`"balance":"170141183460469231731687303715884105728"`), 1)
		}
		return hostileCase{
			class:      4,
			label:      "out-of-range",
			body:       b,
			wantStatus: http.StatusBadRequest,
		}

	case 5:
		// Injection string in constrained field (username, email, city, website, occupation) (400)
		b := appendCreateUserJSON(nil, &baseUser)
		switch seq % 5 {
		case 0:
			b = bytes.Replace(b, []byte(`"`+hUser+`"`), []byte(`"admin' OR 1=1--"`), 1)
		case 1:
			b = bytes.Replace(b, []byte(`"`+hEmail+`"`), []byte(`"bad@example.com;DROP"`), 1)
		case 2:
			b = bytes.Replace(b, []byte(`"New York"`), []byte(`"Dhaka<script>"`), 1)
		case 3:
			b = bytes.Replace(b, []byte(`"https://probe.example.com"`), []byte(`"javascript:alert(1)"`), 1)
		default:
			b = bytes.Replace(b, []byte(`"Engineer"`), []byte(`"Engineer; DROP TABLE"`), 1)
		}
		return hostileCase{
			class:      5,
			label:      "constrained-injection",
			body:       b,
			wantStatus: http.StatusBadRequest,
		}

	case 6:
		// Unknown extra field including client-supplied "version":0 (400)
		var b []byte
		if seq%2 == 0 {
			// model.AppendUserJSON emits ,"version":0}
			b = model.AppendUserJSON(nil, &baseUser)
		} else {
			b = appendCreateUserJSON(nil, &baseUser)
			b = append(b[:len(b)-1], `,"extra_field":"nope"}`...)
		}
		return hostileCase{
			class:      6,
			label:      "unknown-field",
			body:       b,
			wantStatus: http.StatusBadRequest,
		}

	case 7:
		// Control characters (\u0000, \n, \u007f) (400)
		b := appendCreateUserJSON(nil, &baseUser)
		switch seq % 3 {
		case 0:
			b = bytes.Replace(b, []byte(`"bio":"probe"`), []byte(`"bio":"bad\u0000bio"`), 1)
		case 1:
			b = bytes.Replace(b, []byte(`"full_name":"Hostile Probe"`), []byte(`"full_name":"bad\nname"`), 1)
		default:
			b = bytes.Replace(b, []byte(`"bio":"probe"`), []byte(`"bio":"bad\u007fbio"`), 1)
		}
		return hostileCase{
			class:      7,
			label:      "control-chars",
			body:       b,
			wantStatus: http.StatusBadRequest,
		}

	case 8:
		// Oversized body 4097 bytes (413)
		b := appendCreateUserJSON(nil, &baseUser)
		const targetLen = 4097
		pad := make([]byte, targetLen)
		padLen := targetLen - len(b)
		if padLen < 0 {
			padLen = 0
		}
		for i := 0; i < padLen; i++ {
			pad[i] = ' '
		}
		copy(pad[padLen:], b)
		return hostileCase{
			class:      8,
			label:      "oversized-4097",
			body:       pad,
			wantStatus: http.StatusRequestEntityTooLarge,
		}

	default:
		// Class 9: Duplicate id / username / email / referral_code against committed seedUser (409)
		dup := baseUser
		switch seq % 4 {
		case 0:
			dup.ID = seedUser.ID
		case 1:
			dup.Username = seedUser.Username
		case 2:
			dup.Email = seedUser.Email
		default:
			dup.ReferralCode = seedUser.ReferralCode
		}
		return hostileCase{
			class:      9,
			label:      "duplicate-key",
			body:       appendCreateUserJSON(nil, &dup),
			wantStatus: http.StatusConflict,
		}
	}
}

func doRequest(client *http.Client, req *http.Request) (int, http.Header, []byte, int64, error) {
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, 0, err
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return resp.StatusCode, resp.Header, nil, resp.ContentLength, readErr
	}
	return resp.StatusCode, resp.Header, body, resp.ContentLength, nil
}

// Stage P1.3 / Setup
func runSetup(client *http.Client, cfg config) (bool, string) {
	if !cfg.skipFlush {
		req, err := http.NewRequest(http.MethodPost, cfg.baseURL+"/flush", nil)
		if err != nil {
			return false, fmt.Sprintf("flush request build error: %v", err)
		}
		status, _, body, _, err := doRequest(client, req)
		if err != nil {
			return false, fmt.Sprintf("POST /flush failed: %v", err)
		}
		if status != http.StatusOK {
			return false, fmt.Sprintf("POST /flush status=%d want=200 body=%q", status, string(body))
		}
	}

	req, err := http.NewRequest(http.MethodGet, cfg.baseURL+"/health", nil)
	if err != nil {
		return false, fmt.Sprintf("health request build error: %v", err)
	}
	status, hdr, body, _, err := doRequest(client, req)
	if err != nil {
		return false, fmt.Sprintf("GET /health failed: %v", err)
	}
	if status != http.StatusOK {
		return false, fmt.Sprintf("GET /health status=%d want=200 body=%q", status, string(body))
	}
	ct := hdr.Get("Content-Type")
	if !strings.HasPrefix(ct, "text/plain") {
		return false, fmt.Sprintf("GET /health Content-Type=%q want text/plain", ct)
	}
	if !bytes.Equal(body, []byte("OK")) {
		return false, fmt.Sprintf("GET /health body=%q want \"OK\"", string(body))
	}
	return true, "flush+health OK"
}

// Stage P2.1: Health Under Load (20% warmup, 80% measured).
func runP2(client *http.Client, cfg config) stageResult {
	warmupN := cfg.healthReqs / 5
	measuredN := cfg.healthReqs - warmupN
	healthURL := cfg.baseURL + "/health"
	ec := &errCollector{}

	runBatch := func(total int, record bool) ([][]int64, int64, int64, time.Duration) {
		var counter atomic.Int64
		var okCnt atomic.Int64
		var errCnt atomic.Int64
		workerLat := make([][]int64, cfg.concurrency)
		if record {
			perW := total/cfg.concurrency + 64
			for i := range workerLat {
				workerLat[i] = make([]int64, 0, perW)
			}
		}

		start := time.Now()
		var wg sync.WaitGroup
		wg.Add(cfg.concurrency)
		for w := 0; w < cfg.concurrency; w++ {
			go func(wid int) {
				defer wg.Done()
				var localLat []int64
				if record {
					localLat = workerLat[wid]
				}
				for {
					idx := counter.Add(1)
					if int(idx) > total {
						break
					}
					t0 := time.Now()
					req, _ := http.NewRequest(http.MethodGet, healthURL, nil)
					status, _, body, _, err := doRequest(client, req)
					lat := time.Since(t0).Nanoseconds()
					if err != nil {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P2 req err: %v", err))
						continue
					}
					if status != http.StatusOK || !bytes.Equal(body, []byte("OK")) {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P2 bad resp: status=%d body=%q", status, string(body)))
						continue
					}
					okCnt.Add(1)
					if record {
						localLat = append(localLat, lat)
					}
				}
				if record {
					workerLat[wid] = localLat
				}
			}(w)
		}
		wg.Wait()
		return workerLat, okCnt.Load(), errCnt.Load(), time.Since(start)
	}

	var warmupErrs int64
	if warmupN > 0 {
		_, _, warmupErrs, _ = runBatch(warmupN, false)
	}
	workerLat, okCnt, measErrs, elapsed := runBatch(measuredN, true)
	note := fmt.Sprintf("warmup=%d measured=%d", warmupN, measuredN)
	return finalizeStage("P2.1 Health", workerLat, okCnt, warmupErrs+measErrs, elapsed, ec, note)
}

type p3Output struct {
	res          stageResult
	samples      []sampledUser
	totalBalance *big.Int
	hostileTotal int64
	hostileOK    int64
	classCounts  [10]int64
}

// Stage P3.1: User Create + 2% Interleaved Hostile Writes.
func runP3(client *http.Client, cfg config) p3Output {
	ec := &errCollector{}
	usersURL := cfg.baseURL + "/users"

	// Deterministic Fisher-Yates shuffle of 1..users.
	ids := make([]uint32, cfg.users)
	for i := 0; i < cfg.users; i++ {
		ids[i] = uint32(i + 1)
	}
	shufRNG := newRNG(uint64(cfg.seed) ^ 0x123456789abcdef0)
	for i := len(ids) - 1; i > 0; i-- {
		j := shufRNG.intn(i + 1)
		ids[i], ids[j] = ids[j], ids[i]
	}

	// Step 1: Seed & commit ids[0] synchronously so Hostile Class 9 (409) is 100% deterministic.
	seedUser := generateUser(ids[0], cfg.seed)
	seedBody := appendCreateUserJSON(nil, &seedUser)
	totalBal := new(big.Int)
	var samplesMu sync.Mutex
	samples := make([]sampledUser, 0, min(cfg.users, maxSamples))

	var okCnt atomic.Int64
	var errCnt atomic.Int64
	var hostileTotal atomic.Int64
	var hostileOK atomic.Int64
	var classCounts [10]atomic.Int64

	startAll := time.Now()
	{
		req, _ := http.NewRequest(http.MethodPost, usersURL, bytes.NewReader(seedBody))
		req.Header.Set("Content-Type", "application/json")
		status, _, body, _, err := doRequest(client, req)
		if err != nil {
			errCnt.Add(1)
			ec.add(fmt.Sprintf("P3 seed user %d err: %v", seedUser.ID, err))
		} else if status != http.StatusCreated {
			errCnt.Add(1)
			ec.add(fmt.Sprintf("P3 seed user %d status=%d body=%q", seedUser.ID, status, string(body)))
		} else {
			var cr struct {
				ID uint32 `json:"id"`
			}
			if jerr := json.Unmarshal(body, &cr); jerr != nil || cr.ID != seedUser.ID {
				errCnt.Add(1)
				ec.add(fmt.Sprintf("P3 seed user %d bad body=%q", seedUser.ID, string(body)))
			} else {
				okCnt.Add(1)
				totalBal.Add(totalBal, int128ToBig(seedUser.Balance))
				samples = append(samples, sampledUser{
					User: seedUser,
					FNV:  model.FNV1a64Canonical(&seedUser),
				})
			}
		}
	}

	// Sample stride so we keep <= maxSamples in memory even at 1M users.
	sampleStride := cfg.users / maxSamples
	if sampleStride < 1 {
		sampleStride = 1
	}

	remaining := ids[1:]
	var nextIdx atomic.Int64
	var hostileSeq atomic.Uint64
	workerLat := make([][]int64, cfg.concurrency)
	workerSums := make([]*big.Int, cfg.concurrency)
	for i := 0; i < cfg.concurrency; i++ {
		workerLat[i] = make([]int64, 0, len(remaining)/cfg.concurrency+64)
		workerSums[i] = new(big.Int)
	}

	var wg sync.WaitGroup
	wg.Add(cfg.concurrency)
	for w := 0; w < cfg.concurrency; w++ {
		go func(wid int) {
			defer wg.Done()
			localLat := workerLat[wid]
			localSum := workerSums[wid]
			jsonBuf := make([]byte, 0, 1024)
			var localSamples []sampledUser

			for {
				idx := int(nextIdx.Add(1)) - 1
				if idx >= len(remaining) {
					break
				}
				id := remaining[idx]
				u := generateUser(id, cfg.seed)
				jsonBuf = appendCreateUserJSON(jsonBuf[:0], &u)

				t0 := time.Now()
				req, _ := http.NewRequest(http.MethodPost, usersURL, bytes.NewReader(jsonBuf))
				req.Header.Set("Content-Type", "application/json")
				status, _, body, _, err := doRequest(client, req)
				lat := time.Since(t0).Nanoseconds()

				if err != nil {
					errCnt.Add(1)
					ec.add(fmt.Sprintf("P3 user %d err: %v", id, err))
				} else if status != http.StatusCreated {
					errCnt.Add(1)
					ec.add(fmt.Sprintf("P3 user %d status=%d want=201 body=%q", id, status, string(body)))
				} else {
					var cr struct {
						ID uint32 `json:"id"`
					}
					if jerr := json.Unmarshal(body, &cr); jerr != nil || cr.ID != id {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P3 user %d bad resp=%q", id, string(body)))
					} else {
						okCnt.Add(1)
						localLat = append(localLat, lat)
						localSum.Add(localSum, int128ToBig(u.Balance))

						if id == refUserID || (idx%sampleStride == 0) {
							localSamples = append(localSamples, sampledUser{
								User: u,
								FNV:  model.FNV1a64Canonical(&u),
							})
						}
					}
				}

				// Interleave 2% hostile writes on the SAME keep-alive connection.
				if (idx+1)%50 == 0 {
					hSeq := hostileSeq.Add(1)
					cls := int((hSeq-1)%9) + 1
					hc := buildHostileCase(cls, hSeq, &seedUser)
					hostileTotal.Add(1)
					classCounts[cls].Add(1)

					ht0 := time.Now()
					hreq, _ := http.NewRequest(http.MethodPost, usersURL, bytes.NewReader(hc.body))
					hreq.Header.Set("Content-Type", "application/json")
					hStatus, _, hBody, _, hErr := doRequest(client, hreq)
					hLat := time.Since(ht0).Nanoseconds()

					if hErr != nil {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P3 hostile c%d(%s) err: %v", hc.class, hc.label, hErr))
					} else if hStatus != hc.wantStatus {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P3 hostile c%d(%s) status=%d want=%d body=%q", hc.class, hc.label, hStatus, hc.wantStatus, string(hBody)))
					} else {
						hostileOK.Add(1)
						okCnt.Add(1)
						localLat = append(localLat, hLat)
					}
				}
			}

			workerLat[wid] = localLat
			if len(localSamples) > 0 {
				samplesMu.Lock()
				for _, su := range localSamples {
					if su.User.ID == refUserID || len(samples) < maxSamples {
						samples = append(samples, su)
					}
				}
				samplesMu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	// Ensure all 9 hostile classes were exercised even for small -users counts.
	for cls := 1; cls <= 9; cls++ {
		if classCounts[cls].Load() == 0 {
			hSeq := hostileSeq.Add(1)
			hc := buildHostileCase(cls, hSeq, &seedUser)
			hostileTotal.Add(1)
			classCounts[cls].Add(1)
			hreq, _ := http.NewRequest(http.MethodPost, usersURL, bytes.NewReader(hc.body))
			hreq.Header.Set("Content-Type", "application/json")
			hStatus, _, hBody, _, hErr := doRequest(client, hreq)
			if hErr != nil {
				errCnt.Add(1)
				ec.add(fmt.Sprintf("P3 hostile c%d(%s) err: %v", hc.class, hc.label, hErr))
			} else if hStatus != hc.wantStatus {
				errCnt.Add(1)
				ec.add(fmt.Sprintf("P3 hostile c%d(%s) status=%d want=%d body=%q", hc.class, hc.label, hStatus, hc.wantStatus, string(hBody)))
			} else {
				hostileOK.Add(1)
				okCnt.Add(1)
			}
		}
	}

	elapsed := time.Since(startAll)
	for _, ws := range workerSums {
		totalBal.Add(totalBal, ws)
	}

	var out p3Output
	for cls := 1; cls <= 9; cls++ {
		out.classCounts[cls] = classCounts[cls].Load()
	}
	out.samples = samples
	out.totalBalance = totalBal
	out.hostileTotal = hostileTotal.Load()
	out.hostileOK = hostileOK.Load()
	note := fmt.Sprintf("users=%d hostile=%d/%d (9/9 classes) sampled=%d", cfg.users, out.hostileOK, out.hostileTotal, len(samples))
	out.res = finalizeStage("P3.1 Create+Hostile", workerLat, okCnt.Load(), errCnt.Load(), elapsed, ec, note)
	return out
}

// Stage P4.1: Optional docker restart + health recovery <= 20s.
func runP4Restart(client *http.Client, transport *http.Transport, cfg config) (bool, time.Duration, string) {
	if cfg.container == "" {
		return true, 0, "skipped (-container not set)"
	}
	t0 := time.Now()
	cmd := exec.Command("docker", "restart", cfg.container)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, time.Since(t0), fmt.Sprintf("docker restart %s failed: %v (%s)", cfg.container, err, strings.TrimSpace(string(out)))
	}
	transport.CloseIdleConnections()

	deadline := t0.Add(20 * time.Second)
	healthURL := cfg.baseURL + "/health"
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, healthURL, nil)
		status, _, body, _, reqErr := doRequest(client, req)
		if reqErr == nil && status == http.StatusOK && bytes.Equal(body, []byte("OK")) {
			dur := time.Since(t0)
			if dur > 20*time.Second {
				return false, dur, fmt.Sprintf("recovery took %v (> 20s)", dur)
			}
			return true, dur, fmt.Sprintf("recovered in %v (<= 20s)", dur.Round(time.Millisecond))
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false, time.Since(t0), "health check did not recover within 20s"
}

func compareUserResponse(got *userJSONResponse, want *model.UserRaw) string {
	if got.ID != want.ID {
		return fmt.Sprintf("id=%d want=%d", got.ID, want.ID)
	}
	if got.Username != want.Username {
		return fmt.Sprintf("username=%q want=%q", got.Username, want.Username)
	}
	if got.Email != want.Email {
		return fmt.Sprintf("email=%q want=%q", got.Email, want.Email)
	}
	if got.FullName != want.FullName {
		return fmt.Sprintf("full_name=%q want=%q", got.FullName, want.FullName)
	}
	if got.CountryCode != want.CountryCode {
		return fmt.Sprintf("country_code=%q want=%q", got.CountryCode, want.CountryCode)
	}
	if got.City != want.City {
		return fmt.Sprintf("city=%q want=%q", got.City, want.City)
	}
	if got.Age != want.Age {
		return fmt.Sprintf("age=%d want=%d", got.Age, want.Age)
	}
	if got.SignupEpoch != want.SignupEpoch {
		return fmt.Sprintf("signup_epoch=%d want=%d", got.SignupEpoch, want.SignupEpoch)
	}
	if got.LastActiveEpoch != want.LastActiveEpoch {
		return fmt.Sprintf("last_active_epoch=%d want=%d", got.LastActiveEpoch, want.LastActiveEpoch)
	}
	if wantBal := want.Balance.String(); got.Balance != wantBal {
		return fmt.Sprintf("balance=%q want=%q", got.Balance, wantBal)
	}
	if got.CurrencyCode != want.CurrencyCode {
		return fmt.Sprintf("currency_code=%q want=%q", got.CurrencyCode, want.CurrencyCode)
	}
	if got.Bio != want.Bio {
		return fmt.Sprintf("bio=%q want=%q", got.Bio, want.Bio)
	}
	if got.Website != want.Website {
		return fmt.Sprintf("website=%q want=%q", got.Website, want.Website)
	}
	if got.Occupation != want.Occupation {
		return fmt.Sprintf("occupation=%q want=%q", got.Occupation, want.Occupation)
	}
	if got.Company != want.Company {
		return fmt.Sprintf("company=%q want=%q", got.Company, want.Company)
	}
	if got.LanguageCode != want.LanguageCode {
		return fmt.Sprintf("language_code=%q want=%q", got.LanguageCode, want.LanguageCode)
	}
	if got.Timezone != want.Timezone {
		return fmt.Sprintf("timezone=%q want=%q", got.Timezone, want.Timezone)
	}
	if got.ReferralCode != want.ReferralCode {
		return fmt.Sprintf("referral_code=%q want=%q", got.ReferralCode, want.ReferralCode)
	}
	if wantDev := model.DeviceTypeString(want.DeviceType); got.DeviceType != wantDev {
		return fmt.Sprintf("device_type=%q want=%q", got.DeviceType, wantDev)
	}
	if wantSt := model.AccountStatusString(want.AccountStatus); got.AccountStatus != wantSt {
		return fmt.Sprintf("account_status=%q want=%q", got.AccountStatus, wantSt)
	}
	if got.Version != 0 {
		return fmt.Sprintf("version=%d want=0", got.Version)
	}
	return ""
}

// Stage P4.2: Verify up to 10,000 sampled users match all 20 fields + version == 0.
func runP4Verify(client *http.Client, cfg config, samples []sampledUser) stageResult {
	ec := &errCollector{}
	var nextIdx atomic.Int64
	var okCnt atomic.Int64
	var errCnt atomic.Int64
	workerLat := make([][]int64, cfg.concurrency)
	for i := range workerLat {
		workerLat[i] = make([]int64, 0, len(samples)/cfg.concurrency+16)
	}

	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(cfg.concurrency)
	for w := 0; w < cfg.concurrency; w++ {
		go func(wid int) {
			defer wg.Done()
			localLat := workerLat[wid]
			for {
				idx := int(nextIdx.Add(1)) - 1
				if idx >= len(samples) {
					break
				}
				su := &samples[idx]
				uURL := fmt.Sprintf("%s/users/%d", cfg.baseURL, su.User.ID)
				t0 := time.Now()
				req, _ := http.NewRequest(http.MethodGet, uURL, nil)
				status, _, body, _, err := doRequest(client, req)
				lat := time.Since(t0).Nanoseconds()
				if err != nil {
					errCnt.Add(1)
					ec.add(fmt.Sprintf("P4.2 user %d err: %v", su.User.ID, err))
					continue
				}
				if status != http.StatusOK {
					errCnt.Add(1)
					ec.add(fmt.Sprintf("P4.2 user %d status=%d body=%q", su.User.ID, status, string(body)))
					continue
				}
				var got userJSONResponse
				if jerr := json.Unmarshal(body, &got); jerr != nil {
					errCnt.Add(1)
					ec.add(fmt.Sprintf("P4.2 user %d json err: %v", su.User.ID, jerr))
					continue
				}
				if diff := compareUserResponse(&got, &su.User); diff != "" {
					errCnt.Add(1)
					ec.add(fmt.Sprintf("P4.2 user %d mismatch: %s", su.User.ID, diff))
					continue
				}
				okCnt.Add(1)
				localLat = append(localLat, lat)
			}
			workerLat[wid] = localLat
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)
	note := fmt.Sprintf("verified=%d/%d exact 20-field+version", okCnt.Load(), len(samples))
	return finalizeStage("P4.2 Persistence", workerLat, okCnt.Load(), errCnt.Load(), elapsed, ec, note)
}

type querySpec struct {
	rawURL     string
	selectMode string
	hasAgg     bool
}

func buildRandomSearchQuery(baseURL string, r *rng64) querySpec {
	var parts []string
	addParam := func(k, v string) {
		parts = append(parts, k+"="+url.QueryEscape(v))
	}

	// Pick 1..3 random filters across categorical, range, prefix, text/fuzzy.
	filterCount := 1 + r.intn(3)
	var used [14]bool
	hasText := false
	for i := 0; i < filterCount; i++ {
		choice := r.intn(14)
		if used[choice] {
			continue
		}
		used[choice] = true
		switch choice {
		case 0:
			addParam("filter_country", countries[r.intn(len(countries))])
		case 1:
			addParam("filter_city", cities[r.intn(len(cities))])
		case 2:
			addParam("filter_currency", currencies[r.intn(len(currencies))])
		case 3:
			addParam("filter_language", languages[r.intn(len(languages))])
		case 4:
			addParam("filter_timezone", timezones[r.intn(len(timezones))])
		case 5:
			addParam("filter_device", deviceStrings[r.intn(len(deviceStrings))])
		case 6:
			addParam("filter_status", statusStrings[r.intn(len(statusStrings))])
		case 7:
			addParam("filter_occupation", occupations[r.intn(len(occupations))])
		case 8:
			comp := companies[1+r.intn(len(companies)-1)]
			addParam("filter_company", comp)
		case 9:
			addParam("filter_prefix", userPrefixes[r.intn(len(userPrefixes))]+"_")
		case 10:
			minAge := 13 + r.intn(60)
			maxAge := minAge + r.intn(99-minAge+1)
			addParam("filter_min_age", strconv.Itoa(minAge))
			addParam("filter_max_age", strconv.Itoa(maxAge))
		case 11:
			minBal := -int64(r.next()%500_000_000_000) - 1
			maxBal := int64(r.next()%500_000_000_000) + 1
			addParam("filter_min_balance", strconv.FormatInt(minBal, 10))
			addParam("filter_max_balance", strconv.FormatInt(maxBal, 10))
		case 12:
			from := 1500000000 + r.intn(150000000)
			to := from + 10000000 + r.intn(100000000)
			addParam("filter_epoch_from", strconv.Itoa(from))
			addParam("filter_epoch_to", strconv.Itoa(to))
		case 13:
			hasText = true
			addParam("text", zipfWord(r))
			if f := r.intn(3); f > 0 {
				addParam("fuzzy", strconv.Itoa(f))
			}
		}
	}
	_ = hasText

	// Sort across all 13 supported columns + asc/desc.
	sortCol := sortFields[r.intn(len(sortFields))]
	addParam("sort", sortCol)
	if r.intn(2) == 0 {
		addParam("order", "asc")
	} else {
		addParam("order", "desc")
	}

	// Select mode: ids (55%), count (25%), full (20%).
	var selMode string
	selRoll := r.intn(100)
	if selRoll < 55 {
		selMode = "ids"
	} else if selRoll < 80 {
		selMode = "count"
	} else {
		selMode = "full"
	}
	addParam("select", selMode)

	if selMode == "full" {
		addParam("limit", strconv.Itoa(1+r.intn(15)))
	} else {
		addParam("limit", strconv.Itoa(1+r.intn(50)))
	}
	if r.intn(3) == 0 {
		addParam("offset", strconv.Itoa(r.intn(20)))
	}

	hasAgg := false
	if selMode != "count" && r.intn(2) == 0 {
		hasAgg = true
		addParam("aggregate", "signed_sqrt")
	}

	return querySpec{
		rawURL:     baseURL + "/search/query?" + strings.Join(parts, "&"),
		selectMode: selMode,
		hasAgg:     hasAgg,
	}
}

func validateSearchQueryBody(body []byte, spec querySpec) error {
	switch spec.selectMode {
	case "count":
		var resp struct {
			Count *uint32 `json:"count"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return fmt.Errorf("json unmarshal: %v", err)
		}
		if resp.Count == nil {
			return fmt.Errorf("missing count field")
		}
		return nil

	case "ids":
		var resp struct {
			IDs   []uint32 `json:"ids"`
			Value *string  `json:"value"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return fmt.Errorf("json unmarshal: %v", err)
		}
		if resp.IDs == nil {
			return fmt.Errorf("missing ids array")
		}
		if spec.hasAgg {
			if resp.Value == nil || !isCanonicalSignedDecimal(*resp.Value) {
				return fmt.Errorf("invalid aggregate value")
			}
		}
		return nil

	case "full":
		var resp struct {
			Users []json.RawMessage `json:"users"`
			Value *string           `json:"value"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return fmt.Errorf("json unmarshal: %v", err)
		}
		if resp.Users == nil {
			return fmt.Errorf("missing users array")
		}
		if spec.hasAgg {
			if resp.Value == nil || !isCanonicalSignedDecimal(*resp.Value) {
				return fmt.Errorf("invalid aggregate value")
			}
		}
		return nil
	}
	return nil
}

// Stage P5: Mixed Read Workload + Post-P5 Invariant.
func runP5(client *http.Client, cfg config, samples []sampledUser, totalBalance *big.Int) (stageResult, bool, string) {
	ec := &errCollector{}

	warmup := cfg.p5Warmup
	if warmup >= cfg.p5Duration {
		warmup = cfg.p5Duration / 5
	}
	startTime := time.Now()
	warmupEnd := startTime.Add(warmup)
	endTime := startTime.Add(cfg.p5Duration)

	var okCnt atomic.Int64
	var errCnt atomic.Int64
	var qCount, tCount, sCount, scCount atomic.Int64
	workerLat := make([][]int64, cfg.concurrency)
	for i := range workerLat {
		workerLat[i] = make([]int64, 0, 4096)
	}

	// Verify official §4.3 reference score vector if user 48213 was created.
	if cfg.users >= refUserID {
		refURL := fmt.Sprintf("%s/users/%d/score?salt=%d", cfg.baseURL, refUserID, refSalt)
		req, _ := http.NewRequest(http.MethodGet, refURL, nil)
		status, _, body, _, err := doRequest(client, req)
		if err != nil || status != http.StatusOK {
			errCnt.Add(1)
			ec.add(fmt.Sprintf("P5 ref score user 48213 failed: status=%d err=%v", status, err))
		} else {
			var sr struct {
				Score uint32 `json:"score"`
			}
			if jerr := json.Unmarshal(body, &sr); jerr != nil || sr.Score != refExpectedScore {
				errCnt.Add(1)
				ec.add(fmt.Sprintf("P5 ref score got=%d want=%d body=%q", sr.Score, refExpectedScore, string(body)))
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(cfg.concurrency)
	for w := 0; w < cfg.concurrency; w++ {
		go func(wid int) {
			defer wg.Done()
			r := newRNG(uint64(cfg.seed) ^ (uint64(wid+1) * 0x517cc1b727220a95))
			localLat := workerLat[wid]

			for {
				now := time.Now()
				if !now.Before(endTime) {
					break
				}
				measured := !now.Before(warmupEnd)
				roll := r.intn(100)

				t0 := time.Now()
				switch {
				case roll < 35:
					// 35% GET /search/query
					spec := buildRandomSearchQuery(cfg.baseURL, &r)
					req, _ := http.NewRequest(http.MethodGet, spec.rawURL, nil)
					status, _, body, _, err := doRequest(client, req)
					lat := time.Since(t0).Nanoseconds()
					if err != nil {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /search/query err: %v", err))
						continue
					}
					if status != http.StatusOK {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /search/query status=%d url=%s body=%q", status, spec.rawURL, string(body)))
						continue
					}
					if verr := validateSearchQueryBody(body, spec); verr != nil {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /search/query bad body: %v", verr))
						continue
					}
					if measured {
						okCnt.Add(1)
						qCount.Add(1)
						localLat = append(localLat, lat)
					}

				case roll < 60:
					// 25% GET /search/text
					w1 := zipfWord(&r)
					qStr := w1
					if r.intn(3) == 0 {
						qStr = w1 + " " + zipfWord(&r)
					}
					u := cfg.baseURL + "/search/text?q=" + url.QueryEscape(qStr) + "&limit=20"
					if f := r.intn(3); f > 0 {
						u += "&fuzzy=" + strconv.Itoa(f)
					}
					req, _ := http.NewRequest(http.MethodGet, u, nil)
					status, _, body, _, err := doRequest(client, req)
					lat := time.Since(t0).Nanoseconds()
					if err != nil {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /search/text err: %v", err))
						continue
					}
					if status != http.StatusOK {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /search/text status=%d url=%s body=%q", status, u, string(body)))
						continue
					}
					var resp struct {
						IDs   []uint32 `json:"ids"`
						Value string   `json:"value"`
					}
					if jerr := json.Unmarshal(body, &resp); jerr != nil || resp.IDs == nil || !isCanonicalSignedDecimal(resp.Value) {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /search/text bad body=%q", string(body)))
						continue
					}
					if measured {
						okCnt.Add(1)
						tCount.Add(1)
						localLat = append(localLat, lat)
					}

				case roll < 80:
					// 20% GET /users/signed-sqrt/:from/:to (50/30/20 short/medium/long)
					maxIdx := cfg.users - 1
					if maxIdx < 0 {
						maxIdx = 0
					}
					var span int
					rRoll := r.intn(100)
					if rRoll < 50 {
						span = 1 + r.intn(100)
					} else if rRoll < 80 {
						span = 100 + r.intn(4900)
					} else {
						span = maxIdx/4 + r.intn(max(1, maxIdx*3/4))
					}
					if span > maxIdx {
						span = maxIdx
					}
					from := 0
					if maxIdx-span > 0 {
						from = r.intn(maxIdx - span + 1)
					}
					to := from + span
					u := fmt.Sprintf("%s/users/signed-sqrt/%d/%d", cfg.baseURL, from, to)
					req, _ := http.NewRequest(http.MethodGet, u, nil)
					status, _, body, _, err := doRequest(client, req)
					lat := time.Since(t0).Nanoseconds()
					if err != nil {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /users/signed-sqrt err: %v", err))
						continue
					}
					if status != http.StatusOK {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /users/signed-sqrt status=%d url=%s body=%q", status, u, string(body)))
						continue
					}
					var resp struct {
						Value string `json:"value"`
					}
					if jerr := json.Unmarshal(body, &resp); jerr != nil || !isCanonicalSignedDecimal(resp.Value) {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /users/signed-sqrt bad body=%q", string(body)))
						continue
					}
					if measured {
						okCnt.Add(1)
						sCount.Add(1)
						localLat = append(localLat, lat)
					}

				default:
					// 20% GET /users/:id/score?salt=X (exact offline oracle verification!)
					su := &samples[r.intn(len(samples))]
					salt := r.next()
					wantScore := mathx.ComputeScore(su.FNV, salt)
					u := fmt.Sprintf("%s/users/%d/score?salt=%d", cfg.baseURL, su.User.ID, salt)
					req, _ := http.NewRequest(http.MethodGet, u, nil)
					status, _, body, _, err := doRequest(client, req)
					lat := time.Since(t0).Nanoseconds()
					if err != nil {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /score err: %v", err))
						continue
					}
					if status != http.StatusOK {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /score status=%d url=%s body=%q", status, u, string(body)))
						continue
					}
					var resp struct {
						Score uint32 `json:"score"`
					}
					if jerr := json.Unmarshal(body, &resp); jerr != nil {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /score bad json=%q", string(body)))
						continue
					}
					if resp.Score != wantScore {
						errCnt.Add(1)
						ec.add(fmt.Sprintf("P5 /score id=%d salt=%d got=%d want=%d", su.User.ID, salt, resp.Score, wantScore))
						continue
					}
					if measured {
						okCnt.Add(1)
						scCount.Add(1)
						localLat = append(localLat, lat)
					}
				}
			}
			workerLat[wid] = localLat
		}(w)
	}
	wg.Wait()

	measuredDur := time.Since(warmupEnd)
	if measuredDur < 0 {
		measuredDur = time.Since(startTime)
	}
	note := fmt.Sprintf("query=%d text=%d sqrt=%d score=%d", qCount.Load(), tCount.Load(), sCount.Load(), scCount.Load())
	res := finalizeStage("P5 Mixed Reads", workerLat, okCnt.Load(), errCnt.Load(), measuredDur, ec, note)

	// Post-P5 Invariant: GET /users/signed-sqrt/0/<users-1> == signedSqrtBig(S_0).
	invOK := false
	invMsg := ""
	wantSqrt := signedSqrtBig(totalBalance)
	invURL := fmt.Sprintf("%s/users/signed-sqrt/0/%d", cfg.baseURL, cfg.users-1)
	req, _ := http.NewRequest(http.MethodGet, invURL, nil)
	status, _, body, _, err := doRequest(client, req)
	if err != nil {
		invMsg = fmt.Sprintf("request error: %v", err)
	} else if status != http.StatusOK {
		invMsg = fmt.Sprintf("status=%d body=%q", status, string(body))
	} else {
		var resp struct {
			Value string `json:"value"`
		}
		if jerr := json.Unmarshal(body, &resp); jerr != nil {
			invMsg = fmt.Sprintf("json error: %v body=%q", jerr, string(body))
		} else if resp.Value != wantSqrt {
			invMsg = fmt.Sprintf("MISMATCH got=%q want=%q", resp.Value, wantSqrt)
		} else {
			invOK = true
			invMsg = fmt.Sprintf("EXACT match (%s)", resp.Value)
		}
	}

	return res, invOK, invMsg
}

// Deterministic per-userID file generator (4,096..262,144 B) into reusable dst buffer.
func generateFileDeterministic(dst []byte, userID uint32, version uint32, seed int64) (name string, content []byte, hexSHA string) {
	r := newRNG(uint64(seed) ^ (uint64(userID) * 0x9e3779b97f4a7c15) ^ (uint64(version) * 0xbf58476d1ce4e5b9))
	const (
		minSz = 4096
		maxSz = 262144
	)
	size := minSz + int(r.next()%uint64(maxSz-minSz+1))
	if cap(dst) < size {
		dst = make([]byte, size)
	}
	content = dst[:size]

	i := 0
	for ; i+8 <= size; i += 8 {
		binary.LittleEndian.PutUint64(content[i:i+8], r.next())
	}
	if i < size {
		var tail [8]byte
		binary.LittleEndian.PutUint64(tail[:], r.next())
		copy(content[i:], tail[:size-i])
	}

	sum := sha256.Sum256(content)
	hexSHA = hex.EncodeToString(sum[:])
	name = fileNames[int(userID+version)%len(fileNames)]
	return name, content, hexSHA
}

func verifyDownloadedFile(status int, hdr http.Header, body []byte, contentLen int64, wantContent []byte, wantHex string) string {
	if status != http.StatusOK {
		return fmt.Sprintf("status=%d want=200", status)
	}
	ct := hdr.Get("Content-Type")
	if !strings.HasPrefix(ct, "application/octet-stream") {
		return fmt.Sprintf("Content-Type=%q want application/octet-stream", ct)
	}
	wantTotal := len(wantContent) + 64
	if contentLen != int64(wantTotal) {
		return fmt.Sprintf("Content-Length=%d want=%d", contentLen, wantTotal)
	}
	if len(body) != wantTotal {
		return fmt.Sprintf("body len=%d want=%d", len(body), wantTotal)
	}
	suffix := body[len(wantContent):]
	if !isLowerHex64(suffix) || string(suffix) != wantHex {
		return fmt.Sprintf("sha256 suffix=%q want=%q", string(suffix), wantHex)
	}
	if !bytes.Equal(body[:len(wantContent)], wantContent) {
		return "prefix byte mismatch"
	}
	return ""
}

// Stage P6: File Lifecycle (P6.1 upload, P6.2 download+verify, P6.3 concurrent interleaved R/W).
func runP6(client *http.Client, cfg config) (stageResult, stageResult, stageResult, stageResult) {
	numFiles := cfg.p6Files
	if numFiles > cfg.users {
		numFiles = cfg.users
	}
	if numFiles < 2 {
		numFiles = min(cfg.users, 2)
	}

	// P6.1: Concurrent PUT /files/:user_id for 1..numFiles (version 1).
	ec1 := &errCollector{}
	var next1 atomic.Int64
	var ok1, err1 atomic.Int64
	lat1 := make([][]int64, cfg.concurrency)
	for i := range lat1 {
		lat1[i] = make([]int64, 0, numFiles/cfg.concurrency+16)
	}

	t1Start := time.Now()
	var wg1 sync.WaitGroup
	wg1.Add(cfg.concurrency)
	for w := 0; w < cfg.concurrency; w++ {
		go func(wid int) {
			defer wg1.Done()
			buf := make([]byte, 262144)
			localLat := lat1[wid]
			for {
				id := int(next1.Add(1))
				if id > numFiles {
					break
				}
				fname, payload, _ := generateFileDeterministic(buf, uint32(id), 1, cfg.seed)
				u := fmt.Sprintf("%s/files/%d", cfg.baseURL, id)
				t0 := time.Now()
				req, _ := http.NewRequest(http.MethodPut, u, bytes.NewReader(payload))
				req.Header.Set("X-File-Name", fname)
				req.ContentLength = int64(len(payload))
				status, _, body, _, err := doRequest(client, req)
				lat := time.Since(t0).Nanoseconds()
				if err != nil {
					err1.Add(1)
					ec1.add(fmt.Sprintf("P6.1 PUT %d err: %v", id, err))
					continue
				}
				if status != http.StatusCreated {
					err1.Add(1)
					ec1.add(fmt.Sprintf("P6.1 PUT %d status=%d body=%q", id, status, string(body)))
					continue
				}
				ok1.Add(1)
				localLat = append(localLat, lat)
			}
			lat1[wid] = localLat
		}(w)
	}
	wg1.Wait()
	dur1 := time.Since(t1Start)
	res61 := finalizeStage("P6.1 File Upload", lat1, ok1.Load(), err1.Load(), dur1, ec1, fmt.Sprintf("files=%d", numFiles))

	// P6.2: Concurrent GET /files/:user_id for 1..numFiles, exact length + prefix + SHA-256 suffix.
	ec2 := &errCollector{}
	var next2 atomic.Int64
	var ok2, err2 atomic.Int64
	lat2 := make([][]int64, cfg.concurrency)
	for i := range lat2 {
		lat2[i] = make([]int64, 0, numFiles/cfg.concurrency+16)
	}

	t2Start := time.Now()
	var wg2 sync.WaitGroup
	wg2.Add(cfg.concurrency)
	for w := 0; w < cfg.concurrency; w++ {
		go func(wid int) {
			defer wg2.Done()
			buf := make([]byte, 262144)
			localLat := lat2[wid]
			for {
				id := int(next2.Add(1))
				if id > numFiles {
					break
				}
				_, wantContent, wantHex := generateFileDeterministic(buf, uint32(id), 1, cfg.seed)
				u := fmt.Sprintf("%s/files/%d", cfg.baseURL, id)
				t0 := time.Now()
				req, _ := http.NewRequest(http.MethodGet, u, nil)
				status, hdr, body, clen, err := doRequest(client, req)
				lat := time.Since(t0).Nanoseconds()
				if err != nil {
					err2.Add(1)
					ec2.add(fmt.Sprintf("P6.2 GET %d err: %v", id, err))
					continue
				}
				if verr := verifyDownloadedFile(status, hdr, body, clen, wantContent, wantHex); verr != "" {
					err2.Add(1)
					ec2.add(fmt.Sprintf("P6.2 GET %d: %s", id, verr))
					continue
				}
				ok2.Add(1)
				localLat = append(localLat, lat)
			}
			lat2[wid] = localLat
		}(w)
	}
	wg2.Wait()
	dur2 := time.Since(t2Start)
	res62 := finalizeStage("P6.2 File Download", lat2, ok2.Load(), err2.Load(), dur2, ec2, fmt.Sprintf("files=%d byte+sha256 verified", numFiles))

	// P6.3: Concurrent interleaved uploads (disjoint IDs) + downloads of previously uploaded files.
	// Partition IDs so downloaders only read immutable P6.1 files [1..dlMax]
	// and uploaders only write disjoint IDs [ulMin..ulMax] partitioned by worker.
	dlMax := numFiles
	ulMin := numFiles + 1
	ulMax := cfg.users
	if ulMin > ulMax {
		// Split 1..numFiles into disjoint read/write halves when p6Files == users.
		dlMax = numFiles / 2
		if dlMax < 1 {
			dlMax = 1
		}
		ulMin = dlMax + 1
		ulMax = numFiles
	}
	ulSpan := ulMax - ulMin + 1

	ec3 := &errCollector{}
	var ok3, err3, up3, dn3 atomic.Int64
	lat3 := make([][]int64, cfg.concurrency)
	for i := range lat3 {
		lat3[i] = make([]int64, 0, 512)
	}

	t3Start := time.Now()
	t3End := t3Start.Add(cfg.p6ConcDuration)
	var wg3 sync.WaitGroup
	wg3.Add(cfg.concurrency)
	for w := 0; w < cfg.concurrency; w++ {
		go func(wid int) {
			defer wg3.Done()
			r := newRNG(uint64(cfg.seed) ^ (uint64(wid+1) * 0x94d049bb133111eb))
			buf := make([]byte, 262144)
			localLat := lat3[wid]
			var upVer uint32 = 2

			for time.Now().Before(t3End) {
				doUpload := ulSpan > 0 && r.intn(2) == 0 && (wid < ulSpan)
				if doUpload {
					// Disjoint per-worker IDs: ulMin + wid + k*concurrency <= ulMax.
					slots := (ulSpan-1-wid)/cfg.concurrency + 1
					uid := uint32(ulMin + wid + r.intn(slots)*cfg.concurrency)
					upVer++
					fname, payload, _ := generateFileDeterministic(buf, uid, upVer, cfg.seed)
					u := fmt.Sprintf("%s/files/%d", cfg.baseURL, uid)
					t0 := time.Now()
					req, _ := http.NewRequest(http.MethodPut, u, bytes.NewReader(payload))
					req.Header.Set("X-File-Name", fname)
					req.ContentLength = int64(len(payload))
					status, _, body, _, err := doRequest(client, req)
					lat := time.Since(t0).Nanoseconds()
					if err != nil {
						err3.Add(1)
						ec3.add(fmt.Sprintf("P6.3 PUT %d err: %v", uid, err))
						continue
					}
					if status != http.StatusCreated {
						err3.Add(1)
						ec3.add(fmt.Sprintf("P6.3 PUT %d status=%d body=%q", uid, status, string(body)))
						continue
					}
					ok3.Add(1)
					up3.Add(1)
					localLat = append(localLat, lat)
				} else {
					uid := uint32(1 + r.intn(dlMax))
					_, wantContent, wantHex := generateFileDeterministic(buf, uid, 1, cfg.seed)
					u := fmt.Sprintf("%s/files/%d", cfg.baseURL, uid)
					t0 := time.Now()
					req, _ := http.NewRequest(http.MethodGet, u, nil)
					status, hdr, body, clen, err := doRequest(client, req)
					lat := time.Since(t0).Nanoseconds()
					if err != nil {
						err3.Add(1)
						ec3.add(fmt.Sprintf("P6.3 GET %d err: %v", uid, err))
						continue
					}
					if verr := verifyDownloadedFile(status, hdr, body, clen, wantContent, wantHex); verr != "" {
						err3.Add(1)
						ec3.add(fmt.Sprintf("P6.3 GET %d: %s", uid, verr))
						continue
					}
					ok3.Add(1)
					dn3.Add(1)
					localLat = append(localLat, lat)
				}
			}
			lat3[wid] = localLat
		}(w)
	}
	wg3.Wait()
	dur3 := time.Since(t3Start)
	res63 := finalizeStage("P6.3 File Conc R/W", lat3, ok3.Load(), err3.Load(), dur3, ec3, fmt.Sprintf("up=%d dn=%d", up3.Load(), dn3.Load()))

	// Combined P6 aggregate metrics.
	allP6Lat := make([][]int64, 0, len(lat1)+len(lat2)+len(lat3))
	allP6Lat = append(allP6Lat, lat1...)
	allP6Lat = append(allP6Lat, lat2...)
	allP6Lat = append(allP6Lat, lat3...)
	ecAll := &errCollector{}
	for _, s := range res61.errSample {
		ecAll.add(s)
	}
	for _, s := range res62.errSample {
		ecAll.add(s)
	}
	for _, s := range res63.errSample {
		ecAll.add(s)
	}
	totalP6Dur := dur1 + dur2 + dur3
	res6All := finalizeStage(
		"P6 File Overall",
		allP6Lat,
		res61.okCount+res62.okCount+res63.okCount,
		res61.errCount+res62.errCount+res63.errCount,
		totalP6Dur,
		ecAll,
		"P6.1+P6.2+P6.3",
	)

	return res61, res62, res63, res6All
}

func fmtDur(d time.Duration) string {
	if d < time.Millisecond {
		return fmt.Sprintf("%.2fms", float64(d.Microseconds())/1000.0)
	}
	return fmt.Sprintf("%.2fms", float64(d.Nanoseconds())/1e6)
}

func statusTag(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

func printStageRow(r stageResult, checkSLO bool) {
	sloStr := "-"
	if checkSLO {
		if r.p99 < sloP99 {
			sloStr = "OK(<100ms)"
		} else {
			sloStr = "MISS(>=100ms)"
		}
	}
	fmt.Printf("%-20s | %-4s | %9d | %6d | %10.1f | %8s | %8s | %8s | %-13s | %s\n",
		r.name, statusTag(r.passed), r.okCount, r.errCount, r.rps,
		fmtDur(r.p50), fmtDur(r.p95), fmtDur(r.p99), sloStr, r.note)
	for _, e := range r.errSample {
		fmt.Printf("    ERR: %s\n", e)
	}
}

func main() {
	var cfg config
	flag.StringVar(&cfg.baseURL, "url", "http://localhost:8080", "Target Barely Metal server base URL")
	flag.IntVar(&cfg.users, "users", 10000, "Number of users to create in P3 (1..1000000)")
	flag.IntVar(&cfg.healthReqs, "health", 100000, "Total GET /health requests in P2.1 (20% warmup, 80% measured)")
	flag.IntVar(&cfg.concurrency, "concurrency", 200, "Concurrent worker goroutines")
	flag.DurationVar(&cfg.p5Duration, "p5-duration", 15*time.Second, "Total P5 mixed read workload duration")
	flag.DurationVar(&cfg.p5Warmup, "p5-warmup", 3*time.Second, "P5 warmup duration")
	flag.IntVar(&cfg.p6Files, "p6-files", 1000, "Number of files for P6.1 upload and P6.2 download")
	flag.DurationVar(&cfg.p6ConcDuration, "p6-conc-duration", 10*time.Second, "Duration for P6.3 concurrent file R/W")
	flag.StringVar(&cfg.container, "container", "", "Docker container name for P4.1 restart test (optional)")
	flag.BoolVar(&cfg.skipFlush, "skip-flush", false, "Skip POST /flush before P2")
	flag.Int64Var(&cfg.seed, "seed", 20270104, "Deterministic PRNG seed")
	flag.Parse()

	cfg.baseURL = strings.TrimRight(cfg.baseURL, "/")
	if cfg.users < 1 || cfg.users > 1_000_000 {
		fmt.Fprintf(os.Stderr, "invalid -users=%d (must be 1..1000000)\n", cfg.users)
		os.Exit(1)
	}
	if cfg.healthReqs < 1 {
		fmt.Fprintf(os.Stderr, "invalid -health=%d (must be >= 1)\n", cfg.healthReqs)
		os.Exit(1)
	}
	if cfg.concurrency < 1 {
		fmt.Fprintf(os.Stderr, "invalid -concurrency=%d (must be >= 1)\n", cfg.concurrency)
		os.Exit(1)
	}

	transport := &http.Transport{
		MaxIdleConns:        cfg.concurrency + 32,
		MaxIdleConnsPerHost: cfg.concurrency + 32,
		MaxConnsPerHost:     cfg.concurrency + 32,
		DisableCompression:  true,
		IdleConnTimeout:     90 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
	}

	fmt.Printf("Barely Metal Local Verifier & Stress Harness\n")
	fmt.Printf("Target: %s | Users: %d | Health: %d | Concurrency: %d | Seed: %d\n\n",
		cfg.baseURL, cfg.users, cfg.healthReqs, cfg.concurrency, cfg.seed)

	allPassed := true

	// P1.3 Setup
	setupOK, setupMsg := runSetup(client, cfg)
	fmt.Printf("[P1.3 Setup]     %s — %s\n", statusTag(setupOK), setupMsg)
	if !setupOK {
		os.Exit(1)
	}

	// P2.1 Health Under Load
	p2Res := runP2(client, cfg)
	if !p2Res.passed {
		allPassed = false
	}

	// P3.1 User Create + 2% Hostile Writes
	p3Out := runP3(client, cfg)
	if !p3Out.res.passed {
		allPassed = false
	}
	if len(p3Out.samples) == 0 {
		fmt.Fprintln(os.Stderr, "P3 produced zero sampled users; cannot continue P4/P5")
		os.Exit(1)
	}

	// P4.1 Restart Recovery
	p4RestartOK, _, p4RestartMsg := runP4Restart(client, transport, cfg)
	if !p4RestartOK {
		allPassed = false
	}

	// P4.2 Persistence Verification
	p4VerifyRes := runP4Verify(client, cfg, p3Out.samples)
	if !p4VerifyRes.passed {
		allPassed = false
	}

	// P5 Mixed Read Workload + Post-P5 Invariant
	p5Res, invOK, invMsg := runP5(client, cfg, p3Out.samples, p3Out.totalBalance)
	if !p5Res.passed || !invOK {
		allPassed = false
	}

	// P6 File Lifecycle
	p61Res, p62Res, p63Res, p6AllRes := runP6(client, cfg)
	if !p61Res.passed || !p62Res.passed || !p63Res.passed {
		allPassed = false
	}

	combinedScore := 0.5*p5Res.rps + 0.5*p6AllRes.rps

	fmt.Println()
	fmt.Println("================================================== BARELY METAL SCORECARD ==================================================")
	fmt.Printf("%-20s | %-4s | %9s | %6s | %10s | %8s | %8s | %8s | %-13s | %s\n",
		"STAGE", "GATE", "OK_REQS", "ERRORS", "RPS", "P50", "P95", "P99", "SLO(p99<100m)", "DETAILS")
	fmt.Println(strings.Repeat("-", 124))
	printStageRow(p2Res, false)
	printStageRow(p3Out.res, false)
	fmt.Printf("%-20s | %-4s | %9s | %6s | %10s | %8s | %8s | %8s | %-13s | %s\n",
		"P4.1 Restart", statusTag(p4RestartOK), "-", "-", "-", "-", "-", "-", "-", p4RestartMsg)
	printStageRow(p4VerifyRes, false)
	printStageRow(p5Res, true)
	fmt.Printf("%-20s | %-4s | %9s | %6s | %10s | %8s | %8s | %8s | %-13s | %s\n",
		"Post-P5 Invariant", statusTag(invOK), "1", boolErrCount(!invOK), "-", "-", "-", "-", "-", invMsg)
	printStageRow(p61Res, false)
	printStageRow(p62Res, false)
	printStageRow(p63Res, false)
	printStageRow(p6AllRes, true)
	fmt.Println(strings.Repeat("=", 124))
	fmt.Printf("Combined Score (0.5*P5 + 0.5*P6): %.1f RPS | P5 p99: %s | P6 p99: %s | Overall: %s\n",
		combinedScore, fmtDur(p5Res.p99), fmtDur(p6AllRes.p99), statusTag(allPassed))

	if !allPassed {
		os.Exit(1)
	}
}

func boolErrCount(failed bool) string {
	if failed {
		return "1"
	}
	return "0"
}
