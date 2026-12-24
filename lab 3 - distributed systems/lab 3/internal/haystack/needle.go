// Package haystack implements the core binary Needle format and append-only
// Volume storage engine inspired by Facebook's Haystack paper (OSDI 2010).
package haystack

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
)

const (
	HeaderMagic uint32 = 0xCAFEBABE
	FooterMagic uint32 = 0xDEADBEEF

	FlagActive  uint8 = 0x00
	FlagDeleted uint8 = 0x01

	// Fixed binary layout offsets (Big-Endian):
	//   [0..3]   header_magic (4B)
	//   [4..11]  cookie       (8B)
	//   [12..19] key/photo_id (8B)
	//   [20]     flags        (1B)
	//   [21..24] data_size    (4B)
	//   [25]     ct_len       (1B)
	HeaderSize  = 26
	FlagsOffset = 20
	FooterSize  = 8 // footer_magic (4B) + crc32 (4B)
	Alignment   = 8
)

var ErrNeedleCorrupted = errors.New("haystack needle corrupted")

// Needle represents a single photo object stored inside an append-only volume file.
type Needle struct {
	Cookie      uint64
	Key         uint64
	Flags       uint8
	ContentType string
	Data        []byte
}

// IsDeleted returns true if the needle's deleted flag bit is set.
func (n Needle) IsDeleted() bool {
	return (n.Flags & FlagDeleted) != 0
}

// NeedleHeader holds the fixed 26-byte prefix of a needle record.
type NeedleHeader struct {
	Magic          uint32
	Cookie         uint64
	Key            uint64
	Flags          uint8
	DataSize       uint32
	ContentTypeLen uint8
}

// AlignedNeedleSize returns (totalAlignedBytes, paddingBytes) for a needle.
func AlignedNeedleSize(contentTypeLen int, dataSize int) (int64, int) {
	unpadded := int64(HeaderSize + contentTypeLen + dataSize + FooterSize)
	pad := int((Alignment - (unpadded % Alignment)) % Alignment)
	return unpadded + int64(pad), pad
}

// ComputeChecksum calculates IEEE CRC32 over immutable needle fields
// (cookie, key, data length, content-type length, content-type, payload).
// Excluding the mutable flags byte allows in-place soft-delete without
// invalidating payload integrity checks.
func ComputeChecksum(cookie, key uint64, contentType []byte, data []byte) uint32 {
	var meta [21]byte
	binary.BigEndian.PutUint64(meta[0:8], cookie)
	binary.BigEndian.PutUint64(meta[8:16], key)
	binary.BigEndian.PutUint32(meta[16:20], uint32(len(data)))
	meta[20] = uint8(len(contentType))

	h := crc32.NewIEEE()
	_, _ = h.Write(meta[:])
	_, _ = h.Write(contentType)
	_, _ = h.Write(data)
	return h.Sum32()
}

// PackNeedle serializes a Needle into an 8-byte aligned binary byte slice.
func PackNeedle(key, cookie uint64, data []byte, contentType string, flags uint8) ([]byte, error) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	ctBytes := []byte(contentType)
	if len(ctBytes) > 255 {
		return nil, fmt.Errorf("content_type exceeds 255 bytes")
	}

	totalSize, _ := AlignedNeedleSize(len(ctBytes), len(data))
	buf := make([]byte, totalSize)

	// Header
	binary.BigEndian.PutUint32(buf[0:4], HeaderMagic)
	binary.BigEndian.PutUint64(buf[4:12], cookie)
	binary.BigEndian.PutUint64(buf[12:20], key)
	buf[20] = flags
	binary.BigEndian.PutUint32(buf[21:25], uint32(len(data)))
	buf[25] = uint8(len(ctBytes))

	// Variable content-type & payload
	ctEnd := HeaderSize + len(ctBytes)
	copy(buf[HeaderSize:ctEnd], ctBytes)
	dataEnd := ctEnd + len(data)
	copy(buf[ctEnd:dataEnd], data)

	// Footer (magic + CRC32); remaining bytes are already zero padding
	checksum := ComputeChecksum(cookie, key, ctBytes, data)
	binary.BigEndian.PutUint32(buf[dataEnd:dataEnd+4], FooterMagic)
	binary.BigEndian.PutUint32(buf[dataEnd+4:dataEnd+8], checksum)

	return buf, nil
}

// UnpackHeader parses and validates the 26-byte fixed needle header.
func UnpackHeader(raw []byte) (NeedleHeader, error) {
	if len(raw) < HeaderSize {
		return NeedleHeader{}, fmt.Errorf("%w: truncated header (%d bytes)", ErrNeedleCorrupted, len(raw))
	}
	h := NeedleHeader{
		Magic:          binary.BigEndian.Uint32(raw[0:4]),
		Cookie:         binary.BigEndian.Uint64(raw[4:12]),
		Key:            binary.BigEndian.Uint64(raw[12:20]),
		Flags:          raw[20],
		DataSize:       binary.BigEndian.Uint32(raw[21:25]),
		ContentTypeLen: raw[25],
	}
	if h.Magic != HeaderMagic {
		return NeedleHeader{}, fmt.Errorf("%w: bad header magic 0x%08X", ErrNeedleCorrupted, h.Magic)
	}
	return h, nil
}

// UnpackNeedle parses and validates a complete binary needle record.
func UnpackNeedle(raw []byte, verifyChecksum bool) (Needle, error) {
	if len(raw) < HeaderSize+FooterSize {
		return Needle{}, fmt.Errorf("%w: buffer smaller than minimum needle size", ErrNeedleCorrupted)
	}

	hdr, err := UnpackHeader(raw[:HeaderSize])
	if err != nil {
		return Needle{}, err
	}

	expectedTotal, _ := AlignedNeedleSize(int(hdr.ContentTypeLen), int(hdr.DataSize))
	if int64(len(raw)) < expectedTotal {
		return Needle{}, fmt.Errorf(
			"%w: truncated needle body (need %d bytes, got %d)",
			ErrNeedleCorrupted, expectedTotal, len(raw),
		)
	}

	ctStart := HeaderSize
	ctEnd := ctStart + int(hdr.ContentTypeLen)
	dataEnd := ctEnd + int(hdr.DataSize)

	ctBytes := raw[ctStart:ctEnd]
	data := make([]byte, hdr.DataSize)
	copy(data, raw[ctEnd:dataEnd])

	footerMagic := binary.BigEndian.Uint32(raw[dataEnd : dataEnd+4])
	storedCRC := binary.BigEndian.Uint32(raw[dataEnd+4 : dataEnd+8])
	if footerMagic != FooterMagic {
		return Needle{}, fmt.Errorf("%w: bad footer magic 0x%08X", ErrNeedleCorrupted, footerMagic)
	}

	if verifyChecksum {
		actualCRC := ComputeChecksum(hdr.Cookie, hdr.Key, ctBytes, data)
		if actualCRC != storedCRC {
			return Needle{}, fmt.Errorf(
				"%w: crc32 mismatch for key %d (stored=0x%08X actual=0x%08X)",
				ErrNeedleCorrupted, hdr.Key, storedCRC, actualCRC,
			)
		}
	}

	return Needle{
		Cookie:      hdr.Cookie,
		Key:         hdr.Key,
		Flags:       hdr.Flags,
		ContentType: string(ctBytes),
		Data:        data,
	}, nil
}
