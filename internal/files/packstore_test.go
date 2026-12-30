package files

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"barelymetal/internal/validate"
)

func makePayloadBody(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((int(seed)*31 + i*17 + (i >> 3)) & 0xFF)
	}
	return b
}

func verifyPayload(t *testing.T, got []byte, wantBody []byte) {
	t.Helper()
	wantLen := len(wantBody) + SHA256HexLen
	if len(got) != wantLen {
		t.Fatalf("payload len = %d, want %d", len(got), wantLen)
	}
	if !bytes.Equal(got[:len(wantBody)], wantBody) {
		t.Fatalf("payload body mismatch (len=%d)", len(wantBody))
	}
	sum := sha256.Sum256(wantBody)
	wantHex := hex.EncodeToString(sum[:])
	gotHex := string(got[len(wantBody):])
	if gotHex != wantHex {
		t.Fatalf("sha256 hex suffix = %q, want %q", gotHex, wantHex)
	}
}

func TestBitPackingRoundTrip(t *testing.T) {
	offsets := []int64{
		0,
		16,
		32,
		272,
		1 << 20,
		1 << 32,
		1 << 40,
		((int64(1) << 41) - 1) << 4, // max 41-bit aligned offset (~32 TiB)
	}
	lens := []int{MinPayloadLen, MinPayloadLen + 1, 65536 + SHA256HexLen, MaxPayloadLen}

	for shard := uint8(0); shard < NumShards; shard++ {
		for _, off := range offsets {
			for _, plen := range lens {
				entry := packEntry(shard, off, plen)
				if entry == 0 {
					t.Fatalf("packEntry(%d, %d, %d) == 0", shard, off, plen)
				}
				gotShard, gotOff, gotLen := unpackEntry(entry)
				if gotShard != shard || gotOff != off || gotLen != plen {
					t.Fatalf("round-trip mismatch: got (%d, %d, %d), want (%d, %d, %d)",
						gotShard, gotOff, gotLen, shard, off, plen)
				}
			}
		}
	}
}

func TestBoundarySizesAndSHA256Suffix(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	sizes := []int{
		validate.MinFileBytes,     // 4096
		validate.MinFileBytes + 1, // 4097
		65536,
		validate.MaxFileBytes, // 262144
	}

	reusable := AcquireIOBuf()
	defer ReleaseIOBuf(reusable)

	for i, sz := range sizes {
		uid := uint32(100 + i)
		body := makePayloadBody(sz, byte(i+1))
		name := []byte(fmt.Sprintf("file_%d.bin", sz))

		if err := s.PutFile(uid, name, body); err != nil {
			t.Fatalf("PutFile(uid=%d, size=%d): %v", uid, sz, err)
		}
		if !s.HasFile(uid) {
			t.Fatalf("HasFile(%d) = false, want true", uid)
		}
		plen, ok := s.FilePayloadLen(uid)
		if !ok || plen != sz+SHA256HexLen {
			t.Fatalf("FilePayloadLen(%d) = (%d, %v), want (%d, true)", uid, plen, ok, sz+SHA256HexLen)
		}

		// Test nil dst allocation path.
		gotNil, err := s.GetFile(uid, nil)
		if err != nil {
			t.Fatalf("GetFile(uid=%d, nil): %v", uid, err)
		}
		verifyPayload(t, gotNil, body)

		// Test pooled dst reuse path.
		gotBuf, err := s.GetFile(uid, reusable)
		if err != nil {
			t.Fatalf("GetFile(uid=%d, reusable): %v", uid, err)
		}
		verifyPayload(t, gotBuf, body)
		if &gotBuf[0] != &reusable[0] {
			t.Fatalf("GetFile did not reuse dst buffer when cap(dst) >= payloadLen")
		}
	}
}

