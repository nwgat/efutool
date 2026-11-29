//go:build darwin

package scanner

import (
	"os"
	"syscall"

	"github.com/nwgat/efutool/internal/db"
	"github.com/nwgat/efutool/internal/efu"
)

func extractMeta(info os.FileInfo, name string) (modTime, createTime int64, attrs uint32) {
	modTime = info.ModTime().UnixNano()
	createTime = db.NoTime
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if st.Birthtimespec.Sec > 0 || st.Birthtimespec.Nsec > 0 {
			createTime = st.Birthtimespec.Nano()
		}
	}
	attrs = unixAttrs(info, name)
	return modTime, createTime, attrs
}

func unixAttrs(info os.FileInfo, name string) uint32 {
	mode := info.Mode()
	var attrs uint32
	if mode.IsDir() {
		attrs |= efu.AttrDirectory
	} else {
		attrs |= efu.AttrArchive
	}
	if mode&os.ModeSymlink != 0 {
		attrs |= efu.AttrReparsePoint
	}
	if mode.Perm()&0o222 == 0 {
		attrs |= efu.AttrReadOnly
	}
	if len(name) > 1 && name[0] == '.' && name != ".." {
		attrs |= efu.AttrHidden
	}
	return attrs
}
