package model

import (
	"encoding/binary"
	"errors"
	"strconv"
	"sync"

	"barelymetal/internal/mathx"
)

// DeviceType enum constants.
const (
	DeviceMobile  uint8 = 0
	DeviceDesktop uint8 = 1
	DeviceTablet  uint8 = 2
	DeviceAPI     uint8 = 3
)

// AccountStatus enum constants.
const (
	StatusActive    uint8 = 0
	StatusPending   uint8 = 1
	StatusSuspended uint8 = 2
	StatusClosed    uint8 = 3
)

// ParseDeviceType parses a canonical device_type token into its uint8 enum value.
func ParseDeviceType(b []byte) (uint8, bool) {
	switch string(b) {
	case "mobile":
		return DeviceMobile, true
	case "desktop":
		return DeviceDesktop, true
	case "tablet":
		return DeviceTablet, true
	case "api":
		return DeviceAPI, true
	default:
		return 0, false
	}
}

// DeviceTypeString returns the canonical string for a DeviceType enum value.
func DeviceTypeString(v uint8) string {
	switch v {
	case DeviceMobile:
		return "mobile"
	case DeviceDesktop:
		return "desktop"
	case DeviceTablet:
		return "tablet"
	case DeviceAPI:
		return "api"
	default:
		return ""
	}
}

// ParseAccountStatus parses a canonical account_status token into its uint8 enum value.
func ParseAccountStatus(b []byte) (uint8, bool) {
	switch string(b) {
	case "active":
		return StatusActive, true
	case "pending":
		return StatusPending, true
	case "suspended":
		return StatusSuspended, true
	case "closed":
		return StatusClosed, true
	default:
		return 0, false
	}
}

// AccountStatusString returns the canonical string for an AccountStatus enum value.
func AccountStatusString(v uint8) string {
	switch v {
	case StatusActive:
		return "active"
	case StatusPending:
		return "pending"
	case StatusSuspended:
		return "suspended"
	case StatusClosed:
		return "closed"
	default:
		return ""
	}
}

// UserRaw holds all 20 schema fields plus Version.
type UserRaw struct {
	ID              uint32
	Username        string
	Email           string
	FullName        string
	CountryCode     string
	City            string
	Age             uint8
	SignupEpoch     uint32
	LastActiveEpoch uint32
	Balance         mathx.Int128
	CurrencyCode    string
	Bio             string
	Website         string
	Occupation      string
	Company         string
	LanguageCode    string
	Timezone        string
	ReferralCode    string
	DeviceType      uint8
	AccountStatus   uint8
	Version         uint32
}

var userRawPool = sync.Pool{
	New: func() any {
		return &UserRaw{}
	},
}

// AcquireUserRaw gets a zeroed UserRaw from the pool.
func AcquireUserRaw() *UserRaw {
	return userRawPool.Get().(*UserRaw)
}

// ReleaseUserRaw zeroes all fields of u and returns it to the pool.
func ReleaseUserRaw(u *UserRaw) {
	if u == nil {
		return
	}
	*u = UserRaw{}
	userRawPool.Put(u)
}

// FNV1a64Canonical computes the canonical FNV-1a 64-bit hash over the 20 schema
// fields in exact schema order 1..20 (excluding Version).
func FNV1a64Canonical(u *UserRaw) uint64 {
	h := mathx.NewFNV1a64Hasher()
	h.WriteFieldUint64(uint64(u.ID))
	h.WriteFieldString(u.Username)
	h.WriteFieldString(u.Email)
	h.WriteFieldString(u.FullName)
	h.WriteFieldString(u.CountryCode)
	h.WriteFieldString(u.City)
	h.WriteFieldUint64(uint64(u.Age))
	h.WriteFieldUint64(uint64(u.SignupEpoch))
	h.WriteFieldUint64(uint64(u.LastActiveEpoch))
	h.WriteFieldInt128(u.Balance)
	h.WriteFieldString(u.CurrencyCode)
	h.WriteFieldString(u.Bio)
	h.WriteFieldString(u.Website)
	h.WriteFieldString(u.Occupation)
	h.WriteFieldString(u.Company)
	h.WriteFieldString(u.LanguageCode)
	h.WriteFieldString(u.Timezone)
	h.WriteFieldString(u.ReferralCode)
	h.WriteFieldString(DeviceTypeString(u.DeviceType))
	h.WriteFieldString(AccountStatusString(u.AccountStatus))
	return h.Sum64()
}

