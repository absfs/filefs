// Package filefs provides a fixed-size file-backed filesystem implementation
// that conforms to the absfs.FileSystem interface.
//
// filefs is designed for critical systems where storage availability must be
// guaranteed regardless of host disk pressure. It pre-allocates a single file
// of fixed size on the host filesystem, then manages that space internally
// using block allocation. Once created, the backing file's size never changes,
// so even if other processes fill the host disk completely, filefs continues
// to operate within its pre-allocated space.
//
// This is analogous to how operating systems use disk partitions to isolate
// critical storage from user activity, but without requiring kernel-level
// partition management.
//
// # Usage
//
//	// Create a 64 MB filesystem backed by a single file
//	fs, err := filefs.New("/var/lib/myapp/storage.fs", 64*1024*1024)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer fs.Close()
//
//	// Use like any absfs.FileSystem
//	f, _ := fs.Create("/config/app.json")
//	f.Write([]byte(`{"key": "value"}`))
//	f.Close()
//
//	// Sync persists metadata (data writes go directly to the backing file)
//	fs.Sync()
//
// # Persistence
//
// File data is written directly to the backing file on every Write call.
// Metadata (directory tree, file sizes, block mappings) is persisted on
// Sync() and Close(). After a crash, reopening the file recovers the last
// synced state.
//
// # Thread Safety
//
// FileSystem is safe for concurrent use by multiple goroutines.
package filefs

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/absfs/absfs"
	"github.com/absfs/inode"
)

// FileSystem represents a fixed-size file-backed filesystem.
type FileSystem struct {
	Umask   os.FileMode
	Tempdir string

	root *inode.Inode
	cwd  string
	dir  *inode.Inode
	ino  *inode.Ino

	store    *FileByteStore
	symlinks sync.Map // uint64 -> string

	sb   superblock
	path string // path to the backing file
}

// New creates or opens a filefs filesystem at the given path.
//
// If the file does not exist, it is created and formatted with the given size.
// If the file already exists, it is opened and the existing filesystem is loaded;
// the size parameter is ignored in this case.
//
// The size must be at least 1 MB.
func New(filepath string, size int64) (*FileSystem, error) {
	// Check if file exists
	_, err := os.Stat(filepath)
	if os.IsNotExist(err) {
		if size < minFileSize {
			return nil, fmt.Errorf("filefs: size %d too small (minimum %d)", size, minFileSize)
		}
		return createNew(filepath, size)
	}
	if err != nil {
		return nil, fmt.Errorf("filefs: stat %s: %w", filepath, err)
	}
	return openExisting(filepath)
}

// createNew formats and initializes a new filefs filesystem.
func createNew(filepath string, size int64) (*FileSystem, error) {
	file, err := os.Create(filepath)
	if err != nil {
		return nil, fmt.Errorf("filefs: create %s: %w", filepath, err)
	}

	// Pre-allocate the file to the fixed size
	if err := file.Truncate(size); err != nil {
		file.Close()
		os.Remove(filepath)
		return nil, fmt.Errorf("filefs: truncate to %d: %w", size, err)
	}

	// Force allocation of blocks on disk (not just sparse)
	// Write a byte at the end to ensure the space is reserved
	if _, err := file.WriteAt([]byte{0}, size-1); err != nil {
		file.Close()
		os.Remove(filepath)
		return nil, fmt.Errorf("filefs: allocate space: %w", err)
	}

	// Compute layout and write superblock
	sb := computeLayout(size, defaultBlockSize)
	if err := sb.writeTo(file, 0); err != nil {
		file.Close()
		os.Remove(filepath)
		return nil, fmt.Errorf("filefs: write superblock: %w", err)
	}

	// Initialize bitmap (all blocks free)
	bm := newBitmap(sb.NumBlocks)

	// Build filesystem
	fs := &FileSystem{
		Umask:   0755,
		Tempdir: "/tmp",
		path:    filepath,
		sb:      sb,
	}
	fs.ino = new(inode.Ino)
	fs.root = fs.ino.NewDir(fs.Umask)
	fs.cwd = "/"
	fs.dir = fs.root
	fs.store = newFileByteStore(file, defaultBlockSize, int64(sb.DataOff), bm)

	// Persist initial state
	if err := fs.Sync(); err != nil {
		file.Close()
		return nil, fmt.Errorf("filefs: initial sync: %w", err)
	}

	return fs, nil
}

