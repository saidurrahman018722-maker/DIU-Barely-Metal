package httpapi

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"barelymetal/internal/files"
	"barelymetal/internal/search"
	"barelymetal/internal/store"
	"barelymetal/internal/validate"
)

type testEnv struct {
	t      *testing.T
	dir    string
	st     *store.Store
	fts    *search.FTSEngine
	qe     *search.QueryEngine
	fs     *files.PackStore
	srv    *Server
	ln     net.Listener
	addr   string
	base   string
	client *http.Client
	doneCh chan error
}

func startTestServer(t *testing.T, dir string, ready bool) *testEnv {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}

	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	fts, err := search.NewFTSEngine(st)
	if err != nil {
		_ = st.Close()
		t.Fatalf("search.NewFTSEngine: %v", err)
	}
	qe := search.NewQueryEngine(st, fts)
	fs, err := files.Open(dir)
	if err != nil {
		_ = st.Close()
		t.Fatalf("files.Open: %v", err)
	}

	srv := NewServer(st, fts, qe, fs)
	srv.SetReady(ready)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = fs.Close()
		_ = st.Close()
		t.Fatalf("net.Listen: %v", err)
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- srv.Serve(ln)
	}()

	tr := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		DisableCompression:  true,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
	}

	env := &testEnv{
		t:      t,
		dir:    dir,
		st:     st,
		fts:    fts,
		qe:     qe,
		fs:     fs,
		srv:    srv,
		ln:     ln,
		addr:   ln.Addr().String(),
		base:   "http://" + ln.Addr().String(),
		client: client,
		doneCh: doneCh,
	}
	return env
}

func (e *testEnv) close() {
	e.t.Helper()
	e.client.CloseIdleConnections()
	if err := e.srv.Shutdown(5 * time.Second); err != nil {
		e.t.Errorf("srv.Shutdown: %v", err)
	}
	select {
	case <-e.doneCh:
	case <-time.After(5 * time.Second):
		e.t.Errorf("timed out waiting for Serve to exit")
	}
	if err := e.fs.Close(); err != nil {
		e.t.Errorf("fs.Close: %v", err)
	}
	if err := e.st.Close(); err != nil {
		e.t.Errorf("st.Close: %v", err)
	}
}