// Compact binary WAL payload layout (little-endian):
//
// Fixed header (36 bytes):
//   [0:4]   ID              uint32
//   [4]     Age             uint8
//   [5]     DeviceType      uint8 (0..3)
//   [6]     AccountStatus   uint8 (0..3)
//   [7]     Reserved        uint8 (must be 0)
//   [8:12]  SignupEpoch     uint32
//   [12:16] LastActiveEpoch uint32
//   [16:24] Balance.Lo      uint64
//   [24:32] Balance.Hi      int64 (stored as uint64)
//   [32:36] Version         uint32
//
// Variable section (13 length-prefixed UTF-8 strings in schema order):
//   Each string: uint16 little-endian byte length followed by raw UTF-8 bytes.
//   Order: Username, Email, FullName, CountryCode, City, CurrencyCode, Bio,
//          Website, Occupation, Company, LanguageCode, Timezone, ReferralCode.
const (
	binaryHeaderSize = 36
	binaryStrCount   = 13
	maxBinaryStrLen  = 0xFFFF
)

// Binary codec sentinel errors.
var (
	ErrNilUser            = errors.New("model: nil UserRaw destination")
	ErrTruncatedBinary    = errors.New("model: truncated binary user payload")
	ErrTrailingBinaryData = errors.New("model: trailing bytes in binary user payload")
	ErrInvalidBinaryField = errors.New("model: invalid enum or reserved byte in binary user payload")
)

func appendLenPrefixedString(dst []byte, s string) []byte {
	if len(s) > maxBinaryStrLen {
		panic("model: string length exceeds uint16 binary encoding limit")
	}
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(s)))
	return append(dst, s...)
}

// EncodeBinary appends the compact binary WAL representation of u to dst.
func EncodeBinary(dst []byte, u *UserRaw) []byte {
	totalLen := binaryHeaderSize + binaryStrCount*2 +
		len(u.Username) + len(u.Email) + len(u.FullName) + len(u.CountryCode) +
		len(u.City) + len(u.CurrencyCode) + len(u.Bio) + len(u.Website) +
		len(u.Occupation) + len(u.Company) + len(u.LanguageCode) +
		len(u.Timezone) + len(u.ReferralCode)

	if cap(dst)-len(dst) < totalLen {
		grown := make([]byte, len(dst), len(dst)+totalLen)
		copy(grown, dst)
		dst = grown
	}

	base := len(dst)
	dst = dst[:base+binaryHeaderSize]
	hdr := dst[base : base+binaryHeaderSize]

	binary.LittleEndian.PutUint32(hdr[0:4], u.ID)
	hdr[4] = u.Age
	hdr[5] = u.DeviceType
	hdr[6] = u.AccountStatus
	hdr[7] = 0
	binary.LittleEndian.PutUint32(hdr[8:12], u.SignupEpoch)
	binary.LittleEndian.PutUint32(hdr[12:16], u.LastActiveEpoch)
	binary.LittleEndian.PutUint64(hdr[16:24], u.Balance.Lo)
	binary.LittleEndian.PutUint64(hdr[24:32], uint64(u.Balance.Hi))
	binary.LittleEndian.PutUint32(hdr[32:36], u.Version)

	dst = appendLenPrefixedString(dst, u.Username)
	dst = appendLenPrefixedString(dst, u.Email)
	dst = appendLenPrefixedString(dst, u.FullName)
	dst = appendLenPrefixedString(dst, u.CountryCode)
	dst = appendLenPrefixedString(dst, u.City)
	dst = appendLenPrefixedString(dst, u.CurrencyCode)
	dst = appendLenPrefixedString(dst, u.Bio)
	dst = appendLenPrefixedString(dst, u.Website)
	dst = appendLenPrefixedString(dst, u.Occupation)
	dst = appendLenPrefixedString(dst, u.Company)
	dst = appendLenPrefixedString(dst, u.LanguageCode)
	dst = appendLenPrefixedString(dst, u.Timezone)
	dst = appendLenPrefixedString(dst, u.ReferralCode)

	return dst
}

