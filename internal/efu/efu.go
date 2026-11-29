package efu

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nwgat/efutool/internal/db"
)

// Windows FILE_ATTRIBUTE_* flags used by Voidtools Everything EFU files.
const (
	AttrReadOnly     uint32 = 0x00000001
	AttrHidden       uint32 = 0x00000002
	AttrSystem       uint32 = 0x00000004
	AttrDirectory    uint32 = 0x00000010
	AttrArchive      uint32 = 0x00000020
	AttrNormal       uint32 = 0x00000080
	AttrReparsePoint uint32 = 0x00000400
)

const (
	// HeaderLine is the standard Voidtools Everything EFU CSV header.
	HeaderLine = "Filename,Size,Date Modified,Date Created,Attributes"

	// windowsEpochDiff is the number of seconds between 1601-01-01 and 1970-01-01.
	windowsEpochDiff int64 = 11644473600

	exportBufSize = 256 * 1024
)

// ExportOptions controls how EFU files are formatted.
type ExportOptions struct {
	// Prefix replaces the scanned root path when non-empty (e.g. `\\nas\media` or `Z:\`).
	Prefix string
	// Separator overrides the path separator ('\\' or '/'). If 0, auto-detected
	// from Prefix (or the database root path).
	Separator byte
	// IncludeRoot emits an entry for the root directory itself.
	IncludeRoot bool
	// CRLF uses Windows \r\n line endings when true, or \n when false.
	CRLF bool
	// BOM prepends a UTF-8 BOM (0xEF 0xBB 0xBF) when true.
	BOM bool
}

// ExportStats reports counts written during an EFU export.
type ExportStats struct {
	DirsWritten  uint64
	FilesWritten uint64
}

// UnixNanoToFiletime converts a Unix timestamp in nanoseconds to a Windows
// FILETIME (100-nanosecond intervals since 1601-01-01 00:00:00 UTC).
// Returns (0, false) if ns is db.NoTime or precedes the Windows epoch.
func UnixNanoToFiletime(ns int64) (uint64, bool) {
	if ns == db.NoTime {
		return 0, false
	}
	sec := ns / 1_000_000_000
	rem := ns % 1_000_000_000
	if rem < 0 {
		sec--
		rem += 1_000_000_000
	}
	winSec := sec + windowsEpochDiff
	if winSec < 0 {
		return 0, false
	}
	return uint64(winSec)*10_000_000 + uint64(rem/100), true
}