// openExisting opens an existing filefs backing file and restores state.
func openExisting(filepath string) (*FileSystem, error) {
	file, err := os.OpenFile(filepath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("filefs: open %s: %w", filepath, err)
	}

	// Read superblock
	var sb superblock
	if err := sb.readFrom(file, 0); err != nil {
		file.Close()
		return nil, fmt.Errorf("filefs: %w", err)
	}

	// Load bitmap
	bm, err := loadBitmapFromFile(file, &sb)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("filefs: %w", err)
	}

	// Build filesystem with empty state
	fs := &FileSystem{
		Umask:   0755,
		Tempdir: "/tmp",
		path:    filepath,
		sb:      sb,
	}
	fs.ino = new(inode.Ino)
	fs.store = newFileByteStore(file, int(sb.BlockSize), int64(sb.DataOff), bm)

	// Load metadata
	pfs, err := loadMetadata(file, &sb)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("filefs: %w", err)
	}

	if pfs != nil {
		fs.restoreFromMetadata(pfs)
	} else {
		// No metadata: start fresh
		fs.root = fs.ino.NewDir(fs.Umask)
		fs.cwd = "/"
		fs.dir = fs.root
	}

	return fs, nil
}

// Sync persists the filesystem metadata to the backing file.
// File data is already written on each Write call; Sync saves the
// directory tree, block mappings, and allocation bitmap.
func (fs *FileSystem) Sync() error {
	if err := fs.saveBitmap(); err != nil {
		return fmt.Errorf("filefs: save bitmap: %w", err)
	}
	if err := fs.saveMetadata(); err != nil {
		return fmt.Errorf("filefs: save metadata: %w", err)
	}
	return fs.store.file.Sync()
}

// Close syncs metadata and closes the backing file.
func (fs *FileSystem) Close() error {
	if err := fs.Sync(); err != nil {
		fs.store.file.Close()
		return err
	}
	return fs.store.file.Close()
}

// Free returns the number of free bytes available in the filesystem.
func (fs *FileSystem) Free() int64 {
	return int64(fs.store.freeBlocks()) * int64(fs.sb.BlockSize)
}

// Capacity returns the total data capacity in bytes.
func (fs *FileSystem) Capacity() int64 {
	return int64(fs.sb.NumBlocks) * int64(fs.sb.BlockSize)
}

// --- absfs.FileSystem interface implementation ---

func (fs *FileSystem) Rename(oldpath, newpath string) error {
	linkErr := &os.LinkError{Op: "rename", Old: oldpath, New: newpath}
	if oldpath == "/" {
		linkErr.Err = syscall.EINVAL
		return linkErr
	}
	if !path.IsAbs(oldpath) {
		oldpath = path.Join(fs.cwd, oldpath)
	}
	if !path.IsAbs(newpath) {
		newpath = path.Join(fs.cwd, newpath)
	}
	if err := fs.root.Rename(oldpath, newpath); err != nil {
		linkErr.Err = err
		return linkErr
	}
	return nil
}

func (fs *FileSystem) Chdir(name string) error {
	if name == "/" {
		fs.cwd = "/"
		fs.dir = fs.root
		return nil
	}
	wd := fs.root
	cwd := name
	if !path.IsAbs(name) {
		cwd = path.Join(fs.cwd, name)
		wd = fs.dir
	}
	node, err := wd.Resolve(name)
	if err != nil {
		return &os.PathError{Op: "chdir", Path: name, Err: err}
	}
	if !node.IsDir() {
		return &os.PathError{Op: "chdir", Path: name, Err: syscall.ENOTDIR}
	}
	fs.cwd = cwd
	fs.dir = node
	return nil
}

func (fs *FileSystem) Getwd() (string, error) {
	return fs.cwd, nil
}

