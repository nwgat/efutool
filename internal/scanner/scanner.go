package scanner

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nwgat/efutool/internal/db"
)

// Options configures a filesystem scan.
type Options struct {
	// Workers sets the number of concurrent directory scanner goroutines.
	// If <= 0, defaults to a sensible value based on runtime.NumCPU().
	Workers int
	// FastDirMtime skips os.ReadDir on directories whose mtime matches the
	// previous database, reusing cached file entries and only checking known
	// subdirectories. Detects added, removed, and renamed files/dirs, but
	// skips in-place modifications to existing files.
	FastDirMtime bool
	// Excludes is a list of glob patterns (matched against basename or
	// forward-slash relative path) to skip during scanning.
	Excludes []string
	// SkipHidden skips dotfiles/dotdirs (names starting with '.').
	SkipHidden bool
	// OnError is an optional callback invoked for non-fatal filesystem errors
	// (e.g., permission denied).
	OnError func(path string, err error)
}

// Stats summarizes the results of a scan.
type Stats struct {
	DirsTotal      uint64
	DirsAdded      uint64
	DirsUpdated    uint64
	DirsRemoved    uint64
	DirsUnchanged  uint64
	DirsSkipped    uint64 // skipped ReadDir via FastDirMtime
	FilesTotal     uint64
	FilesAdded     uint64
	FilesUpdated   uint64
	FilesRemoved   uint64
	FilesUnchanged uint64
	Errors         uint64
	Duration       time.Duration
}

// Changed reports whether any directory or file was added, updated, or removed.
func (s Stats) Changed() bool {
	return s.DirsAdded > 0 || s.DirsUpdated > 0 || s.DirsRemoved > 0 ||
		s.FilesAdded > 0 || s.FilesUpdated > 0 || s.FilesRemoved > 0
}

type workItem struct {
	relPath string
	absPath string
	info    os.FileInfo
}

