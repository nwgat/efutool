//go:build linux

package watcher

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"github.com/nwgat/efutool/internal/db"
	"github.com/nwgat/efutool/internal/efu"
	"github.com/nwgat/efutool/internal/scanner"
)

const inotifyMask uint32 = syscall.IN_CREATE |
	syscall.IN_DELETE |
	syscall.IN_CLOSE_WRITE |
	syscall.IN_MOVED_FROM |
	syscall.IN_MOVED_TO |
	syscall.IN_ATTRIB |
	syscall.IN_DELETE_SELF |
	syscall.IN_MOVE_SELF |
	syscall.IN_ONLYDIR

var errWatchLimit = errors.New("inotify watch limit reached (ENOSPC)")

type rawInotifyEvent struct {
	wd   int
	mask uint32
}

func watchNative(ctx context.Context, current *db.Database, opts Options) error {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		opts.logf("warn: inotify unavailable (%v), falling back to polling", err)
		return watchPoll(ctx, current, opts)
	}

	f := os.NewFile(uintptr(fd), "inotify")
	if f == nil {
		_ = syscall.Close(fd)
		return watchPoll(ctx, current, opts)
	}

	idx := newDBIndex(current)
	wdToRel := make(map[int]string, len(idx.dirs))
	relToWD := make(map[string]int, len(idx.dirs))

	addWatch := func(relPath string) error {
		if _, exists := relToWD[relPath]; exists {
			return nil
		}
		absPath := opts.RootDir
		if relPath != "" {
			absPath = filepath.Join(opts.RootDir, filepath.FromSlash(relPath))
		}
		wd, err := syscall.InotifyAddWatch(fd, absPath, inotifyMask)
		if err != nil {
			if errors.Is(err, syscall.ENOSPC) {
				return errWatchLimit
			}
			// Ignore vanished or permission-denied directories.
			return nil
		}
		wdToRel[wd] = relPath
		relToWD[relPath] = wd
		return nil
	}

	removeWatch := func(relPath string) {
		wd, ok := relToWD[relPath]
		if !ok {
			return
		}
		delete(relToWD, relPath)
		delete(wdToRel, wd)
		_, _ = syscall.InotifyRmWatch(fd, uint32(wd))
	}

	// Register initial watches for all indexed directories.
	for rel := range idx.dirs {
		if err := addWatch(rel); err != nil {
			_ = f.Close()
			if errors.Is(err, errWatchLimit) {
				opts.logf("warn: inotify watch limit reached (%d dirs); raise fs.inotify.max_user_watches or use -poll. Falling back to polling.", len(idx.dirs))
				return watchPoll(ctx, current, opts)
			}
			return err
		}
	}

	opts.logf("watching %s via inotify (%d dirs, debounce %s)", opts.RootDir, len(relToWD), opts.Debounce)

	eventsCh := make(chan rawInotifyEvent, 4096)
	readDone := make(chan struct{})

	go func() {
		defer close(readDone)
		defer close(eventsCh)
		buf := make([]byte, 64*1024)
		for {
			n, err := f.Read(buf)
			if err != nil {
				return
			}
			var offset int
			for offset+syscall.SizeofInotifyEvent <= n {
				ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[offset]))
				offset += syscall.SizeofInotifyEvent + int(ev.Len)
				select {
				case eventsCh <- rawInotifyEvent{wd: int(ev.Wd), mask: ev.Mask}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	// Close inotify fd when ctx is canceled so the reader goroutine unblocks immediately.
	go func() {
		<-ctx.Done()
		_ = f.Close()
	}()

	dirty := make(map[string]struct{})
	needFullRescan := false

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timerActive := false

	armTimer := func() {
		if !timerActive {
			timer.Reset(opts.Debounce)
			timerActive = true
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(opts.Debounce)
		}
	}

	flush := func() error {
		timerActive = false
		if !needFullRescan && len(dirty) == 0 {
			return nil
		}

		start := time.Now()
		var changed bool
		var updatedDB *db.Database

		if needFullRescan {
			needFullRescan = false
			clear(dirty)
			prevDB := idx.toDatabase()
			res, stats, err := scanner.Scan(opts.RootDir, prevDB, opts.ScanOpts)
			if err != nil {
				opts.logf("warn: overflow rescan failed: %v", err)
				return nil
			}
			idx = newDBIndex(res)
			for rel := range idx.dirs {
				if err := addWatch(rel); errors.Is(err, errWatchLimit) {
					return errWatchLimit
				}
			}
			changed = stats.Changed()
			updatedDB = res
		} else {
			dirtyList := make([]string, 0, len(dirty))
			for rel := range dirty {
				dirtyList = append(dirtyList, rel)
			}
			clear(dirty)

			for _, rel := range dirtyList {
				ch, addedDirs, removedDirs := idx.refreshDir(rel, opts.ScanOpts)
				if ch {
					changed = true
				}
				for _, rem := range removedDirs {
					removeWatch(rem)
				}
				for _, add := range addedDirs {
					if err := addWatch(add); errors.Is(err, errWatchLimit) {
						return errWatchLimit
					}
				}
			}
			if changed {
				updatedDB = idx.toDatabase()
			}
		}

		if !changed || updatedDB == nil {
			return nil
		}

		if err := db.Save(opts.DBPath, updatedDB); err != nil {
			opts.logf("warn: save db failed: %v", err)
			return nil
		}
		current = updatedDB
		opts.logf("updated %s in %s: %d dirs, %d files",
			opts.DBPath, time.Since(start).Round(time.Millisecond),
			updatedDB.Header.DirCount, updatedDB.Header.FileCount,
		)

		if opts.OutPath != "" {
			expStats, err := efu.ExportToFile(updatedDB, opts.OutPath, opts.ExportOpts)
			if err != nil {
				opts.logf("warn: export %s failed: %v", opts.OutPath, err)
				return nil
			}
			opts.logf("exported %s: %d dirs, %d files", opts.OutPath, expStats.DirsWritten, expStats.FilesWritten)
		}
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			<-readDone
			// Flush any pending changes before exiting.
			_ = flush()
			return nil

		case ev, ok := <-eventsCh:
			if !ok {
				<-readDone
				_ = flush()
				return nil
			}
			if ev.mask&syscall.IN_Q_OVERFLOW != 0 {
				opts.logf("warn: inotify event queue overflowed; scheduling full incremental rescan")
				needFullRescan = true
				armTimer()
				continue
			}
			if ev.mask&syscall.IN_IGNORED != 0 {
				if rel, exists := wdToRel[ev.wd]; exists {
					delete(wdToRel, ev.wd)
					if relToWD[rel] == ev.wd {
						delete(relToWD, rel)
					}
					if rel != "" {
						parent := path.Dir(rel)
						if parent == "." {
							parent = ""
						}
						dirty[parent] = struct{}{}
						armTimer()
					}
				}
				continue
			}

			rel, exists := wdToRel[ev.wd]
			if !exists {
				continue
			}
			dirty[rel] = struct{}{}
			if (ev.mask&(syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF)) != 0 && rel != "" {
				parent := path.Dir(rel)
				if parent == "." {
					parent = ""
				}
				dirty[parent] = struct{}{}
			}
			armTimer()

		case <-timer.C:
			if err := flush(); errors.Is(err, errWatchLimit) {
				_ = f.Close()
				<-readDone
				opts.logf("warn: inotify watch limit reached while adding new directories; falling back to polling")
				return watchPoll(ctx, current, opts)
			}
		}
	}
}

// Keep fmt imported if needed in future error messages.
var _ = fmt.Sprintf