func (fs *FileSystem) TempDir() string {
	return fs.Tempdir
}

func (fs *FileSystem) Open(name string) (absfs.File, error) {
	return fs.OpenFile(name, os.O_RDONLY, 0)
}

func (fs *FileSystem) Create(name string) (absfs.File, error) {
	return fs.OpenFile(name, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
}

func (fs *FileSystem) OpenFile(name string, flag int, perm os.FileMode) (absfs.File, error) {
	if name == "/" {
		return &File{fs: fs, name: name, flags: flag, node: fs.root}, nil
	}
	if name == "." {
		return &File{fs: fs, name: name, flags: flag, node: fs.dir}, nil
	}

	wd := fs.root
	if !path.IsAbs(name) {
		wd = fs.dir
	}

	var exists bool
	node, err := wd.Resolve(name)
	if err == nil {
		exists = true
		if node.Mode&os.ModeSymlink != 0 {
			resolvedNode, err := fs.fileStat(fs.cwd, name)
			if err != nil {
				if flag&os.O_CREATE == 0 {
					return &absfs.InvalidFile{Path: name}, err
				}
				return &absfs.InvalidFile{Path: name}, err
			}
			node = resolvedNode
		}
	}

	dir, filename := path.Split(name)
	dir = path.Clean(dir)
	parent, err := wd.Resolve(dir)
	if err != nil {
		return nil, err
	}

	access := flag & absfs.O_ACCESS
	create := flag&os.O_CREATE != 0
	truncate := flag&os.O_TRUNC != 0

	if !exists && !create {
		return &absfs.InvalidFile{Path: name}, &os.PathError{Op: "open", Path: name, Err: syscall.ENOENT}
	}
	if exists {
		if create && flag&os.O_EXCL != 0 {
			return &absfs.InvalidFile{Path: name}, &os.PathError{Op: "open", Path: name, Err: syscall.EEXIST}
		}
		if node.IsDir() {
			if access != os.O_RDONLY || truncate {
				return &absfs.InvalidFile{Path: name}, &os.PathError{Op: "open", Path: name, Err: syscall.EISDIR}
			}
		}
		if truncate {
			fs.store.Truncate(node.Ino, 0)
			node.Size = 0
		}
	} else {
		if !create {
			return &absfs.InvalidFile{Path: name}, &os.PathError{Op: "open", Path: name, Err: syscall.ENOENT}
		}
		node = fs.ino.New(fs.Umask & perm)
		if err := parent.Link(filename, node); err != nil {
			return &absfs.InvalidFile{Path: name}, &os.PathError{Op: "open", Path: name, Err: err}
		}
	}

	if !create {
		if access == os.O_RDONLY && node.Mode&absfs.OS_ALL_R == 0 ||
			access == os.O_WRONLY && node.Mode&absfs.OS_ALL_W == 0 ||
			access == os.O_RDWR && (node.Mode&absfs.OS_ALL_R == 0 || node.Mode&absfs.OS_ALL_W == 0) {
			return &absfs.InvalidFile{Path: name}, &os.PathError{Op: "open", Path: name, Err: os.ErrPermission}
		}
	}
	return &File{fs: fs, name: name, flags: flag, node: node}, nil
}

func (fs *FileSystem) Truncate(name string, size int64) error {
	p := inode.Abs(fs.cwd, name)
	child, err := fs.root.Resolve(p)
	if err != nil {
		return err
	}
	if err := fs.store.Truncate(child.Ino, size); err != nil {
		return err
	}
	child.Size = size
	return nil
}

func (fs *FileSystem) Mkdir(name string, perm os.FileMode) error {
	wd := fs.root
	abs := name
	if !path.IsAbs(abs) {
		abs = path.Join(fs.cwd, abs)
		wd = fs.dir
	}
	if _, err := wd.Resolve(name); err == nil {
		return &os.PathError{Op: "mkdir", Path: name, Err: syscall.EEXIST}
	}

	parent := fs.root
	dir, filename := path.Split(abs)
	dir = path.Clean(dir)
	var err error
	if dir != "/" {
		parent, err = fs.root.Resolve(strings.TrimLeft(dir, "/"))
		if err != nil {
			return &os.PathError{Op: "mkdir", Path: dir, Err: err}
		}
	}

	child := fs.ino.NewDir(fs.Umask & perm)
	parent.Link(filename, child)
	child.Link("..", parent)
	return nil
}

func (fs *FileSystem) MkdirAll(name string, perm os.FileMode) error {
	name = inode.Abs(fs.cwd, name)
	dirPath := ""
	for _, p := range strings.Split(name, "/") {
		if p == "" {
			p = "/"
		}
		dirPath = path.Join(dirPath, p)
		fs.Mkdir(dirPath, perm)
	}
	return nil
}

func (fs *FileSystem) cleanupData(node *inode.Inode) {
	if node == nil {
		return
	}
	if node.IsDir() {
		for _, entry := range node.Dir {
			if entry.Name() != ".." && entry.Name() != "." {
				fs.cleanupData(entry.Inode)
			}
		}
	}
	fs.store.Remove(node.Ino)
}

func (fs *FileSystem) Remove(name string) error {
	wd := fs.root
	abs := name
	if !path.IsAbs(abs) {
		abs = path.Join(fs.cwd, abs)
		wd = fs.dir
	}
	child, err := wd.Resolve(name)
	if err != nil {
		return &os.PathError{Op: "remove", Path: name, Err: err}
	}
	if child.IsDir() && len(child.Dir) > 2 {
		return &os.PathError{Op: "remove", Path: name, Err: syscall.ENOTEMPTY}
	}

	parent := fs.root
	dir, filename := path.Split(abs)
	dir = path.Clean(dir)
	if dir != "/" {
		parent, err = fs.root.Resolve(strings.TrimLeft(dir, "/"))
		if err != nil {
			return &os.PathError{Op: "remove", Path: dir, Err: err}
		}
	}
	fs.cleanupData(child)
	return parent.Unlink(filename)
}

func (fs *FileSystem) RemoveAll(name string) error {
	wd := fs.root
	abs := name
	if !path.IsAbs(abs) {
		abs = path.Join(fs.cwd, abs)
		wd = fs.dir
	}
	child, err := wd.Resolve(name)
	if err != nil {
		return &os.PathError{Op: "remove", Path: name, Err: err}
	}

	parent := fs.root
	dir, filename := path.Split(abs)
	dir = path.Clean(dir)
	if dir != "/" {
		parent, err = fs.root.Resolve(strings.TrimLeft(dir, "/"))
		if err != nil {
			return &os.PathError{Op: "remove", Path: dir, Err: err}
		}
	}
	fs.cleanupData(child)
	child.UnlinkAll()
	return parent.Unlink(filename)
}

func (fs *FileSystem) Chtimes(name string, atime time.Time, mtime time.Time) error {
	node := fs.root
	name = inode.Abs(fs.cwd, name)
	if name != "/" {
		var err error
		node, err = fs.root.Resolve(strings.TrimLeft(name, "/"))
		if err != nil {
			return err
		}
	}
	node.SetAtime(atime)
	node.SetMtime(mtime)
	return nil
}

func (fs *FileSystem) Chown(name string, uid, gid int) error {
	node := fs.root
	name = inode.Abs(fs.cwd, name)
	if name != "/" {
		var err error
		node, err = fs.root.Resolve(name)
		if err != nil {
			return err
		}
	}
	node.Uid = uint32(uid)
	node.Gid = uint32(gid)
	return nil
}

func (fs *FileSystem) Chmod(name string, mode os.FileMode) error {
	node := fs.root
	name = inode.Abs(fs.cwd, name)
	if name != "/" {
		var err error
		node, err = fs.root.Resolve(strings.TrimLeft(name, "/"))
		if err != nil {
			return err
		}
	}
	node.Mode = mode
	return nil
}

func (fs *FileSystem) fileStat(cwd, name string) (*inode.Inode, error) {
	visited := make(map[uint64]bool)
	return fs.fileStatWithVisited(cwd, name, visited)
}

func (fs *FileSystem) fileStatWithVisited(cwd, name string, visited map[uint64]bool) (*inode.Inode, error) {
	name = inode.Abs(cwd, name)
	node, err := fs.root.Resolve(strings.TrimLeft(name, "/"))
	if err != nil {
		return nil, &os.PathError{Op: "stat", Path: name, Err: err}
	}
	if node.Mode&os.ModeSymlink == 0 {
		return node, nil
	}
	if visited[node.Ino] {
		return nil, &os.PathError{Op: "stat", Path: name, Err: syscall.ELOOP}
	}
	visited[node.Ino] = true
	targetVal, ok := fs.symlinks.Load(node.Ino)
	if !ok {
		return nil, &os.PathError{Op: "stat", Path: name, Err: syscall.EINVAL}
	}
	target := targetVal.(string)
	return fs.fileStatWithVisited(path.Dir(name), target, visited)
}

func (fs *FileSystem) Stat(name string) (os.FileInfo, error) {
	if name == "/" {
		return &fileinfo{"/", fs.root}, nil
	}
	node, err := fs.fileStat(fs.cwd, name)
	return &fileinfo{path.Base(name), node}, err
}

func (fs *FileSystem) Lstat(name string) (os.FileInfo, error) {
	if name == "/" {
		return &fileinfo{"/", fs.root}, nil
	}
	name = inode.Abs(fs.cwd, name)
	node, err := fs.root.Resolve(strings.TrimLeft(name, "/"))
	if err != nil {
		return nil, &os.PathError{Op: "lstat", Path: name, Err: err}
	}
	return &fileinfo{path.Base(name), node}, nil
}

func (fs *FileSystem) Lchown(name string, uid, gid int) error {
	if name == "/" {
		fs.root.Uid = uint32(uid)
		fs.root.Gid = uint32(gid)
		return nil
	}
	name = inode.Abs(fs.cwd, name)
	node, err := fs.root.Resolve(strings.TrimLeft(name, "/"))
	if err != nil {
		return err
	}
	node.Uid = uint32(uid)
	node.Gid = uint32(gid)
	return nil
}

func (fs *FileSystem) Readlink(name string) (string, error) {
	var ino uint64
	if name == "/" {
		ino = fs.root.Ino
	} else {
		node, err := fs.root.Resolve(strings.TrimLeft(name, "/"))
		if err != nil {
			return "", err
		}
		ino = node.Ino
	}
	targetVal, ok := fs.symlinks.Load(ino)
	if !ok {
		return "", nil
	}
	return targetVal.(string), nil
}

func (fs *FileSystem) Symlink(oldname, newname string) error {
	wd := fs.root
	abs := newname
	if !path.IsAbs(newname) {
		abs = path.Join(fs.cwd, newname)
		wd = fs.dir
	}
	if _, err := wd.Resolve(newname); err == nil {
		return &os.PathError{Op: "symlink", Path: newname, Err: syscall.EEXIST}
	}
	dir, filename := path.Split(abs)
	dir = path.Clean(dir)
	parent := fs.root
	var err error
	if dir != "/" {
		parent, err = fs.root.Resolve(strings.TrimLeft(dir, "/"))
		if err != nil {
			return &os.PathError{Op: "symlink", Path: newname, Err: err}
		}
	}
	newNode := fs.ino.New(os.ModeSymlink | 0777)
	if err := parent.Link(filename, newNode); err != nil {
		return &os.PathError{Op: "symlink", Path: newname, Err: err}
	}
	fs.symlinks.Store(newNode.Ino, oldname)
	return nil
}

func (fs *FileSystem) ReadDir(name string) ([]fs.DirEntry, error) {
	f, err := fs.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func (fs *FileSystem) ReadFile(name string) ([]byte, error) {
	f, err := fs.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	data := make([]byte, info.Size())
	n, err := io.ReadFull(f, data)
	if err != nil && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return data[:n], nil
}

func (fs *FileSystem) Sub(dir string) (fs.FS, error) {
	return absfs.FilerToFS(fs, dir)
}

func timeFromNano(ns int64) time.Time {
	return time.Unix(0, ns)
}
