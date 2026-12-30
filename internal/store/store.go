package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"barelymetal/internal/mathx"
	"barelymetal/internal/model"
	"barelymetal/internal/validate"
)

const (
	AbsentSlot                 uint32 = 0xFFFFFFFF
	MaxUsers                          = int(validate.MaxUserID) // 1_000_000
	EmailUniqueCaseInsensitive        = true                    // GOLDEN-SERVER SYNC

	initialUniqueTableCap = 1024
)

var (
	ErrDuplicate    = errors.New("store: duplicate unique key")
	ErrNotFound     = errors.New("store: user not found")
	ErrInvalidRange = errors.New("store: invalid range")
	ErrInvalidID    = errors.New("store: invalid user id")
	ErrStoreClosed  = errors.New("store: store is closed")
	ErrStoreFull    = errors.New("store: store capacity reached")
)

// Store is the durable, pointer-free columnar user store with CRC32C group-commit WAL.
type Store struct {
	count atomic.Uint32

	idToSlot      []uint32 // len MaxUsers+1, AbsentSlot == absent
	slotToID      []uint32 // len N, cap MaxUsers (0-indexed insertion order)
	idToWalOffset []uint64 // len MaxUsers+1, 0 == absent, else (payloadOff<<16)|payloadLen
	fnvHash       []uint64 // len MaxUsers+1
	prefixSum     []mathx.Int192 // len N+1, prefixSum[0] == Int192{}

	age             []uint8        // len MaxUsers+1
	signupEpoch     []uint32       // len MaxUsers+1
	lastActiveEpoch []uint32       // len MaxUsers+1
	balance         []mathx.Int128 // len MaxUsers+1
	deviceType      []uint8        // len MaxUsers+1
	accountStatus   []uint8        // len MaxUsers+1

	country  []uint16 // len MaxUsers+1
	currency []uint16 // len MaxUsers+1
	language []uint16 // len MaxUsers+1
	timezone []uint16 // len MaxUsers+1

	cityRaw       []uint32 // len MaxUsers+1
	cityCI        []uint32 // len MaxUsers+1
	occupationRaw []uint32 // len MaxUsers+1
	occupationCI  []uint32 // len MaxUsers+1
	companyRaw    []uint32 // len MaxUsers+1
	companyCI     []uint32 // len MaxUsers+1

	countryDict    *StringDict
	currencyDict   *StringDict
	languageDict   *StringDict
	timezoneDict   *StringDict
	cityDict       *StringDict
	occupationDict *StringDict
	companyDict    *StringDict

	usernameBytes []byte
	usernameSpan  []uint64 // len MaxUsers+1, (off<<24)|len
	emailBytes    []byte
	emailSpan     []uint64 // len MaxUsers+1, (off<<24)|len
	fullNameBytes []byte
	fullNameSpan  []uint64 // len MaxUsers+1, (off<<24)|len

	referralPacked []uint64 // len MaxUsers+1
	websiteHash    []uint64 // len MaxUsers+1, 0 == empty website

	// Pointer-free unique lookup tables.
	usernameTable []uint32 // open-addr table storing userID (0 == empty)
	emailTable    []uint32 // open-addr table storing userID (0 == empty)
	referralMap   u64HashMap

	readIdx      atomic.Pointer[ReadIndexes]
	indexesDirty atomic.Bool
	buildMu      sync.Mutex
	mu           sync.RWMutex

	// WAL and single-writer coordinator state.
	dir        string
	walPath    string
	walFile    *os.File
	walOff     int64
	writeCh    chan *insertReq
	flushCh    chan *flushReq
	stopCh     chan struct{}
	writerDone chan struct{}
	closed     atomic.Bool
	closeOnce  sync.Once
}

