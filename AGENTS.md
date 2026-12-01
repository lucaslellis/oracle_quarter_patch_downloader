# AGENTS.md

Single-purpose Go CLI downloader for Oracle quarterly patches (ARU catalog) — single static binary, no runtime
dependencies. The legacy Python implementation was removed from this branch (last state: `develop` at `6446de7`);

## Structure
- `cmd/oracle_quarter_patch_downloader` — CLI entrypoint (`main.go`: `run()` flow, exit codes), `flags.go` (pflag
  parsing mirroring argparse, incl. bare `-p` = prompt shim), `*_test.go`. Hardcoded patch numbers: AHF `30166242`,
  OPatch `6880880`.
- `internal/downloader` — library: `Downloader` + `Catalog`/`Patch`/`PatchFile`/`PatchType`
  (`ahf` / `opatch` / `quarter_patches`) / `ErrChecksumMismatch` / `SupportError`; files `client.go` (authed HTTP),
  `auth.go` (logon), `catalog.go` (em_catalog parse), `config.go`/`csv.go`/`util.go` (pure logic),
  `download.go` (engine), `progress.go` (`Progress` iface, `BarManager`), `tasks.go` (flows), `logf.go`.
- `config.json.template`, `patches.csv.template` — copy to `config.json` / `patches.csv` to run. `config.json` is gitignored; never commit real credentials.
- `internal/downloader/testdata/em_catalog/` — committed catalog slices for unit tests.
- `docs/GO_REWRITE_PLAN.md` — original port plan (historical; behavior notes still useful).

## Run
- Requires Go >= 1.25. The `go 1.25.0` floor in `go.mod` is load-bearing: after ANY `go get`, run
  `go mod edit -go=1.25.0 && go mod tidy` and confirm `head -3 go.mod` still says `go 1.25.0` (`go get` silently bumps the
  directive toward the local toolchain — this has bitten twice: progressbar/x/sync, then x/term/x/sys).
- `cp config.json.template config.json` + fill `username`, `password`, `target_dir`, `platforms`; then
  `go run ./cmd/oracle_quarter_patch_downloader --dry-run` before real runs.
- Safe verification without credentials/download cost: `go vet ./...`, `go test ./...`, `go build ./...`,
  4-way `make cross` (`make test` runs the same suite). Full-catalog golden test is local-only and env-gated:
  `ORACLE_TESTDATA=/path/to/target_with_em_catalog go test ./...` (skipped otherwise; never in CI).
- Release archives: `./build.sh` (requires the tag first; calls `make dist VERSION=<tag>`, bakes it in via ldflags).
- Docker image publishes only on git tags via `.github/workflows/docker-publish.yml`; floor guard + vet/test run on
  push/PR via `.github/workflows/go-ci.yml` (Go 1.25 job).

## Gotchas
- `config.json` defaults to next-to-the-executable (`DefaultConfigPath()`), not cwd; `-c/--config` overrides
  (e.g. separate local vs Docker configs). Docker default mount is `/app/config.json` with `target_dir` set to
  `/patches`. `target_dir` is a required config key; missing keys and bad `ignored_*` regexes fail fast with exit 1.
- `ignored_releases` / `ignored_description_words` are case-sensitive regexes with `re.search` semantics, compiled
  with RE2: PCRE-only constructs (backreferences, lookaround) are rejected at config load — fail fast with exit 1.
  They must be JSON-escaped in `config.json`.
- CSV patch-list mode (`-f`): exactly 5 columns `patch,ignored,description,group,platform`; blank/whitespace-only lines
  and `#` comments (even indented) are skipped via `isDataLine()` (physical-line pre-filter, verbatim quirk). Blank
  platform = generic platform `2000`; RAW-field numeric (padded numerics like `" 809 "` are NOT numeric, `"0809"` →
  `"809"`) = platform code; otherwise must exactly match `-l` platform name on the raw field or the line is skipped.
