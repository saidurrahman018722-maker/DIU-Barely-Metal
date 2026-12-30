package store

import (
	"bufio"
	"encoding/binary"
	"hash/crc32"
	"io"
	"sync"

	"barelymetal/internal/model"
)

const (
	walFileName      = "users.wal"
	walMagic         = uint32(0x424D5531) // "BMU1"
	walHeaderSize    = 12
	walMinPayloadLen = 36
	walMaxPayloadLen = 8192
	walWriteChCap    = 512
	walMaxBatch      = 256
	walReplayBufSize = 1 << 20 // 1 MiB
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

type insertReq struct {
	u       *model.UserRaw
	fnv     uint64
	payload []byte
	done    chan error
}

type flushReq struct {
	done chan error
}

var insertReqPool = sync.Pool{
	New: func() any {
		return &insertReq{
			payload: make([]byte, 0, 512),
			done:    make(chan error, 1),
		}
	},
}

func acquireInsertReq() *insertReq {
	return insertReqPool.Get().(*insertReq)
}

func releaseInsertReq(r *insertReq) {
	r.u = nil
	r.fnv = 0
	r.payload = r.payload[:0]
	insertReqPool.Put(r)
}

// packWalOffset packs payloadOff and payloadLen into a non-zero uint64.
// Since payloadOff >= 12 and payloadLen >= 62, valid entries are never 0.
func packWalOffset(payloadOff int64, payloadLen uint32) uint64 {
	return (uint64(payloadOff) << 16) | uint64(payloadLen)
}

func unpackWalOffset(packed uint64) (payloadOff int64, payloadLen int) {
	return int64(packed >> 16), int(packed & 0xFFFF)
}

// InsertUser validates uniqueness, persists u durably via group-committed WAL
// (WriteAt + fdatasync), and commits u into in-memory columnar storage.
func (s *Store) InsertUser(u *model.UserRaw) error {
	if u == nil || u.ID == 0 || int(u.ID) > MaxUsers {
		return ErrInvalidID
	}
	if s.closed.Load() {
		return ErrStoreClosed
	}

	req := acquireInsertReq()
	req.u = u
	req.fnv = model.FNV1a64Canonical(u)
	req.payload = model.EncodeBinary(req.payload[:0], u)

	select {
	case s.writeCh <- req:
	case <-s.stopCh:
		releaseInsertReq(req)
		return ErrStoreClosed
	}

	select {
	case err := <-req.done:
		releaseInsertReq(req)
		return err
	case <-s.writerDone:
		select {
		case err := <-req.done:
			releaseInsertReq(req)
			return err
		default:
			return ErrStoreClosed
		}
	}
}

// writerLoop is the single-writer group-commit coordinator goroutine.
func (s *Store) writerLoop() {
	defer close(s.writerDone)

	batch := make([]*insertReq, 0, walMaxBatch)
	accepted := make([]*insertReq, 0, walMaxBatch)
	payloadOffs := make([]int64, 0, walMaxBatch)
	batchBuf := make([]byte, 0, 64*1024)

	// Reusable scratch sets for intra-batch duplicate detection (used only when len(batch) > 1).
	batchIDs := make(map[uint32]struct{}, walMaxBatch)
	batchUsers := make(map[string]struct{}, walMaxBatch)
	batchEmails := make(map[string]struct{}, walMaxBatch)
	batchRefs := make(map[uint64]struct{}, walMaxBatch)
	var emailLowerBuf [128]byte

	for {
		select {
		case first := <-s.writeCh:
			batch = batch[:0]
			batch = append(batch, first)
			for len(batch) < walMaxBatch {
				select {
				case r := <-s.writeCh:
					batch = append(batch, r)
				default:
					goto drained
				}
			}
		drained:
			accepted = accepted[:0]
			payloadOffs = payloadOffs[:0]
			multi := len(batch) > 1
			if multi {
				clear(batchIDs)
				clear(batchUsers)
				clear(batchEmails)
				clear(batchRefs)
			}

			curCount := int(s.count.Load())

			// Phase A: uniqueness & capacity checks (including intra-batch duplicates).
			for _, req := range batch {
				u := req.u
				if u.ID == 0 || int(u.ID) > MaxUsers {
					req.done <- ErrInvalidID
					continue
				}
				if s.idToSlot[u.ID] != AbsentSlot {
					req.done <- ErrDuplicate
					continue
				}
				refPacked := packReferralCode([]byte(u.ReferralCode))
				if s.hasUsernameUnlocked(u.Username) ||
					s.hasEmailUnlocked(u.Email) ||
					s.hasReferralUnlocked(refPacked) {
					req.done <- ErrDuplicate
					continue
				}

				if multi {
					if _, dup := batchIDs[u.ID]; dup {
						req.done <- ErrDuplicate
						continue
					}
					if _, dup := batchUsers[u.Username]; dup {
						req.done <- ErrDuplicate
						continue
					}
					var emailKey string
					if EmailUniqueCaseInsensitive {
						emailKey = string(lowerASCIIInto(emailLowerBuf[:0], []byte(u.Email)))
					} else {
						emailKey = u.Email
					}
					if _, dup := batchEmails[emailKey]; dup {
						req.done <- ErrDuplicate
						continue
					}
					if _, dup := batchRefs[refPacked]; dup {
						req.done <- ErrDuplicate
						continue
					}
					if curCount+len(accepted) >= MaxUsers {
						req.done <- ErrStoreFull
						continue
					}
					batchIDs[u.ID] = struct{}{}
					batchUsers[u.Username] = struct{}{}
					batchEmails[emailKey] = struct{}{}
					batchRefs[refPacked] = struct{}{}
				} else if curCount+len(accepted) >= MaxUsers {
					req.done <- ErrStoreFull
					continue
				}

				accepted = append(accepted, req)
			}

			if len(accepted) == 0 {
				continue
			}

			// Phase B: disk durability WITHOUT holding s.mu so readers never stall.
			batchBuf = batchBuf[:0]
			curOff := s.walOff
			for _, req := range accepted {
				payloadOffs = append(payloadOffs, curOff+walHeaderSize)
				pLen := uint32(len(req.payload))
				crc := crc32.Checksum(req.payload, crc32cTable)
				var hdr [walHeaderSize]byte
				binary.LittleEndian.PutUint32(hdr[0:4], walMagic)
				binary.LittleEndian.PutUint32(hdr[4:8], pLen)
				binary.LittleEndian.PutUint32(hdr[8:12], crc)
				batchBuf = append(batchBuf, hdr[:]...)
				batchBuf = append(batchBuf, req.payload...)
				curOff += int64(walHeaderSize) + int64(pLen)
			}

			n, err := s.walFile.WriteAt(batchBuf, s.walOff)
			if err == nil && n != len(batchBuf) {
				err = io.ErrShortWrite
			}
			if err == nil {
				err = fdatasyncFile(s.walFile)
			}
			if err != nil {
				_ = s.walFile.Truncate(s.walOff)
				for _, req := range accepted {
					req.done <- err
				}
				continue
			}

			// Phase C: brief write lock to commit all accepted rows into memory.
			s.mu.Lock()
			for i, req := range accepted {
				s.commitUserLocked(req.u, req.fnv, payloadOffs[i], uint32(len(req.payload)))
			}
			s.walOff = curOff
			s.indexesDirty.Store(true)
			s.mu.Unlock()

			// Phase D: notify callers strictly AFTER fdatasync + memory commit.
			for _, req := range accepted {
				req.done <- nil
			}

		case fReq := <-s.flushCh:
			fReq.done <- s.doFlush()

		case <-s.stopCh:
			// Drain any queued requests so callers never block forever.
			for {
				select {
				case req := <-s.writeCh:
					req.done <- ErrStoreClosed
				case fReq := <-s.flushCh:
					fReq.done <- ErrStoreClosed
				default:
					return
				}
			}
		}
	}
}

// replayWAL streams <dir>/users.wal from offset 0, validates every frame's magic,
// length, CRC32C, and binary payload, populates committed structures in exact WAL
// physical order, and cleanly truncates any torn/corrupt trailing bytes.
func (s *Store) replayWAL() error {
	if _, err := s.walFile.Seek(0, io.SeekStart); err != nil {
		return err
	}

	br := bufio.NewReaderSize(s.walFile, walReplayBufSize)
	var hdr [walHeaderSize]byte
	var payloadBuf [walMaxPayloadLen]byte
	var u model.UserRaw
	var validEndOff int64

	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			break
		}
		magic := binary.LittleEndian.Uint32(hdr[0:4])
		pLen := binary.LittleEndian.Uint32(hdr[4:8])
		wantCRC := binary.LittleEndian.Uint32(hdr[8:12])
		if magic != walMagic || pLen < walMinPayloadLen || pLen > walMaxPayloadLen {
			break
		}

		payload := payloadBuf[:pLen]
		if _, err := io.ReadFull(br, payload); err != nil {
			break
		}
		if crc32.Checksum(payload, crc32cTable) != wantCRC {
			break
		}

		u = model.UserRaw{}
		if err := model.DecodeBinary(payload, &u); err != nil {
			break
		}
		if u.ID == 0 || int(u.ID) > MaxUsers || s.idToSlot[u.ID] != AbsentSlot {
			break
		}

		payloadOff := validEndOff + walHeaderSize
		fnv := model.FNV1a64Canonical(&u)
		s.commitUserLocked(&u, fnv, payloadOff, pLen)
		validEndOff += int64(walHeaderSize) + int64(pLen)
	}

	st, err := s.walFile.Stat()
	if err != nil {
		return err
	}
	if st.Size() != validEndOff {
		if err := s.walFile.Truncate(validEndOff); err != nil {
			return err
		}
		if err := fdatasyncFile(s.walFile); err != nil {
			return err
		}
	}
	s.walOff = validEndOff
	return nil
}

