package filefs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"syscall"
	"time"

	"github.com/absfs/absfs"
	"github.com/absfs/inode"
)

var errClosed = errors.New("use of closed file")

// File represents an open file in the file-backed filesystem.
type File struct {
	fs *FileSystem

	name  string
	flags int
	node  *inode.Inode

	offset    int64
	diroffset int
}

func (f *File) Name() string {
	return f.name
}

func (f *File) Read(p []byte) (int, error) {
	if f.flags&absfs.O_ACCESS == os.O_WRONLY {
		return 0, &os.PathError{Op: "read", Path: f.name, Err: syscall.EBADF}
	}
	if f.node == nil {
		return 0, &os.PathError{Op: "read", Path: f.name, Err: syscall.EBADF}
	}
	if f.node.IsDir() {
		size, _ := f.fs.store.Stat(f.node.Ino)
		if size == 0 {
			return 0, &os.PathError{Op: "read", Path: f.name, Err: syscall.EISDIR}
		}
	}

	n, err := f.fs.store.ReadAt(f.node.Ino, p, f.offset)
	f.offset += int64(n)
	if err == io.EOF && n > 0 {
		return n, nil
	}
	return n, err
}

func (f *File) ReadAt(b []byte, off int64) (int, error) {
	if f.flags&absfs.O_ACCESS == os.O_WRONLY {
		return 0, os.ErrPermission
	}
	if f.node == nil {
		return 0, &os.PathError{Op: "read", Path: f.name, Err: syscall.EBADF}
	}
	return f.fs.store.ReadAt(f.node.Ino, b, off)
}

func (f *File) Write(p []byte) (int, error) {
	if f.flags&absfs.O_ACCESS == os.O_RDONLY {
		return 0, &os.PathError{Op: "write", Path: f.name, Err: syscall.EBADF}
	}
	if f.node == nil {
		return 0, &os.PathError{Op: "write", Path: f.name, Err: syscall.EBADF}
	}

	writeOffset := f.offset
	if f.flags&os.O_APPEND != 0 {
		writeOffset = f.node.Size
	}

	n, err := f.fs.store.WriteAt(f.node.Ino, p, writeOffset)
	if err != nil {
		return n, err
	}

	newOffset := writeOffset + int64(n)
	f.offset = newOffset
	if newOffset > f.node.Size {
		f.node.Size = newOffset
	}
	return n, nil
}

func (f *File) WriteAt(b []byte, off int64) (int, error) {
	if f.flags&absfs.O_ACCESS == os.O_RDONLY {
		return 0, &os.PathError{Op: "write", Path: f.name, Err: syscall.EBADF}
	}
	if f.node == nil {
		return 0, &os.PathError{Op: "write", Path: f.name, Err: syscall.EBADF}
	}
	n, err := f.fs.store.WriteAt(f.node.Ino, b, off)
	if err != nil {
		return n, err
	}
	newSize := off + int64(n)
	if newSize > f.node.Size {
		f.node.Size = newSize
	}
	return n, nil
}

func (f *File) Close() error {
	f.node = nil
	return nil
}

func (f *File) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		f.offset = offset
	case io.SeekCurrent:
		f.offset += offset
	case io.SeekEnd:
		size, err := f.fs.store.Stat(f.node.Ino)
		if err != nil {
			return 0, err
		}
		f.offset = size + offset
	}
	if f.offset < 0 {
		f.offset = 0
	}
	return f.offset, nil
}

func (f *File) Stat() (os.FileInfo, error) {
	if f.node == nil {
		return nil, &os.PathError{Op: "stat", Path: f.name, Err: syscall.EBADF}
	}
	return &fileinfo{path.Base(f.name), f.node}, nil
}

func (f *File) Sync() error {
	return nil
}

func (f *File) Readdir(n int) ([]os.FileInfo, error) {
	if f.flags&absfs.O_ACCESS == os.O_WRONLY {
		return nil, os.ErrPermission
	}
	if f.node == nil {
		return nil, &os.PathError{Op: "readdir", Path: f.name, Err: errClosed}
	}
	if !f.node.IsDir() {
		return nil, syscall.ENOTDIR
	}

	var dirs []*inode.DirEntry
	for _, entry := range f.node.Dir {
		if entry.Name() != "." && entry.Name() != ".." {
			dirs = append(dirs, entry)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name() < dirs[j].Name() })

	if n < 1 {
		infos := make([]os.FileInfo, len(dirs))
		for i, entry := range dirs {
			infos[i] = &fileinfo{entry.Name(), entry.Inode}
		}
		f.diroffset = len(dirs)
		return infos, nil
	}

	if f.diroffset >= len(dirs) {
		return nil, io.EOF
	}

	end := f.diroffset + n
	if end > len(dirs) {
		end = len(dirs)
	}
	count := end - f.diroffset
	infos := make([]os.FileInfo, count)
	for i, entry := range dirs[f.diroffset:end] {
		infos[i] = &fileinfo{entry.Name(), entry.Inode}
	}
	f.diroffset = end
	return infos, nil
}