// Open opens or creates the WAL in dir, replays committed records, builds initial
// read indexes, and starts the background group-commit writerLoop.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	walPath := filepath.Join(dir, walFileName)
	f, err := os.OpenFile(walPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}

	const nSlots = MaxUsers + 1
	s := &Store{
		idToSlot:        make([]uint32, nSlots),
		slotToID:        make([]uint32, 0, MaxUsers),
		idToWalOffset:   make([]uint64, nSlots),
		fnvHash:         make([]uint64, nSlots),
		prefixSum:       make([]mathx.Int192, 1, nSlots),
		age:             make([]uint8, nSlots),
		signupEpoch:     make([]uint32, nSlots),
		lastActiveEpoch: make([]uint32, nSlots),
		balance:         make([]mathx.Int128, nSlots),
		deviceType:      make([]uint8, nSlots),
		accountStatus:   make([]uint8, nSlots),
		country:         make([]uint16, nSlots),
		currency:        make([]uint16, nSlots),
		language:        make([]uint16, nSlots),
		timezone:        make([]uint16, nSlots),
		cityRaw:         make([]uint32, nSlots),
		cityCI:          make([]uint32, nSlots),
		occupationRaw:   make([]uint32, nSlots),
		occupationCI:    make([]uint32, nSlots),
		companyRaw:      make([]uint32, nSlots),
		companyCI:       make([]uint32, nSlots),
		countryDict:     NewStringDict(false),
		currencyDict:    NewStringDict(false),
		languageDict:    NewStringDict(false),
		timezoneDict:    NewStringDict(false),
		cityDict:        NewStringDict(true),
		occupationDict:  NewStringDict(true),
		companyDict:     NewStringDict(true),
		usernameSpan:    make([]uint64, nSlots),
		emailSpan:       make([]uint64, nSlots),
		fullNameSpan:    make([]uint64, nSlots),
		referralPacked:  make([]uint64, nSlots),
		websiteHash:     make([]uint64, nSlots),
		usernameTable:   make([]uint32, initialUniqueTableCap),
		emailTable:      make([]uint32, initialUniqueTableCap),
		referralMap:     newU64HashMap(initialUniqueTableCap),
		dir:             dir,
		walPath:         walPath,
		walFile:         f,
		writeCh:         make(chan *insertReq, walWriteChCap),
		flushCh:         make(chan *flushReq, 1),
		stopCh:          make(chan struct{}),
		writerDone:      make(chan struct{}),
	}

	for i := range s.idToSlot {
		s.idToSlot[i] = AbsentSlot
	}

	if err := s.replayWAL(); err != nil {
		_ = f.Close()
		return nil, err
	}

	s.readIdx.Store(s.buildReadIndexes())
	s.indexesDirty.Store(false)

	go s.writerLoop()
	return s, nil
}

// commitUserLocked writes a validated, WAL-persisted user into all in-memory
// columnar arrays, arenas, dicts, and unique tables. Caller must hold s.mu.Lock()
// (or be in single-threaded startup replayWAL).
func (s *Store) commitUserLocked(u *model.UserRaw, fnv uint64, payloadOff int64, payloadLen uint32) {
	id := u.ID
	slot := uint32(len(s.slotToID))

	s.idToSlot[id] = slot
	s.slotToID = append(s.slotToID, id)
	s.idToWalOffset[id] = packWalOffset(payloadOff, payloadLen)
	s.fnvHash[id] = fnv

	prevSum := s.prefixSum[len(s.prefixSum)-1]
	s.prefixSum = append(s.prefixSum, prevSum.AddInt128(u.Balance))

	s.age[id] = u.Age
	s.signupEpoch[id] = u.SignupEpoch
	s.lastActiveEpoch[id] = u.LastActiveEpoch
	s.balance[id] = u.Balance
	s.deviceType[id] = u.DeviceType
	s.accountStatus[id] = u.AccountStatus

	cID, _ := s.countryDict.Intern([]byte(u.CountryCode))
	s.country[id] = uint16(cID)
	curID, _ := s.currencyDict.Intern([]byte(u.CurrencyCode))
	s.currency[id] = uint16(curID)
	langID, _ := s.languageDict.Intern([]byte(u.LanguageCode))
	s.language[id] = uint16(langID)
	tzID, _ := s.timezoneDict.Intern([]byte(u.Timezone))
	s.timezone[id] = uint16(tzID)

	s.cityRaw[id], s.cityCI[id] = s.cityDict.Intern([]byte(u.City))
	s.occupationRaw[id], s.occupationCI[id] = s.occupationDict.Intern([]byte(u.Occupation))
	s.companyRaw[id], s.companyCI[id] = s.companyDict.Intern([]byte(u.Company))

	uOff := uint64(len(s.usernameBytes))
	s.usernameBytes = append(s.usernameBytes, u.Username...)
	s.usernameSpan[id] = (uOff << 24) | uint64(len(u.Username))

	eOff := uint64(len(s.emailBytes))
	s.emailBytes = append(s.emailBytes, u.Email...)
	s.emailSpan[id] = (eOff << 24) | uint64(len(u.Email))

	fOff := uint64(len(s.fullNameBytes))
	s.fullNameBytes = append(s.fullNameBytes, u.FullName...)
	s.fullNameSpan[id] = (fOff << 24) | uint64(len(u.FullName))

	refPacked := packReferralCode([]byte(u.ReferralCode))
	s.referralPacked[id] = refPacked
	s.websiteHash[id] = hashWebsite([]byte(u.Website))

	nextCount := slot + 1
	s.insertUsernameLocked(id, nextCount)
	s.insertEmailLocked(id, nextCount)
	s.referralMap.put(refPacked, id)

	s.count.Store(nextCount)
}

