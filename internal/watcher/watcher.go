package watcher

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nwgat/efutool/internal/db"
	"github.com/nwgat/efutool/internal/efu"
	"github.com/nwgat/efutool/internal/scanner"
)

// Options configures the filesystem watcher.
type Options struct {
	RootDir    string
	DBPath     string
	OutPath    string // optional .efu output path to regenerate on changes
	ScanOpts   scanner.Options
	ExportOpts efu.ExportOptions
	// Debounce waits this long after the last filesystem event before flushing
	// batched updates to the database and optional .efu file. Default: 2s.
	Debounce time.Duration
	// PollInterval forces periodic incremental scanning instead of real-time
	// OS notifications when > 0. On non-Linux systems, defaults to 30s.
	PollInterval time.Duration
	// OnLog receives human-readable status and warning messages.
	OnLog func(format string, args ...any)
}

func (o *Options) logf(format string, args ...any) {
	if o.OnLog != nil {
		o.OnLog(format, args...)
	}
}

// Watch performs an initial incremental sync and then continuously watches
// opts.RootDir for filesystem changes, updating opts.DBPath (and optionally
// opts.OutPath) until ctx is canceled.
func Watch(ctx context.Context, opts Options) error {
	if opts.Debounce <= 0 {
		opts.Debounce = 2 * time.Second
	}

	absRoot, err := filepath.Abs(opts.RootDir)
	if err != nil {
		return fmt.Errorf("resolve root path: %w", err)
	}
	opts.RootDir = filepath.Clean(absRoot)

	// Load existing DB if present.
	var prev *db.Database
	if _, statErr := os.Stat(opts.DBPath); statErr == nil {
		prev, err = db.Load(opts.DBPath)
		if err != nil {
			return fmt.Errorf("load existing db %s: %w", opts.DBPath, err)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat db %s: %w", opts.DBPath, statErr)
	}

	// Initial sync to bring DB up to date before watching.
	database, stats, err := scanner.Scan(opts.RootDir, prev, opts.ScanOpts)
	if err != nil {
		return fmt.Errorf("initial scan: %w", err)
	}

	needSave := prev == nil || stats.Changed()
	if needSave {
		if err := db.Save(opts.DBPath, database); err != nil {
			return fmt.Errorf("save db: %w", err)
		}
	}
	opts.logf("initial sync %s in %s: %d dirs, %d files (db saved: %v)",
		opts.RootDir, stats.Duration.Round(time.Millisecond), stats.DirsTotal, stats.FilesTotal, needSave)

	if opts.OutPath != "" {
		_, outStatErr := os.Stat(opts.OutPath)
		if needSave || errors.Is(outStatErr, os.ErrNotExist) {
			expStats, err := efu.ExportToFile(database, opts.OutPath, opts.ExportOpts)
			if err != nil {
				return fmt.Errorf("initial export: %w", err)
			}
			opts.logf("exported %s: %d dirs, %d files", opts.OutPath, expStats.DirsWritten, expStats.FilesWritten)
		}
	}

	if opts.PollInterval > 0 {
		return watchPoll(ctx, database, opts)
	}
	return watchNative(ctx, database, opts)
}

// watchPoll periodically runs incremental scanner.Scan and saves/exports only
// when changes are detected.
func watchPoll(ctx context.Context, current *db.Database, opts Options) error {
	interval := opts.PollInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	opts.logf("watching %s via polling every %s", opts.RootDir, interval)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			updated, stats, err := scanner.Scan(opts.RootDir, current, opts.ScanOpts)
			if err != nil {
				opts.logf("warn: poll scan failed: %v", err)
				continue
			}
			if !stats.Changed() {
				continue
			}
			if err := db.Save(opts.DBPath, updated); err != nil {
				opts.logf("warn: save db failed: %v", err)
				continue
			}
			current = updated
			opts.logf("updated %s in %s: dirs +%d ~%d -%d | files +%d ~%d -%d",
				opts.DBPath, stats.Duration.Round(time.Millisecond),
				stats.DirsAdded, stats.DirsUpdated, stats.DirsRemoved,
				stats.FilesAdded, stats.FilesUpdated, stats.FilesRemoved,
			)
			if opts.OutPath != "" {
				expStats, err := efu.ExportToFile(current, opts.OutPath, opts.ExportOpts)
				if err != nil {
					opts.logf("warn: export %s failed: %v", opts.OutPath, err)
					continue
				}
				opts.logf("exported %s: %d dirs, %d files", opts.OutPath, expStats.DirsWritten, expStats.FilesWritten)
			}
		}
	}
}