// DetectSeparator chooses '\\' if path looks like a Windows path (contains '\\'
// or starts with a drive letter like "C:"), otherwise '/'.
func DetectSeparator(path string) byte {
	if strings.ContainsRune(path, '\\') {
		return '\\'
	}
	if len(path) >= 2 && path[1] == ':' && ((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) {
		return '\\'
	}
	return '/'
}

// ExportDB streams an EFU file directly from a database file on disk using
// constant memory.
func ExportDB(dbPath string, w io.Writer, opts ExportOptions) (ExportStats, error) {
	ew := newWriter(w, opts)
	headerWritten := false

	err := db.Stream(dbPath, func(hdr db.Header, dir *db.DirEntry) error {
		if !headerWritten {
			if err := ew.init(hdr.Root); err != nil {
				return err
			}
			headerWritten = true
		}
		return ew.writeDir(dir)
	})
	if err != nil {
		return ew.stats, err
	}
	if !headerWritten {
		hdr, err := db.ReadHeader(dbPath)
		if err != nil {
			return ew.stats, err
		}
		if err := ew.init(hdr.Root); err != nil {
			return ew.stats, err
		}
	}
	if err := ew.flush(); err != nil {
		return ew.stats, err
	}
	return ew.stats, nil
}

// Export writes an EFU file from an in-memory database.
func Export(database *db.Database, w io.Writer, opts ExportOptions) (ExportStats, error) {
	ew := newWriter(w, opts)
	if err := ew.init(database.Header.Root); err != nil {
		return ew.stats, err
	}
	for i := range database.Dirs {
		if err := ew.writeDir(&database.Dirs[i]); err != nil {
			return ew.stats, err
		}
	}
	if err := ew.flush(); err != nil {
		return ew.stats, err
	}
	return ew.stats, nil
}

// DBSource pairs a database file path with an optional prefix override for
// multi-database exports.
type DBSource struct {
	DBPath string
	Prefix string
}

// ExportMultiDB streams multiple database files sequentially into a single EFU
// file with one CSV header and constant memory.
func ExportMultiDB(sources []DBSource, w io.Writer, opts ExportOptions) (ExportStats, error) {
	if len(sources) == 0 {
		return ExportStats{}, fmt.Errorf("no databases specified")
	}

	ew := newWriter(w, opts)
	headerWritten := false

	for _, src := range sources {
		srcPrefix := src.Prefix
		if srcPrefix == "" {
			srcPrefix = opts.Prefix
		}
		dirInitialized := false

		err := db.Stream(src.DBPath, func(hdr db.Header, dir *db.DirEntry) error {
			if !headerWritten {
				if err := ew.writeHeader(); err != nil {
					return err
				}
				headerWritten = true
			}
			if !dirInitialized {
				ew.setRoot(hdr.Root, srcPrefix)
				dirInitialized = true
			}
			return ew.writeDir(dir)
		})
		if err != nil {
			return ew.stats, err
		}
	}

	if !headerWritten {
		if err := ew.writeHeader(); err != nil {
			return ew.stats, err
		}
	}
	if err := ew.flush(); err != nil {
		return ew.stats, err
	}
	return ew.stats, nil
}

// ExportMultiDBToFile streams multiple databases into a single EFU file at
// outPath (or stdout if outPath == "-").
func ExportMultiDBToFile(sources []DBSource, outPath string, opts ExportOptions) (ExportStats, error) {
	if outPath == "-" {
		return ExportMultiDB(sources, os.Stdout, opts)
	}
	return atomicWriteFile(outPath, func(w io.Writer) (ExportStats, error) {
		return ExportMultiDB(sources, w, opts)
	})
}

// ExportDBToFile exports a database file on disk to outPath (or stdout if outPath == "-").
// When writing to a file, writes atomically via a temporary file and rename.
func ExportDBToFile(dbPath, outPath string, opts ExportOptions) (ExportStats, error) {
	if outPath == "-" {
		return ExportDB(dbPath, os.Stdout, opts)
	}
	return atomicWriteFile(outPath, func(w io.Writer) (ExportStats, error) {
		return ExportDB(dbPath, w, opts)
	})
}

// ExportToFile exports an in-memory database to outPath (or stdout if outPath == "-").
func ExportToFile(database *db.Database, outPath string, opts ExportOptions) (ExportStats, error) {
	if outPath == "-" {
		return Export(database, os.Stdout, opts)
	}
	return atomicWriteFile(outPath, func(w io.Writer) (ExportStats, error) {
		return Export(database, w, opts)
	})
}

func atomicWriteFile(outPath string, fn func(w io.Writer) (ExportStats, error)) (stats ExportStats, retErr error) {
	parent := filepath.Dir(outPath)
	if parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return ExportStats{}, fmt.Errorf("create output directory: %w", err)
		}
	}

	tmp, err := os.CreateTemp(parent, ".efu-*.tmp")
	if err != nil {
		return ExportStats{}, fmt.Errorf("create temp efu file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if retErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	stats, err = fn(tmp)
	if err != nil {
		return stats, err
	}
	if err := tmp.Close(); err != nil {
		return stats, fmt.Errorf("close temp efu file: %w", err)
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return stats, fmt.Errorf("rename temp efu file: %w", err)
	}
	return stats, nil
}

type writer struct {
	bw          *bufio.Writer
	opts        ExportOptions
	sep         byte
	basePrefix  string // normalized prefix without trailing separator (except e.g. "/" or "C:\")
	rootDisplay string // display string when IncludeRoot is true
	lineEnd     string
	lineBuf     []byte
	pathBuf     []byte
	stats       ExportStats
}

func newWriter(w io.Writer, opts ExportOptions) *writer {
	lineEnd := "\n"
	if opts.CRLF {
		lineEnd = "\r\n"
	}
	return &writer{
		bw:      bufio.NewWriterSize(w, exportBufSize),
		opts:    opts,
		lineEnd: lineEnd,
		lineBuf: make([]byte, 0, 512),
		pathBuf: make([]byte, 0, 256),
	}
}

func (ew *writer) init(dbRoot string) error {
	ew.setRoot(dbRoot, ew.opts.Prefix)
	return ew.writeHeader()
}

func (ew *writer) setRoot(dbRoot, prefixOverride string) {
	rawPrefix := prefixOverride
	if rawPrefix == "" {
		rawPrefix = dbRoot
	}

	sep := ew.opts.Separator
	if sep == 0 {
		sep = DetectSeparator(rawPrefix)
	}
	ew.sep = sep

	// Normalize separators in prefix to match chosen separator.
	norm := normalizePrefix(rawPrefix, sep)
	ew.rootDisplay = norm
	ew.basePrefix = trimTrailingSep(norm, sep)
}

func (ew *writer) writeHeader() error {
	if ew.opts.BOM {
		if _, err := ew.bw.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
			return err
		}
	}
	if _, err := ew.bw.WriteString(HeaderLine); err != nil {
		return err
	}
	_, err := ew.bw.WriteString(ew.lineEnd)
	return err
}

func normalizePrefix(p string, sep byte) string {
	if sep == '\\' {
		return strings.ReplaceAll(p, "/", "\\")
	}
	return strings.ReplaceAll(p, "\\", "/")
}

