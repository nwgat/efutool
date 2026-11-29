package db

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
)

const (
	// Magic identifies an efutool binary database file.
	Magic = "EFUDB001"
	// FooterMagic marks the end of a valid database file after the checksum.
	FooterMagic = "ENDF"
	// FormatVersion is the current binary format version.
	FormatVersion uint32 = 1
	// NoTime is the sentinel value for an unknown/unset timestamp.
	NoTime int64 = math.MinInt64

	ioBufSize = 256 * 1024
)

var (
	crc32cTable = crc32.MakeTable(crc32.Castagnoli)

	ErrInvalidMagic    = errors.New("db: invalid file magic (not an efutool database)")
	ErrUnsupportedVer  = errors.New("db: unsupported database format version")
	ErrCorruptChecksum = errors.New("db: checksum mismatch (corrupt database)")
	ErrCorruptFooter   = errors.New("db: invalid footer (truncated or corrupt database)")
)

// Header holds metadata for an efutool database.
type Header struct {
	Version   uint32
	Flags     uint32
	CreatedAt int64
	UpdatedAt int64
	Root      string
	DirCount  uint64
	FileCount uint64
	TotalSize uint64
}

// FileEntry represents a single file inside a directory.
type FileEntry struct {
	Name       string
	Size       int64
	ModTime    int64
	CreateTime int64
	Attrs      uint32
}

// DirEntry represents a directory and its direct file children.
type DirEntry struct {
	RelPath    string
	ModTime    int64
	CreateTime int64
	Attrs      uint32
	Files      []FileEntry
}

// Database is an in-memory representation of an efutool index.
type Database struct {
	Header Header
	Dirs   []DirEntry
}

// Normalize sorts all directories and their file lists lexicographically
// and updates Header counts (DirCount, FileCount, TotalSize).
func (d *Database) Normalize() {
	sort.Slice(d.Dirs, func(i, j int) bool {
		return d.Dirs[i].RelPath < d.Dirs[j].RelPath
	})

	var totalFiles uint64
	var totalSize uint64
	for i := range d.Dirs {
		files := d.Dirs[i].Files
		sort.Slice(files, func(a, b int) bool {
			return files[a].Name < files[b].Name
		})
		totalFiles += uint64(len(files))
		for j := range files {
			if files[j].Size > 0 {
				totalSize += uint64(files[j].Size)
			}
		}
	}

	d.Header.Version = FormatVersion
	d.Header.DirCount = uint64(len(d.Dirs))
	d.Header.FileCount = totalFiles
	d.Header.TotalSize = totalSize
}

// Save atomically writes the database to path using a temp file and rename.
func Save(path string, database *Database) (retErr error) {
	database.Normalize()

	parent := filepath.Dir(path)
	if parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("create db directory: %w", err)
		}
	}

	tmp, err := os.CreateTemp(parent, ".efudb-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp db file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if retErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err := Write(tmp, database); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp db file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp db file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp db file: %w", err)
	}
	return nil
}

