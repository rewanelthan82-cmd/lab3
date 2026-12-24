package haystack

import (
	"bytes"
	"errors"
	"testing"
)

func TestPackUnpackNeedleAndIntegrity(t *testing.T) {
	payload := bytes.Repeat([]byte("HAYSTACK_PNG_DATA_"), 17)
	raw, err := PackNeedle(42, 987654321, payload, "image/png", FlagActive)
	if err != nil {
		t.Fatalf("PackNeedle failed: %v", err)
	}
	if len(raw)%Alignment != 0 {
		t.Fatalf("expected 8-byte alignment, got length %d", len(raw))
	}

	needle, err := UnpackNeedle(raw, true)
	if err != nil {
		t.Fatalf("UnpackNeedle failed: %v", err)
	}
	if needle.Key != 42 || needle.Cookie != 987654321 || needle.ContentType != "image/png" {
		t.Fatalf("unexpected needle metadata: %+v", needle)
	}
	if !bytes.Equal(needle.Data, payload) {
		t.Fatalf("payload mismatch")
	}

	// Flip a byte in payload and verify CRC32 detects corruption
	corrupted := append([]byte(nil), raw...)
	corrupted[HeaderSize+10] ^= 0xFF
	if _, err := UnpackNeedle(corrupted, true); !errors.Is(err, ErrNeedleCorrupted) {
		t.Fatalf("expected ErrNeedleCorrupted on bit flip, got %v", err)
	}

	// Corrupt header magic
	badMagic := append([]byte(nil), raw...)
	badMagic[0] = 0x00
	if _, err := UnpackNeedle(badMagic, true); !errors.Is(err, ErrNeedleCorrupted) {
		t.Fatalf("expected ErrNeedleCorrupted on bad magic, got %v", err)
	}
}

func TestVolumeAppendReadDeleteRecoverCompact(t *testing.T) {
	dir := t.TempDir()
	vol, err := OpenVolume(1, dir)
	if err != nil {
		t.Fatalf("OpenVolume failed: %v", err)
	}

	img1 := bytes.Repeat([]byte("IMG1_"), 60)
	img2 := bytes.Repeat([]byte("IMG2_"), 150)
	img3 := bytes.Repeat([]byte("IMG3_"), 90)

	e1, _, err := vol.Append(101, 1111, img1, "image/jpeg")
	if err != nil {
		t.Fatalf("append 101: %v", err)
	}
	e2, _, err := vol.Append(102, 2222, img2, "image/png")
	if err != nil {
		t.Fatalf("append 102: %v", err)
	}
	e3, _, err := vol.Append(103, 3333, img3, "image/webp")
	if err != nil {
		t.Fatalf("append 103: %v", err)
	}

	if e1.Offset != 0 || e2.Offset != e1.TotalSize || e3.Offset != e1.TotalSize+e2.TotalSize {
		t.Fatalf("unexpected offsets: e1=%d e2=%d e3=%d", e1.Offset, e2.Offset, e3.Offset)
	}

	// Valid O(1) read
	got2, ct2, off2, err := vol.Read(102, 2222)
	if err != nil {
		t.Fatalf("read 102 failed: %v", err)
	}
	if !bytes.Equal(got2, img2) || ct2 != "image/png" || off2 != e2.Offset {
		t.Fatalf("read 102 returned unexpected data/meta")
	}

	// Wrong cookie must return ErrInvalidCookie
	if _, _, _, err := vol.Read(102, 9999); !errors.Is(err, ErrInvalidCookie) {
		t.Fatalf("expected ErrInvalidCookie, got %v", err)
	}

	// Soft-delete 102
	c2 := uint64(2222)
	if _, err := vol.SoftDelete(102, &c2); err != nil {
		t.Fatalf("soft delete 102 failed: %v", err)
	}
	if _, _, _, err := vol.Read(102, 2222); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	_ = vol.Close()

	// Reopen to verify crash recovery from `.haystack` volume file
	reopened, err := OpenVolume(1, dir)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer reopened.Close()

	stats := reopened.Stats()
	if stats.ActiveNeedles != 2 || stats.DeletedNeedles != 1 || stats.DeletedBytes != e2.TotalSize {
		t.Fatalf("unexpected recovered stats: %+v", stats)
	}
	if _, _, _, err := reopened.Read(102, 2222); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted needle reappeared after recovery")
	}

	// Compact and verify reclaimed space + intact surviving needles
	res, err := reopened.Compact()
	if err != nil {
		t.Fatalf("compact failed: %v", err)
	}
	if res.ReclaimedNeedles != 1 || res.ReclaimedBytes != e2.TotalSize {
		t.Fatalf("unexpected compact result: %+v", res)
	}
	if res.NewSizeBytes != e1.TotalSize+e3.TotalSize {
		t.Fatalf("expected new size %d, got %d", e1.TotalSize+e3.TotalSize, res.NewSizeBytes)
	}

	d1, _, _, err := reopened.Read(101, 1111)
	if err != nil || !bytes.Equal(d1, img1) {
		t.Fatalf("photo 101 unreadable after compact: %v", err)
	}
	d3, _, _, err := reopened.Read(103, 3333)
	if err != nil || !bytes.Equal(d3, img3) {
		t.Fatalf("photo 103 unreadable after compact: %v", err)
	}
}
