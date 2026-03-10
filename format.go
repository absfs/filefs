package filefs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// On-disk format for the filefs backing file.
//
// Layout:
//   Block 0:           Superblock (filesystem metadata)
//   Blocks 1..B:       Block allocation bitmap
//   Blocks B+1..B+R:   Reserved for metadata (inode tree serialization)
//   Blocks B+R+1..end: Data blocks

const (
	// superblockMagic identifies a filefs backing file.
	superblockMagic = "FILEFS01"

	// superblockVersion is the current on-disk format version.
	superblockVersion = 1

	// defaultBlockSize is the default block size in bytes.
	defaultBlockSize = 4096

	// defaultMetaBlocks is the default number of blocks reserved for metadata.
	defaultMetaBlocks = 256 // 1 MB at 4096 block size

	// minFileSize is the minimum backing file size (must fit superblock + bitmap + meta + some data).
	minFileSize = 1 << 20 // 1 MB
)

// superblock is the on-disk superblock stored in block 0.
type superblock struct {
	Magic      [8]byte  // "FILEFS01"
	Version    uint32   // format version
	BlockSize  uint32   // block size in bytes
	TotalSize  uint64   // total backing file size
	NumBlocks  uint64   // total number of data blocks
	FreeBlocks uint64   // number of free data blocks
	BitmapOff  uint64   // byte offset to bitmap region
	BitmapLen  uint64   // number of blocks in bitmap region
	MetaOff    uint64   // byte offset to metadata region
	MetaLen    uint64   // number of blocks in metadata region
	MetaUsed   uint64   // bytes of metadata actually written
	DataOff    uint64   // byte offset to data region
	NextIno    uint64   // next inode number to allocate
}

// superblockSize is the serialized size of the superblock struct.
const superblockSize = 8 + 4 + 4 + 8*9 // = 88 bytes

// writeTo writes the superblock to w in little-endian format.
func (sb *superblock) writeTo(w io.WriterAt, off int64) error {
	buf := make([]byte, defaultBlockSize)
	copy(buf[0:8], sb.Magic[:])
	binary.LittleEndian.PutUint32(buf[8:12], sb.Version)
	binary.LittleEndian.PutUint32(buf[12:16], sb.BlockSize)
	binary.LittleEndian.PutUint64(buf[16:24], sb.TotalSize)
	binary.LittleEndian.PutUint64(buf[24:32], sb.NumBlocks)
	binary.LittleEndian.PutUint64(buf[32:40], sb.FreeBlocks)
	binary.LittleEndian.PutUint64(buf[40:48], sb.BitmapOff)
	binary.LittleEndian.PutUint64(buf[48:56], sb.BitmapLen)
	binary.LittleEndian.PutUint64(buf[56:64], sb.MetaOff)
	binary.LittleEndian.PutUint64(buf[64:72], sb.MetaLen)
	binary.LittleEndian.PutUint64(buf[72:80], sb.MetaUsed)
	binary.LittleEndian.PutUint64(buf[80:88], sb.DataOff)
	binary.LittleEndian.PutUint64(buf[88:96], sb.NextIno)
	_, err := w.WriteAt(buf, off)
	return err
}

// readFrom reads the superblock from r at the given offset.
func (sb *superblock) readFrom(r io.ReaderAt, off int64) error {
	buf := make([]byte, defaultBlockSize)
	if _, err := r.ReadAt(buf, off); err != nil {
		return fmt.Errorf("read superblock: %w", err)
	}
	copy(sb.Magic[:], buf[0:8])
	if string(sb.Magic[:]) != superblockMagic {
		return errors.New("not a filefs filesystem (bad magic)")
	}
	sb.Version = binary.LittleEndian.Uint32(buf[8:12])
	if sb.Version != superblockVersion {
		return fmt.Errorf("unsupported filefs version %d", sb.Version)
	}
	sb.BlockSize = binary.LittleEndian.Uint32(buf[12:16])
	sb.TotalSize = binary.LittleEndian.Uint64(buf[16:24])
	sb.NumBlocks = binary.LittleEndian.Uint64(buf[24:32])
	sb.FreeBlocks = binary.LittleEndian.Uint64(buf[32:40])
	sb.BitmapOff = binary.LittleEndian.Uint64(buf[40:48])
	sb.BitmapLen = binary.LittleEndian.Uint64(buf[48:56])
	sb.MetaOff = binary.LittleEndian.Uint64(buf[56:64])
	sb.MetaLen = binary.LittleEndian.Uint64(buf[64:72])
	sb.MetaUsed = binary.LittleEndian.Uint64(buf[72:80])
	sb.DataOff = binary.LittleEndian.Uint64(buf[80:88])
	sb.NextIno = binary.LittleEndian.Uint64(buf[88:96])
	return nil
}

// computeLayout calculates the on-disk layout for a given file size and block size.
func computeLayout(totalSize int64, blockSize int) superblock {
	bs := uint64(blockSize)

	// Block 0 is the superblock
	bitmapOff := bs

	// Calculate how many blocks are available after superblock
	totalBlocks := uint64(totalSize) / bs
	remaining := totalBlocks - 1 // minus superblock

	// Bitmap: 1 bit per potential data block, bs*8 bits per bitmap block
	// We need to solve: bitmapBlocks + metaBlocks + dataBlocks = remaining
	// bitmapBlocks = ceil(dataBlocks / (bs * 8))
	// Use conservative estimate: assume all remaining are data blocks
	bitmapBlocks := (remaining + bs*8 - 1) / (bs * 8)
	if bitmapBlocks == 0 {
		bitmapBlocks = 1
	}

	metaBlocks := uint64(defaultMetaBlocks)

	// Data blocks are what's left
	dataBlocks := remaining - bitmapBlocks - metaBlocks
	if remaining < bitmapBlocks+metaBlocks {
		dataBlocks = 0
	}

	// Recalculate bitmap to fit exactly the data blocks
	bitmapBlocks = (dataBlocks + bs*8 - 1) / (bs * 8)
	if bitmapBlocks == 0 {
		bitmapBlocks = 1
	}
	dataBlocks = remaining - bitmapBlocks - metaBlocks

	metaOff := bitmapOff + bitmapBlocks*bs
	dataOff := metaOff + metaBlocks*bs

	var sb superblock
	copy(sb.Magic[:], superblockMagic)
	sb.Version = superblockVersion
	sb.BlockSize = uint32(blockSize)
	sb.TotalSize = uint64(totalSize)
	sb.NumBlocks = dataBlocks
	sb.FreeBlocks = dataBlocks
	sb.BitmapOff = bitmapOff
	sb.BitmapLen = bitmapBlocks
	sb.MetaOff = metaOff
	sb.MetaLen = metaBlocks
	sb.MetaUsed = 0
	sb.DataOff = dataOff
	sb.NextIno = 0
	return sb
}
