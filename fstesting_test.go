package filefs_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/absfs/filefs"
	"github.com/absfs/fstesting"
)

func TestFileSystemSuite(t *testing.T) {
	tmpDir := t.TempDir()
	backingFile := filepath.Join(tmpDir, "test.fs")

	fs, err := filefs.New(backingFile, 16*1024*1024) // 16 MB
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	t.Cleanup(func() { fs.Close() })

	// Create /tmp for the test suite
	fs.MkdirAll("/tmp", 0755)

	suite := &fstesting.Suite{
		FS: fs,
		Features: fstesting.Features{
			Symlinks:    true,
			Permissions: true,
			Timestamps:  true,
		},
	}
	suite.Run(t)
}

func TestCreateAndReopen(t *testing.T) {
	tmpDir := t.TempDir()
	backingFile := filepath.Join(tmpDir, "persist.fs")

	// Create filesystem and write data
	fs, err := filefs.New(backingFile, 4*1024*1024)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	fs.MkdirAll("/data", 0755)
	f, err := fs.Create("/data/hello.txt")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	f.Write([]byte("hello, world"))
	f.Close()

	// Close (persists metadata)
	if err := fs.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Reopen and verify
	fs2, err := filefs.New(backingFile, 0) // size ignored for existing
	if err != nil {
		t.Fatalf("Reopen failed: %v", err)
	}
	defer fs2.Close()

	data, err := fs2.ReadFile("/data/hello.txt")
	if err != nil {
		t.Fatalf("ReadFile after reopen failed: %v", err)
	}
	if string(data) != "hello, world" {
		t.Errorf("content mismatch: got %q, want %q", data, "hello, world")
	}

	// Verify directory structure persisted
	entries, err := fs2.ReadDir("/data")
	if err != nil {
		t.Fatalf("ReadDir after reopen failed: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("expected 1 entry, got %d", len(entries))
	}
}

func TestCapacityAndFree(t *testing.T) {
	tmpDir := t.TempDir()
	backingFile := filepath.Join(tmpDir, "capacity.fs")

	fs, err := filefs.New(backingFile, 2*1024*1024) // 2 MB
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer fs.Close()

	capacity := fs.Capacity()
	free := fs.Free()

	if capacity <= 0 {
		t.Errorf("capacity should be positive, got %d", capacity)
	}
	if free <= 0 {
		t.Errorf("free should be positive, got %d", free)
	}
	if free > capacity {
		t.Errorf("free (%d) should not exceed capacity (%d)", free, capacity)
	}

	// Write some data
	f, _ := fs.Create("/bigfile")
	data := make([]byte, 100*1024) // 100 KB
	for i := range data {
		data[i] = byte(i % 256)
	}
	f.Write(data)
	f.Close()

	newFree := fs.Free()
	if newFree >= free {
		t.Errorf("free space should decrease after write: before=%d after=%d", free, newFree)
	}
}

func TestFixedSize(t *testing.T) {
	tmpDir := t.TempDir()
	backingFile := filepath.Join(tmpDir, "fixed.fs")
	size := int64(4 * 1024 * 1024) // 4 MB

	fs, err := filefs.New(backingFile, size)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	// Write some data
	f, _ := fs.Create("/test.txt")
	f.Write([]byte("test data"))
	f.Close()
	fs.Close()

	// Verify the backing file is exactly the specified size
	info, err := os.Stat(backingFile)
	if err != nil {
		t.Fatalf("Stat backing file: %v", err)
	}
	if info.Size() != size {
		t.Errorf("backing file size: got %d, want %d", info.Size(), size)
	}
}

func TestMinSize(t *testing.T) {
	tmpDir := t.TempDir()
	backingFile := filepath.Join(tmpDir, "tiny.fs")

	// Should fail for files that are too small
	_, err := filefs.New(backingFile, 1024) // 1 KB - too small
	if err == nil {
		t.Error("expected error for size below minimum")
	}
}