func TestValidationRejections(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	validBody := makePayloadBody(validate.MinFileBytes, 7)
	validName := []byte("report.bin")

	// Invalid user IDs.
	for _, badID := range []uint32{0, uint32(validate.MaxUserID + 1)} {
		if err := s.PutFile(badID, validName, validBody); !errors.Is(err, ErrInvalidUserID) {
			t.Fatalf("PutFile(id=%d) err = %v, want ErrInvalidUserID", badID, err)
		}
		if _, err := s.GetFile(badID, nil); !errors.Is(err, ErrInvalidUserID) {
			t.Fatalf("GetFile(id=%d) err = %v, want ErrInvalidUserID", badID, err)
		}
		if s.HasFile(badID) {
			t.Fatalf("HasFile(%d) = true, want false", badID)
		}
	}

	// File too small (4095) and too large (262145).
	if err := s.PutFile(1, validName, makePayloadBody(validate.MinFileBytes-1, 1)); !errors.Is(err, ErrFileTooSmall) {
		t.Fatalf("PutFile(4095) err = %v, want ErrFileTooSmall", err)
	}
	if err := s.PutFile(1, validName, makePayloadBody(validate.MaxFileBytes+1, 1)); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("PutFile(262145) err = %v, want ErrFileTooLarge", err)
	}

	// Invalid file names: empty, 256 bytes, control characters.
	tooLongName := bytes.Repeat([]byte("a"), validate.MaxFileNameBytes+1)
	badNames := [][]byte{
		nil,
		{},
		tooLongName,
		[]byte("bad\x00name.txt"),
		[]byte("bad\nname.txt"),
		[]byte("bad\x7fname.txt"),
	}
	for i, name := range badNames {
		if err := s.PutFile(1, name, validBody); !errors.Is(err, ErrInvalidFileName) {
			t.Fatalf("PutFile(badName[%d]) err = %v, want ErrInvalidFileName", i, err)
		}
	}

	// Missing file.
	if _, err := s.GetFile(42, nil); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("GetFile(42) err = %v, want ErrFileNotFound", err)
	}
}

