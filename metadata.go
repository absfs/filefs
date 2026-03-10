package filefs

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"os"

	"github.com/absfs/inode"
)

// persistedFS holds the serializable state of the entire filesystem.
type persistedFS struct {
	NextIno    uint64
	Umask      uint32
	Cwd        string
	Tempdir    string
	Inodes     []persistedInode
	DirEntries []persistedDirEntry
	Symlinks   []persistedSymlink
}

// persistedInode is the serializable representation of an inode.
type persistedInode struct {
	Ino    uint64
	Mode   uint32
	Nlink  uint64
	Size   int64
	Uid    uint32
	Gid    uint32
	Atime  int64 // unix nanoseconds
	Mtime  int64
	Ctime  int64
	Blocks []uint32 // data block indices
}

// persistedDirEntry records a parent-child relationship in the directory tree.
type persistedDirEntry struct {
	ParentIno uint64
	Name      string
	ChildIno  uint64
}

// persistedSymlink records a symlink target.
type persistedSymlink struct {
	Ino    uint64
	Target string
}

// saveMetadata serializes the filesystem state and writes it to the metadata region.
func (fs *FileSystem) saveMetadata() error {
	pfs := persistedFS{
		NextIno: uint64(*fs.ino),
		Umask:   uint32(fs.Umask),
		Cwd:     fs.cwd,
		Tempdir: fs.Tempdir,
	}

	// Walk the inode tree to collect all inodes and directory entries
	visited := make(map[uint64]bool)
	fs.walkInodes(fs.root, &pfs, visited)

	// Collect symlinks
	fs.symlinks.Range(func(key, value any) bool {
		pfs.Symlinks = append(pfs.Symlinks, persistedSymlink{
			Ino:    key.(uint64),
			Target: value.(string),
		})
		return true
	})

	// Encode with gob
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&pfs); err != nil {
		return fmt.Errorf("encode metadata: %w", err)
	}

	data := buf.Bytes()
	metaCapacity := int64(fs.sb.MetaLen) * int64(fs.sb.BlockSize)
	if int64(len(data)) > metaCapacity {
		return fmt.Errorf("metadata (%d bytes) exceeds reserved space (%d bytes)", len(data), metaCapacity)
	}

	// Write metadata to reserved region
	if _, err := fs.store.file.WriteAt(data, int64(fs.sb.MetaOff)); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}

	// Zero the rest of the metadata region to avoid stale data
	if remaining := metaCapacity - int64(len(data)); remaining > 0 {
		zeros := make([]byte, min64(remaining, 4096))
		off := int64(fs.sb.MetaOff) + int64(len(data))
		for remaining > 0 {
			n := min64(remaining, int64(len(zeros)))
			fs.store.file.WriteAt(zeros[:n], off)
			off += n
			remaining -= n
		}
	}

	// Update superblock with metadata size
	fs.sb.MetaUsed = uint64(len(data))
	fs.sb.FreeBlocks = fs.store.bm.freeCount
	fs.sb.NextIno = uint64(*fs.ino)
	return fs.sb.writeTo(fs.store.file, 0)
}

// walkInodes recursively collects inode data and directory entries.
func (fs *FileSystem) walkInodes(node *inode.Inode, pfs *persistedFS, visited map[uint64]bool) {
	if node == nil || visited[node.Ino] {
		return
	}
	visited[node.Ino] = true

	// Collect inode metadata
	fs.store.mu.Lock()
	blocks := make([]uint32, len(fs.store.blockMap[node.Ino]))
	copy(blocks, fs.store.blockMap[node.Ino])
	size := fs.store.sizes[node.Ino]
	fs.store.mu.Unlock()

	pi := persistedInode{
		Ino:    node.Ino,
		Mode:   uint32(node.Mode),
		Nlink:  node.Nlink,
		Size:   size,
		Uid:    node.Uid,
		Gid:    node.Gid,
		Atime:  node.Atime().UnixNano(),
		Mtime:  node.Mtime().UnixNano(),
		Ctime:  node.Ctime().UnixNano(),
		Blocks: blocks,
	}
	pfs.Inodes = append(pfs.Inodes, pi)

	// If directory, collect entries and recurse
	if !node.IsDir() {
		return
	}

	entries := node.ReadDir()
	for _, entry := range entries {
		name := entry.Name()
		if name == "." || name == ".." {
			continue
		}
		pfs.DirEntries = append(pfs.DirEntries, persistedDirEntry{
			ParentIno: node.Ino,
			Name:      name,
			ChildIno:  entry.Inode.Ino,
		})
		fs.walkInodes(entry.Inode, pfs, visited)
	}
}

