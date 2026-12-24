package haystack

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

var (
	ErrNotFound      = errors.New("photo not found")
	ErrInvalidCookie = errors.New("invalid photo cookie")
)

// IndexEntry is stored in RAM per active photo for O(1) positional disk reads.
type IndexEntry struct {
	Key         uint64
	Cookie      uint64
	Offset      int64
	TotalSize   int64
	DataSize    uint32
	ContentType string
}

// VolumeStats summarizes live health and fragmentation of a `.haystack` volume file.
type VolumeStats struct {
	VolumeID         int     `json:"volume_id"`
	FilePath         string  `json:"file_path"`
	FileSizeBytes    int64   `json:"file_size_bytes"`
	ActiveNeedles    int     `json:"active_needles"`
	ActiveDataBytes  int64   `json:"active_data_bytes"`
	DeletedNeedles   int     `json:"deleted_needles"`
	DeletedBytes     int64   `json:"deleted_bytes"`
	FragmentationPct float64 `json:"fragmentation_pct"`
}

// CompactResult describes space reclaimed after compacting a volume file.
type CompactResult struct {
	VolumeID         int    `json:"volume_id"`
	NodeName         string `json:"node_name,omitempty"`
	OldSizeBytes     int64  `json:"old_size_bytes"`
	NewSizeBytes     int64  `json:"new_size_bytes"`
	ReclaimedBytes   int64  `json:"reclaimed_bytes"`
	ReclaimedNeedles int    `json:"reclaimed_needles"`
	ActiveNeedles    int    `json:"active_needles"`
}

// Volume manages one append-only `.haystack` file and its in-memory needle index.
type Volume struct {
	volumeID       int
	filePath       string
	mu             sync.RWMutex
	file           *os.File
	index          map[uint64]IndexEntry
	deletedNeedles int
	deletedBytes   int64
}