func (s *Store) insertUsernameLocked(id uint32, newCount uint32) {
	if int(newCount)*maxLoadFactorDen > len(s.usernameTable)*maxLoadFactorNum {
		s.growUsernameTableLocked()
	}
	b := s.usernameSlice(id)
	mask := uint64(len(s.usernameTable) - 1)
	slot := fnv64Bytes(b) & mask
	for s.usernameTable[slot] != 0 {
		slot = (slot + 1) & mask
	}
	s.usernameTable[slot] = id
}

func (s *Store) growUsernameTableLocked() {
	newCap := len(s.usernameTable) * 2
	if newCap < initialUniqueTableCap {
		newCap = initialUniqueTableCap
	}
	newTable := make([]uint32, newCap)
	mask := uint64(newCap - 1)
	for _, id := range s.usernameTable {
		if id == 0 {
			continue
		}
		slot := fnv64Bytes(s.usernameSlice(id)) & mask
		for newTable[slot] != 0 {
			slot = (slot + 1) & mask
		}
		newTable[slot] = id
	}
	s.usernameTable = newTable
}

func (s *Store) insertEmailLocked(id uint32, newCount uint32) {
	if int(newCount)*maxLoadFactorDen > len(s.emailTable)*maxLoadFactorNum {
		s.growEmailTableLocked()
	}
	b := s.emailSlice(id)
	mask := uint64(len(s.emailTable) - 1)
	slot := fnv64LowerASCII(b) & mask
	for s.emailTable[slot] != 0 {
		slot = (slot + 1) & mask
	}
	s.emailTable[slot] = id
}

func (s *Store) growEmailTableLocked() {
	newCap := len(s.emailTable) * 2
	if newCap < initialUniqueTableCap {
		newCap = initialUniqueTableCap
	}
	newTable := make([]uint32, newCap)
	mask := uint64(newCap - 1)
	for _, id := range s.emailTable {
		if id == 0 {
			continue
		}
		slot := fnv64LowerASCII(s.emailSlice(id)) & mask
		for newTable[slot] != 0 {
			slot = (slot + 1) & mask
		}
		newTable[slot] = id
	}
	s.emailTable = newTable
}

func (s *Store) usernameSlice(id uint32) []byte {
	span := s.usernameSpan[id]
	off := span >> 24
	n := span & 0xFFFFFF
	return s.usernameBytes[off : off+n]
}

func (s *Store) emailSlice(id uint32) []byte {
	span := s.emailSpan[id]
	off := span >> 24
	n := span & 0xFFFFFF
	return s.emailBytes[off : off+n]
}

func (s *Store) fullNameSlice(id uint32) []byte {
	span := s.fullNameSpan[id]
	off := span >> 24
	n := span & 0xFFFFFF
	return s.fullNameBytes[off : off+n]
}