func TestPathTraversalMetadataSafety(t *testing.T) {
	parentDir := t.TempDir()
	storeDir := filepath.Join(parentDir, "packstore")

	s, err := Open(storeDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	trickyNames := []string{
		"../../etc/passwd~",
		`C:\Windows\System32\cmd.exe`,
		"/root/.ssh/id_rsa",
	}

	for i, name := range trickyNames {
		uid := uint32(500 + i)
		body := makePayloadBody(4096+i*137, byte(i+11))
		if err := s.PutFile(uid, []byte(name), body); err != nil {
			t.Fatalf("PutFile(%q): %v", name, err)
		}
		got, err := s.GetFile(uid, nil)
		if err != nil {
			t.Fatalf("GetFile(%d): %v", uid, err)
		}
		verifyPayload(t, got, body)
	}

	// Verify ONLY the 16 expected shard files exist in storeDir and nothing escaped to parentDir.
	parentEntries, err := os.ReadDir(parentDir)
	if err != nil {
		t.Fatalf("ReadDir(parentDir): %v", err)
	}
	if len(parentEntries) != 1 || parentEntries[0].Name() != "packstore" {
		t.Fatalf("unexpected entries in parentDir: %v", parentEntries)
	}

	storeEntries, err := os.ReadDir(storeDir)
	if err != nil {
		t.Fatalf("ReadDir(storeDir): %v", err)
	}
	if len(storeEntries) != NumShards {
		t.Fatalf("storeDir has %d entries, want %d", len(storeEntries), NumShards)
	}
}

func TestOverwriteReplacement(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	uid := uint32(777)
	versions := []int{4096, 12345, 262144, 5000}
	for i, sz := range versions {
		body := makePayloadBody(sz, byte(i+40))
		if err := s.PutFile(uid, []byte(fmt.Sprintf("v%d.dat", i)), body); err != nil {
			t.Fatalf("PutFile v%d: %v", i, err)
		}
		got, err := s.GetFile(uid, nil)
		if err != nil {
			t.Fatalf("GetFile v%d: %v", i, err)
		}
		verifyPayload(t, got, body)
	}
}

func TestConcurrencyStress(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Pre-populate a set of shared IDs so readers immediately exercise concurrent reads/overwrites.
	for uid := uint32(1); uid <= 32; uid++ {
		body := makePayloadBody(4096+int(uid)*64, byte(uid))
		if err := s.PutFile(uid, []byte("init.bin"), body); err != nil {
			t.Fatalf("seed PutFile(%d): %v", uid, err)
		}
	}

	const numGoroutines = 200
	const opsPerGoroutine = 20

	var wg sync.WaitGroup
	errCh := make(chan error, numGoroutines)

	for g := 0; g < numGoroutines; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			buf := AcquireIOBuf()
			defer ReleaseIOBuf(buf)

			for op := 0; op < opsPerGoroutine; op++ {
				// Mix overlapping IDs (1..32) and disjoint IDs (1000+gid).
				var uid uint32
				if op%2 == 0 {
					uid = uint32((gid+op)%32 + 1)
				} else {
					uid = uint32(1000 + gid)
				}

				if (gid+op)%3 != 0 {
					sz := 4096 + ((gid*131 + op*97) % 16384)
					body := makePayloadBody(sz, byte(gid+op))
					if err := s.PutFile(uid, []byte("concurrent.bin"), body); err != nil {
						errCh <- fmt.Errorf("PutFile(uid=%d): %w", uid, err)
						return
					}
				}

				got, err := s.GetFile(uid, buf)
				if errors.Is(err, ErrFileNotFound) {
					continue
				}
				if err != nil {
					errCh <- fmt.Errorf("GetFile(uid=%d): %w", uid, err)
					return
				}
				if len(got) < MinPayloadLen || len(got) > MaxPayloadLen {
					errCh <- fmt.Errorf("GetFile(uid=%d): bad len %d", uid, len(got))
					return
				}
				bodyLen := len(got) - SHA256HexLen
				sum := sha256.Sum256(got[:bodyLen])
				var wantHex [SHA256HexLen]byte
				hex.Encode(wantHex[:], sum[:])
				if !bytes.Equal(got[bodyLen:], wantHex[:]) {
					errCh <- fmt.Errorf("GetFile(uid=%d): sha256 mismatch (len=%d)", uid, len(got))
					return
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestRestartReplayAndTornTailRecovery(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Shard 1 (uid 1, 17): put uid=1, overwrite uid=1, then we will append trailing garbage bytes.
	uid1 := uint32(1)
	body1v1 := makePayloadBody(4096, 1)
	body1v2 := makePayloadBody(8192, 2)
	if err := s.PutFile(uid1, []byte("first.bin"), body1v1); err != nil {
		t.Fatalf("PutFile uid1 v1: %v", err)
	}
	if err := s.PutFile(uid1, []byte("second.bin"), body1v2); err != nil {
		t.Fatalf("PutFile uid1 v2: %v", err)
	}

	// Shard 2 (uid 2): put v1, then put v2 whose body we will corrupt to simulate a torn tail write.
	uid2 := uint32(2)
	body2v1 := makePayloadBody(5000, 3)
	body2v2 := makePayloadBody(6000, 4)
	if err := s.PutFile(uid2, []byte("u2_v1.bin"), body2v1); err != nil {
		t.Fatalf("PutFile uid2 v1: %v", err)
	}
	shard2SizeBeforeV2 := s.shards[2].nextOff.Load()
	if err := s.PutFile(uid2, []byte("u2_v2.bin"), body2v2); err != nil {
		t.Fatalf("PutFile uid2 v2: %v", err)
	}

	// Shard 3 (uid 3): intact single file.
	uid3 := uint32(3)
	body3 := makePayloadBody(4097, 5)
	if err := s.PutFile(uid3, []byte("u3.bin"), body3); err != nil {
		t.Fatalf("PutFile uid3: %v", err)
	}

	shard1ValidSize := s.shards[1].nextOff.Load()

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Append partial/corrupt bytes to shard 1 pack file.
	shard1Path := filepath.Join(dir, "files_01.pack")
	f1, err := os.OpenFile(shard1Path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open shard1: %v", err)
	}
	if _, err := f1.Write([]byte("BMF1partial_corrupt_tail_data")); err != nil {
		_ = f1.Close()
		t.Fatalf("append shard1: %v", err)
	}
	_ = f1.Close()

	// Corrupt a byte inside the body of the final record (v2) in shard 2 to simulate a torn write.
	shard2Path := filepath.Join(dir, "files_02.pack")
	f2, err := os.OpenFile(shard2Path, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open shard2: %v", err)
	}
	corruptOff := shard2SizeBeforeV2 + 64 // well inside v2 body
	var oneByte [1]byte
	if _, err := f2.ReadAt(oneByte[:], corruptOff); err != nil {
		_ = f2.Close()
		t.Fatalf("read shard2: %v", err)
	}
	oneByte[0] ^= 0xFF
	if _, err := f2.WriteAt(oneByte[:], corruptOff); err != nil {
		_ = f2.Close()
		t.Fatalf("corrupt shard2: %v", err)
	}
	_ = f2.Close()

	// Reopen and verify recovery.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	defer s2.Close()

	// Shard 1 should recover latest overwrite (body1v2) and truncate trailing garbage.
	got1, err := s2.GetFile(uid1, nil)
	if err != nil {
		t.Fatalf("GetFile(uid1) after replay: %v", err)
	}
	verifyPayload(t, got1, body1v2)
	info1, err := os.Stat(shard1Path)
	if err != nil {
		t.Fatalf("stat shard1: %v", err)
	}
	if info1.Size() != shard1ValidSize {
		t.Fatalf("shard1 size after truncation = %d, want %d", info1.Size(), shard1ValidSize)
	}

	// Shard 2 should roll back torn v2 to intact v1 and truncate to shard2SizeBeforeV2.
	got2, err := s2.GetFile(uid2, nil)
	if err != nil {
		t.Fatalf("GetFile(uid2) after replay: %v", err)
	}
	verifyPayload(t, got2, body2v1)
	info2, err := os.Stat(shard2Path)
	if err != nil {
		t.Fatalf("stat shard2: %v", err)
	}
	if info2.Size() != shard2SizeBeforeV2 {
		t.Fatalf("shard2 size after truncation = %d, want %d", info2.Size(), shard2SizeBeforeV2)
	}

	// Shard 3 should be completely intact.
	got3, err := s2.GetFile(uid3, nil)
	if err != nil {
		t.Fatalf("GetFile(uid3) after replay: %v", err)
	}
	verifyPayload(t, got3, body3)

	// New writes after replay must work cleanly on truncated shards.
	bodyNew := makePayloadBody(4096, 99)
	if err := s2.PutFile(uid2, []byte("after_recovery.bin"), bodyNew); err != nil {
		t.Fatalf("PutFile after recovery: %v", err)
	}
	gotNew, err := s2.GetFile(uid2, nil)
	if err != nil {
		t.Fatalf("GetFile after recovery: %v", err)
	}
	verifyPayload(t, gotNew, bodyNew)
}

func TestFlushAndClose(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	for uid := uint32(1); uid <= 20; uid++ {
		if err := s.PutFile(uid, []byte("f.bin"), makePayloadBody(4096, byte(uid))); err != nil {
			t.Fatalf("PutFile(%d): %v", uid, err)
		}
	}

	if err := s.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// All files should be gone and all 16 shard files truncated to 0.
	for uid := uint32(1); uid <= 20; uid++ {
		if s.HasFile(uid) {
			t.Fatalf("HasFile(%d) = true after Flush", uid)
		}
		if _, err := s.GetFile(uid, nil); !errors.Is(err, ErrFileNotFound) {
			t.Fatalf("GetFile(%d) after Flush err = %v, want ErrFileNotFound", uid, err)
		}
	}
	for i := 0; i < NumShards; i++ {
		info, err := os.Stat(filepath.Join(dir, fmt.Sprintf("files_%02d.pack", i)))
		if err != nil {
			t.Fatalf("stat shard %d: %v", i, err)
		}
		if info.Size() != 0 {
			t.Fatalf("shard %d size = %d after Flush, want 0", i, info.Size())
		}
	}

	// Subsequent PutFile / GetFile after Flush must work cleanly.
	body := makePayloadBody(4096, 55)
	if err := s.PutFile(10, []byte("post_flush.bin"), body); err != nil {
		t.Fatalf("PutFile post-Flush: %v", err)
	}
	got, err := s.GetFile(10, nil)
	if err != nil {
		t.Fatalf("GetFile post-Flush: %v", err)
	}
	verifyPayload(t, got, body)

	// Close and verify operations return ErrStoreClosed.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := s.PutFile(10, []byte("x.bin"), body); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("PutFile after Close err = %v, want ErrStoreClosed", err)
	}
	if _, err := s.GetFile(10, nil); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("GetFile after Close err = %v, want ErrStoreClosed", err)
	}
	if err := s.Flush(); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("Flush after Close err = %v, want ErrStoreClosed", err)
	}
	if err := s.Sync(); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("Sync after Close err = %v, want ErrStoreClosed", err)
	}
}