func (e *testEnv) doReq(method, path string, body []byte, headers map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, e.base+path, r)
	if err != nil {
		e.t.Fatalf("NewRequest(%s %s): %v", method, path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("Do(%s %s): %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("ReadAll(%s %s): %v", method, path, err)
	}
	return resp, data
}

func makeUserJSON(id uint32, username, email, fullName, city, balance, bio, occ, company, ref string) []byte {
	m := map[string]any{
		"id":                id,
		"username":          username,
		"email":             email,
		"full_name":         fullName,
		"country_code":      "BD",
		"city":              city,
		"age":               27,
		"signup_epoch":      1735689600,
		"last_active_epoch": 1767225600,
		"balance":           balance,
		"currency_code":     "BDT",
		"bio":               bio,
		"website":           "https://nova.example.com",
		"occupation":        occ,
		"company":           company,
		"language_code":     "en",
		"timezone":          "Asia/Dhaka",
		"referral_code":     ref,
		"device_type":       "desktop",
		"account_status":    "active",
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

func referenceVectorUserJSON() []byte {
	return makeUserJSON(
		48213,
		"nova_k7",
		"nova.k7@example.com",
		"Nova Karim",
		"Dhaka",
		"125000",
		"hello, world",
		"Software Engineer",
		"Nova Labs",
		"Q7ZK3M9A",
	)
}

func TestHealthReadinessAndMethod(t *testing.T) {
	env := startTestServer(t, "", false)
	defer env.close()

	resp, body := env.doReq("GET", "/health", nil, nil)
	if resp.StatusCode != 503 {
		t.Fatalf("GET /health before ready = %d, want 503", resp.StatusCode)
	}
	if string(body) != "not ready" {
		t.Fatalf("GET /health before ready body = %q, want %q", body, "not ready")
	}

	env.srv.SetReady(true)

	resp, body = env.doReq("GET", "/health", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /health ready = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("GET /health Content-Type = %q, want text/plain", ct)
	}
	if string(body) != "OK" {
		t.Fatalf("GET /health ready body = %q, want %q", body, "OK")
	}

	resp, _ = env.doReq("POST", "/health", nil, nil)
	if resp.StatusCode != 405 {
		t.Fatalf("POST /health = %d, want 405", resp.StatusCode)
	}
}

func TestUsersCreateGetScoreAndKeepAlive413(t *testing.T) {
	env := startTestServer(t, "", true)
	defer env.close()

	// 1. Valid POST /users with §4.3 reference vector.
	refJSON := referenceVectorUserJSON()
	resp, body := env.doReq("POST", "/users", refJSON, map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 201 {
		t.Fatalf("POST /users ref = %d (%s), want 201", resp.StatusCode, body)
	}
	if string(body) != `{"id":48213}` {
		t.Fatalf("POST /users ref body = %q, want %q", body, `{"id":48213}`)
	}

	// 2. Duplicate POST /users -> 409.
	resp, _ = env.doReq("POST", "/users", refJSON, map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 409 {
		t.Fatalf("duplicate POST /users = %d, want 409", resp.StatusCode)
	}

	// 3. Hostile / invalid POST /users -> 400.
	hostileCases := [][]byte{
		[]byte(`{}`),
		[]byte(`not json`),
		[]byte(`{"id":1,"extra":true}`),
		makeUserJSON(10, "ab", "valid10@example.com", "Bad User", "Dhaka", "0", "", "Engineer", "Corp", "AAAA1111"), // username too short
	}
	for i, tc := range hostileCases {
		resp, _ = env.doReq("POST", "/users", tc, nil)
		if resp.StatusCode != 400 {
			t.Fatalf("hostile case %d = %d, want 400", i, resp.StatusCode)
		}
	}
	// Non-empty query on POST /users -> 400.
	resp, _ = env.doReq("POST", "/users?foo=1", makeUserJSON(99, "valid_99", "v99@example.com", "Name", "Dhaka", "1", "", "Dev", "Co", "BBBB2222"), nil)
	if resp.StatusCode != 400 {
		t.Fatalf("POST /users?foo=1 = %d, want 400", resp.StatusCode)
	}

	// 4. 413 on 4097B payload followed immediately on SAME keep-alive TCP conn by valid 201!
	conn, err := net.DialTimeout("tcp", env.addr, 3*time.Second)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)

	oversized := bytes.Repeat([]byte("a"), validate.MaxUserBodyBytes+1)
	raw413 := fmt.Sprintf("POST /users HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", len(oversized))
	if _, err := conn.Write([]byte(raw413)); err != nil {
		t.Fatalf("write 413 hdr: %v", err)
	}
	if _, err := conn.Write(oversized); err != nil {
		t.Fatalf("write 413 body: %v", err)
	}
	r1, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("ReadResponse 413: %v", err)
	}
	_, _ = io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != 413 {
		t.Fatalf("oversized POST /users = %d, want 413", r1.StatusCode)
	}

	// Immediately send valid 201 POST /users on the EXACT same TCP connection.
	awkwardUser := makeUserJSON(
		200,
		"awkward_u",
		"awkward@example.com",
		`O'Brien <tag> & "quotes" \ café 東京`,
		"Dhaka",
		"-10",
		`Line "1" <script> & \ backslash 日本語`,
		"Systems Engineer",
		"Acme Labs",
		"UTF89999",
	)
	raw201 := fmt.Sprintf("POST /users HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n\r\n", len(awkwardUser))
	if _, err := conn.Write([]byte(raw201)); err != nil {
		t.Fatalf("write 201 hdr: %v", err)
	}
	if _, err := conn.Write(awkwardUser); err != nil {
		t.Fatalf("write 201 body: %v", err)
	}
	r2, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("ReadResponse 201 on same keep-alive conn: %v", err)
	}
	b2, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != 201 || string(b2) != `{"id":200}` {
		t.Fatalf("keep-alive follow-up POST /users = %d (%q), want 201 {\"id\":200}", r2.StatusCode, b2)
	}

	// 5. GET /users/:id verifies all 20 fields + version:0 + awkward UTF-8.
	resp, body = env.doReq("GET", "/users/200", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /users/200 = %d, want 200", resp.StatusCode)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal GET /users/200: %v (%s)", err, body)
	}
	if len(got) != 21 {
		t.Fatalf("GET /users/200 field count = %d, want 21 (20 fields + version)", len(got))
	}
	if got["version"] != float64(0) {
		t.Fatalf("version = %v, want 0", got["version"])
	}
	if got["full_name"] != `O'Brien <tag> & "quotes" \ café 東京` {
		t.Fatalf("full_name = %q", got["full_name"])
	}
	if got["bio"] != `Line "1" <script> & \ backslash 日本語` {
		t.Fatalf("bio = %q", got["bio"])
	}

	// GET /users/:id 404 & 400s.
	resp, _ = env.doReq("GET", "/users/999999", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("GET /users/999999 = %d, want 404", resp.StatusCode)
	}
	for _, bad := range []string{"/users/0", "/users/1000001", "/users/abc", "/users/01", "/users/200?x=1"} {
		resp, _ = env.doReq("GET", bad, nil, nil)
		if resp.StatusCode != 400 {
			t.Fatalf("GET %s = %d, want 400", bad, resp.StatusCode)
		}
	}

	// 6. GET /users/:id/score?salt=123456789 (§4.3 exact vector).
	resp, body = env.doReq("GET", "/users/48213/score?salt=123456789", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /users/48213/score = %d (%s), want 200", resp.StatusCode, body)
	}
	if string(body) != `{"score":4289308473}` {
		t.Fatalf("score body = %q, want %q", body, `{"score":4289308473}`)
	}

	resp, _ = env.doReq("GET", "/users/999999/score?salt=123456789", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("score 404 = %d, want 404", resp.StatusCode)
	}
	for _, bad := range []string{
		"/users/48213/score",
		"/users/48213/score?salt=",
		"/users/48213/score?salt=01",
		"/users/48213/score?salt=-1",
		"/users/48213/score?salt=1&extra=2",
		"/users/48213/score?salt=1&salt=2",
		"/users/0/score?salt=1",
	} {
		resp, _ = env.doReq("GET", bad, nil, nil)
		if resp.StatusCode != 400 {
			t.Fatalf("GET %s = %d, want 400", bad, resp.StatusCode)
		}
	}
}

func TestSignedSqrtSearchTextAndQuery(t *testing.T) {
	env := startTestServer(t, "", true)
	defer env.close()

	users := [][]byte{
		makeUserJSON(1, "alice_01", "alice01@example.com", "Alice Rahman", "Dhaka", "100", "golang systems engineer", "Backend Engineer", "Alpha Corp", "REF00001"),
		makeUserJSON(2, "bob_0002", "bob02@example.com", "Bob Karim", "Chittagong", "-20", "rust and golang distributed", "Systems Architect", "Beta Labs", "REF00002"),
		makeUserJSON(3, "carol_03", "carol03@example.com", "Carol Das", "Dhaka", "-150", "python machine learning", "Data Scientist", "Alpha Corp", "REF00003"),
	}
	for _, u := range users {
		resp, body := env.doReq("POST", "/users", u, nil)
		if resp.StatusCode != 201 {
			t.Fatalf("seed POST /users = %d (%s)", resp.StatusCode, body)
		}
	}

	// Signed-sqrt ranges:
	// [0,0] = 100 -> 10
	// [0,1] = 80 -> floor(sqrt(80)) = 8
	// [1,2] = -170 -> -floor(sqrt(170)) = -13
	// [0,2] = -70 -> -floor(sqrt(70)) = -8
	sqrtCases := []struct {
		path string
		want string
	}{
		{"/users/signed-sqrt/0/0", `{"value":"10"}`},
		{"/users/signed-sqrt/0/1", `{"value":"8"}`},
		{"/users/signed-sqrt/1/2", `{"value":"-13"}`},
		{"/users/signed-sqrt/0/2", `{"value":"-8"}`},
	}
	for _, tc := range sqrtCases {
		resp, body := env.doReq("GET", tc.path, nil, nil)
		if resp.StatusCode != 200 || string(body) != tc.want {
			t.Fatalf("GET %s = %d %q, want 200 %q", tc.path, resp.StatusCode, body, tc.want)
		}
	}
	for _, bad := range []string{
		"/users/signed-sqrt/2/1",
		"/users/signed-sqrt/0/3",
		"/users/signed-sqrt/01/2",
		"/users/signed-sqrt/0/1/2",
		"/users/signed-sqrt/0/1?x=1",
	} {
		resp, _ := env.doReq("GET", bad, nil, nil)
		if resp.StatusCode != 400 {
			t.Fatalf("GET %s = %d, want 400", bad, resp.StatusCode)
		}
	}

	// GET /search/text exact & fuzzy + value.
	resp, body := env.doReq("GET", "/search/text?q=golang&limit=10", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /search/text exact = %d (%s)", resp.StatusCode, body)
	}
	// Users 1 (bal 100) and 2 (bal -20) both have TF=1 -> sorted by id ASC: [1,2], sum=80 -> value="8".
	if string(body) != `{"ids":[1,2],"value":"8"}` {
		t.Fatalf("/search/text exact = %q, want %q", body, `{"ids":[1,2],"value":"8"}`)
	}

	// Fuzzy=1: "golnag" (1 transposition/2 edits -> wait: "golan" is 1 deletion from "golang").
	resp, body = env.doReq("GET", "/search/text?q=golan&limit=10&fuzzy=1", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"ids":[1,2],"value":"8"}` {
		t.Fatalf("/search/text fuzzy=1 = %d %q, want 200 {\"ids\":[1,2],\"value\":\"8\"}", resp.StatusCode, body)
	}

	for _, bad := range []string{
		"/search/text",
		"/search/text?limit=10",
		"/search/text?q=the+and",
		"/search/text?q=golang&limit=0",
		"/search/text?q=golang&limit=101",
		"/search/text?q=golang&fuzzy=3",
		"/search/text?q=golang&unknown=1",
		"/search/text?q=golang&q=rust",
		"/search/text?q=%ZZ",
	} {
		resp, _ = env.doReq("GET", bad, nil, nil)
		if resp.StatusCode != 400 {
			t.Fatalf("GET %s = %d, want 400", bad, resp.StatusCode)
		}
	}

	// GET /search/query: ids, count, full, aggregate=signed_sqrt.
	resp, body = env.doReq("GET", "/search/query?filter_city=dhaka&sort=id&order=asc&select=ids&aggregate=signed_sqrt", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"ids":[1,3],"value":"-7"}` {
		t.Fatalf("/search/query ids+agg = %d %q, want 200 {\"ids\":[1,3],\"value\":\"-7\"}", resp.StatusCode, body)
	}

	resp, body = env.doReq("GET", "/search/query?filter_city=dhaka&select=count", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"count":2}` {
		t.Fatalf("/search/query count = %d %q, want 200 {\"count\":2}", resp.StatusCode, body)
	}

	resp, body = env.doReq("GET", "/search/query?filter_company=alpha+corp&select=full&aggregate=signed_sqrt", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("/search/query full = %d (%s)", resp.StatusCode, body)
	}
	var fullResp struct {
		Users []map[string]any `json:"users"`
		Value string           `json:"value"`
	}
	if err := json.Unmarshal(body, &fullResp); err != nil {
		t.Fatalf("unmarshal full query: %v", err)
	}
	if len(fullResp.Users) != 2 || fullResp.Value != "-7" {
		t.Fatalf("full query = %d users, value=%q; want 2, -7", len(fullResp.Users), fullResp.Value)
	}

	for _, bad := range []string{
		"/search/query?unknown=1",
		"/search/query?fuzzy=1",
		"/search/query?select=count&aggregate=signed_sqrt",
		"/search/query?limit=0",
		"/search/query?sort=bogus",
		"/search/query?filter_device=smartwatch",
	} {
		resp, _ = env.doReq("GET", bad, nil, nil)
		if resp.StatusCode != 400 {
			t.Fatalf("GET %s = %d, want 400", bad, resp.StatusCode)
		}
	}
}

func TestFilesPutGetBoundariesMetadataAndErrors(t *testing.T) {
	env := startTestServer(t, "", true)
	defer env.close()

	// Seed user 7.
	resp, _ := env.doReq("POST", "/users", makeUserJSON(7, "file_usr7", "file7@example.com", "File User", "Dhaka", "50", "bio", "Engineer", "Co", "FILE0007"), nil)
	if resp.StatusCode != 201 {
		t.Fatalf("seed user 7 = %d, want 201", resp.StatusCode)
	}

	// GET before upload -> 404.
	resp, _ = env.doReq("GET", "/files/7", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("GET /files/7 before PUT = %d, want 404", resp.StatusCode)
	}

	// PUT/GET for non-existent user -> 404.
	minPayload := bytes.Repeat([]byte("A"), validate.MinFileBytes)
	resp, _ = env.doReq("PUT", "/files/999", minPayload, map[string]string{"X-File-Name": "a.bin"})
	if resp.StatusCode != 404 {
		t.Fatalf("PUT /files/999 = %d, want 404", resp.StatusCode)
	}
	resp, _ = env.doReq("GET", "/files/999", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("GET /files/999 = %d, want 404", resp.StatusCode)
	}

	// PUT 4096B with traversal metadata "../../etc/passwd" -> 201.
	resp, _ = env.doReq("PUT", "/files/7", minPayload, map[string]string{"X-File-Name": "../../etc/passwd"})
	if resp.StatusCode != 201 {
		t.Fatalf("PUT 4096B = %d, want 201", resp.StatusCode)
	}

	// Verify GET /files/7 returns octet-stream, Content-Length == 4096+64, lowercase sha256 suffix.
	checkFile := func(expected []byte) {
		t.Helper()
		resp, body := env.doReq("GET", "/files/7", nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("GET /files/7 = %d, want 200", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
			t.Fatalf("Content-Type = %q, want application/octet-stream", ct)
		}
		wantLen := len(expected) + 64
		if resp.ContentLength != int64(wantLen) || len(body) != wantLen {
			t.Fatalf("Content-Length=%d bodyLen=%d, want %d", resp.ContentLength, len(body), wantLen)
		}
		if !bytes.Equal(body[:len(expected)], expected) {
			t.Fatalf("file body bytes mismatch")
		}
		sum := sha256.Sum256(expected)
		wantHex := hex.EncodeToString(sum[:])
		if string(body[len(expected):]) != wantHex {
			t.Fatalf("sha256 suffix = %q, want %q", body[len(expected):], wantHex)
		}
	}
	checkFile(minPayload)

	// Overwrite with max size 262144B -> 201 + verify GET.
	maxPayload := make([]byte, validate.MaxFileBytes)
	for i := range maxPayload {
		maxPayload[i] = byte(i * 31)
	}
	resp, _ = env.doReq("PUT", "/files/7", maxPayload, map[string]string{"X-File-Name": "max.bin"})
	if resp.StatusCode != 201 {
		t.Fatalf("PUT 262144B = %d, want 201", resp.StatusCode)
	}
	checkFile(maxPayload)

	// Error cases: < 4096B -> 400, > 262144B -> 413, missing X-File-Name -> 400.
	resp, _ = env.doReq("PUT", "/files/7", bytes.Repeat([]byte("x"), validate.MinFileBytes-1), map[string]string{"X-File-Name": "small.bin"})
	if resp.StatusCode != 400 {
		t.Fatalf("PUT 4095B = %d, want 400", resp.StatusCode)
	}
	resp, _ = env.doReq("PUT", "/files/7", bytes.Repeat([]byte("x"), validate.MaxFileBytes+1), map[string]string{"X-File-Name": "big.bin"})
	if resp.StatusCode != 413 {
		t.Fatalf("PUT 262145B = %d, want 413", resp.StatusCode)
	}
	resp, _ = env.doReq("PUT", "/files/7", minPayload, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("PUT missing X-File-Name = %d, want 400", resp.StatusCode)
	}

	// Duplicate X-File-Name header via raw TCP -> 400.
	conn, err := net.DialTimeout("tcp", env.addr, 3*time.Second)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	rawDup := fmt.Sprintf("PUT /files/7 HTTP/1.1\r\nHost: localhost\r\nX-File-Name: a.bin\r\nX-File-Name: b.bin\r\nContent-Length: %d\r\n\r\n", len(minPayload))
	_, _ = conn.Write([]byte(rawDup))
	_, _ = conn.Write(minPayload)
	rDup, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse dup X-File-Name: %v", err)
	}
	rDup.Body.Close()
	if rDup.StatusCode != 400 {
		t.Fatalf("PUT duplicate X-File-Name = %d, want 400", rDup.StatusCode)
	}
}

func TestChunkedAndExpect100Continue(t *testing.T) {
	env := startTestServer(t, "", true)
	defer env.close()

	// 1. Chunked POST /users.
	conn, err := net.DialTimeout("tcp", env.addr, 3*time.Second)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)

	u1 := makeUserJSON(501, "chunk_u1", "chunk1@example.com", "Chunk One", "Dhaka", "400", "chunked bio", "Engineer", "ChunkCo", "CHNK0001")
	mid := len(u1) / 2
	chunkReq := fmt.Sprintf(
		"POST /users HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n%x\r\n%s\r\n0\r\n\r\n",
		mid, u1[:mid], len(u1)-mid, u1[mid:],
	)
	if _, err := conn.Write([]byte(chunkReq)); err != nil {
		t.Fatalf("write chunked POST: %v", err)
	}
	r1, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("ReadResponse chunked POST: %v", err)
	}
	b1, _ := io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != 201 || string(b1) != `{"id":501}` {
		t.Fatalf("chunked POST /users = %d %q, want 201 {\"id\":501}", r1.StatusCode, b1)
	}

	// 2. Expect: 100-continue on valid POST /users.
	u2 := makeUserJSON(502, "expect_u2", "expect2@example.com", "Expect Two", "Dhaka", "900", "expect bio", "Engineer", "ExpectCo", "EXPT0002")
	expHdr := fmt.Sprintf("POST /users HTTP/1.1\r\nHost: localhost\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", len(u2))
	if _, err := conn.Write([]byte(expHdr)); err != nil {
		t.Fatalf("write Expect hdr: %v", err)
	}
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read 100-continue line: %v", err)
	}
	if !strings.Contains(statusLine, "100") {
		t.Fatalf("expected 100 Continue, got %q", statusLine)
	}
	blankLine, err := br.ReadString('\n')
	if err != nil || blankLine != "\r\n" {
		t.Fatalf("expected CRLF after 100 Continue, got %q (err=%v)", blankLine, err)
	}
	if _, err := conn.Write(u2); err != nil {
		t.Fatalf("write Expect body: %v", err)
	}
	r2, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("ReadResponse after 100 Continue: %v", err)
	}
	b2, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != 201 || string(b2) != `{"id":502}` {
		t.Fatalf("Expect 100-continue POST = %d %q, want 201 {\"id\":502}", r2.StatusCode, b2)
	}

	// 3. Expect: 100-continue on oversized POST /users -> 413 WITHOUT 100 Continue!
	conn2, err := net.DialTimeout("tcp", env.addr, 3*time.Second)
	if err != nil {
		t.Fatalf("Dial conn2: %v", err)
	}
	defer conn2.Close()
	_ = conn2.SetDeadline(time.Now().Add(5 * time.Second))
	br2 := bufio.NewReader(conn2)

	expBig := fmt.Sprintf("POST /users HTTP/1.1\r\nHost: localhost\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", validate.MaxUserBodyBytes+1)
	if _, err := conn2.Write([]byte(expBig)); err != nil {
		t.Fatalf("write Expect 413 hdr: %v", err)
	}
	r3, err := http.ReadResponse(br2, nil)
	if err != nil {
		t.Fatalf("ReadResponse Expect 413: %v", err)
	}
	r3.Body.Close()
	if r3.StatusCode != 413 {
		t.Fatalf("Expect 100-continue oversized = %d, want 413 (and no 100 Continue)", r3.StatusCode)
	}
}

func TestRestartPersistenceAndFlush(t *testing.T) {
	dir := t.TempDir()

	// Phase 1: start server, populate user + file, shut down cleanly.
	env1 := startTestServer(t, dir, true)
	resp, body := env1.doReq("POST", "/users", referenceVectorUserJSON(), nil)
	if resp.StatusCode != 201 {
		t.Fatalf("phase1 POST /users = %d (%s)", resp.StatusCode, body)
	}
	fileBody := bytes.Repeat([]byte("P"), 8192)
	resp, _ = env1.doReq("PUT", "/files/48213", fileBody, map[string]string{"X-File-Name": "persist.bin"})
	if resp.StatusCode != 201 {
		t.Fatalf("phase1 PUT /files/48213 = %d", resp.StatusCode)
	}
	env1.close()

	// Phase 2: reopen same directory on fresh server instance and verify all endpoints.
	env2 := startTestServer(t, dir, true)
	defer env2.close()

	resp, body = env2.doReq("GET", "/health", nil, nil)
	if resp.StatusCode != 200 || string(body) != "OK" {
		t.Fatalf("phase2 /health = %d %q", resp.StatusCode, body)
	}
	resp, _ = env2.doReq("GET", "/users/48213", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("phase2 GET /users/48213 = %d, want 200", resp.StatusCode)
	}
	resp, body = env2.doReq("GET", "/users/signed-sqrt/0/0", nil, nil)
	// floor(sqrt(125000)) = 353 (353^2 = 124609, 354^2 = 125316)
	if resp.StatusCode != 200 || string(body) != `{"value":"353"}` {
		t.Fatalf("phase2 signed-sqrt = %d %q, want 200 {\"value\":\"353\"}", resp.StatusCode, body)
	}
	resp, body = env2.doReq("GET", "/users/48213/score?salt=123456789", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"score":4289308473}` {
		t.Fatalf("phase2 score = %d %q, want 200 {\"score\":4289308473}", resp.StatusCode, body)
	}
	resp, body = env2.doReq("GET", "/search/text?q=nova&limit=10", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"ids":[48213],"value":"353"}` {
		t.Fatalf("phase2 search/text = %d %q", resp.StatusCode, body)
	}
	resp, body = env2.doReq("GET", "/search/query?filter_country=BD&select=count", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"count":1}` {
		t.Fatalf("phase2 search/query = %d %q", resp.StatusCode, body)
	}
	resp, body = env2.doReq("GET", "/files/48213", nil, nil)
	sum := sha256.Sum256(fileBody)
	if resp.StatusCode != 200 || len(body) != len(fileBody)+64 || string(body[len(fileBody):]) != hex.EncodeToString(sum[:]) {
		t.Fatalf("phase2 GET /files/48213 = %d len=%d", resp.StatusCode, len(body))
	}

	// Phase 3: POST /flush resets both store and files cleanly.
	resp, body = env2.doReq("POST", "/flush", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"flushed": true}` {
		t.Fatalf("POST /flush = %d %q, want 200 {\"flushed\": true}", resp.StatusCode, body)
	}

	resp, _ = env2.doReq("GET", "/users/48213", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("after flush GET /users/48213 = %d, want 404", resp.StatusCode)
	}
	resp, _ = env2.doReq("GET", "/files/48213", nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("after flush GET /files/48213 = %d, want 404", resp.StatusCode)
	}
	resp, body = env2.doReq("GET", "/search/query?select=count", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"count":0}` {
		t.Fatalf("after flush query count = %d %q, want 200 {\"count\":0}", resp.StatusCode, body)
	}
	resp, body = env2.doReq("GET", "/search/text?q=nova&limit=10", nil, nil)
	if resp.StatusCode != 200 || string(body) != `{"ids":[],"value":"0"}` {
		t.Fatalf("after flush search/text = %d %q, want 200 {\"ids\":[],\"value\":\"0\"}", resp.StatusCode, body)
	}
	// Re-inserting same user ID after flush succeeds.
	resp, _ = env2.doReq("POST", "/users", referenceVectorUserJSON(), nil)
	if resp.StatusCode != 201 {
		t.Fatalf("re-insert after flush = %d, want 201", resp.StatusCode)
	}
}
