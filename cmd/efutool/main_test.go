package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIScanExportInfo(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "docs", "notes.txt"), []byte("hello efu"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "data.efudb")
	efuPath := filepath.Join(tmp, "data.efu")

	var stdout, stderr bytes.Buffer

	// 1. Scan + export
	err := run([]string{"scan", "-db", dbPath, "-out", efuPath, "-prefix", `\\nas\share`, dataDir}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("scan failed: %v\nstderr: %s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "saved db:") {
		t.Fatalf("expected saved db message, got:\n%s", stdout.String())
	}

	// Verify exported EFU content
	efuBytes, err := os.ReadFile(efuPath)
	if err != nil {
		t.Fatal(err)
	}
	efuStr := string(efuBytes)
	if !strings.Contains(efuStr, `\\nas\share\docs\notes.txt,9,`) {
		t.Fatalf("unexpected efu content:\n%s", efuStr)
	}

	// 2. Re-scan unchanged (should skip DB rewrite)
	stdout.Reset()
	stderr.Reset()
	err = run([]string{"scan", "-fast", "-db", dbPath, dataDir}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("rescan failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "db unchanged:") {
		t.Fatalf("expected db unchanged message, got:\n%s", stdout.String())
	}

	// 3. Export directly from DB to stdout with drive letter prefix
	stdout.Reset()
	stderr.Reset()
	err = run([]string{"export", "-db", dbPath, "-prefix", `Z:\`}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	if !strings.Contains(stdout.String(), `Z:\docs\notes.txt,9,`) {
		t.Fatalf("unexpected stdout export:\n%s", stdout.String())
	}

	// 4. Info with CRC verify
	stdout.Reset()
	stderr.Reset()
	err = run([]string{"info", "-db", dbPath, "-verify"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("info failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Integrity:   OK") {
		t.Fatalf("expected Integrity OK, got:\n%s", stdout.String())
	}
}

func TestCLIMultiDBExport(t *testing.T) {
	tmp := t.TempDir()
	dir1 := filepath.Join(tmp, "freki-data")
	dir2 := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dir1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir1, "a.bin"), []byte("123"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "b.bin"), []byte("4567"), 0o644); err != nil {
		t.Fatal(err)
	}

	db1 := filepath.Join(tmp, "freki-data.efudb")
	db2 := filepath.Join(tmp, "data.efudb")

	var stdout, stderr bytes.Buffer
	if err := run([]string{"scan", "-db", db1, dir1}, &stdout, &stderr); err != nil {
		t.Fatalf("scan dir1 failed: %v", err)
	}
	if err := run([]string{"scan", "-db", db2, dir2}, &stdout, &stderr); err != nil {
		t.Fatalf("scan dir2 failed: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	err := run([]string{
		"export",
		"-db", db1 + `=\\baldur\freki-data\`,
		"-db", db2 + `=\\baldur\data`,
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("multi-db export failed: %v", err)
	}

	out := stdout.String()
	if strings.Count(out, "Filename,Size,Date Modified,Date Created,Attributes") != 1 {
		t.Fatalf("expected exactly one CSV header, got:\n%s", out)
	}
	if !strings.Contains(out, `\\baldur\freki-data\a.bin,3,`) {
		t.Fatalf("missing freki-data entry in:\n%s", out)
	}
	if !strings.Contains(out, `\\baldur\data\b.bin,4,`) {
		t.Fatalf("missing data entry in:\n%s", out)
	}
}