- `em_catalog.zip` in `target_dir` is reused if <24h old; use `-r/--refresh-catalog` (`CleanupResources()`) to force redownload.
  The download stages into `em_catalog.zip.part` and renames on success, so an interrupted run can never leave a truncated zip whose
  fresh mtime would satisfy `catalogFresh()` (that used to break the next run on a missing `aru_platforms.xml`). `CleanupResources()`
  removes the `.part` too.
- Oracle auth quirk: login requires `User-Agent: Wget/1.20.3` and manual redirect handling (301/302/307 only,
  `CheckRedirect` refuses). Do not "simplify" to automatic redirects. The manual walk is capped at `maxLogonHops` (10): the logon client
  never reads a body, so a redirect loop would otherwise hang forever with no watchdog to fire.
- `ObtainChecksum` fails fast on a non-200 (an expired session must not read as "no checksum available" and silently downgrade a
  download to unverified). A 200 without a 64-hex token warns and skips verification.
- Segment status classification is load-bearing in `downloadRange`: only a **200** to a ranged request means "Range not honored" and
  triggers the single-stream fallback. A transient 5xx/429/408 says nothing about Range support and must be **retried** — treating it
  as a fallback aborted the segmented download and re-fetched the whole file while sibling segments were still writing. The
  `counted` progress baseline is relative to `start` (not 0), because `off` is an absolute file offset.
- The HTTP `Transport` idle pool is sized to `maxWorkers + maxSegmentsPerFile` (see `newClient`); the `http.Transport` default of
  `MaxIdleConnsPerHost: 2` thrashed connections under load. Do not reintroduce the default.
- Progress bars and logs SHARE stderr and mpb renders from a background goroutine: **never write to the bar output writer directly**
  (use `LogWriter()` / `logWriterLocked()`), or you race the render loop and corrupt its cursor accounting. `BarManager.CloseAll`
  does this deliberately. Tests use the `syncBuffer` wrapper in `progress_test.go` for the same reason.
- Path containment has TWO sides, both required. `checkContainedPath` (`util.go`, called from `DownloadLink`) guards the FILE name;
  `checkSubdir` guards the DIRECTORY. The directory side is not optional: the CSV `group` column and the catalog `comp.Version` both reach
  `filepath.Join` unsanitized, so a name-only guard would validate a harmless file name against an already-escaped directory and pass. Both
  funnel through `containmentError` so the escape decision lives in one place. `platName` is safe by `normalizeDirectoryName`; `patchType` is an
  internal constant.
- Containment checks are on the RESOLVED path, not on slash presence: non-Oracle URLs keep their scheme/host slashes (documented parity quirk the
  httptest tests rely on). `filepath.Join` cleans a `..` only when a preceding component absorbs it (`x/../f.zip` is contained), so an escape
  needs the depth to exceed it — test URLs need several `../`, not one. A test using a single `../escape.zip` proves nothing: it is rejected for
  resolving exactly to the target dir, a different branch. `TestCheckContainedPath` pins this boundary.
- Escape tests must keep their blast radius inside `t.TempDir()` (target dir = a SUBDIRECTORY of the temp root). Asserting on a bare
  `t.TempDir()` target means a failing mutation test creates real dirs in `/tmp` that nothing cleans up.
- Password precedence is `-p` flag > `ORACLE_PASSWORD` env > `config.json` (`ResolvePassword`). `-p` is visible via `ps`, so document
  the env var for scripts and CI.
- The CSV `ignored` column (column 2) is now honored: `CPU`/`version` skips the line (`CSVPatchEntry.IsIgnored`). Python parsed and
  ignored it; do not "restore" that.
- `config.json` string fields reject an explicit `null`: unmarshalling `null` into a string is a silent no-op that would otherwise
  connect as an empty user.
