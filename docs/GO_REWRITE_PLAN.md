# Go Rewrite Plan — Single Static Binary

## Motivation

The Python tool works but always needs `pip install -r requirements.txt`
or Docker. A Go rewrite produces a single static binary with no runtime
dependencies, plus easy cross-compilation (`linux/amd64,arm64`, `windows`,
`macOS`).

Current size: ~2635 lines of Python across 2 files
(`oracle_quarter_patch_downloader.py` 601 lines,
`oraclepatchdownloader.py` 2034 lines), 4 third-party deps
(`requests`, `beautifulsoup4`, `html5lib`, `tqdm`, all unpinned).

## Goals

- Single static binary, no `pip` / Docker required to run.
- CLI + `config.json` + `patches.csv` formats byte-identical for drop-in migration.
- Preserve all flags: `-h`, `--dry-run`, `--debug`, `-f`, `-c`, `-p`, `-u`,
  `-l`, `-r`, `-j`, `--no-progress`.
- Preserve all Oracle quirks and download semantics (see §4).
- Cross-compile via `GOOS`/`GOARCH`; `scratch`-based Docker image.
- Replace `$Id$` + `build.sh` `sed` stamping with `ldflags -X main.version=$TAG`.

## Non-goals

- No behavior changes to filtering, checksums, retry, or layout beyond
  what is needed for the port.
- No new patch sources or output formats.

## 1. Proposed layout

New code lives alongside Python until parity is proven:

```
go.mod (module github.com/lucaslellis/oracle_quarter_patch_downloader, go >=1.22)
cmd/oracle_quarter_patch_downloader/main.go   # flag parsing, config load, progress manager
internal/downloader/downloader.go             # OraclePatchDownloader port
internal/downloader/types.go                  # OraclePatch/File/Type, errors
internal/downloader/auth.go                   # logon to Oracle Support
internal/downloader/catalog.go                # em_catalog, platforms, components, recommendations
internal/downloader/download.go               # download_link/single/segmented/range/probe/checksum
internal/downloader/util.go                   # pure fns: filename, ranges, Content-Range, dirname, ignored
```

Use stdlib `flag` (not Cobra) to preserve exact flag spelling with least churn.

## 2. Dependency mapping

| Python | Go |
|---|---|
| `requests` + manual redirects + `Wget/1.20.3` | `net/http` + `cookiejar` + custom `CheckRedirect: http.ErrUseLastResponse`, manual loop over 301/302/307, same UA header, 30s timeout |
| `BeautifulSoup` + `html5lib` (`a[href=*.zip]`) | `golang.org/x/net/html` (lenient parser) + small node walker, or `github.com/PuerkitoBio/goquery` wrapper. Compiled into the binary, invisible to users. |
| `xml.etree` + `iterparse` for large `patch_recommendations.xml` | `encoding/xml` + `xml.Decoder` token streaming, same `elem.Clear()` memory discipline |
| `ThreadPoolExecutor` + segmented `Range` | `golang.org/x/sync/errgroup` + semaphore (`max_workers`), per-file segment goroutines capped at `min(jobs,4)`. Go equivalent of the daemon-worker + cancel-event design: a `context.WithCancel` shared by the batch, checked between chunks, so a single Ctrl-C aborts promptly and partials are kept for resume (see §3). |
| `hashlib.sha256`, `archive/zip`, `csv`, `json`, `regexp`, `logging` | stdlib (`crypto/sha256`, `archive/zip`, `encoding/csv`, `encoding/json`, `regexp`, `log/slog`) |
| `tqdm` per-file bars | `github.com/schollz/progressbar/v3` or `cheggaaa/pb` with `leave=false` equivalent + `NO_PROGRESS`/non-TTY/`--no-progress` auto-disable. Must also port the `reset`/`closed` semantics: display reopens at the start of each batch, and straggler updates from an aborted batch are dropped instead of creating zombie bars. |

Keep the library↔CLI contract: `ProgressFunc(file, size, downloaded)`
plus `CloseFile`/`CloseAll` hooks.

## 3. Concurrency design

- Top level: bounded worker pool of `max_workers` (`-j/--jobs`, default 4,
  `1` = sequential with same order and abort-on-network-error semantics).
- Large files (`>= 100MB`, `_SEGMENT_THRESHOLD`): `Range: bytes=0-0` probe;
  on `206` + parseable `Content-Range`, split into `min(jobs,4)` segments,
  download to `*.part` then `os.Rename`. Any non-206 → single-stream fallback
  at runtime.
- DELIBERATE DIVERGENCE (post-port decision): at most ONE segmented download
  runs at a time (`segmentedSem`, ctx-aware wait). Python fans out to
  `jobs×4` concurrent streams, which throttles per-connection throughput
  against Oracle; small files still fill all worker slots, so worst case is
  `jobs+3` streams. Byte accounting, resume, and progress are unaffected.
- Per-file errors (incl. `ChecksumMismatch`) are logged and contribute
  0 bytes in parallel mode instead of aborting the batch.
- Sequential mode (`-j 1`) also routes through the segmented path
  (`segments_per_file() == 1`) and logs one `Downloaded <label> (<MB> MB)`
  line per file — port that, not the old silent sequential path.
- Ctrl-C handling: a single interrupt must abort promptly with CLI exit 130.
  Design: a shared cancel flag/context checked between chunks in both
  single-stream and segment loops; cancellation bypasses the `.part`
  cleanup (partials are kept — resume on next run works via the existing
  size/checksum logic) but still closes the progress display. Pending files
  are cancelled, not awaited. In Go this is natural with
  `context.WithCancel` + goroutines — no fragile interpreter-hook
  workarounds needed (the Python version needs daemon threads + pool
  abandonment because the interpreter joins non-daemon pool threads on exit).