func trimTrailingSep(p string, sep byte) string {
	// Keep UNC prefix "\\" intact if someone passed something weird,
	// and strip trailing separators so joining with sep produces clean paths.
	for len(p) > 0 && p[len(p)-1] == sep {
		// Don't strip root "/" down to empty if we need "/" + relPath -> "/relPath".
		// Actually, if basePrefix is "" and sep is '/', joining "" + '/' + "foo" produces "/foo"!
		// And for "Z:\" -> basePrefix "Z:", joining "Z:" + '\\' + "foo" produces "Z:\foo"!
		p = p[:len(p)-1]
	}
	return p
}

func (ew *writer) writeDir(dir *db.DirEntry) error {
	// Build full directory path into pathBuf.
	ew.buildDirPath(dir.RelPath)

	if dir.RelPath != "" || ew.opts.IncludeRoot {
		dirPath := ew.pathBuf
		if dir.RelPath == "" {
			dirPath = []byte(ew.rootDisplay)
		}
		if err := ew.writeRow(dirPath, -1, dir.ModTime, dir.CreateTime, dir.Attrs); err != nil {
			return err
		}
		ew.stats.DirsWritten++
	}

	// Remember dir path length so we can append each file basename in-place.
	dirLen := len(ew.pathBuf)
	for i := range dir.Files {
		f := &dir.Files[i]
		ew.pathBuf = ew.pathBuf[:dirLen]
		if len(ew.pathBuf) == 0 || ew.pathBuf[len(ew.pathBuf)-1] != ew.sep {
			ew.pathBuf = append(ew.pathBuf, ew.sep)
		}
		ew.pathBuf = append(ew.pathBuf, f.Name...)

		if err := ew.writeRow(ew.pathBuf, f.Size, f.ModTime, f.CreateTime, f.Attrs); err != nil {
			return err
		}
		ew.stats.FilesWritten++
	}
	return nil
}

func (ew *writer) buildDirPath(relPath string) {
	ew.pathBuf = ew.pathBuf[:0]
	ew.pathBuf = append(ew.pathBuf, ew.basePrefix...)
	if relPath == "" {
		return
	}
	if len(ew.pathBuf) == 0 || ew.pathBuf[len(ew.pathBuf)-1] != ew.sep {
		ew.pathBuf = append(ew.pathBuf, ew.sep)
	}
	if ew.sep == '/' {
		ew.pathBuf = append(ew.pathBuf, relPath...)
	} else {
		for i := 0; i < len(relPath); i++ {
			c := relPath[i]
			if c == '/' {
				c = '\\'
			}
			ew.pathBuf = append(ew.pathBuf, c)
		}
	}
}

// writeRow writes one CSV line. Pass size < 0 for directories (empty Size column).
func (ew *writer) writeRow(path []byte, size int64, modTime, createTime int64, attrs uint32) error {
	ew.lineBuf = ew.lineBuf[:0]

	// Column 1: Filename (RFC 4180 CSV quoting when needed)
	ew.lineBuf = appendCSVField(ew.lineBuf, path)
	ew.lineBuf = append(ew.lineBuf, ',')

	// Column 2: Size (blank for directories)
	if size >= 0 {
		ew.lineBuf = strconv.AppendInt(ew.lineBuf, size, 10)
	}
	ew.lineBuf = append(ew.lineBuf, ',')

	// Column 3: Date Modified (Windows FILETIME)
	if ft, ok := UnixNanoToFiletime(modTime); ok {
		ew.lineBuf = strconv.AppendUint(ew.lineBuf, ft, 10)
	}
	ew.lineBuf = append(ew.lineBuf, ',')

	// Column 4: Date Created (Windows FILETIME)
	if ft, ok := UnixNanoToFiletime(createTime); ok {
		ew.lineBuf = strconv.AppendUint(ew.lineBuf, ft, 10)
	}
	ew.lineBuf = append(ew.lineBuf, ',')

	// Column 5: Attributes
	ew.lineBuf = strconv.AppendUint(ew.lineBuf, uint64(attrs), 10)
	ew.lineBuf = append(ew.lineBuf, ew.lineEnd...)

	_, err := ew.bw.Write(ew.lineBuf)
	return err
}

func appendCSVField(dst, field []byte) []byte {
	needsQuote := false
	for _, b := range field {
		if b == ',' || b == '"' || b == '\n' || b == '\r' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return append(dst, field...)
	}
	dst = append(dst, '"')
	for _, b := range field {
		if b == '"' {
			dst = append(dst, '"', '"')
		} else {
			dst = append(dst, b)
		}
	}
	dst = append(dst, '"')
	return dst
}

func (ew *writer) flush() error {
	return ew.bw.Flush()
}
