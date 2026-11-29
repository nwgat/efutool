package efu

import (
	"bytes"
	"encoding/csv"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwgat/efutool/internal/db"
)

func TestUnixNanoToFiletime(t *testing.T) {
	// Unix epoch 1970-01-01T00:00:00Z -> 116444736000000000
	ft, ok := UnixNanoToFiletime(0)
	if !ok || ft != 116444736000000000 {
		t.Fatalf("unix epoch: got (%d, %v), want (116444736000000000, true)", ft, ok)
	}

	// 2024-01-01T00:00:00.500Z
	ts := time.Date(2024, 1, 1, 0, 0, 0, 500_000_000, time.UTC).UnixNano()
	ft, ok = UnixNanoToFiletime(ts)
	want := uint64(1704067200+11644473600)*10_000_000 + 5_000_000
	if !ok || ft != want {
		t.Fatalf("2024-01-01: got (%d, %v), want (%d, true)", ft, ok, want)
	}

	// Sentinel db.NoTime
	if _, ok := UnixNanoToFiletime(db.NoTime); ok {
		t.Fatal("expected db.NoTime to return ok=false")
	}
}

func TestDetectSeparator(t *testing.T) {
	cases := []struct {
		in   string
		want byte
	}{
		{`/mnt/media`, '/'},
		{`\\nas\media`, '\\'},
		{`Z:\`, '\\'},
		{`C:`, '\\'},
		{`D:\Data\Files`, '\\'},
		{`relative/path`, '/'},
	}
	for _, tc := range cases {
		if got := DetectSeparator(tc.in); got != tc.want {
			t.Errorf("DetectSeparator(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestExportPrefixRemappingAndCSVQuoting(t *testing.T) {
	ts := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC).UnixNano()
	wantFT, _ := UnixNanoToFiletime(ts)

	database := &db.Database{
		Header: db.Header{
			Root:      "/mnt/nas/media",
			CreatedAt: ts,
			UpdatedAt: ts,
		},
		Dirs: []db.DirEntry{
			{
				RelPath:    "",
				ModTime:    ts,
				CreateTime: db.NoTime,
				Attrs:      AttrDirectory,
				Files: []db.FileEntry{
					{Name: "top.txt", Size: 10, ModTime: ts, CreateTime: db.NoTime, Attrs: AttrArchive},
				},
			},
			{
				RelPath:    "Movies/Action, 2025",
				ModTime:    ts,
				CreateTime: db.NoTime,
				Attrs:      AttrDirectory,
				Files: []db.FileEntry{
					{Name: `My "Film", 4K.mkv`, Size: 1234567, ModTime: ts, CreateTime: ts, Attrs: AttrArchive},
				},
			},
		},
	}

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "media.efudb")
	if err := db.Save(dbPath, database); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Test UNC prefix remapping via streaming ExportDB
	var buf bytes.Buffer
	stats, err := ExportDB(dbPath, &buf, ExportOptions{
		Prefix: `\\nas\media\`,
		CRLF:   true,
	})
	if err != nil {
		t.Fatalf("ExportDB failed: %v", err)
	}
	if stats.DirsWritten != 1 || stats.FilesWritten != 2 {
		t.Fatalf("unexpected export stats: %+v", stats)
	}

	out := buf.String()
	if !strings.Contains(out, "\r\n") {
		t.Fatal("expected CRLF line endings")
	}

	// Parse back with encoding/csv to verify RFC 4180 compliance.
	rows, err := csv.NewReader(strings.NewReader(out)).ReadAll()
	if err != nil {
		t.Fatalf("csv parse failed: %v\noutput:\n%s", err, out)
	}
	if len(rows) != 4 { // header + 1 top file + 1 subdir + 1 movie file
		t.Fatalf("expected 4 CSV rows, got %d:\n%s", len(rows), out)
	}
	if strings.Join(rows[0], ",") != HeaderLine {
		t.Fatalf("unexpected header: %v", rows[0])
	}

	// Row 1: top.txt
	if rows[1][0] != `\\nas\media\top.txt` || rows[1][1] != "10" || rows[1][3] != "" || rows[1][4] != "32" {
		t.Fatalf("unexpected row 1: %v", rows[1])
	}
	// Row 2: directory (empty Size column)
	if rows[2][0] != `\\nas\media\Movies\Action, 2025` || rows[2][1] != "" || rows[2][4] != "16" {
		t.Fatalf("unexpected row 2: %v", rows[2])
	}
	// Row 3: quoted filename with commas and quotes
	if rows[3][0] != `\\nas\media\Movies\Action, 2025\My "Film", 4K.mkv` || rows[3][1] != "1234567" {
		t.Fatalf("unexpected row 3: %v", rows[3])
	}
	if rows[3][2] == "" || rows[3][3] == "" || rows[3][2] != rows[3][3] {
		t.Fatalf("expected matching FILETIME in row 3: %v (want %d)", rows[3], wantFT)
	}

	// Test Windows drive letter prefix Z:\ with IncludeRoot
	buf.Reset()
	stats, err = Export(database, &buf, ExportOptions{
		Prefix:      `Z:\`,
		IncludeRoot: true,
		CRLF:        false,
	})
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	if stats.DirsWritten != 2 || stats.FilesWritten != 2 {
		t.Fatalf("unexpected stats with IncludeRoot: %+v", stats)
	}
	rows, err = csv.NewReader(strings.NewReader(buf.String())).ReadAll()
	if err != nil {
		t.Fatalf("csv parse failed: %v", err)
	}
	if rows[1][0] != `Z:\` || rows[2][0] != `Z:\top.txt` || rows[3][0] != `Z:\Movies\Action, 2025` {
		t.Fatalf("unexpected drive letter paths: %v", rows)
	}
}
