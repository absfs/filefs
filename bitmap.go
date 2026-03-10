package filefs

import "errors"

// errNoSpace is returned when the filesystem has no free blocks.
var errNoSpace = errors.New("no space left on device")

// bitmap manages block allocation using a bit array.
// Bit 0 = free, bit 1 = allocated.
type bitmap struct {
	bits      []byte
	numBlocks uint64
	freeCount uint64
}

// newBitmap creates a bitmap for numBlocks data blocks, all initially free.
func newBitmap(numBlocks uint64) *bitmap {
	byteLen := (numBlocks + 7) / 8
	return &bitmap{
		bits:      make([]byte, byteLen),
		numBlocks: numBlocks,
		freeCount: numBlocks,
	}
}

// loadBitmap creates a bitmap from existing data.
func loadBitmap(data []byte, numBlocks uint64) *bitmap {
	bm := &bitmap{
		bits:      make([]byte, len(data)),
		numBlocks: numBlocks,
	}
	copy(bm.bits, data)

	// Count free blocks
	var used uint64
	for i := uint64(0); i < numBlocks; i++ {
		if bm.bits[i/8]&(1<<(i%8)) != 0 {
			used++
		}
	}
	bm.freeCount = numBlocks - used
	return bm
}

// alloc finds and allocates a free block, returning its index.
func (bm *bitmap) alloc() (uint32, error) {
	if bm.freeCount == 0 {
		return 0, errNoSpace
	}
	for i := uint64(0); i < bm.numBlocks; i++ {
		byteIdx := i / 8
		bitIdx := i % 8
		if bm.bits[byteIdx]&(1<<bitIdx) == 0 {
			bm.bits[byteIdx] |= 1 << bitIdx
			bm.freeCount--
			return uint32(i), nil
		}
	}
	return 0, errNoSpace
}

// free releases a block back to the free pool.
func (bm *bitmap) free(blockIdx uint32) {
	i := uint64(blockIdx)
	if i >= bm.numBlocks {
		return
	}
	byteIdx := i / 8
	bitIdx := i % 8
	if bm.bits[byteIdx]&(1<<bitIdx) != 0 {
		bm.bits[byteIdx] &^= 1 << bitIdx
		bm.freeCount++
	}
}

// isAllocated returns true if the block is allocated.
func (bm *bitmap) isAllocated(blockIdx uint32) bool {
	i := uint64(blockIdx)
	if i >= bm.numBlocks {
		return false
	}
	return bm.bits[i/8]&(1<<(i%8)) != 0
}