- Progress callback must be thread-safe; probe/branch/segment start/done
  go to `logging.debug` equivalents.

## 4. Quirks to port verbatim

1. Auth: `User-Agent: Wget/1.20.3`, manual redirect handling
   (`allow_redirects=False` equivalent). Never "simplify" to default client.
2. Broken Oracle HTML → lenient parser only.
3. Checksum: uppercased SHA-256 hex; on mismatch keep file at final name,
   log error, user deletes manually and reruns.
4. Skip-existing: size == `content-length` → skip download, then checksum.
5. `em_catalog.zip` reuse if <24h old; `-r/--refresh-catalog` forces redownload.
6. CSV (`-f`): exactly 5 columns `patch,ignored,description,group,platform`;
   skip blanks/`#` comments (even indented); blank platform → generic `2000`;
   numeric → platform code; otherwise exact `-l` name match or skip line.
7. `quarter_patches/<version>/<platform>/description.txt`: append during run,
   dedup/sort at end.
8. Password-protected patches skipped with a **WARNING** log (demoted from
   ERROR — a skip is routine, not a failure).
9. `ignored_releases` / `ignored_description_words`: case-sensitive
   `re.search` regexes; missing keys and bad regexes fail fast with exit 1.
10. `target_dir` required; `config.json` defaults to script dir, `-c` overrides.
11. Recommended-patches mode only covers DB-family `RELEASE` components
    (`_DB_FAMILY_RELEASE_NAMES`): `Oracle Database`, `RAC One Node`,
    `Oracle Clusterware`, `Oracle Real Application Clusters`,
    `Oracle Database Client`, `Oracle Database Vault`,
    `Advanced Networking Option`, `Advanced Security`, `Partitioning`,
    `OLAP`, `Label Security`, `Connection Manager`,
    `Oracle Exadata Storage Server`. Anything else (WebLogic, Java,
    Tuxedo, …) goes through CSV list mode. Port the frozenset as-is so
    future component additions stay one-line.
12. Hardened catalog parsing (nil-safe, warn-and-skip): unknown
    component/platform in recommendations → warning + skip; recommended
    patch uid with no matching patch entry → warning + skip; patch with
    missing metadata (uid/platform/name/abstract/release) → warning + skip;
    file with missing download_url/digest/name/size → warning + skip file;
    patch left with no valid files → warning + skip patch. Empty/missing
    `access`/`description` treated as `""`, never nil-dereferenced.
13. Per-file log/display labels: quarter mode uses
    `"<description> - <filename>"` (bare filename when description blank);
    CSV mode prepends the stripped CSV description column the same way
    (`"<csv-desc> - <filename>"`, bare filename when blank); AHF/OPatch
    use bare filenames. `Downloaded <label> (<MB> MB)` info lines fire in
    both sequential and parallel modes. Checksum-mismatch messages use the
    bare filename.
14. Ctrl-C anywhere (connect, batch, multi-batch quarter run) → warn
    `Interrupted by user`, exit 130, progress display closed. Single
    interrupt suffices (see §3).

## 5. Phased execution

1. **Scaffold**: `go mod init`, layout above, `Makefile`
   (`build`, `vet`, `test`, `cross`).
2. **Pure utils + tests first**: filename extract, `Content-Range` parse,
   `splitRanges`, `normalizeDir`, `isIgnored`, CSV filter, checksum —
   table-driven `go test`, plus `httptest` mocks for login-redirect chain
   and Range-probe 206/non-206 paths.
3. **Catalog layer**: download/extract `em_catalog.zip`, parse
   `aru_platforms.xml`, `components.xml`, streaming `patch_recommendations.xml`.
4. **Download engine**: single-stream, probe, segmented `.part` → rename,
   3x segment retry, progress callbacks.
5. **CLI**: flags, config validation, `handle_file`, progress manager,
   logging format parity.
6. **Release pipeline**: `goreleaser` (or `GOOS`/`GOARCH` matrix) →
   `build/*.tar.gz` + checksums; `Dockerfile` → `FROM scratch` + binary;
   update `docker-publish.yml`; keep `develop → main → tag vX.Y.Z` flow.
7. **Parity check**: `./go-bin -h` diff vs `./py -h`;
   `go vet ./... && go test ./...`; dry-run against recorded fixtures
   (no creds needed in CI).

## 6. Verification (no creds / no download cost)

- `go vet ./... && go test ./...`
- `go build ./...` and `./oracle_quarter_patch_downloader -h`
  (Go equivalent of `python3 -m py_compile` + `-h`).
- Diff `-h` output against Python version for flag parity.
- `--dry-run` with mocked `httptest` server or saved fixtures.

## 7. Risks

- No test suite today + no Oracle CI account → regression risk is the main
  cost. Mitigate with fixture-based tests from saved `em_catalog/` XML +
  mocked HTTP.
- Estimated ~2500–3000 lines of Go (verbose error handling).
- Release pipeline changes: `build.sh`, `Dockerfile`,
  `.github/workflows/docker-publish.yml`, `README.md` all need updates;
  keep Python release working until Go reaches parity.

## 8. Cheaper alternative (for reference)

Stdlib-only Python (~200-line diff: `urllib` + `html.parser`, `tqdm`
already optional) removes the `pip install` pain with ~10x less risk but
does not produce a single binary. Chosen direction here is the full Go
rewrite.