// ForEachUserRecord streams committed WAL records sequentially with a 1 MiB
// buffered reader, invoking fn(id, binPayload) for each record.
// Note: binPayload is reused across calls; callers must copy if retaining bytes.
func (s *Store) ForEachUserRecord(fn func(id uint32, binPayload []byte) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed.Load() || s.walFile == nil {
		return ErrStoreClosed
	}
	limit := s.walOff
	if limit == 0 {
		return nil
	}

	sr := io.NewSectionReader(s.walFile, 0, limit)
	br := bufio.NewReaderSize(sr, walReplayBufSize)
	var hdr [walHeaderSize]byte
	var payloadBuf [walMaxPayloadLen]byte

	for {
		_, err := io.ReadFull(br, hdr[:])
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		magic := binary.LittleEndian.Uint32(hdr[0:4])
		pLen := binary.LittleEndian.Uint32(hdr[4:8])
		wantCRC := binary.LittleEndian.Uint32(hdr[8:12])
		if magic != walMagic || pLen < walMinPayloadLen || pLen > walMaxPayloadLen {
			return io.ErrUnexpectedEOF
		}

		payload := payloadBuf[:pLen]
		if _, err := io.ReadFull(br, payload); err != nil {
			return err
		}
		if crc32.Checksum(payload, crc32cTable) != wantCRC {
			return io.ErrUnexpectedEOF
		}

		id := binary.LittleEndian.Uint32(payload[0:4])
		if err := fn(id, payload); err != nil {
			return err
		}
	}
}