// hasUsernameUnlocked is called exclusively by writerLoop during Phase A.
func (s *Store) hasUsernameUnlocked(username string) bool {
	if s.count.Load() == 0 {
		return false
	}
	var stackBuf [64]byte
	b := append(stackBuf[:0], username...)
	mask := uint64(len(s.usernameTable) - 1)
	slot := fnv64Bytes(b) & mask
	for {
		id := s.usernameTable[slot]
		if id == 0 {
			return false
		}
		if bytes.Equal(s.usernameSlice(id), b) {
			return true
		}
		slot = (slot + 1) & mask
	}
}

// hasEmailUnlocked is called exclusively by writerLoop during Phase A.
func (s *Store) hasEmailUnlocked(email string) bool {
	if s.count.Load() == 0 {
		return false
	}
	var stackBuf [128]byte
	b := append(stackBuf[:0], email...)
	mask := uint64(len(s.emailTable) - 1)
	slot := fnv64LowerASCII(b) & mask
	for {
		id := s.emailTable[slot]
		if id == 0 {
			return false
		}
		if EmailUniqueCaseInsensitive {
			if equalFoldASCII(s.emailSlice(id), b) {
				return true
			}
		} else {
			if bytes.Equal(s.emailSlice(id), b) {
				return true
			}
		}
		slot = (slot + 1) & mask
	}
}

// hasReferralUnlocked is called exclusively by writerLoop during Phase A.
func (s *Store) hasReferralUnlocked(refPacked uint64) bool {
	_, ok := s.referralMap.get(refPacked)
	return ok
}

// GetUserJSONByID reads the user's WAL binary record using a zero-alloc stack
// buffer and appends its canonical JSON directly to dst.
func (s *Store) GetUserJSONByID(id uint32, dst []byte) ([]byte, bool, error) {
	if id == 0 || int(id) > MaxUsers {
		return dst, false, nil
	}

	s.mu.RLock()
	if s.closed.Load() || s.walFile == nil {
		s.mu.RUnlock()
		return dst, false, ErrStoreClosed
	}
	packed := s.idToWalOffset[id]
	if packed == 0 {
		s.mu.RUnlock()
		return dst, false, nil
	}
	off, pLen := unpackWalOffset(packed)
	var stackBuf [2048]byte
	var buf []byte
	if pLen <= len(stackBuf) {
		buf = stackBuf[:pLen]
	} else {
		buf = make([]byte, pLen)
	}
	n, err := s.walFile.ReadAt(buf, off)
	s.mu.RUnlock()

	if err != nil && (err != io.EOF || n != pLen) {
		return dst, false, err
	}
	out, err := model.AppendUserJSONFromBinary(dst, buf)
	if err != nil {
		return dst, false, err
	}
	return out, true, nil
}

// GetUserRawByID reads and decodes the user's WAL binary record into dst.
func (s *Store) GetUserRawByID(id uint32, dst *model.UserRaw) (bool, error) {
	if id == 0 || int(id) > MaxUsers {
		return false, nil
	}

	s.mu.RLock()
	if s.closed.Load() || s.walFile == nil {
		s.mu.RUnlock()
		return false, ErrStoreClosed
	}
	packed := s.idToWalOffset[id]
	if packed == 0 {
		s.mu.RUnlock()
		return false, nil
	}
	off, pLen := unpackWalOffset(packed)
	var stackBuf [2048]byte
	var buf []byte
	if pLen <= len(stackBuf) {
		buf = stackBuf[:pLen]
	} else {
		buf = make([]byte, pLen)
	}
	n, err := s.walFile.ReadAt(buf, off)
	s.mu.RUnlock()

	if err != nil && (err != io.EOF || n != pLen) {
		return false, err
	}
	if err := model.DecodeBinary(buf, dst); err != nil {
		return false, err
	}
	return true, nil
}

// SignedSqrtRange returns sign(S) * floor(sqrt(|S|)) over the inclusive 0-indexed
// insertion-order range [from, to] in O(1) time using the Int192 prefix-sum array.
func (s *Store) SignedSqrtRange(from, to uint32) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := s.count.Load()
	if from > to || to >= n {
		return "", ErrInvalidRange
	}
	diff := s.prefixSum[to+1].Sub(s.prefixSum[from])
	return diff.SignedSqrt(), nil
}