// Write serializes the database in binary format with a trailing CRC32C checksum.
func Write(w io.Writer, database *Database) error {
	bw := bufio.NewWriterSize(w, ioBufSize)
	hasher := crc32.New(crc32cTable)
	mw := io.MultiWriter(bw, hasher)

	var scratch [64]byte

	// Magic (8 bytes)
	if _, err := mw.Write([]byte(Magic)); err != nil {
		return err
	}

	// Fixed header fields (56 bytes):
	// Version(4) + Flags(4) + CreatedAt(8) + UpdatedAt(8) + DirCount(8) + FileCount(8) + TotalSize(8) + RootLen(4) = 52 bytes
	binary.LittleEndian.PutUint32(scratch[0:4], FormatVersion)
	binary.LittleEndian.PutUint32(scratch[4:8], database.Header.Flags)
	binary.LittleEndian.PutUint64(scratch[8:16], uint64(database.Header.CreatedAt))
	binary.LittleEndian.PutUint64(scratch[16:24], uint64(database.Header.UpdatedAt))
	binary.LittleEndian.PutUint64(scratch[24:32], database.Header.DirCount)
	binary.LittleEndian.PutUint64(scratch[32:40], database.Header.FileCount)
	binary.LittleEndian.PutUint64(scratch[40:48], database.Header.TotalSize)
	binary.LittleEndian.PutUint32(scratch[48:52], uint32(len(database.Header.Root)))
	if _, err := mw.Write(scratch[0:52]); err != nil {
		return err
	}
	if len(database.Header.Root) > 0 {
		if _, err := io.WriteString(mw, database.Header.Root); err != nil {
			return err
		}
	}

	// Directory entries
	for i := range database.Dirs {
		dir := &database.Dirs[i]
		// RelPathLen(4) + ModTime(8) + CreateTime(8) + Attrs(4) + FileCount(4) = 28 bytes
		binary.LittleEndian.PutUint32(scratch[0:4], uint32(len(dir.RelPath)))
		binary.LittleEndian.PutUint64(scratch[4:12], uint64(dir.ModTime))
		binary.LittleEndian.PutUint64(scratch[12:20], uint64(dir.CreateTime))
		binary.LittleEndian.PutUint32(scratch[20:24], dir.Attrs)
		binary.LittleEndian.PutUint32(scratch[24:28], uint32(len(dir.Files)))
		if _, err := mw.Write(scratch[0:28]); err != nil {
			return err
		}
		if len(dir.RelPath) > 0 {
			if _, err := io.WriteString(mw, dir.RelPath); err != nil {
				return err
			}
		}

		for j := range dir.Files {
			f := &dir.Files[j]
			if len(f.Name) > math.MaxUint16 {
				return fmt.Errorf("filename too long (%d bytes): %s", len(f.Name), f.Name)
			}
			// NameLen(2) + Size(8) + ModTime(8) + CreateTime(8) + Attrs(4) = 30 bytes
			binary.LittleEndian.PutUint16(scratch[0:2], uint16(len(f.Name)))
			binary.LittleEndian.PutUint64(scratch[2:10], uint64(f.Size))
			binary.LittleEndian.PutUint64(scratch[10:18], uint64(f.ModTime))
			binary.LittleEndian.PutUint64(scratch[18:26], uint64(f.CreateTime))
			binary.LittleEndian.PutUint32(scratch[26:30], f.Attrs)
			if _, err := mw.Write(scratch[0:30]); err != nil {
				return err
			}
			if len(f.Name) > 0 {
				if _, err := io.WriteString(mw, f.Name); err != nil {
					return err
				}
			}
		}
	}

	// Footer: CRC32C(4) + FooterMagic(4) = 8 bytes (written directly to bw, not hasher)
	binary.LittleEndian.PutUint32(scratch[0:4], hasher.Sum32())
	copy(scratch[4:8], FooterMagic)
	if _, err := bw.Write(scratch[0:8]); err != nil {
		return err
	}

	return bw.Flush()
}

// ReadHeader reads only the database header in O(1) time.
func ReadHeader(path string) (Header, error) {
	f, err := os.Open(path)
	if err != nil {
		return Header{}, err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 4096)
	return readHeader(br)
}

func readHeader(r io.Reader) (Header, error) {
	var magic [8]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Header{}, ErrInvalidMagic
		}
		return Header{}, err
	}
	if string(magic[:]) != Magic {
		return Header{}, ErrInvalidMagic
	}

	var buf [52]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return Header{}, err
	}

	ver := binary.LittleEndian.Uint32(buf[0:4])
	if ver != FormatVersion {
		return Header{}, fmt.Errorf("%w: %d", ErrUnsupportedVer, ver)
	}

	rootLen := binary.LittleEndian.Uint32(buf[48:52])
	rootBytes := make([]byte, rootLen)
	if rootLen > 0 {
		if _, err := io.ReadFull(r, rootBytes); err != nil {
			return Header{}, err
		}
	}

	return Header{
		Version:   ver,
		Flags:     binary.LittleEndian.Uint32(buf[4:8]),
		CreatedAt: int64(binary.LittleEndian.Uint64(buf[8:16])),
		UpdatedAt: int64(binary.LittleEndian.Uint64(buf[16:24])),
		DirCount:  binary.LittleEndian.Uint64(buf[24:32]),
		FileCount: binary.LittleEndian.Uint64(buf[32:40]),
		TotalSize: binary.LittleEndian.Uint64(buf[40:48]),
		Root:      string(rootBytes),
	}, nil
}

// Load reads the entire database into memory and verifies its CRC32C checksum.
func Load(path string) (*Database, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return Read(f)
}

