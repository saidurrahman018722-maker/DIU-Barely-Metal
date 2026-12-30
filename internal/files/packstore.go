package files

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"barelymetal/internal/validate"
)

// Store layout and framing constants.
const (
	NumShards     = 16 // files_00.pack .. files_15.pack
	SHA256HexLen  = 64
	MinPayloadLen = validate.MinFileBytes + SHA256HexLen // 4160
	MaxPayloadLen = validate.MaxFileBytes + SHA256HexLen // 262208
	IOBufSize     = 264 * 1024                           // large enough for max record frame (262496 bytes)
)

const (
	recordMagic         uint32 = 0x424D4631 // "BMF1"
	recordHeaderSize           = 16
	recordAlign                = 16
	alignShift                 = 4
	writebackChunkBytes int64  = 4 * 1024 * 1024 // 4 MiB per shard

	// Lock-free uint64 index bit-packing layout:
	//   bits [0..18]  (19 bits): payloadLen (4160..262208 < 2^19)
	//   bits [19..22] ( 4 bits): shardID (0..15)
	//   bits [23..63] (41 bits): payloadOff >> 4 (16-byte aligned, up to 32 TiB/shard)
	payloadLenBits = 19
	payloadLenMask = (1 << payloadLenBits) - 1
	shardShift     = 19
	shardMask      = 0xF
	offsetShift    = 23
)

// Sentinel errors returned by PackStore operations.
var (
	ErrInvalidUserID   = errors.New("files: invalid user id")
	ErrInvalidFileName = errors.New("files: invalid file name")
	ErrFileTooSmall    = errors.New("files: file too small")
	ErrFileTooLarge    = errors.New("files: file too large")
	ErrFileNotFound    = errors.New("files: file not found")
	ErrBufferTooSmall  = errors.New("files: buffer too small")
	ErrStoreClosed     = errors.New("files: store closed")
)

var ioBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, IOBufSize)
		return &b
	},
}

// AcquireIOBuf returns a pooled byte slice of length and capacity IOBufSize.
func AcquireIOBuf() []byte {
	bp := ioBufPool.Get().(*[]byte)
	return (*bp)[:IOBufSize]
}

// ReleaseIOBuf returns a slice acquired from AcquireIOBuf to the pool.
// Slices with capacity smaller than IOBufSize are discarded.
func ReleaseIOBuf(b []byte) {
	if cap(b) < IOBufSize {
		return
	}
	b = b[:IOBufSize]
	ioBufPool.Put(&b)
}

type packShard struct {
	file         *os.File
	nextOff      atomic.Int64
	writebackOff atomic.Int64
}

// PackStore is a 16-shard append-only packed binary file store with a lock-free
// pointer-free uint64 index covering user IDs 1..1,000,000.
type PackStore struct {
	dir    string
	shards [NumShards]packShard
	index  []uint64 // length validate.MaxUserID + 1 (noscan slice)
	opMu   sync.RWMutex
	closed atomic.Bool
}

// Open initializes or reopens a PackStore in dir, creating dir and all 16 shard
// pack files (files_00.pack..files_15.pack) if needed and replaying existing
// records to rebuild the in-memory index and truncate any corrupt trailing frame.
func Open(dir string) (*PackStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	s := &PackStore{
		dir:   dir,
		index: make([]uint64, validate.MaxUserID+1),
	}

	for i := 0; i < NumShards; i++ {
		path := filepath.Join(dir, fmt.Sprintf("files_%02d.pack", i))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = s.shards[j].file.Close()
				s.shards[j].file = nil
			}
			return nil, err
		}
		s.shards[i].file = f
	}

	if err := s.replay(); err != nil {
		for i := 0; i < NumShards; i++ {
			if s.shards[i].file != nil {
				_ = s.shards[i].file.Close()
				s.shards[i].file = nil
			}
		}
		return nil, err
	}

	return s, nil
}

// packEntry encodes (shardID, payloadOff, payloadLen) into a non-zero uint64.
// payloadOff must be 16-byte aligned and payloadLen must be in [MinPayloadLen, MaxPayloadLen].
func packEntry(shardID uint8, payloadOff int64, payloadLen int) uint64 {
	return uint64(payloadLen&payloadLenMask) |
		(uint64(shardID&shardMask) << shardShift) |
		(uint64(payloadOff>>alignShift) << offsetShift)
}

