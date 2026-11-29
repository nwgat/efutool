package watcher

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwgat/efutool/internal/db"
	"github.com/nwgat/efutool/internal/efu"
)

func waitUntil(t *testing.T, timeout time.Duration, check func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestWatchRealTimeAndExport(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "freki-data")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "init.txt"), []byte("init"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "freki-data.efudb")
	efuPath := filepath.Join(tmp, "freki-data.efu")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Watch(ctx, Options{
			RootDir:  root,
			DBPath:   dbPath,
			OutPath:  efuPath,
			Debounce: 100 * time.Millisecond,
			ExportOpts: efu.ExportOptions{
				Prefix: `\\baldur\freki-data`,
				CRLF:   true,
			},
		})
	}()

	// Wait for initial sync.
	waitUntil(t, 3*time.Second, func() bool {
		b, err := os.ReadFile(efuPath)
		return err == nil && strings.Contains(string(b), `\\baldur\freki-data\init.txt,4,`)
	}, "initial sync")

	// 1. Add a nested directory and file.
	subDir := filepath.Join(root, "movies", "2026")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "clip.mkv"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 3*time.Second, func() bool {
		b, err := os.ReadFile(efuPath)
		return err == nil && strings.Contains(string(b), `\\baldur\freki-data\movies\2026\clip.mkv,10,`)
	}, "nested dir + file creation")

	// 2. Modify an existing file in-place inside the newly watched subdir.
	if err := os.WriteFile(filepath.Join(subDir, "clip.mkv"), []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		b, err := os.ReadFile(efuPath)
		return err == nil && strings.Contains(string(b), `\\baldur\freki-data\movies\2026\clip.mkv,16,`)
	}, "in-place file modification")

	// 3. Delete the nested subtree.
	if err := os.RemoveAll(filepath.Join(root, "movies")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		hdr, err := db.ReadHeader(dbPath)
		return err == nil && hdr.DirCount == 1 && hdr.FileCount == 1
	}, "subtree deletion")

	// Graceful shutdown.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Watch returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Watch did not stop on context cancel")
	}
}

func TestWatchPollMode(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "data")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "data.efudb")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Watch(ctx, Options{
			RootDir:      root,
			DBPath:       dbPath,
			PollInterval: 50 * time.Millisecond,
		})
	}()

	waitUntil(t, 3*time.Second, func() bool {
		_, err := os.Stat(dbPath)
		return err == nil
	}, "initial poll db creation")

	if err := os.WriteFile(filepath.Join(root, "added.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 3*time.Second, func() bool {
		hdr, err := db.ReadHeader(dbPath)
		return err == nil && hdr.FileCount == 1 && hdr.TotalSize == 5
	}, "poll detected new file")

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("poll Watch returned error: %v", err)
	}
}
