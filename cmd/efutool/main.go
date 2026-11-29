package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nwgat/efutool/internal/db"
	"github.com/nwgat/efutool/internal/efu"
	"github.com/nwgat/efutool/internal/scanner"
	"github.com/nwgat/efutool/internal/watcher"
)

var version = "0.1.0"

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "efutool: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return nil
	}

	switch args[0] {
	case "scan":
		return runScan(args[1:], stdout, stderr)
	case "watch":
		return runWatch(args[1:], stdout, stderr)
	case "export":
		return runExport(args[1:], stdout, stderr)
	case "info":
		return runInfo(args[1:], stdout, stderr)
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "efutool %s\n", version)
		return nil
	case "help", "-h", "--help":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `efutool %s - fast Voidtools Everything (.efu) index & generator

Usage:
  efutool <command> [flags]

Commands:
  scan      Scan a directory into an index database (incremental updates)
  watch     Watch a directory for changes and update the database (and .efu) automatically
  export    Stream a .efu file list directly from an existing database
  info      Show database metadata and optionally verify integrity
  version   Print version information

Run "efutool <command> -h" for command-specific flags.
`, version)
}

func runScan(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dbPath      string
		outPath     string
		fast        bool
		workers     int
		excludes    stringSliceFlag
		skipHidden  bool
		prefix      string
		winSep      bool
		unixSep     bool
		includeRoot bool
		crlf        bool
		bom         bool
		forceSave   bool
		verbose     bool
	)

	fs.StringVar(&dbPath, "db", "", "Database file path (default: <dirname>.efudb)")
	fs.StringVar(&outPath, "out", "", "Optional .efu output path to export after scanning ('-' for stdout)")
	fs.BoolVar(&fast, "fast", false, "Skip reading directories whose mtime has not changed")
	fs.IntVar(&workers, "workers", 0, "Concurrent scanner workers (default: auto)")
	fs.Var(&excludes, "exclude", "Glob pattern to exclude by name or relative path (repeatable)")
	fs.BoolVar(&skipHidden, "skip-hidden", false, "Skip dotfiles and dotdirs")
	fs.StringVar(&prefix, "prefix", "", "Replace scanned root path in .efu output (e.g. \\\\nas\\media or Z:\\)")
	fs.BoolVar(&winSep, "win", false, "Force Windows '\\' path separators in .efu output")
	fs.BoolVar(&unixSep, "unix", false, "Force Unix '/' path separators in .efu output")
	fs.BoolVar(&includeRoot, "include-root", false, "Include the root directory itself in .efu output")
	fs.BoolVar(&crlf, "crlf", true, "Use Windows CRLF line endings in .efu output")
	fs.BoolVar(&bom, "bom", false, "Prepend UTF-8 BOM to .efu output")
	fs.BoolVar(&forceSave, "force-save", false, "Always rewrite database even when no changes were detected")
	fs.BoolVar(&verbose, "v", false, "Verbose logging (print non-fatal scan errors)")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: efutool scan [flags] <root-dir>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if fs.NArg() != 1 {
		fs.Usage()
		return fmt.Errorf("expected exactly 1 <root-dir> argument (note: place flags before <root-dir>)")
	}

	rootDir := fs.Arg(0)
	if dbPath == "" {
		base := filepath.Base(filepath.Clean(rootDir))
		if base == "" || base == "." || base == string(filepath.Separator) {
			base = "index"
		}
		dbPath = base + ".efudb"
	}

	sep, err := resolveSep(winSep, unixSep)
	if err != nil {
		return err
	}

	// Load existing database for incremental update if it exists.
	var prev *db.Database
	if _, statErr := os.Stat(dbPath); statErr == nil {
		prev, err = db.Load(dbPath)
		if err != nil {
			return fmt.Errorf("load existing db %s: %w", dbPath, err)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat db %s: %w", dbPath, statErr)
	}

	scanOpts := scanner.Options{
		Workers:      workers,
		FastDirMtime: fast,
		Excludes:     excludes,
		SkipHidden:   skipHidden,
	}
	if verbose {
		scanOpts.OnError = func(p string, e error) {
			fmt.Fprintf(stderr, "warn: %s: %v\n", p, e)
		}
	}

	database, stats, err := scanner.Scan(rootDir, prev, scanOpts)
	if err != nil {
		return err
	}

	needSave := prev == nil || stats.Changed() || forceSave
	var saveDur time.Duration
	if needSave {
		saveStart := time.Now()
		if err := db.Save(dbPath, database); err != nil {
			return fmt.Errorf("save db %s: %w", dbPath, err)
		}
		saveDur = time.Since(saveStart)
	}

	// Send status summary to stderr when exporting to stdout so stdout stays clean CSV.
	logOut := stdout
	if outPath == "-" {
		logOut = stderr
	}

	fmt.Fprintf(logOut, "scanned %s in %s: %d dirs, %d files (%s)\n",
		database.Header.Root,
		stats.Duration.Round(time.Millisecond),
		stats.DirsTotal,
		stats.FilesTotal,
		formatBytes(database.Header.TotalSize),
	)
	if prev != nil {
		fmt.Fprintf(logOut, "incremental: dirs +%d ~%d -%d =%d (skipped %d) | files +%d ~%d -%d =%d\n",
			stats.DirsAdded, stats.DirsUpdated, stats.DirsRemoved, stats.DirsUnchanged, stats.DirsSkipped,
			stats.FilesAdded, stats.FilesUpdated, stats.FilesRemoved, stats.FilesUnchanged,
		)
	}
	if stats.Errors > 0 {
		fmt.Fprintf(logOut, "warnings: %d non-fatal filesystem errors (use -v to list)\n", stats.Errors)
	}
	if needSave {
		fmt.Fprintf(logOut, "saved db: %s (%s)\n", dbPath, saveDur.Round(time.Millisecond))
	} else {
		fmt.Fprintf(logOut, "db unchanged: %s (skipped rewrite)\n", dbPath)
	}

	if outPath != "" {
		expStart := time.Now()
		expOpts := efu.ExportOptions{
			Prefix:      prefix,
			Separator:   sep,
			IncludeRoot: includeRoot,
			CRLF:        crlf,
			BOM:         bom,
		}
		expStats, err := efu.ExportToFile(database, outPath, expOpts)
		if err != nil {
			return fmt.Errorf("export efu: %w", err)
		}
		fmt.Fprintf(logOut, "exported %s in %s: %d dirs, %d files\n",
			outPath,
			time.Since(expStart).Round(time.Millisecond),
			expStats.DirsWritten,
			expStats.FilesWritten,
		)
	}

	return nil
}

