# filefs - Fixed-Size File-Backed Filesystem

[![GoDoc](https://godoc.org/github.com/absfs/filefs?status.svg)](https://godoc.org/github.com/absfs/filefs)

The `filefs` package implements the `absfs.FileSystem` interface using a single
pre-allocated file as backing storage.

filefs is designed for critical systems where storage availability must be
guaranteed regardless of host disk pressure. It pre-allocates a fixed-size file
on the host filesystem, then manages that space internally with block allocation.
Even if other processes fill the host disk completely, filefs continues to
operate within its reserved space.

This is analogous to how operating systems use disk partitions to isolate
critical storage from user activity, but without requiring kernel-level
partition management.

## Features

- **Guaranteed Storage**: Pre-allocates a fixed-size backing file, immune to host disk-full conditions
- **POSIX-like File Operations**: Create, Open, Read, Write, Seek, Truncate, Close
- **Directory Operations**: Mkdir, MkdirAll, Remove, RemoveAll, Chdir, Getwd, Readdir
- **Symbolic Links**: Full symlink support with cycle detection
- **File Permissions**: Chmod, Chown, Lchown with standard Unix-style permissions
- **File Metadata**: Stat, Lstat, modification times, ownership, and size tracking
- **Persistence**: Data writes go directly to disk; metadata is persisted on Sync/Close
- **Capacity Tracking**: Free() and Capacity() report available and total space
- **absfs Interface**: Full implementation of absfs.FileSystem and absfs.SymlinkFileSystem
- **Thread Safety**: All operations are safe for concurrent use

## Install

```bash
go get github.com/absfs/filefs
```

## Example Usage

```go
package main

import (
    "fmt"
    "log"

    "github.com/absfs/filefs"
)

func main() {
    // Create a 64 MB filesystem backed by a single file
    fs, err := filefs.New("/var/lib/myapp/storage.fs", 64*1024*1024)
    if err != nil {
        log.Fatal(err)
    }
    defer fs.Close()

    // Use like any absfs.FileSystem
    fs.MkdirAll("/config", 0755)

    f, _ := fs.Create("/config/app.json")
    f.Write([]byte(`{"key": "value"}`))
    f.Close()

    // Read it back
    data, _ := fs.ReadFile("/config/app.json")
    fmt.Println(string(data)) // {"key": "value"}

    // Check available space
    fmt.Printf("Free: %d MB / %d MB\n",
        fs.Free()/1024/1024,
        fs.Capacity()/1024/1024)
}
```

## When to Use filefs

**Use filefs when:**
- Your application must continue writing data even if the host disk fills up
- You need partition-like storage isolation without root privileges or OS support
- You're building a daemon, agent, or embedded system that requires guaranteed log/state storage
- You want a self-contained filesystem image that can be copied or backed up as a single file

**Use memfs instead when:**
- You don't need persistence (testing, scratch space)
- You don't need protection from host disk pressure

**Use osfs instead when:**
- You want to work with the real host filesystem directly
- You don't need isolation from disk-full conditions

## How It Works

### On-Disk Layout

The backing file is divided into fixed-size blocks (4096 bytes by default):

```
+-------------+----------------+------------------+------------------+
| Superblock  | Block Bitmap   | Metadata Region  | Data Blocks      |
| (1 block)   | (variable)     | (256 blocks)     | (remaining)      |
+-------------+----------------+------------------+------------------+
```

- **Superblock**: Filesystem parameters, layout offsets, free block count
- **Block Bitmap**: One bit per data block (0 = free, 1 = allocated)
- **Metadata Region**: Serialized directory tree, block mappings, and symlinks
- **Data Blocks**: File contents, allocated on demand from the free pool

### Persistence Model

- **File data** is written directly to the backing file on every `Write()` call. No buffering, no data loss window.
- **Metadata** (directory structure, file sizes, block allocation) is persisted when you call `Sync()` or `Close()`. After a crash, reopening recovers the last synced state.

```go
// Data is immediately on disk after Write
f, _ := fs.Create("/important.dat")
f.Write(criticalData)
f.Close()

// Persist the metadata so the file survives a restart
fs.Sync()
```

### Space Guarantees

When filefs creates the backing file, it pre-allocates the full size on disk.
This means:

1. The OS reserves the disk blocks immediately
2. Other processes filling the disk cannot reclaim this space
3. filefs operations that need more blocks check the internal bitmap, not the host disk
4. If the filefs is full, writes return `ENOSPC` — but this is independent of host disk state

This is the same principle behind dedicated partitions, loop-mounted filesystem
images, and pre-allocated database files like SQLite in WAL mode with
`journal_size_limit`.

## Thread Safety

filefs is thread-safe. The `FileByteStore` uses a mutex to protect block
allocation and file I/O. The `inode` package provides lock-free atomic
timestamps and mutex-protected directory operations. Multiple goroutines
can safely read and write different files concurrently.

For maximum throughput with heavy concurrent workloads, consider wrapping
with `lockfs` for reader-writer lock granularity at the filesystem level.

## Limitations

- **Fixed size**: The backing file size cannot be changed after creation. Choose a size that accommodates your expected usage with headroom.
- **Metadata region**: The metadata region is fixed at 1 MB (256 blocks). This is sufficient for tens of thousands of files/directories. Extremely large directory trees may exceed this limit.
- **Block size**: Fixed at 4096 bytes. Files smaller than one block still consume one full block. Very small files waste space; very large files work fine but require more block map entries.
- **No journaling**: Metadata is only persisted on `Sync()`/`Close()`. A crash between writes and sync loses metadata changes (file data already on disk is preserved, but the directory tree reverts to the last sync point).
- **Single-host**: The backing file should only be opened by one process at a time. No file locking is enforced between processes.

## Related

- [absfs](https://github.com/absfs/absfs) - The absfs filesystem interface
- [memfs](https://github.com/absfs/memfs) - In-memory filesystem (no persistence)
- [osfs](https://github.com/absfs/osfs) - Host OS filesystem wrapper
- [lockfs](https://github.com/absfs/lockfs) - Thread-safe filesystem wrapper
- [inode](https://github.com/absfs/inode) - Inode and directory tree primitives

## License

This project is governed by the MIT License. See [LICENSE](https://github.com/absfs/filefs/blob/master/LICENSE).
