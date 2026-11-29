# efutool

Fast, zero-dependency Go CLI tool to index directories into a compact binary database and generate [Voidtools Everything](https://www.voidtools.com/) `.efu` file lists.

## Features

- **Zero external dependencies**: Pure Go standard library — builds into a single static binary and cross-compiles cleanly to Linux, Windows, and macOS.
- **Compact, crash-safe binary database (`.efudb`)**: Directory-grouped binary format (basenames stored per directory to avoid repeating parent paths), written atomically via temp-file + rename with CRC32C integrity verification.
- **Fast incremental updates**: Concurrent directory walker diffs against the previous database and skips rewriting the DB when nothing changed. Optional `-fast` mode skips `ReadDir` on directories whose mtime has not changed.
- **Constant-memory streaming `.efu` export**: Generates RFC 4180 CSV `.efu` files with Windows `FILETIME` timestamps and `FILE_ATTRIBUTE_*` bitmasks directly from the database with zero filesystem I/O.
- **Cross-platform path remapping**: Scan on Linux/NAS (e.g. `/mnt/media`) once, then export `.efu` lists mapped to Windows UNC shares (`\\nas\media`) or mapped drives (`Z:\`) with automatic `\` separators.

## Build

```bash
go build -o efutool ./cmd/efutool
```

Cross-compile examples:

```bash
GOOS=windows GOARCH=amd64 go build -o efutool.exe ./cmd/efutool
GOOS=linux   GOARCH=arm64 go build -o efutool-linux-arm64 ./cmd/efutool
```

## Usage

### 1. Scan a directory into a database (and optionally export `.efu`)

```bash
# Initial scan on Linux/NAS -> save DB + export Windows UNC .efu
efutool scan -db media.efudb -out media.efu -prefix '\\nas\media' /mnt/media

# Incremental update (skips DB rewrite if unchanged)
efutool scan -db media.efudb -out media.efu -prefix '\\nas\media' /mnt/media

# Fast incremental mode (skips ReadDir on unchanged directory mtimes; ideal for media/archive trees)
efutool scan -fast -db media.efudb -out media.efu -prefix '\\nas\media' /mnt/media

# Exclude common NAS metadata directories and temp files
efutool scan -db media.efudb -exclude '@eaDir' -exclude '#recycle' -exclude '*.tmp' /mnt/media
```

### 2. Export `.efu` directly from an existing database (no filesystem I/O)

```bash
# Export as UNC path
efutool export -db media.efudb -prefix '\\nas\media' -out media-unc.efu

# Export the same DB as a mapped Windows drive letter
efutool export -db media.efudb -prefix 'Z:\' -out media-z.efu

# Combine multiple databases into a single .efu with per-DB prefixes
efutool export \
  -db freki-data.efudb='\\baldur\freki-data' \
  -db data.efudb='\\baldur\data' \
  -out baldur.efu

# Stream to stdout
efutool export -db media.efudb -prefix 'Z:\'
```

### 3. Watch for file changes and auto-update DB (and `.efu`)

Uses Linux `inotify` for real-time recursive change detection (zero dependencies, debounced incremental directory refreshes, automatic fallback to polling if `fs.inotify.max_user_watches` is exceeded or on non-Linux OSes):

```bash
# Watch /freki-data in real time and auto-update DB + .efu
efutool watch -db freki-data.efudb -out freki-data.efu -prefix '\\baldur\freki-data' /freki-data

# Watch /data in real time
efutool watch -db data.efudb -out data.efu -prefix '\\baldur\data' /data

# Or force periodic polling (e.g. for very large trees or network mounts)
efutool watch -poll 30s -fast -db data.efudb -out data.efu -prefix '\\baldur\data' /data
```

### 4. Inspect and verify a database

```bash
efutool info -db media.efudb
efutool info -db media.efudb -verify
```

## License

See [LICENSE](LICENSE).