// ComputeUserScore computes the deterministic score for user id and salt.
func (s *Store) ComputeUserScore(id uint32, salt uint64) (uint32, bool) {
	if id == 0 || int(id) > MaxUsers {
		return 0, false
	}
	s.mu.RLock()
	if s.idToSlot[id] == AbsentSlot {
		s.mu.RUnlock()
		return 0, false
	}
	h := s.fnvHash[id]
	s.mu.RUnlock()
	return mathx.ComputeScore(h, salt), true
}

// Exists reports whether a user with the given ID exists.
func (s *Store) Exists(id uint32) bool {
	if id == 0 || int(id) > MaxUsers {
		return false
	}
	s.mu.RLock()
	ok := s.idToSlot[id] != AbsentSlot
	s.mu.RUnlock()
	return ok
}

// Count returns the current number of committed users.
func (s *Store) Count() uint32 {
	return s.count.Load()
}

// EnsureIndexes returns the current immutable ReadIndexes snapshot, lazily
// rebuilding it if writes have occurred since the last build.
func (s *Store) EnsureIndexes() *ReadIndexes {
	if !s.indexesDirty.Load() {
		if ri := s.readIdx.Load(); ri != nil {
			return ri
		}
	}

	s.buildMu.Lock()
	defer s.buildMu.Unlock()

	if !s.indexesDirty.Load() {
		if ri := s.readIdx.Load(); ri != nil {
			return ri
		}
	}

	s.mu.RLock()
	ri := s.buildReadIndexes()
	s.readIdx.Store(ri)
	s.indexesDirty.Store(false)
	s.mu.RUnlock()
	return ri
}

// ReadIndexes returns the up-to-date immutable ReadIndexes snapshot.
func (s *Store) ReadIndexes() *ReadIndexes {
	return s.EnsureIndexes()
}

// Flush drains any in-flight writes through writerLoop, truncates the WAL to 0,
// and resets all in-memory structures and read indexes cleanly.
func (s *Store) Flush() error {
	if s.closed.Load() {
		return ErrStoreClosed
	}
	fReq := &flushReq{done: make(chan error, 1)}
	select {
	case s.flushCh <- fReq:
	case <-s.stopCh:
		return ErrStoreClosed
	}
	select {
	case err := <-fReq.done:
		return err
	case <-s.writerDone:
		select {
		case err := <-fReq.done:
			return err
		default:
			return ErrStoreClosed
		}
	}
}

func (s *Store) doFlush() error {
	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.walFile != nil {
		if err := s.walFile.Truncate(0); err != nil {
			return err
		}
		if err := fdatasyncFile(s.walFile); err != nil {
			return err
		}
	}
	s.walOff = 0
	s.count.Store(0)

	for i := range s.idToSlot {
		s.idToSlot[i] = AbsentSlot
	}
	s.slotToID = s.slotToID[:0]
	clear(s.idToWalOffset)
	clear(s.fnvHash)
	s.prefixSum = s.prefixSum[:1]
	s.prefixSum[0] = mathx.Int192{}

	clear(s.age)
	clear(s.signupEpoch)
	clear(s.lastActiveEpoch)
	clear(s.balance)
	clear(s.deviceType)
	clear(s.accountStatus)

	clear(s.country)
	clear(s.currency)
	clear(s.language)
	clear(s.timezone)

	clear(s.cityRaw)
	clear(s.cityCI)
	clear(s.occupationRaw)
	clear(s.occupationCI)
	clear(s.companyRaw)
	clear(s.companyCI)

	s.countryDict.Reset()
	s.currencyDict.Reset()
	s.languageDict.Reset()
	s.timezoneDict.Reset()
	s.cityDict.Reset()
	s.occupationDict.Reset()
	s.companyDict.Reset()

	s.usernameBytes = s.usernameBytes[:0]
	clear(s.usernameSpan)
	s.emailBytes = s.emailBytes[:0]
	clear(s.emailSpan)
	s.fullNameBytes = s.fullNameBytes[:0]
	clear(s.fullNameSpan)

	clear(s.referralPacked)
	clear(s.websiteHash)

	s.usernameTable = make([]uint32, initialUniqueTableCap)
	s.emailTable = make([]uint32, initialUniqueTableCap)
	s.referralMap.reset()

	s.readIdx.Store(s.buildReadIndexes())
	s.indexesDirty.Store(false)
	return nil
}