// dbIndex holds an in-memory map of directories for fast targeted updates
// without rescanning the entire tree.
type dbIndex struct {
	root      string
	createdAt int64
	dirs      map[string]db.DirEntry
}

func newDBIndex(database *db.Database) *dbIndex {
	m := make(map[string]db.DirEntry, len(database.Dirs))
	for _, d := range database.Dirs {
		m[d.RelPath] = d
	}
	return &dbIndex{
		root:      database.Header.Root,
		createdAt: database.Header.CreatedAt,
		dirs:      m,
	}
}

func (idx *dbIndex) toDatabase() *db.Database {
	dirs := make([]db.DirEntry, 0, len(idx.dirs))
	for _, d := range idx.dirs {
		dirs = append(dirs, d)
	}
	database := &db.Database{
		Header: db.Header{
			Version:   db.FormatVersion,
			CreatedAt: idx.createdAt,
			UpdatedAt: time.Now().UnixNano(),
			Root:      idx.root,
		},
		Dirs: dirs,
	}
	database.Normalize()
	return database
}

// removeSubtree deletes relPath and all descendant directories from idx,
// returning the list of removed relative paths.
func (idx *dbIndex) removeSubtree(relPath string) []string {
	var removed []string
	prefix := relPath + "/"
	for k := range idx.dirs {
		if k == relPath || (relPath != "" && strings.HasPrefix(k, prefix)) {
			delete(idx.dirs, k)
			removed = append(removed, k)
		}
	}
	return removed
}

// refreshDir rescans a single directory (and recursively scans any newly
// discovered subdirectories not yet in idx). Returns whether idx changed,
// any newly discovered subdirectory relPaths, and any removed subdirectory relPaths.
func (idx *dbIndex) refreshDir(relPath string, scanOpts scanner.Options) (changed bool, addedDirs []string, removedDirs []string) {
	queue := []string{relPath}
	seen := make(map[string]struct{})

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if _, ok := seen[cur]; ok {
			continue
		}
		seen[cur] = struct{}{}

		absPath := idx.root
		if cur != "" {
			absPath = filepath.Join(idx.root, filepath.FromSlash(cur))
		}

		info, err := os.Lstat(absPath)
		if err != nil {
			if os.IsNotExist(err) {
				if cur != "" {
					rem := idx.removeSubtree(cur)
					if len(rem) > 0 {
						changed = true
						removedDirs = append(removedDirs, rem...)
					}
				}
			}
			continue
		}
		if !info.IsDir() {
			if cur != "" {
				rem := idx.removeSubtree(cur)
				if len(rem) > 0 {
					changed = true
					removedDirs = append(removedDirs, rem...)
				}
			}
			continue
		}

		// Rescan this single directory.
		newDir, childSubdirs, err := scanner.ReadSingleDir(absPath, cur, info, scanOpts)
		if err != nil {
			continue
		}

		// Check if any previously known direct child subdirectories disappeared.
		childSet := make(map[string]struct{}, len(childSubdirs))
		for _, c := range childSubdirs {
			childSet[c] = struct{}{}
		}

		var vanished []string
		for k := range idx.dirs {
			if k == "" {
				continue
			}
			parent := path.Dir(k)
			if parent == "." {
				parent = ""
			}
			if parent == cur {
				if _, stillExists := childSet[k]; !stillExists {
					vanished = append(vanished, k)
				}
			}
		}
		for _, v := range vanished {
			rem := idx.removeSubtree(v)
			if len(rem) > 0 {
				changed = true
				removedDirs = append(removedDirs, rem...)
			}
		}

		// Enqueue any newly discovered subdirectories.
		for _, c := range childSubdirs {
			if _, exists := idx.dirs[c]; !exists {
				addedDirs = append(addedDirs, c)
				queue = append(queue, c)
			}
		}

		oldDir, existed := idx.dirs[cur]
		if !existed || !dirEntriesEqual(oldDir, newDir) {
			idx.dirs[cur] = newDir
			changed = true
		}
	}

	sort.Strings(addedDirs)
	return changed, addedDirs, removedDirs
}

func dirEntriesEqual(a, b db.DirEntry) bool {
	if a.RelPath != b.RelPath || a.ModTime != b.ModTime || a.Attrs != b.Attrs || len(a.Files) != len(b.Files) {
		return false
	}
	for i := range a.Files {
		if a.Files[i] != b.Files[i] {
			return false
		}
	}
	return true
}
