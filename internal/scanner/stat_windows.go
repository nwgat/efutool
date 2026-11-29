//go:build windows

package scanner

import (
	"os"
	"syscall"

	"github.com/nwgat/efutool/internal/db"
	"github.com/nwgat/efutool/internal/efu"
)

func extractMeta(info os.FileInfo, _ string) (modTime, createTime int64, attrs uint32) {
	modTime = info.ModTime().UnixNano()
	createTime = db.NoTime
	if d, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		attrs = d.FileAttributes
		if ns := d.CreationTime.Nanoseconds(); ns != 0 {
			createTime = ns
		}
		return modTime, createTime, attrs
	}
	if info.IsDir() {
		attrs = efu.AttrDirectory
	} else {
		attrs = efu.AttrArchive
	}
	return modTime, createTime, attrs
}