// Close stops the writerLoop, syncs, and closes the WAL cleanly. Idempotent.
func (s *Store) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.stopCh)
		<-s.writerDone

		s.mu.Lock()
		if s.walFile != nil {
			if err := fdatasyncFile(s.walFile); err != nil && closeErr == nil {
				closeErr = err
			}
			if err := s.walFile.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
			s.walFile = nil
		}
		s.mu.Unlock()
	})
	return closeErr
}

// Column & lookup accessors for Segments 5 & 6.

func (s *Store) UsernameBytes(id uint32) []byte {
	if id == 0 || int(id) > MaxUsers || s.idToSlot[id] == AbsentSlot {
		return nil
	}
	return s.usernameSlice(id)
}

func (s *Store) EmailBytes(id uint32) []byte {
	if id == 0 || int(id) > MaxUsers || s.idToSlot[id] == AbsentSlot {
		return nil
	}
	return s.emailSlice(id)
}

func (s *Store) FullNameBytes(id uint32) []byte {
	if id == 0 || int(id) > MaxUsers || s.idToSlot[id] == AbsentSlot {
		return nil
	}
	return s.fullNameSlice(id)
}

func (s *Store) LookupEmailCI(email []byte) (uint32, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.count.Load() == 0 {
		return 0, false
	}
	mask := uint64(len(s.emailTable) - 1)
	slot := fnv64LowerASCII(email) & mask
	for {
		id := s.emailTable[slot]
		if id == 0 {
			return 0, false
		}
		if equalFoldASCII(s.emailSlice(id), email) {
			return id, true
		}
		slot = (slot + 1) & mask
	}
}

func (s *Store) LookupReferral(code []byte) (uint32, bool) {
	if len(code) != 8 {
		return 0, false
	}
	s.mu.RLock()
	id, ok := s.referralMap.get(packReferralCode(code))
	s.mu.RUnlock()
	return id, ok
}

func (s *Store) WebsiteHashOf(id uint32) uint64 {
	if id == 0 || int(id) > MaxUsers {
		return 0
	}
	return s.websiteHash[id]
}

func (s *Store) HashWebsite(b []byte) uint64 {
	return hashWebsite(b)
}

func (s *Store) ColumnIDToSlot() []uint32        { return s.idToSlot }
func (s *Store) ColumnAge() []uint8              { return s.age }
func (s *Store) ColumnSignupEpoch() []uint32     { return s.signupEpoch }
func (s *Store) ColumnLastActiveEpoch() []uint32 { return s.lastActiveEpoch }
func (s *Store) ColumnBalance() []mathx.Int128   { return s.balance }
func (s *Store) ColumnDeviceType() []uint8       { return s.deviceType }
func (s *Store) ColumnAccountStatus() []uint8    { return s.accountStatus }
func (s *Store) ColumnCountry() []uint16         { return s.country }
func (s *Store) ColumnCurrency() []uint16        { return s.currency }
func (s *Store) ColumnLanguage() []uint16        { return s.language }
func (s *Store) ColumnTimezone() []uint16        { return s.timezone }
func (s *Store) ColumnCityRaw() []uint32         { return s.cityRaw }
func (s *Store) ColumnCityCI() []uint32          { return s.cityCI }
func (s *Store) ColumnOccupationRaw() []uint32   { return s.occupationRaw }
func (s *Store) ColumnOccupationCI() []uint32    { return s.occupationCI }
func (s *Store) ColumnCompanyRaw() []uint32      { return s.companyRaw }
func (s *Store) ColumnCompanyCI() []uint32       { return s.companyCI }

func (s *Store) CountryDict() *StringDict    { return s.countryDict }
func (s *Store) CurrencyDict() *StringDict   { return s.currencyDict }
func (s *Store) LanguageDict() *StringDict   { return s.languageDict }
func (s *Store) TimezoneDict() *StringDict   { return s.timezoneDict }
func (s *Store) CityDict() *StringDict       { return s.cityDict }
func (s *Store) OccupationDict() *StringDict { return s.occupationDict }
func (s *Store) CompanyDict() *StringDict    { return s.companyDict }