- HTML scraping uses `golang.org/x/net/html` (lenient parser — Oracle HTML is broken), pinned to a floor-compatible
  version (see floor rule above); link match is substring `.zip` on raw hrefs. Checksum comparison is uppercased
  SHA-256. Existing file with matching `content-length` size is skipped, then checksummed; on `ErrChecksumMismatch`
  the file is kept and only logged — user must delete it manually and rerun. Cancel (Ctrl-C) keeps partials too
  (resume on next run); only transient segmented failures remove `.part`.
- `quarter_patches/<version>/<platform>/description.txt` files are appended during run (even dry-run) and
  deduplicated/sorted at the end; password-protected patches are skipped with a WARNING (demoted from ERROR).
- Filename extraction keeps a trailing bare `?` (`\?.+$` verbatim); non-Oracle URLs keep scheme/host slashes — tests
  stage nested dirs via `stageTaskFile` for this reason.
- Parallelism: `-j/--jobs` (default 4, `1` = sequential) fans files out over an errgroup+semaphore; sequential paths
  preserve order and abort on network error. Large files are probed with `Range: bytes=0-0` (probe skipped when the
  catalog already reports a size below `segmentThreshold`, 100 MB) and, on a 206 answer, split into up to
  `min(jobs, 4)` segments; any non-206 answer falls back to single-stream at runtime. Segmented files download to
  `*.part` then rename. DELIBERATE DIVERGENCE from Python: at most ONE segmented download runs at a time
  (`segmentedSem`, ctx-aware wait so Ctrl-C aborts queued files) — Python allows up to `jobs×4` concurrent streams,
  which throttles per-connection throughput against Oracle. Small single-stream files still fill all `-j` slots;
  worst case is now `jobs+3` streams, not `jobs×4`. In parallel mode per-file errors (incl. `ErrChecksumMismatch`) are logged and contribute
  0 bytes instead of aborting the batch. Progress: `Progress` interface (`Update`/`CloseFile`/`CloseAll`/`Reset`)
  with `BarManager` (mpb container, one line per file, dropped at 100% — drop BEFORE completion since
  `Abort` on a completed bar is a silent no-op; no fixed line slots, unlike tqdm positions) or
  `PlainProgress`; auto-disabled when not a TTY / `NO_PROGRESS` / `--no-progress`. Bars AND logs share
  stderr: slog output routes through `BarManager.LogWriter()` (mpb prints them above the bars); writing to the
  terminal past mpb corrupts its cursor accounting. Probe outcome, branch decision,
  and segment start/done are debug logs — a `--debug` run on a large file shows whether Oracle honors `Range`.
- Recommendation buckets iterate in SORTED (cid, platform) order for determinism (Python follows catalog document
  order; totals match). `components_recommendations/group/release` chains share one walker with standalone releases.
- Log envelope is slog TextHandler (`time= level= msg=`), NOT Python's `DATE - name - LEVEL - msg`; message texts stay
  verbatim. Exit codes: 0 ok / 1 config-or-connect / 2 flag syntax / 130 on Ctrl-C (signal.NotifyContext).
- The `components.xml` DB-family allowlist lives in `dbFamilyReleaseNames` (one-line additions).

## Release
- Flow is `develop` → merge to `main` → tag `vX.Y.Z` (lightweight, `v`-prefixed) on `main` → `./build.sh` → push branches + tag → `gh release create` with the `build/dist/*` assets. Tag push also triggers Docker publish (`:latest` + version tag, amd64+arm64 scratch image ~15 MB).
- `./build.sh` requires the tag to exist first (`git describe --tags --abbrev=0` bakes it into the binary via ldflags and into archive names); `build/` is gitignored, never committed.
- Exact sequence: commit on `develop`; `git checkout main && git merge develop`; `git tag vX.Y.Z`; `./build.sh`; `git push origin develop main vX.Y.Z`; `gh release create vX.Y.Z --title "vX.Y.Z" --notes "..." build/dist/*`.