func runWatch(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dbPath      string
		outPath     string
		debounce    time.Duration
		poll        time.Duration
		fast        bool
		workers     int
		excludes    stringSliceFlag
		skipHidden  bool
		prefix      string
		winSep      bool
		unixSep     bool
		includeRoot bool
		crlf        bool
		bom         bool
		verbose     bool
	)

	fs.StringVar(&dbPath, "db", "", "Database file path (default: <dirname>.efudb)")
	fs.StringVar(&outPath, "out", "", "Optional .efu output path to regenerate on every change")
	fs.DurationVar(&debounce, "debounce", 2*time.Second, "Wait this long after the last event before saving")
	fs.DurationVar(&poll, "poll", 0, "Force periodic polling interval (e.g. 30s) instead of Linux inotify")
	fs.BoolVar(&fast, "fast", false, "Use fast dir-mtime mode during initial/polling scans")
	fs.IntVar(&workers, "workers", 0, "Concurrent scanner workers (default: auto)")
	fs.Var(&excludes, "exclude", "Glob pattern to exclude by name or relative path (repeatable)")
	fs.BoolVar(&skipHidden, "skip-hidden", false, "Skip dotfiles and dotdirs")
	fs.StringVar(&prefix, "prefix", "", "Replace scanned root path in .efu output (e.g. \\\\baldur\\data)")
	fs.BoolVar(&winSep, "win", false, "Force Windows '\\' path separators in .efu output")
	fs.BoolVar(&unixSep, "unix", false, "Force Unix '/' path separators in .efu output")
	fs.BoolVar(&includeRoot, "include-root", false, "Include the root directory itself in .efu output")
	fs.BoolVar(&crlf, "crlf", true, "Use Windows CRLF line endings in .efu output")
	fs.BoolVar(&bom, "bom", false, "Prepend UTF-8 BOM to .efu output")
	fs.BoolVar(&verbose, "v", false, "Verbose logging (print non-fatal scan errors)")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: efutool watch [flags] <root-dir>\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if fs.NArg() != 1 {
		fs.Usage()
		return fmt.Errorf("expected exactly 1 <root-dir> argument (note: place flags before <root-dir>)")
	}

	rootDir := fs.Arg(0)
	if dbPath == "" {
		base := filepath.Base(filepath.Clean(rootDir))
		if base == "" || base == "." || base == string(filepath.Separator) {
			base = "index"
		}
		dbPath = base + ".efudb"
	}

	sep, err := resolveSep(winSep, unixSep)
	if err != nil {
		return err
	}

	scanOpts := scanner.Options{
		Workers:      workers,
		FastDirMtime: fast,
		Excludes:     excludes,
		SkipHidden:   skipHidden,
	}
	if verbose {
		scanOpts.OnError = func(p string, e error) {
			fmt.Fprintf(stderr, "warn: %s: %v\n", p, e)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return watcher.Watch(ctx, watcher.Options{
		RootDir:  rootDir,
		DBPath:   dbPath,
		OutPath:  outPath,
		ScanOpts: scanOpts,
		ExportOpts: efu.ExportOptions{
			Prefix:      prefix,
			Separator:   sep,
			IncludeRoot: includeRoot,
			CRLF:        crlf,
			BOM:         bom,
		},
		Debounce:     debounce,
		PollInterval: poll,
		OnLog: func(format string, args ...any) {
			fmt.Fprintf(stdout, "[%s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
		},
	})
}

func runExport(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dbSpecs     stringSliceFlag
		outPath     string
		prefix      string
		winSep      bool
		unixSep     bool
		includeRoot bool
		crlf        bool
		bom         bool
	)

	fs.Var(&dbSpecs, "db", "Database file path, or path=prefix for per-DB remapping (repeatable, required)")
	fs.StringVar(&outPath, "out", "-", "Output .efu file path ('-' for stdout)")
	fs.StringVar(&prefix, "prefix", "", "Default prefix replacing scanned root path (e.g. \\\\nas\\media or Z:\\)")
	fs.BoolVar(&winSep, "win", false, "Force Windows '\\' path separators")
	fs.BoolVar(&unixSep, "unix", false, "Force Unix '/' path separators")
	fs.BoolVar(&includeRoot, "include-root", false, "Include the root directory itself")
	fs.BoolVar(&crlf, "crlf", true, "Use Windows CRLF line endings")
	fs.BoolVar(&bom, "bom", false, "Prepend UTF-8 BOM")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: efutool export -db <path[=prefix]> [-db ...] [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if len(dbSpecs) == 0 {
		fs.Usage()
		return fmt.Errorf("at least one -db is required")
	}

	sep, err := resolveSep(winSep, unixSep)
	if err != nil {
		return err
	}

	sources := make([]efu.DBSource, 0, len(dbSpecs))
	for _, spec := range dbSpecs {
		dbPath, srcPrefix, _ := strings.Cut(spec, "=")
		if dbPath == "" {
			return fmt.Errorf("invalid -db value %q: empty database path", spec)
		}
		sources = append(sources, efu.DBSource{
			DBPath: dbPath,
			Prefix: srcPrefix,
		})
	}

	start := time.Now()
	opts := efu.ExportOptions{
		Prefix:      prefix,
		Separator:   sep,
		IncludeRoot: includeRoot,
		CRLF:        crlf,
		BOM:         bom,
	}

	var stats efu.ExportStats
	if outPath == "-" {
		stats, err = efu.ExportMultiDB(sources, stdout, opts)
	} else {
		stats, err = efu.ExportMultiDBToFile(sources, outPath, opts)
	}
	if err != nil {
		return err
	}

	if outPath != "-" {
		fmt.Fprintf(stdout, "exported %s in %s: %d dirs, %d files\n",
			outPath,
			time.Since(start).Round(time.Millisecond),
			stats.DirsWritten,
			stats.FilesWritten,
		)
	}
	return nil
}

func runInfo(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("info", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dbPath string
		verify bool
	)

	fs.StringVar(&dbPath, "db", "", "Database file path (required)")
	fs.BoolVar(&verify, "verify", false, "Verify CRC32C integrity of the entire database")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: efutool info -db <path> [-verify]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if dbPath == "" {
		fs.Usage()
		return fmt.Errorf("-db is required")
	}

	fi, err := os.Stat(dbPath)
	if err != nil {
		return err
	}

	start := time.Now()
	var hdr db.Header
	if verify {
		hdr, err = db.Verify(dbPath)
	} else {
		hdr, err = db.ReadHeader(dbPath)
	}
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "Database:    %s (%s)\n", dbPath, formatBytes(uint64(fi.Size())))
	fmt.Fprintf(stdout, "Format:      EFUDB v%d\n", hdr.Version)
	fmt.Fprintf(stdout, "Root:        %s\n", hdr.Root)
	fmt.Fprintf(stdout, "Directories: %d\n", hdr.DirCount)
	fmt.Fprintf(stdout, "Files:       %d\n", hdr.FileCount)
	fmt.Fprintf(stdout, "Total Size:  %s (%d bytes)\n", formatBytes(hdr.TotalSize), hdr.TotalSize)
	fmt.Fprintf(stdout, "Created:     %s\n", time.Unix(0, hdr.CreatedAt).Format(time.RFC3339))
	fmt.Fprintf(stdout, "Updated:     %s\n", time.Unix(0, hdr.UpdatedAt).Format(time.RFC3339))
	if verify {
		fmt.Fprintf(stdout, "Integrity:   OK (verified in %s)\n", time.Since(start).Round(time.Millisecond))
	}
	return nil
}

func resolveSep(winSep, unixSep bool) (byte, error) {
	if winSep && unixSep {
		return 0, fmt.Errorf("cannot specify both -win and -unix")
	}
	if winSep {
		return '\\', nil
	}
	if unixSep {
		return '/', nil
	}
	return 0, nil
}

func formatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