// parseBinarySpans validates the binary header and all 13 string field bounds
// without allocating. Returns the [start, end] byte offsets for each string
// and total string byte length.
func parseBinarySpans(src []byte) (spans [binaryStrCount][2]int, totalStrBytes int, err error) {
	if len(src) < binaryHeaderSize {
		return spans, 0, ErrTruncatedBinary
	}
	if src[5] > DeviceAPI || src[6] > StatusClosed || src[7] != 0 {
		return spans, 0, ErrInvalidBinaryField
	}

	off := binaryHeaderSize
	for i := 0; i < binaryStrCount; i++ {
		if off+2 > len(src) {
			return spans, 0, ErrTruncatedBinary
		}
		n := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+n > len(src) {
			return spans, 0, ErrTruncatedBinary
		}
		spans[i] = [2]int{off, off + n}
		off += n
		totalStrBytes += n
	}

	if off != len(src) {
		return spans, 0, ErrTrailingBinaryData
	}
	return spans, totalStrBytes, nil
}

// DecodeBinary decodes a compact binary WAL payload into u with strict bounds
// validation. All string bytes are copied into an owned allocation so u remains
// safe even if the caller mutates or reuses src.
func DecodeBinary(src []byte, u *UserRaw) error {
	if u == nil {
		return ErrNilUser
	}
	spans, totalStrBytes, err := parseBinarySpans(src)
	if err != nil {
		return err
	}

	// Copy all string bytes into one contiguous immutable string so mutating src
	// cannot affect u and decoding uses at most one allocation.
	var packed string
	var strOff [binaryStrCount][2]int
	if totalStrBytes > 0 {
		buf := make([]byte, totalStrBytes)
		pos := 0
		for i := 0; i < binaryStrCount; i++ {
			s0, s1 := spans[i][0], spans[i][1]
			n := s1 - s0
			copy(buf[pos:pos+n], src[s0:s1])
			strOff[i] = [2]int{pos, pos + n}
			pos += n
		}
		packed = string(buf)
	}

	u.ID = binary.LittleEndian.Uint32(src[0:4])
	u.Age = src[4]
	u.DeviceType = src[5]
	u.AccountStatus = src[6]
	u.SignupEpoch = binary.LittleEndian.Uint32(src[8:12])
	u.LastActiveEpoch = binary.LittleEndian.Uint32(src[12:16])
	u.Balance = mathx.Int128{
		Lo: binary.LittleEndian.Uint64(src[16:24]),
		Hi: int64(binary.LittleEndian.Uint64(src[24:32])),
	}
	u.Version = binary.LittleEndian.Uint32(src[32:36])

	u.Username = packed[strOff[0][0]:strOff[0][1]]
	u.Email = packed[strOff[1][0]:strOff[1][1]]
	u.FullName = packed[strOff[2][0]:strOff[2][1]]
	u.CountryCode = packed[strOff[3][0]:strOff[3][1]]
	u.City = packed[strOff[4][0]:strOff[4][1]]
	u.CurrencyCode = packed[strOff[5][0]:strOff[5][1]]
	u.Bio = packed[strOff[6][0]:strOff[6][1]]
	u.Website = packed[strOff[7][0]:strOff[7][1]]
	u.Occupation = packed[strOff[8][0]:strOff[8][1]]
	u.Company = packed[strOff[9][0]:strOff[9][1]]
	u.LanguageCode = packed[strOff[10][0]:strOff[10][1]]
	u.Timezone = packed[strOff[11][0]:strOff[11][1]]
	u.ReferralCode = packed[strOff[12][0]:strOff[12][1]]

	return nil
}

