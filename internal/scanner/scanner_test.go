package scanner

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestScanFreshAndIncremental(t *testing.T) {
	root := t.TempDir()

	// Create initial tree:
	// root/a.txt (5 bytes)
	// root/.hidden (3 bytes)
	// root/sub/b.txt (10 bytes)
	// root/skipme/ignored.tmp (4 bytes)
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("a.txt", "hello")
	mustWrite(".hidden", "sec")
	mustWrite("sub/b.txt", "0123456789")
	mustWrite("skipme/ignored.tmp", "temp")

	opts := Options{
		Workers:  4,
		Excludes: []string{"skipme", "*.tmp"},
	}

	// 1. Fresh scan
	db1, st1, err := Scan(root, nil, opts)
	if err != nil {
		t.Fatalf("fresh scan failed: %v", err)
	}
	if st1.DirsTotal != 2 || st1.FilesTotal != 3 {
		t.Fatalf("expected 2 dirs & 3 files, got %+v", st1)
	}
	if st1.DirsAdded != 2 || st1.FilesAdded != 3 || !st1.Changed() {
		t.Fatalf("unexpected fresh scan stats: %+v", st1)
	}

	// 2. Unchanged incremental scan
	db2, st2, err := Scan(root, db1, opts)
	if err != nil {
		t.Fatalf("unchanged scan failed: %v", err)
	}
	if st2.Changed() {
		t.Fatalf("expected no changes, got %+v", st2)
	}
	if st2.DirsUnchanged != 2 || st2.FilesUnchanged != 3 {
		t.Fatalf("unexpected unchanged stats: %+v", st2)
	}

	// 3. Modify a file, add a file, delete a directory -> incremental exact scan
	time.Sleep(15 * time.Millisecond)
	mustWrite("a.txt", "hello world!") // updated
	mustWrite("c.txt", "new")          // added
	if err := os.RemoveAll(filepath.Join(root, "sub")); err != nil {
		t.Fatal(err)
	}

	db3, st3, err := Scan(root, db2, opts)
	if err != nil {
		t.Fatalf("incremental scan failed: %v", err)
	}
	if !st3.Changed() {
		t.Fatal("expected changes to be detected")
	}
	if st3.FilesAdded != 1 || st3.FilesUpdated != 1 || st3.FilesRemoved != 1 || st3.DirsRemoved != 1 {
		t.Fatalf("unexpected incremental diff: %+v", st3)
	}
	if db3.Header.DirCount != 1 || db3.Header.FileCount != 3 {
		t.Fatalf("unexpected db3 counts: %+v", db3.Header)
	}

	// 4. FastDirMtime scan when nothing changed -> skips ReadDir
	_, st4, err := Scan(root, db3, Options{
		Workers:      4,
		FastDirMtime: true,
		Excludes:     opts.Excludes,
	})
	if err != nil {
		t.Fatalf("fast scan failed: %v", err)
	}
	if st4.DirsSkipped != 1 || st4.Changed() {
		t.Fatalf("expected 1 skipped dir and no changes, got %+v", st4)
	}

	// 5. FastDirMtime scan after adding a new subdir + file -> detects new subdir because parent mtime changes
	time.Sleep(15 * time.Millisecond)
	mustWrite("newdir/d.txt", "added")
	db5, st5, err := Scan(root, db3, Options{
		Workers:      4,
		FastDirMtime: true,
		Excludes:     opts.Excludes,
	})
	if err != nil {
		t.Fatalf("fast scan with new dir failed: %v", err)
	}
	if !st5.Changed() || st5.DirsAdded != 1 || st5.FilesAdded != 1 || db5.Header.FileCount != 4 {
		t.Fatalf("expected fast scan to detect newdir/d.txt, got stats=%+v hdr=%+v", st5, db5.Header)
	}
}