// OpenVolume opens (or creates) `vol_<id>.haystack` and rebuilds its RAM index.
func OpenVolume(volumeID int, dataDir string) (*Volume, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	fp := filepath.Join(dataDir, fmt.Sprintf("vol_%d.haystack", volumeID))
	f, err := os.OpenFile(fp, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open volume file %s: %w", fp, err)
	}

	v := &Volume{
		volumeID: volumeID,
		filePath: fp,
		file:     f,
		index:    make(map[uint64]IndexEntry),
	}
	if err := v.recoverIndex(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return v, nil
}

func (v *Volume) recoverIndex() error {
	info, err := v.file.Stat()
	if err != nil {
		return fmt.Errorf("stat volume %d: %w", v.volumeID, err)
	}
	fileSize := info.Size()
	var offset int64 = 0

	headerBuf := make([]byte, HeaderSize)
	footerBuf := make([]byte, FooterSize)

	for offset < fileSize {
		if fileSize-offset < HeaderSize+FooterSize {
			log.Printf("[WARN] Volume %d: %d trailing bytes at offset %d; stopping scan",
				v.volumeID, fileSize-offset, offset)
			break
		}

		if _, err := v.file.ReadAt(headerBuf, offset); err != nil {
			log.Printf("[WARN] Volume %d: header read failed at offset %d: %v", v.volumeID, offset, err)
			break
		}
		hdr, err := UnpackHeader(headerBuf)
		if err != nil {
			log.Printf("[ERROR] Volume %d: header corruption at offset %d: %v", v.volumeID, offset, err)
			break
		}

		totalSize, _ := AlignedNeedleSize(int(hdr.ContentTypeLen), int(hdr.DataSize))
		if offset+totalSize > fileSize {
			log.Printf("[WARN] Volume %d: incomplete needle at offset %d; stopping scan", v.volumeID, offset)
			break
		}

		ctBuf := make([]byte, hdr.ContentTypeLen)
		if hdr.ContentTypeLen > 0 {
			if _, err := v.file.ReadAt(ctBuf, offset+HeaderSize); err != nil {
				log.Printf("[ERROR] Volume %d: content-type read failed at offset %d: %v", v.volumeID, offset, err)
				break
			}
		}

		footerOff := offset + int64(HeaderSize) + int64(hdr.ContentTypeLen) + int64(hdr.DataSize)
		if _, err := v.file.ReadAt(footerBuf, footerOff); err != nil {
			log.Printf("[ERROR] Volume %d: footer read failed at offset %d: %v", v.volumeID, offset, err)
			break
		}
		footerMagic := binary.BigEndian.Uint32(footerBuf[0:4])
		if footerMagic != FooterMagic {
			log.Printf("[ERROR] Volume %d: footer magic mismatch at offset %d", v.volumeID, offset)
			break
		}

		if (hdr.Flags & FlagDeleted) != 0 {
			v.deletedNeedles++
			v.deletedBytes += totalSize
			delete(v.index, hdr.Key)
		} else {
			if old, exists := v.index[hdr.Key]; exists {
				v.deletedNeedles++
				v.deletedBytes += old.TotalSize
			}
			v.index[hdr.Key] = IndexEntry{
				Key:         hdr.Key,
				Cookie:      hdr.Cookie,
				Offset:      offset,
				TotalSize:   totalSize,
				DataSize:    hdr.DataSize,
				ContentType: string(ctBuf),
			}
		}

		offset += totalSize
	}

	log.Printf("[INFO] Volume %d recovered: %d active needles, %d deleted needles, %d bytes",
		v.volumeID, len(v.index), v.deletedNeedles, fileSize)
	return nil
}

// Append writes a new needle to the end of the volume file, fsyncs, and updates the RAM index.
func (v *Volume) Append(key, cookie uint64, data []byte, contentType string) (IndexEntry, int64, error) {
	raw, err := PackNeedle(key, cookie, data, contentType, FlagActive)
	if err != nil {
		return IndexEntry{}, 0, err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	offset, err := v.file.Seek(0, io.SeekEnd)
	if err != nil {
		return IndexEntry{}, 0, fmt.Errorf("seek volume %d: %w", v.volumeID, err)
	}
	if _, err := v.file.Write(raw); err != nil {
		return IndexEntry{}, 0, fmt.Errorf("write needle to volume %d: %w", v.volumeID, err)
	}
	if err := v.file.Sync(); err != nil {
		return IndexEntry{}, 0, fmt.Errorf("fsync volume %d: %w", v.volumeID, err)
	}

	if old, exists := v.index[key]; exists {
		v.deletedNeedles++
		v.deletedBytes += old.TotalSize
	}

	entry := IndexEntry{
		Key:         key,
		Cookie:      cookie,
		Offset:      offset,
		TotalSize:   int64(len(raw)),
		DataSize:    uint32(len(data)),
		ContentType: contentType,
	}
	v.index[key] = entry
	return entry, offset + int64(len(raw)), nil
}

// Read performs a single O(1) positional disk read (`ReadAt` / pread) for a needle.
func (v *Volume) Read(key, cookie uint64) ([]byte, string, int64, error) {
	v.mu.RLock()
	entry, ok := v.index[key]
	if !ok {
		v.mu.RUnlock()
		return nil, "", 0, ErrNotFound
	}
	if entry.Cookie != cookie {
		v.mu.RUnlock()
		return nil, "", 0, ErrInvalidCookie
	}
	raw := make([]byte, entry.TotalSize)
	_, err := v.file.ReadAt(raw, entry.Offset)
	v.mu.RUnlock()

	if err != nil {
		return nil, "", 0, fmt.Errorf("read needle at offset %d: %w", entry.Offset, err)
	}

	needle, err := UnpackNeedle(raw, true)
	if err != nil {
		return nil, "", 0, err
	}
	if needle.IsDeleted() {
		return nil, "", 0, ErrNotFound
	}
	if needle.Key != key || needle.Cookie != cookie {
		return nil, "", 0, fmt.Errorf("%w: identity mismatch at offset %d", ErrNeedleCorrupted, entry.Offset)
	}
	return needle.Data, needle.ContentType, entry.Offset, nil
}

// SoftDelete marks the needle's flags byte deleted on disk and removes it from the RAM index.
func (v *Volume) SoftDelete(key uint64, cookie *uint64) (IndexEntry, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	entry, ok := v.index[key]
	if !ok {
		return IndexEntry{}, ErrNotFound
	}
	if cookie != nil && entry.Cookie != *cookie {
		return IndexEntry{}, ErrInvalidCookie
	}

	if _, err := v.file.WriteAt([]byte{FlagDeleted}, entry.Offset+FlagsOffset); err != nil {
		return IndexEntry{}, fmt.Errorf("mark deleted flag: %w", err)
	}
	if err := v.file.Sync(); err != nil {
		return IndexEntry{}, fmt.Errorf("fsync soft-delete: %w", err)
	}

	delete(v.index, key)
	v.deletedNeedles++
	v.deletedBytes += entry.TotalSize
	return entry, nil
}

// Compact rewrites active needles into a fresh file and atomically swaps it over the old volume.
func (v *Volume) Compact() (CompactResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	info, err := v.file.Stat()
	if err != nil {
		return CompactResult{}, err
	}
	oldSize := info.Size()

	compactPath := v.filePath + ".compact"
	cf, err := os.OpenFile(compactPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return CompactResult{}, fmt.Errorf("create compact file: %w", err)
	}

	active := make([]IndexEntry, 0, len(v.index))
	for _, e := range v.index {
		active = append(active, e)
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Offset < active[j].Offset })

	newIndex := make(map[uint64]IndexEntry, len(active))
	var newOffset int64 = 0

	for _, e := range active {
		buf := make([]byte, e.TotalSize)
		if _, err := v.file.ReadAt(buf, e.Offset); err != nil {
			_ = cf.Close()
			_ = os.Remove(compactPath)
			return CompactResult{}, fmt.Errorf("read active needle %d during compact: %w", e.Key, err)
		}
		if _, err := cf.Write(buf); err != nil {
			_ = cf.Close()
			_ = os.Remove(compactPath)
			return CompactResult{}, fmt.Errorf("write active needle %d during compact: %w", e.Key, err)
		}
		e.Offset = newOffset
		newIndex[e.Key] = e
		newOffset += e.TotalSize
	}

	if err := cf.Sync(); err != nil {
		_ = cf.Close()
		_ = os.Remove(compactPath)
		return CompactResult{}, fmt.Errorf("fsync compact file: %w", err)
	}

	oldFile := v.file
	if err := os.Rename(compactPath, v.filePath); err != nil {
		_ = cf.Close()
		_ = os.Remove(compactPath)
		return CompactResult{}, fmt.Errorf("atomic swap compact volume: %w", err)
	}
	v.file = cf
	_ = oldFile.Close()

	reclaimedNeedles := v.deletedNeedles
	reclaimedBytes := oldSize - newOffset
	if reclaimedBytes < 0 {
		reclaimedBytes = 0
	}
	v.index = newIndex
	v.deletedNeedles = 0
	v.deletedBytes = 0

	log.Printf("[INFO] Volume %d compacted: %d -> %d bytes (reclaimed %d bytes, %d needles)",
		v.volumeID, oldSize, newOffset, reclaimedBytes, reclaimedNeedles)

	return CompactResult{
		VolumeID:         v.volumeID,
		OldSizeBytes:     oldSize,
		NewSizeBytes:     newOffset,
		ReclaimedBytes:   reclaimedBytes,
		ReclaimedNeedles: reclaimedNeedles,
		ActiveNeedles:    len(v.index),
	}, nil
}

// Stats returns live statistics for this volume.
func (v *Volume) Stats() VolumeStats {
	v.mu.RLock()
	defer v.mu.RUnlock()

	var fileSize int64
	if info, err := v.file.Stat(); err == nil {
		fileSize = info.Size()
	}
	var activeData int64
	for _, e := range v.index {
		activeData += int64(e.DataSize)
	}
	fragPct := 0.0
	if fileSize > 0 {
		fragPct = math.Round((float64(v.deletedBytes)/float64(fileSize))*10000) / 100
	}
	return VolumeStats{
		VolumeID:         v.volumeID,
		FilePath:         v.filePath,
		FileSizeBytes:    fileSize,
		ActiveNeedles:    len(v.index),
		ActiveDataBytes:  activeData,
		DeletedNeedles:   v.deletedNeedles,
		DeletedBytes:     v.deletedBytes,
		FragmentationPct: fragPct,
	}
}

// Close closes the underlying volume file descriptor.
func (v *Volume) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.file != nil {
		err := v.file.Close()
		v.file = nil
		return err
	}
	return nil
}