// loadMetadata reads and deserializes the filesystem state from the metadata region.
func loadMetadata(file *os.File, sb *superblock) (*persistedFS, error) {
	if sb.MetaUsed == 0 {
		return nil, nil
	}

	data := make([]byte, sb.MetaUsed)
	if _, err := file.ReadAt(data, int64(sb.MetaOff)); err != nil {
		return nil, fmt.Errorf("read metadata: %w", err)
	}

	var pfs persistedFS
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&pfs); err != nil {
		return nil, fmt.Errorf("decode metadata: %w", err)
	}
	return &pfs, nil
}

// restoreFromMetadata rebuilds the in-memory state from persisted metadata.
func (fs *FileSystem) restoreFromMetadata(pfs *persistedFS) {
	// Set filesystem-level state
	*fs.ino = inode.Ino(pfs.NextIno)
	fs.Umask = os.FileMode(pfs.Umask)
	fs.cwd = pfs.Cwd
	fs.Tempdir = pfs.Tempdir

	// Build inode lookup table
	inodeMap := make(map[uint64]*inode.Inode, len(pfs.Inodes))

	for _, pi := range pfs.Inodes {
		var node *inode.Inode
		if os.FileMode(pi.Mode)&os.ModeDir != 0 {
			node = fs.ino.NewDir(os.FileMode(pi.Mode) &^ os.ModeDir)
		} else {
			node = fs.ino.New(os.FileMode(pi.Mode))
		}
		// Override the auto-assigned ino with the persisted one
		node.Ino = pi.Ino
		node.Mode = os.FileMode(pi.Mode)
		node.Nlink = pi.Nlink
		node.Size = pi.Size
		node.Uid = pi.Uid
		node.Gid = pi.Gid
		node.SetAtime(timeFromNano(pi.Atime))
		node.SetMtime(timeFromNano(pi.Mtime))
		node.SetCtime(timeFromNano(pi.Ctime))

		inodeMap[pi.Ino] = node

		// Restore block mapping in the store
		if len(pi.Blocks) > 0 {
			fs.store.mu.Lock()
			fs.store.blockMap[pi.Ino] = make([]uint32, len(pi.Blocks))
			copy(fs.store.blockMap[pi.Ino], pi.Blocks)
			fs.store.sizes[pi.Ino] = pi.Size
			fs.store.mu.Unlock()
		}
	}

	// Rebuild directory tree
	for _, de := range pfs.DirEntries {
		parent := inodeMap[de.ParentIno]
		child := inodeMap[de.ChildIno]
		if parent == nil || child == nil {
			continue
		}
		parent.Link(de.Name, child)
		if child.IsDir() {
			child.Link("..", parent)
		}
	}

	// Restore symlinks
	for _, sl := range pfs.Symlinks {
		fs.symlinks.Store(sl.Ino, sl.Target)
	}

	// Set root and resolve cwd
	if root, ok := inodeMap[1]; ok {
		fs.root = root
	}
	fs.dir = fs.root
	if fs.cwd != "/" {
		if node, err := fs.root.Resolve(fs.cwd[1:]); err == nil {
			fs.dir = node
		}
	}

	// Reset ino counter to be past all existing inodes
	*fs.ino = inode.Ino(pfs.NextIno)
}

// saveBitmap writes the block bitmap to the bitmap region of the backing file.
func (fs *FileSystem) saveBitmap() error {
	_, err := fs.store.file.WriteAt(fs.store.bm.bits, int64(fs.sb.BitmapOff))
	return err
}

// loadBitmapFromFile reads the block bitmap from the backing file.
func loadBitmapFromFile(file *os.File, sb *superblock) (*bitmap, error) {
	bitmapBytes := sb.BitmapLen * uint64(sb.BlockSize)
	data := make([]byte, bitmapBytes)
	if _, err := file.ReadAt(data, int64(sb.BitmapOff)); err != nil {
		return nil, fmt.Errorf("read bitmap: %w", err)
	}
	return loadBitmap(data, sb.NumBlocks), nil
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