const hexDigits = "0123456789abcdef"

// appendJSONString appends s as a JSON string literal. Escapes '"', '\\', and
// control bytes < 0x20 as \u00xx. Preserves '<', '>', '&', '\'', and non-ASCII
// UTF-8 bytes unaltered.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		if start < i {
			dst = append(dst, s[start:i]...)
		}
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0x0F])
		}
		start = i + 1
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	dst = append(dst, '"')
	return dst
}

// appendJSONBytes appends b as a JSON string literal with zero heap allocations.
func appendJSONBytes(dst []byte, b []byte) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		if start < i {
			dst = append(dst, b[start:i]...)
		}
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0x0F])
		}
		start = i + 1
	}
	if start < len(b) {
		dst = append(dst, b[start:]...)
	}
	dst = append(dst, '"')
	return dst
}

// AppendUserJSON serializes u to canonical JSON without reflection or HTML
// escaping, emitting all 20 schema fields plus "version".
func AppendUserJSON(dst []byte, u *UserRaw) []byte {
	dst = append(dst, `{"id":`...)
	dst = strconv.AppendUint(dst, uint64(u.ID), 10)

	dst = append(dst, `,"username":`...)
	dst = appendJSONString(dst, u.Username)

	dst = append(dst, `,"email":`...)
	dst = appendJSONString(dst, u.Email)

	dst = append(dst, `,"full_name":`...)
	dst = appendJSONString(dst, u.FullName)

	dst = append(dst, `,"country_code":`...)
	dst = appendJSONString(dst, u.CountryCode)

	dst = append(dst, `,"city":`...)
	dst = appendJSONString(dst, u.City)

	dst = append(dst, `,"age":`...)
	dst = strconv.AppendUint(dst, uint64(u.Age), 10)

	dst = append(dst, `,"signup_epoch":`...)
	dst = strconv.AppendUint(dst, uint64(u.SignupEpoch), 10)

	dst = append(dst, `,"last_active_epoch":`...)
	dst = strconv.AppendUint(dst, uint64(u.LastActiveEpoch), 10)

	dst = append(dst, `,"balance":"`...)
	dst = mathx.AppendInt128(dst, u.Balance)
	dst = append(dst, '"')

	dst = append(dst, `,"currency_code":`...)
	dst = appendJSONString(dst, u.CurrencyCode)

	dst = append(dst, `,"bio":`...)
	dst = appendJSONString(dst, u.Bio)

	dst = append(dst, `,"website":`...)
	dst = appendJSONString(dst, u.Website)

	dst = append(dst, `,"occupation":`...)
	dst = appendJSONString(dst, u.Occupation)

	dst = append(dst, `,"company":`...)
	dst = appendJSONString(dst, u.Company)

	dst = append(dst, `,"language_code":`...)
	dst = appendJSONString(dst, u.LanguageCode)

	dst = append(dst, `,"timezone":`...)
	dst = appendJSONString(dst, u.Timezone)

	dst = append(dst, `,"referral_code":`...)
	dst = appendJSONString(dst, u.ReferralCode)

	dst = append(dst, `,"device_type":"`...)
	dst = append(dst, DeviceTypeString(u.DeviceType)...)
	dst = append(dst, '"')

	dst = append(dst, `,"account_status":"`...)
	dst = append(dst, AccountStatusString(u.AccountStatus)...)
	dst = append(dst, '"')

	dst = append(dst, `,"version":`...)
	dst = strconv.AppendUint(dst, uint64(u.Version), 10)

	dst = append(dst, '}')
	return dst
}