// VolumeManager maintains all open Haystack volumes on a storage node.
type VolumeManager struct {
	dataDir string
	mu      sync.RWMutex
	volumes map[int]*Volume
}

// NewVolumeManager discovers existing `.haystack` files and initializes default volume IDs.
func NewVolumeManager(dataDir string, defaultIDs []int) (*VolumeManager, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	vm := &VolumeManager{
		dataDir: dataDir,
		volumes: make(map[int]*Volume),
	}

	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "vol_") && strings.HasSuffix(name, ".haystack") {
			idStr := strings.TrimSuffix(strings.TrimPrefix(name, "vol_"), ".haystack")
			if vid, convErr := strconv.Atoi(idStr); convErr == nil {
				vol, openErr := OpenVolume(vid, dataDir)
				if openErr != nil {
					return nil, openErr
				}
				vm.volumes[vid] = vol
			}
		}
	}

	for _, vid := range defaultIDs {
		if _, exists := vm.volumes[vid]; !exists {
			vol, openErr := OpenVolume(vid, dataDir)
			if openErr != nil {
				return nil, openErr
			}
			vm.volumes[vid] = vol
		}
	}
	return vm, nil
}

func (vm *VolumeManager) Get(volumeID int) *Volume {
	vm.mu.RLock()
	defer vm.mu.RUnlock()
	return vm.volumes[volumeID]
}

func (vm *VolumeManager) GetOrCreate(volumeID int) (*Volume, error) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if vol, ok := vm.volumes[volumeID]; ok {
		return vol, nil
	}
	vol, err := OpenVolume(volumeID, vm.dataDir)
	if err != nil {
		return nil, err
	}
	vm.volumes[volumeID] = vol
	return vol, nil
}

func (vm *VolumeManager) ListStats() []VolumeStats {
	vm.mu.RLock()
	ids := make([]int, 0, len(vm.volumes))
	for id := range vm.volumes {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	out := make([]VolumeStats, 0, len(ids))
	for _, id := range ids {
		out = append(out, vm.volumes[id].Stats())
	}
	vm.mu.RUnlock()
	return out
}

func (vm *VolumeManager) CloseAll() {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	for _, v := range vm.volumes {
		_ = v.Close()
	}
	vm.volumes = make(map[int]*Volume)
}
