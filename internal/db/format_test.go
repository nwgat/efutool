package db

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRoundTripSaveLoadStreamVerify(t *testing.T) {
	now := time.Now().UnixNano()
	orig := &Database{
		Header: Header{
			CreatedAt: now - 1000,
			UpdatedAt: now,
			Root:      "/mnt/nas/media",
		},
		Dirs: []DirEntry{
			{
				RelPath:    "b/sub",
				ModTime:    now,
				CreateTime: NoTime,
				Attrs:      16,
				Files: []FileEntry{
					{Name: "z.mkv", Size: 4096, ModTime: now, CreateTime: NoTime, Attrs: 32},
					{Name: "a, \"quoted\".txt", Size: 123, ModTime: now - 500, CreateTime: now - 600, Attrs: 33},
				},
			},
			{
				RelPath:    "",
				ModTime:    now - 200,
				CreateTime: NoTime,
				Attrs:      16,
				Files: []FileEntry{
					{Name: "readme.md", Size: 42, ModTime: now - 100, CreateTime: NoTime, Attrs: 32},
				},
			},
		},
	}

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.efudb")

	if err := Save(dbPath, orig); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// ReadHeader (O(1))
	hdr, err := ReadHeader(dbPath)
	if err != nil {
		t.Fatalf("ReadHeader failed: %v", err)
	}
	if hdr.Root != "/mnt/nas/media" || hdr.DirCount != 2 || hdr.FileCount != 3 || hdr.TotalSize != 4096+123+42 {
		t.Fatalf("unexpected header: %+v", hdr)
	}

	// Verify
	vhdr, err := Verify(dbPath)
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if vhdr != hdr {
		t.Fatalf("Verify header mismatch: %+v vs %+v", vhdr, hdr)
	}

	// Load
	loaded, err := Load(dbPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(loaded.Dirs) != 2 {
		t.Fatalf("expected 2 dirs, got %d", len(loaded.Dirs))
	}
	// Verify deterministic sort order ("" before "b/sub", "a..." before "z.mkv").
	if loaded.Dirs[0].RelPath != "" || loaded.Dirs[1].RelPath != "b/sub" {
		t.Fatalf("dirs not sorted: %+v", loaded.Dirs)
	}
	if loaded.Dirs[1].Files[0].Name != "a, \"quoted\".txt" || loaded.Dirs[1].Files[1].Name != "z.mkv" {
		t.Fatalf("files not sorted: %+v", loaded.Dirs[1].Files)
	}
	if loaded.Dirs[1].Files[0].CreateTime != now-600 || loaded.Dirs[1].Files[1].CreateTime != NoTime {
		t.Fatalf("unexpected create times: %+v", loaded.Dirs[1].Files)
	}

	// Stream
	var streamedDirs int
	var streamedFiles int
	err = Stream(dbPath, func(_ Header, d *DirEntry) error {
		streamedDirs++
		streamedFiles += len(d.Files)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if streamedDirs != 2 || streamedFiles != 3 {
		t.Fatalf("unexpected stream counts: dirs=%d files=%d", streamedDirs, streamedFiles)
	}
}

func TestCorruptChecksumDetected(t *testing.T) {
	var buf bytes.Buffer
	orig := &Database{
		Header: Header{Root: "/tmp/test", CreatedAt: 1, UpdatedAt: 2},
		Dirs: []DirEntry{
			{RelPath: "", ModTime: 10, CreateTime: NoTime, Attrs: 16, Files: []FileEntry{
				{Name: "file.txt", Size: 100, ModTime: 20, CreateTime: NoTime, Attrs: 32},
			}},
		},
	}
	orig.Normalize()
	if err := Write(&buf, orig); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	data := buf.Bytes()
	idx := bytes.Index(data, []byte("file.txt"))
	if idx < 0 {
		t.Fatal("could not find filename in serialized db")
	}
	// Flip a byte in the filename payload (keeping length prefixes intact).
	data[idx] ^= 0xFF

	_, err := Read(bytes.NewReader(data))
	if !errors.Is(err, ErrCorruptChecksum) {
		t.Fatalf("expected ErrCorruptChecksum, got: %v", err)
	}
}

func TestEmptyDatabaseRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "empty.efudb")

	orig := &Database{
		Header: Header{Root: "/empty", CreatedAt: 100, UpdatedAt: 200},
	}
	if err := Save(dbPath, orig); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := Load(dbPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.Header.Root != "/empty" || loaded.Header.DirCount != 0 || len(loaded.Dirs) != 0 {
		t.Fatalf("unexpected empty db: %+v", loaded)
	}

	// Corrupt magic test
	if err := os.WriteFile(dbPath, []byte("NOTEFUDB"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dbPath); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("expected ErrInvalidMagic, got %v", err)
	}
}