// AppendUserJSONFromBinary serializes a compact binary WAL payload directly to
// JSON without decoding into a UserRaw or allocating on the heap (assuming dst
// has sufficient capacity).
func AppendUserJSONFromBinary(dst []byte, bin []byte) ([]byte, error) {
	spans, _, err := parseBinarySpans(bin)
	if err != nil {
		return dst, err
	}

	id := binary.LittleEndian.Uint32(bin[0:4])
	age := bin[4]
	deviceType := bin[5]
	accountStatus := bin[6]
	signupEpoch := binary.LittleEndian.Uint32(bin[8:12])
	lastActiveEpoch := binary.LittleEndian.Uint32(bin[12:16])
	balance := mathx.Int128{
		Lo: binary.LittleEndian.Uint64(bin[16:24]),
		Hi: int64(binary.LittleEndian.Uint64(bin[24:32])),
	}
	version := binary.LittleEndian.Uint32(bin[32:36])

	dst = append(dst, `{"id":`...)
	dst = strconv.AppendUint(dst, uint64(id), 10)

	dst = append(dst, `,"username":`...)
	dst = appendJSONBytes(dst, bin[spans[0][0]:spans[0][1]])

	dst = append(dst, `,"email":`...)
	dst = appendJSONBytes(dst, bin[spans[1][0]:spans[1][1]])

	dst = append(dst, `,"full_name":`...)
	dst = appendJSONBytes(dst, bin[spans[2][0]:spans[2][1]])

	dst = append(dst, `,"country_code":`...)
	dst = appendJSONBytes(dst, bin[spans[3][0]:spans[3][1]])

	dst = append(dst, `,"city":`...)
	dst = appendJSONBytes(dst, bin[spans[4][0]:spans[4][1]])

	dst = append(dst, `,"age":`...)
	dst = strconv.AppendUint(dst, uint64(age), 10)

	dst = append(dst, `,"signup_epoch":`...)
	dst = strconv.AppendUint(dst, uint64(signupEpoch), 10)

	dst = append(dst, `,"last_active_epoch":`...)
	dst = strconv.AppendUint(dst, uint64(lastActiveEpoch), 10)

	dst = append(dst, `,"balance":"`...)
	dst = mathx.AppendInt128(dst, balance)
	dst = append(dst, '"')

	dst = append(dst, `,"currency_code":`...)
	dst = appendJSONBytes(dst, bin[spans[5][0]:spans[5][1]])

	dst = append(dst, `,"bio":`...)
	dst = appendJSONBytes(dst, bin[spans[6][0]:spans[6][1]])

	dst = append(dst, `,"website":`...)
	dst = appendJSONBytes(dst, bin[spans[7][0]:spans[7][1]])

	dst = append(dst, `,"occupation":`...)
	dst = appendJSONBytes(dst, bin[spans[8][0]:spans[8][1]])

	dst = append(dst, `,"company":`...)
	dst = appendJSONBytes(dst, bin[spans[9][0]:spans[9][1]])

	dst = append(dst, `,"language_code":`...)
	dst = appendJSONBytes(dst, bin[spans[10][0]:spans[10][1]])

	dst = append(dst, `,"timezone":`...)
	dst = appendJSONBytes(dst, bin[spans[11][0]:spans[11][1]])

	dst = append(dst, `,"referral_code":`...)
	dst = appendJSONBytes(dst, bin[spans[12][0]:spans[12][1]])

	dst = append(dst, `,"device_type":"`...)
	dst = append(dst, DeviceTypeString(deviceType)...)
	dst = append(dst, '"')

	dst = append(dst, `,"account_status":"`...)
	dst = append(dst, AccountStatusString(accountStatus)...)
	dst = append(dst, '"')

	dst = append(dst, `,"version":`...)
	dst = strconv.AppendUint(dst, uint64(version), 10)

	dst = append(dst, '}')
	return dst, nil
}