// Scan walks rootDir concurrently and returns an updated Database and scan Stats.
// If prev is non-nil, it is used for incremental diffing (and FastDirMtime caching).
func Scan(rootDir string, prev *db.Database, opts Options) (*db.Database, Stats, error) {
	start := time.Now()

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, Stats{}, fmt.Errorf("resolve root path: %w", err)
	}
	absRoot = filepath.Clean(absRoot)

	rootInfo, err := os.Lstat(absRoot)
	if err != nil {
		return nil, Stats{}, fmt.Errorf("stat root path: %w", err)
	}
	if !rootInfo.IsDir() {
		return nil, Stats{}, fmt.Errorf("root path is not a directory: %s", absRoot)
	}

	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.NumCPU() * 2
		if workers < 4 {
			workers = 4
		}
		if workers > 16 {
			workers = 16
		}
	}

	// Build lookup maps from previous database if provided.
	var prevDirs map[string]*db.DirEntry
	var prevChildren map[string][]string
	if prev != nil && len(prev.Dirs) > 0 {
		prevDirs = make(map[string]*db.DirEntry, len(prev.Dirs))
		prevChildren = make(map[string][]string, len(prev.Dirs)/2+1)
		for i := range prev.Dirs {
			d := &prev.Dirs[i]
			prevDirs[d.RelPath] = d
			if d.RelPath != "" {
				parent := path.Dir(d.RelPath)
				if parent == "." {
					parent = ""
				}
				prevChildren[parent] = append(prevChildren[parent], d.RelPath)
			}
		}
	}

	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		queue   = []workItem{{relPath: "", absPath: absRoot, info: rootInfo}}
		pending = 1
		results = make([]db.DirEntry, 0, max(64, len(prevDirs)))
		visited = make(map[string]struct{}, len(prevDirs))

		dirsAdded      atomic.Uint64
		dirsUpdated    atomic.Uint64
		dirsUnchanged  atomic.Uint64
		dirsSkipped    atomic.Uint64
		filesAdded     atomic.Uint64
		filesUpdated   atomic.Uint64
		filesRemoved   atomic.Uint64
		filesUnchanged atomic.Uint64
		errCount       atomic.Uint64
	)

	reportErr := func(p string, e error) {
		errCount.Add(1)
		if opts.OnError != nil {
			opts.OnError(p, e)
		}
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && pending > 0 {
					cond.Wait()
				}
				if len(queue) == 0 && pending == 0 {
					mu.Unlock()
					return
				}
				// LIFO pop keeps queue memory bounded.
				item := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				mu.Unlock()

				modTime, createTime, attrs := extractMeta(item.info, filepath.Base(item.absPath))
				dirEntry := db.DirEntry{
					RelPath:    item.relPath,
					ModTime:    modTime,
					CreateTime: createTime,
					Attrs:      attrs,
				}

				oldDir := prevDirs[item.relPath]
				var subdirs []workItem

				if opts.FastDirMtime && oldDir != nil && oldDir.ModTime == modTime {
					// Fast path: directory mtime unchanged; reuse cached files and
					// only stat known child subdirectories.
					dirEntry.Files = oldDir.Files
					dirsSkipped.Add(1)
					dirsUnchanged.Add(1)
					filesUnchanged.Add(uint64(len(oldDir.Files)))

					for _, childRel := range prevChildren[item.relPath] {
						childName := path.Base(childRel)
						if isExcluded(childName, childRel, opts) {
							continue
						}
						childAbs := filepath.Join(absRoot, filepath.FromSlash(childRel))
						cInfo, err := os.Lstat(childAbs)
						if err != nil {
							if !os.IsNotExist(err) {
								reportErr(childAbs, err)
							}
							continue
						}
						if cInfo.IsDir() {
							subdirs = append(subdirs, workItem{
								relPath: childRel,
								absPath: childAbs,
								info:    cInfo,
							})
						}
					}
				} else {
					entries, err := os.ReadDir(item.absPath)
					if err != nil {
						reportErr(item.absPath, err)
					} else {
						files := make([]db.FileEntry, 0, len(entries))
						for _, de := range entries {
							name := de.Name()
							var childRel string
							if item.relPath == "" {
								childRel = name
							} else {
								childRel = item.relPath + "/" + name
							}
							if isExcluded(name, childRel, opts) {
								continue
							}

							info, err := de.Info()
							if err != nil {
								reportErr(filepath.Join(item.absPath, name), err)
								continue
							}

							// Use Type().IsDir() so symlinks to directories are treated as
							// symlink entries rather than followed recursively.
							if de.Type().IsDir() {
								subdirs = append(subdirs, workItem{
									relPath: childRel,
									absPath: filepath.Join(item.absPath, name),
									info:    info,
								})
								continue
							}

							fMod, fCreate, fAttrs := extractMeta(info, name)
							files = append(files, db.FileEntry{
								Name:       name,
								Size:       info.Size(),
								ModTime:    fMod,
								CreateTime: fCreate,
								Attrs:      fAttrs,
							})
						}
						sort.Slice(files, func(i, j int) bool {
							return files[i].Name < files[j].Name
						})
						dirEntry.Files = files
					}

					// Diff against previous directory entry for accurate incremental stats.
					if oldDir == nil {
						dirsAdded.Add(1)
						filesAdded.Add(uint64(len(dirEntry.Files)))
					} else {
						if oldDir.ModTime != dirEntry.ModTime || oldDir.Attrs != dirEntry.Attrs {
							dirsUpdated.Add(1)
						} else {
							dirsUnchanged.Add(1)
						}
						added, updated, removed, unchanged := diffSortedFiles(oldDir.Files, dirEntry.Files)
						filesAdded.Add(added)
						filesUpdated.Add(updated)
						filesRemoved.Add(removed)
						filesUnchanged.Add(unchanged)
					}
				}

				mu.Lock()
				results = append(results, dirEntry)
				if prevDirs != nil {
					visited[item.relPath] = struct{}{}
				}
				if len(subdirs) > 0 {
					queue = append(queue, subdirs...)
					pending += len(subdirs)
				}
				pending--
				if pending == 0 || len(subdirs) > 0 {
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	// Account for directories present in prev that no longer exist.
	var dirsRemoved uint64
	if prevDirs != nil {
		for rel, oldDir := range prevDirs {
			if _, ok := visited[rel]; !ok {
				dirsRemoved++
				filesRemoved.Add(uint64(len(oldDir.Files)))
			}
		}
	}

	now := time.Now().UnixNano()
	createdAt := now
	if prev != nil && prev.Header.CreatedAt != 0 {
		createdAt = prev.Header.CreatedAt
	}

	database := &db.Database{
		Header: db.Header{
			Version:   db.FormatVersion,
			CreatedAt: createdAt,
			UpdatedAt: now,
			Root:      absRoot,
		},
		Dirs: results,
	}
	database.Normalize()

	stats := Stats{
		DirsTotal:      database.Header.DirCount,
		DirsAdded:      dirsAdded.Load(),
		DirsUpdated:    dirsUpdated.Load(),
		DirsRemoved:    dirsRemoved,
		DirsUnchanged:  dirsUnchanged.Load(),
		DirsSkipped:    dirsSkipped.Load(),
		FilesTotal:     database.Header.FileCount,
		FilesAdded:     filesAdded.Load(),
		FilesUpdated:   filesUpdated.Load(),
		FilesRemoved:   filesRemoved.Load(),
		FilesUnchanged: filesUnchanged.Load(),
		Errors:         errCount.Load(),
		Duration:       time.Since(start),
	}

	return database, stats, nil
}

// ReadSingleDir scans a single directory (non-recursively) and returns its
// normalized DirEntry along with the forward-slash relative paths of its direct
// subdirectories (honoring opts.Excludes and opts.SkipHidden).
func ReadSingleDir(absPath, relPath string, info os.FileInfo, opts Options) (db.DirEntry, []string, error) {
	modTime, createTime, attrs := extractMeta(info, filepath.Base(absPath))
	dirEntry := db.DirEntry{
		RelPath:    relPath,
		ModTime:    modTime,
		CreateTime: createTime,
		Attrs:      attrs,
	}

	entries, err := os.ReadDir(absPath)
	if err != nil {
		return dirEntry, nil, err
	}

	files := make([]db.FileEntry, 0, len(entries))
	var subdirs []string
	for _, de := range entries {
		name := de.Name()
		var childRel string
		if relPath == "" {
			childRel = name
		} else {
			childRel = relPath + "/" + name
		}
		if isExcluded(name, childRel, opts) {
			continue
		}

		cInfo, err := de.Info()
		if err != nil {
			if opts.OnError != nil {
				opts.OnError(filepath.Join(absPath, name), err)
			}
			continue
		}

		if de.Type().IsDir() {
			subdirs = append(subdirs, childRel)
			continue
		}

		fMod, fCreate, fAttrs := extractMeta(cInfo, name)
		files = append(files, db.FileEntry{
			Name:       name,
			Size:       cInfo.Size(),
			ModTime:    fMod,
			CreateTime: fCreate,
			Attrs:      fAttrs,
		})
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Name < files[j].Name
	})
	dirEntry.Files = files
	return dirEntry, subdirs, nil
}

func isExcluded(name, relPath string, opts Options) bool {
	if opts.SkipHidden && len(name) > 0 && name[0] == '.' {
		return true
	}
	for _, pat := range opts.Excludes {
		if matched, err := path.Match(pat, name); err == nil && matched {
			return true
		}
		if matched, err := path.Match(pat, relPath); err == nil && matched {
			return true
		}
	}
	return false
}

// diffSortedFiles compares two name-sorted FileEntry slices in O(n+m) with zero allocations.
func diffSortedFiles(oldFiles, newFiles []db.FileEntry) (added, updated, removed, unchanged uint64) {
	i, j := 0, 0
	for i < len(oldFiles) && j < len(newFiles) {
		a := &oldFiles[i]
		b := &newFiles[j]
		if a.Name < b.Name {
			removed++
			i++
		} else if a.Name > b.Name {
			added++
			j++
		} else {
			if a.Size == b.Size && a.ModTime == b.ModTime && a.Attrs == b.Attrs {
				unchanged++
			} else {
				updated++
			}
			i++
			j++
		}
	}
	removed += uint64(len(oldFiles) - i)
	added += uint64(len(newFiles) - j)
	return added, updated, removed, unchanged
}
