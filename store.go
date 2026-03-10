package filefs

import (
	"io"
	"os"
	"sync"
	"syscall"

	"github.com/absfs/inode"
)

// Compile-time check that FileByteStore implements inode.ByteStore.
var _ inode.ByteStore = (*FileByteStore)(nil)

// FileByteStore implements inode.ByteStore using a fixed-size backing file.
//
// File data is stored in fixed-size blocks within the backing file. Each inode's
// data is mapped to an ordered list of block indices. Blocks are allocated from
// a bitmap-managed free pool.
//
// Thread Safety: All methods are safe for concurrent use. A mutex protects all
// state mutations and file I/O to ensure consistency.
type FileByteStore struct {
	mu sync.Mutex

	file      *os.File
	blockSize int

	// On-disk layout offsets
	dataOffset int64

	// Block allocation
	bm *bitmap

	// Inode -> blocks mapping
	blockMap map[uint64][]uint32
	sizes    map[uint64]int64
}

// newFileByteStore creates a new FileByteStore backed by the given file.
func newFileByteStore(file *os.File, blockSize int, dataOffset int64, bm *bitmap) *FileByteStore {
	return &FileByteStore{
		file:       file,
		blockSize:  blockSize,
		dataOffset: dataOffset,
		bm:         bm,
		blockMap:   make(map[uint64][]uint32),
		sizes:      make(map[uint64]int64),
	}
}

// blockFileOffset returns the byte offset in the backing file for the given
// data block index and offset within the block.
func (s *FileByteStore) blockFileOffset(blockIdx uint32, offInBlock int64) int64 {
	return s.dataOffset + int64(blockIdx)*int64(s.blockSize) + offInBlock
}

// ReadAt reads len(p) bytes from the inode's data at the given offset.
func (s *FileByteStore) ReadAt(ino uint64, p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	size := s.sizes[ino]
	if off >= size {
		return 0, io.EOF
	}

	blocks := s.blockMap[ino]
	totalRead := 0

	for off < size && totalRead < len(p) {
		blockIdx := int(off / int64(s.blockSize))
		blockOff := off % int64(s.blockSize)

		if blockIdx >= len(blocks) {
			break
		}

		// How much to read from this block
		readLen := int64(s.blockSize) - blockOff
		if readLen > int64(len(p)-totalRead) {
			readLen = int64(len(p) - totalRead)
		}
		if off+readLen > size {
			readLen = size - off
		}

		fileOff := s.blockFileOffset(blocks[blockIdx], blockOff)
		n, err := s.file.ReadAt(p[totalRead:totalRead+int(readLen)], fileOff)
		totalRead += n
		off += int64(n)

		if err != nil && err != io.EOF {
			return totalRead, err
		}
		if n < int(readLen) {
			return totalRead, io.EOF
		}
	}

	if totalRead < len(p) {
		return totalRead, io.EOF
	}
	return totalRead, nil
}

// WriteAt writes len(p) bytes to the inode's data at the given offset.
// Allocates new blocks as needed. Returns syscall.ENOSPC if the filesystem is full.
func (s *FileByteStore) WriteAt(ino uint64, p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	endOffset := off + int64(len(p))
	neededBlocks := int((endOffset + int64(s.blockSize) - 1) / int64(s.blockSize))

	blocks := s.blockMap[ino]

	// Allocate additional blocks if needed
	for len(blocks) < neededBlocks {
		blockIdx, err := s.bm.alloc()
		if err != nil {
			// Store what we have so far
			s.blockMap[ino] = blocks
			return 0, syscall.ENOSPC
		}
		// Zero the newly allocated block
		zeroBuf := make([]byte, s.blockSize)
		s.file.WriteAt(zeroBuf, s.blockFileOffset(blockIdx, 0))
		blocks = append(blocks, blockIdx)
	}
	s.blockMap[ino] = blocks

	// Write data across blocks
	totalWritten := 0
	writeOff := off

	for totalWritten < len(p) {
		blockIdx := int(writeOff / int64(s.blockSize))
		blockOff := writeOff % int64(s.blockSize)

		writeLen := int64(s.blockSize) - blockOff
		if writeLen > int64(len(p)-totalWritten) {
			writeLen = int64(len(p) - totalWritten)
		}

		fileOff := s.blockFileOffset(blocks[blockIdx], blockOff)
		n, err := s.file.WriteAt(p[totalWritten:totalWritten+int(writeLen)], fileOff)
		totalWritten += n
		writeOff += int64(n)

		if err != nil {
			// Update size if we extended
			if writeOff > s.sizes[ino] {
				s.sizes[ino] = writeOff
			}
			return totalWritten, err
		}
	}

	// Update logical size
	if endOffset > s.sizes[ino] {
		s.sizes[ino] = endOffset
	}

	return totalWritten, nil
}

// Truncate changes the logical size of the inode's data.
// Frees blocks beyond the new size. Allocates and zeroes blocks if extending.
func (s *FileByteStore) Truncate(ino uint64, size int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	blocks := s.blockMap[ino]
	oldSize := s.sizes[ino]

	if size == 0 {
		// Free all blocks
		for _, b := range blocks {
			s.bm.free(b)
		}
		delete(s.blockMap, ino)
		s.sizes[ino] = 0
		return nil
	}

	neededBlocks := int((size + int64(s.blockSize) - 1) / int64(s.blockSize))

	if neededBlocks < len(blocks) {
		// Shrink: free excess blocks
		for i := neededBlocks; i < len(blocks); i++ {
			s.bm.free(blocks[i])
		}
		blocks = blocks[:neededBlocks]
		s.blockMap[ino] = blocks
	} else if neededBlocks > len(blocks) {
		// Grow: allocate new blocks
		for len(blocks) < neededBlocks {
			blockIdx, err := s.bm.alloc()
			if err != nil {
				s.blockMap[ino] = blocks
				return syscall.ENOSPC
			}
			// Zero new block
			zeroBuf := make([]byte, s.blockSize)
			s.file.WriteAt(zeroBuf, s.blockFileOffset(blockIdx, 0))
			blocks = append(blocks, blockIdx)
		}
		s.blockMap[ino] = blocks
	}

	// If shrinking, zero the tail of the last block
	if size < oldSize && len(blocks) > 0 {
		lastBlockEnd := size % int64(s.blockSize)
		if lastBlockEnd > 0 {
			zeroLen := int64(s.blockSize) - lastBlockEnd
			zeroBuf := make([]byte, zeroLen)
			lastBlock := blocks[len(blocks)-1]
			s.file.WriteAt(zeroBuf, s.blockFileOffset(lastBlock, lastBlockEnd))
		}
	}

	s.sizes[ino] = size
	return nil
}

// Remove deletes all data associated with the inode.
func (s *FileByteStore) Remove(ino uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	blocks := s.blockMap[ino]
	for _, b := range blocks {
		s.bm.free(b)
	}
	delete(s.blockMap, ino)
	delete(s.sizes, ino)
	return nil
}

// Stat returns the current logical size of the inode's data.
func (s *FileByteStore) Stat(ino uint64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.sizes[ino], nil
}

// freeBlocks returns the number of free data blocks.
func (s *FileByteStore) freeBlocks() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bm.freeCount
}