func (f *File) Readdirnames(n int) ([]string, error) {
	var list []string
	if f.flags&absfs.O_ACCESS == os.O_WRONLY {
		return list, os.ErrPermission
	}
	if f.node == nil {
		return list, &os.PathError{Op: "readdirnames", Path: f.name, Err: errClosed}
	}
	if !f.node.IsDir() {
		return list, syscall.ENOTDIR
	}

	var dirs []*inode.DirEntry
	for _, entry := range f.node.Dir {
		if entry.Name() != "." && entry.Name() != ".." {
			dirs = append(dirs, entry)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name() < dirs[j].Name() })

	if n < 1 {
		list = make([]string, len(dirs))
		for i, entry := range dirs {
			list[i] = entry.Name()
		}
		f.diroffset = len(dirs)
		return list, nil
	}

	if f.diroffset >= len(dirs) {
		return list, io.EOF
	}

	end := f.diroffset + n
	if end > len(dirs) {
		end = len(dirs)
	}
	count := end - f.diroffset
	list = make([]string, count)
	for i, entry := range dirs[f.diroffset:end] {
		list[i] = entry.Name()
	}
	f.diroffset = end
	return list, nil
}

func (f *File) ReadDir(n int) ([]fs.DirEntry, error) {
	if f.node == nil {
		return nil, &os.PathError{Op: "readdir", Path: f.name, Err: syscall.EBADF}
	}
	if !f.node.IsDir() {
		return nil, syscall.ENOTDIR
	}

	var dirs []*inode.DirEntry
	for _, entry := range f.node.Dir {
		if entry.Name() != "." && entry.Name() != ".." {
			dirs = append(dirs, entry)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name() < dirs[j].Name() })

	if n < 1 {
		if f.diroffset >= len(dirs) {
			return nil, nil
		}
		remaining := len(dirs) - f.diroffset
		entries := make([]fs.DirEntry, remaining)
		for i, entry := range dirs[f.diroffset:] {
			entries[i] = &dirEntry{
				name: entry.Name(),
				info: &fileinfo{entry.Name(), entry.Inode},
			}
		}
		f.diroffset = len(dirs)
		return entries, nil
	}

	if f.diroffset >= len(dirs) {
		return nil, io.EOF
	}

	end := f.diroffset + n
	if end > len(dirs) {
		end = len(dirs)
	}
	count := end - f.diroffset
	entries := make([]fs.DirEntry, count)
	for i, entry := range dirs[f.diroffset:end] {
		entries[i] = &dirEntry{
			name: entry.Name(),
			info: &fileinfo{entry.Name(), entry.Inode},
		}
	}
	f.diroffset = end
	return entries, nil
}

func (f *File) Truncate(size int64) error {
	if f.flags&absfs.O_ACCESS == os.O_RDONLY {
		return os.ErrPermission
	}
	if f.node == nil {
		return &os.PathError{Op: "truncate", Path: f.name, Err: syscall.EBADF}
	}
	if err := f.fs.store.Truncate(f.node.Ino, size); err != nil {
		return err
	}
	f.node.Size = size
	return nil
}

func (f *File) WriteString(s string) (int, error) {
	return f.Write([]byte(s))
}

// fileinfo implements os.FileInfo.
type fileinfo struct {
	name string
	node *inode.Inode
}

func (i *fileinfo) Name() string        { return i.name }
func (i *fileinfo) Size() int64         { return i.node.Size }
func (i *fileinfo) ModTime() time.Time  { return i.node.Mtime() }
func (i *fileinfo) Mode() os.FileMode   { return i.node.Mode }
func (i *fileinfo) Sys() interface{}    { return i.node }
func (i *fileinfo) IsDir() bool         { return i.node.IsDir() }

// dirEntry implements fs.DirEntry.
type dirEntry struct {
	name string
	info *fileinfo
}

func (d *dirEntry) Name() string               { return d.name }
func (d *dirEntry) IsDir() bool                { return d.info.IsDir() }
func (d *dirEntry) Type() fs.FileMode          { return d.info.Mode().Type() }
func (d *dirEntry) Info() (fs.FileInfo, error)  { return d.info, nil }