// Read deserializes a database from r and verifies its CRC32C checksum.
func Read(r io.Reader) (*Database, error) {
	br := bufio.NewReaderSize(r, ioBufSize)
	hasher := crc32.New(crc32cTable)
	tr := io.TeeReader(br, hasher)

	hdr, err := readHeader(tr)
	if err != nil {
		return nil, err
	}

	result := &Database{
		Header: hdr,
		Dirs:   make([]DirEntry, 0, hdr.DirCount),
	}

	err = readDirs(tr, hdr, func(_ Header, dir *DirEntry) error {
		filesCopy := make([]FileEntry, len(dir.Files))
		copy(filesCopy, dir.Files)
		result.Dirs = append(result.Dirs, DirEntry{
			RelPath:    dir.RelPath,
			ModTime:    dir.ModTime,
			CreateTime: dir.CreateTime,
			Attrs:      dir.Attrs,
			Files:      filesCopy,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	if err := verifyFooter(br, hasher.Sum32()); err != nil {
		return nil, err
	}
	return result, nil
}

// Stream iterates through all directories in the database file at path in
// constant memory, calling fn for each directory. Note that the *DirEntry
// passed to fn is reused across calls and must not be retained.
// The CRC32C checksum is verified after the last directory is read.
func Stream(path string, fn func(hdr Header, dir *DirEntry) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	return streamFromReader(f, fn)
}

// Verify reads the entire database file and validates its CRC32C checksum.
func Verify(path string) (Header, error) {
	f, err := os.Open(path)
	if err != nil {
		return Header{}, err
	}
	defer f.Close()

	var hdr Header
	br := bufio.NewReaderSize(f, ioBufSize)
	hasher := crc32.New(crc32cTable)
	tr := io.TeeReader(br, hasher)

	hdr, err = readHeader(tr)
	if err != nil {
		return Header{}, err
	}

	if err := readDirs(tr, hdr, nil); err != nil {
		return Header{}, err
	}

	if err := verifyFooter(br, hasher.Sum32()); err != nil {
		return Header{}, err
	}
	return hdr, nil
}

func streamFromReader(r io.Reader, fn func(hdr Header, dir *DirEntry) error) error {
	br := bufio.NewReaderSize(r, ioBufSize)
	hasher := crc32.New(crc32cTable)
	tr := io.TeeReader(br, hasher)

	hdr, err := readHeader(tr)
	if err != nil {
		return err
	}

	if err := readDirs(tr, hdr, fn); err != nil {
		return err
	}

	return verifyFooter(br, hasher.Sum32())
}

func readDirs(r io.Reader, hdr Header, fn func(hdr Header, dir *DirEntry) error) error {
	var dirBuf [28]byte
	var fileBuf [30]byte
	var strBuf []byte
	var dir DirEntry

	for i := uint64(0); i < hdr.DirCount; i++ {
		if _, err := io.ReadFull(r, dirBuf[:]); err != nil {
			return fmt.Errorf("read dir header %d: %w", i, err)
		}
		relLen := int(binary.LittleEndian.Uint32(dirBuf[0:4]))
		dir.ModTime = int64(binary.LittleEndian.Uint64(dirBuf[4:12]))
		dir.CreateTime = int64(binary.LittleEndian.Uint64(dirBuf[12:20]))
		dir.Attrs = binary.LittleEndian.Uint32(dirBuf[20:24])
		fileCount := int(binary.LittleEndian.Uint32(dirBuf[24:28]))

		if relLen > 0 {
			if cap(strBuf) < relLen {
				strBuf = make([]byte, relLen)
			}
			strBuf = strBuf[:relLen]
			if _, err := io.ReadFull(r, strBuf); err != nil {
				return fmt.Errorf("read dir path %d: %w", i, err)
			}
			dir.RelPath = string(strBuf)
		} else {
			dir.RelPath = ""
		}

		if cap(dir.Files) < fileCount {
			dir.Files = make([]FileEntry, fileCount)
		} else {
			dir.Files = dir.Files[:fileCount]
		}

		for j := 0; j < fileCount; j++ {
			if _, err := io.ReadFull(r, fileBuf[:]); err != nil {
				return fmt.Errorf("read file header %d/%d: %w", i, j, err)
			}
			nameLen := int(binary.LittleEndian.Uint16(fileBuf[0:2]))
			fe := &dir.Files[j]
			fe.Size = int64(binary.LittleEndian.Uint64(fileBuf[2:10]))
			fe.ModTime = int64(binary.LittleEndian.Uint64(fileBuf[10:18]))
			fe.CreateTime = int64(binary.LittleEndian.Uint64(fileBuf[18:26]))
			fe.Attrs = binary.LittleEndian.Uint32(fileBuf[26:30])

			if nameLen > 0 {
				if cap(strBuf) < nameLen {
					strBuf = make([]byte, nameLen)
				}
				strBuf = strBuf[:nameLen]
				if _, err := io.ReadFull(r, strBuf); err != nil {
					return fmt.Errorf("read file name %d/%d: %w", i, j, err)
				}
				fe.Name = string(strBuf)
			} else {
				fe.Name = ""
			}
		}

		if fn != nil {
			if err := fn(hdr, &dir); err != nil {
				return err
			}
		}
	}

	return nil
}

func verifyFooter(r io.Reader, expectedCRC uint32) error {
	var footer [8]byte
	if _, err := io.ReadFull(r, footer[:]); err != nil {
		return ErrCorruptFooter
	}
	if string(footer[4:8]) != FooterMagic {
		return ErrCorruptFooter
	}
	actualCRC := binary.LittleEndian.Uint32(footer[0:4])
	if actualCRC != expectedCRC {
		return fmt.Errorf("%w: got %08x, want %08x", ErrCorruptChecksum, actualCRC, expectedCRC)
	}
	return nil
}