// unpackEntry decodes a packed uint64 index entry into (shardID, payloadOff, payloadLen).
func unpackEntry(entry uint64) (shardID uint8, payloadOff int64, payloadLen int) {
	payloadLen = int(entry & payloadLenMask)
	shardID = uint8((entry >> shardShift) & shardMask)
	payloadOff = int64((entry >> offsetShift) << alignShift)
	return shardID, payloadOff, payloadLen
}

// alignPad returns the number of zero padding bytes (0..15) needed to round n
// up to a multiple of 16.
func alignPad(n int) int {
	return (recordAlign - (n & (recordAlign - 1))) & (recordAlign - 1)
}

func isLowerHex(b []byte) bool {
	for i := 0; i < len(b); i++ {
		c := b[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *PackStore) replay() error {
	for i := 0; i < NumShards; i++ {
		if err := s.replayShard(uint8(i)); err != nil {
			return err
		}
	}
	return nil
}

func (s *PackStore) replayShard(shardID uint8) error {
	shard := &s.shards[shardID]
	f := shard.file

	info, err := f.Stat()
	if err != nil {
		return err
	}
	fileSize := info.Size()
	if fileSize == 0 {
		shard.nextOff.Store(0)
		shard.writebackOff.Store(0)
		return nil
	}

	var (
		hdr                 [recordHeaderSize]byte
		hexTail             [SHA256HexLen]byte
		off                 int64
		validEndOff         int64
		lastValidOff        int64 = -1
		lastValidPayloadOff int64
		lastValidPayloadLen int
		lastValidUserID     uint32
		lastValidPrevEntry  uint64
	)

	for off+recordHeaderSize <= fileSize {
		n, err := f.ReadAt(hdr[:], off)
		if err != nil && (err != io.EOF || n != recordHeaderSize) {
			return err
		}
		if n != recordHeaderSize {
			break
		}

		magic := binary.LittleEndian.Uint32(hdr[0:4])
		if magic != recordMagic {
			break
		}
		userID := binary.LittleEndian.Uint32(hdr[4:8])
		if uint64(userID) < validate.MinUserID || uint64(userID) > validate.MaxUserID {
			break
		}
		if uint8(userID&(NumShards-1)) != shardID {
			break
		}
		payloadLen := int(binary.LittleEndian.Uint32(hdr[8:12]))
		if payloadLen < MinPayloadLen || payloadLen > MaxPayloadLen {
			break
		}
		nameLen := int(binary.LittleEndian.Uint16(hdr[12:14]))
		if nameLen < 1 || nameLen > validate.MaxFileNameBytes {
			break
		}
		namePadLen := int(binary.LittleEndian.Uint16(hdr[14:16]))
		if namePadLen >= recordAlign || (recordHeaderSize+nameLen+namePadLen)%recordAlign != 0 {
			break
		}

		payloadRelOff := int64(recordHeaderSize + nameLen + namePadLen)
		tailPadLen := alignPad(payloadLen)
		totalRecSize := payloadRelOff + int64(payloadLen) + int64(tailPadLen)
		if off+totalRecSize > fileSize {
			break
		}

		payloadOff := off + payloadRelOff
		hexOff := payloadOff + int64(payloadLen) - SHA256HexLen
		hn, err := f.ReadAt(hexTail[:], hexOff)
		if err != nil && (err != io.EOF || hn != SHA256HexLen) {
			return err
		}
		if hn != SHA256HexLen || !isLowerHex(hexTail[:]) {
			break
		}

		lastValidOff = off
		lastValidPayloadOff = payloadOff
		lastValidPayloadLen = payloadLen
		lastValidUserID = userID
		lastValidPrevEntry = atomic.LoadUint64(&s.index[userID])

		atomic.StoreUint64(&s.index[userID], packEntry(shardID, payloadOff, payloadLen))
		off += totalRecSize
		validEndOff = off
	}

	// Verify full SHA-256 on the final valid record to catch torn writes at the tail.
	if lastValidOff >= 0 {
		bp := ioBufPool.Get().(*[]byte)
		payload := (*bp)[:lastValidPayloadLen]
		n, err := f.ReadAt(payload, lastValidPayloadOff)
		if err != nil && (err != io.EOF || n != lastValidPayloadLen) {
			ioBufPool.Put(bp)
			return err
		}
		corrupt := n != lastValidPayloadLen
		if !corrupt {
			bodyLen := lastValidPayloadLen - SHA256HexLen
			sum := sha256.Sum256(payload[:bodyLen])
			var expectedHex [SHA256HexLen]byte
			hex.Encode(expectedHex[:], sum[:])
			for i := 0; i < SHA256HexLen; i++ {
				if payload[bodyLen+i] != expectedHex[i] {
					corrupt = true
					break
				}
			}
		}
		ioBufPool.Put(bp)

		if corrupt {
			atomic.StoreUint64(&s.index[lastValidUserID], lastValidPrevEntry)
			validEndOff = lastValidOff
		}
	}

	if validEndOff != fileSize {
		if err := f.Truncate(validEndOff); err != nil {
			return err
		}
	}

	shard.nextOff.Store(validEndOff)
	shard.writebackOff.Store(validEndOff)
	return nil
}

// PutFile validates inputs, frames the record with a 16-byte-aligned payload
// containing body immediately followed by its 64-byte lowercase hex SHA-256
// digest, appends it to the user's shard file, and atomically publishes the
// index entry only after WriteAt succeeds.
// fileName is stored strictly as opaque metadata and never used as a file path.
func (s *PackStore) PutFile(userID uint32, fileName []byte, body []byte) error {
	if uint64(userID) < validate.MinUserID || uint64(userID) > validate.MaxUserID {
		return ErrInvalidUserID
	}
	if !validate.ValidateFileName(fileName) {
		return ErrInvalidFileName
	}
	if len(body) < validate.MinFileBytes {
		return ErrFileTooSmall
	}
	if len(body) > validate.MaxFileBytes {
		return ErrFileTooLarge
	}

	s.opMu.RLock()
	defer s.opMu.RUnlock()

	if s.closed.Load() {
		return ErrStoreClosed
	}

	nameLen := len(fileName)
	namePadLen := alignPad(nameLen)
	payloadRelOff := recordHeaderSize + nameLen + namePadLen
	payloadLen := len(body) + SHA256HexLen
	tailPadLen := alignPad(payloadLen)
	totalRecSize := payloadRelOff + payloadLen + tailPadLen

	bp := ioBufPool.Get().(*[]byte)
	defer ioBufPool.Put(bp)
	frame := (*bp)[:totalRecSize]

	binary.LittleEndian.PutUint32(frame[0:4], recordMagic)
	binary.LittleEndian.PutUint32(frame[4:8], userID)
	binary.LittleEndian.PutUint32(frame[8:12], uint32(payloadLen))
	binary.LittleEndian.PutUint16(frame[12:14], uint16(nameLen))
	binary.LittleEndian.PutUint16(frame[14:16], uint16(namePadLen))

	copy(frame[recordHeaderSize:recordHeaderSize+nameLen], fileName)
	if namePadLen > 0 {
		clear(frame[recordHeaderSize+nameLen : payloadRelOff])
	}

	copy(frame[payloadRelOff:payloadRelOff+len(body)], body)
	sum := sha256.Sum256(body)
	hex.Encode(frame[payloadRelOff+len(body):payloadRelOff+payloadLen], sum[:])

	if tailPadLen > 0 {
		clear(frame[payloadRelOff+payloadLen : totalRecSize])
	}

	shardID := uint8(userID & (NumShards - 1))
	shard := &s.shards[shardID]
	endOff := shard.nextOff.Add(int64(totalRecSize))
	recordStart := endOff - int64(totalRecSize)

	n, err := shard.file.WriteAt(frame, recordStart)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}

	payloadOff := recordStart + int64(payloadRelOff)
	atomic.StoreUint64(&s.index[userID], packEntry(shardID, payloadOff, payloadLen))

	s.maybeTriggerWriteback(shard, endOff)
	return nil
}

func (s *PackStore) maybeTriggerWriteback(shard *packShard, currentEnd int64) {
	prev := shard.writebackOff.Load()
	if currentEnd-prev < writebackChunkBytes {
		return
	}
	if shard.writebackOff.CompareAndSwap(prev, currentEnd) {
		triggerAsyncWriteback(shard.file, prev, currentEnd-prev)
	}
}

// GetFile reads the stored file payload for userID, returning exact
// [original_bytes][64 lowercase hex sha256(original_bytes)] with no separator
// or trailing newline.
//
// Buffer reuse contract: if cap(dst) >= payloadLen, GetFile reuses dst[:payloadLen]
// with zero allocations; if cap(dst) < payloadLen (including nil), GetFile
// allocates make([]byte, payloadLen) so callers passing nil work safely.
func (s *PackStore) GetFile(userID uint32, dst []byte) ([]byte, error) {
	if uint64(userID) < validate.MinUserID || uint64(userID) > validate.MaxUserID {
		return nil, ErrInvalidUserID
	}

	s.opMu.RLock()
	defer s.opMu.RUnlock()

	if s.closed.Load() {
		return nil, ErrStoreClosed
	}

	entry := atomic.LoadUint64(&s.index[userID])
	if entry == 0 {
		return nil, ErrFileNotFound
	}

	shardID, payloadOff, payloadLen := unpackEntry(entry)

	var out []byte
	if cap(dst) >= payloadLen {
		out = dst[:payloadLen]
	} else {
		out = make([]byte, payloadLen)
	}

	n, err := s.shards[shardID].file.ReadAt(out, payloadOff)
	if err != nil && (err != io.EOF || n != payloadLen) {
		return nil, err
	}
	if n != payloadLen {
		return nil, io.ErrUnexpectedEOF
	}
	return out, nil
}

// HasFile reports whether userID currently has a file stored.
func (s *PackStore) HasFile(userID uint32) bool {
	if uint64(userID) < validate.MinUserID || uint64(userID) > validate.MaxUserID {
		return false
	}
	if s.closed.Load() {
		return false
	}
	return atomic.LoadUint64(&s.index[userID]) != 0
}

// FilePayloadLen returns the stored payload length (len(body) + 64) for userID
// and true if a file exists, or (0, false) otherwise.
func (s *PackStore) FilePayloadLen(userID uint32) (int, bool) {
	if uint64(userID) < validate.MinUserID || uint64(userID) > validate.MaxUserID {
		return 0, false
	}
	if s.closed.Load() {
		return 0, false
	}
	entry := atomic.LoadUint64(&s.index[userID])
	if entry == 0 {
		return 0, false
	}
	_, _, payloadLen := unpackEntry(entry)
	return payloadLen, true
}

// Flush removes all stored files, zeroing the in-memory index, truncating all
// 16 shard pack files to 0 bytes, and resetting shard offsets to 0.
func (s *PackStore) Flush() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if s.closed.Load() {
		return ErrStoreClosed
	}

	for i := range s.index {
		atomic.StoreUint64(&s.index[i], 0)
	}

	var firstErr error
	for i := 0; i < NumShards; i++ {
		shard := &s.shards[i]
		if err := shard.file.Truncate(0); err != nil && firstErr == nil {
			firstErr = err
		}
		shard.nextOff.Store(0)
		shard.writebackOff.Store(0)
	}
	return firstErr
}

// Sync fsyncs all 16 shard pack files to stable storage.
func (s *PackStore) Sync() error {
	s.opMu.RLock()
	defer s.opMu.RUnlock()

	if s.closed.Load() {
		return ErrStoreClosed
	}

	var firstErr error
	for i := 0; i < NumShards; i++ {
		if err := s.shards[i].file.Sync(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Close marks the store closed, syncs and closes all 16 shard pack files.
// Calling Close more than once is a no-op returning nil.
func (s *PackStore) Close() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if s.closed.Swap(true) {
		return nil
	}

	var firstErr error
	for i := 0; i < NumShards; i++ {
		f := s.shards[i].file
		if f == nil {
			continue
		}
		if err := f.Sync(); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.shards[i].file = nil
	}
	return firstErr
}
