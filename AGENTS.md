# AGENTS.md

Single-purpose Python CLI downloader for Oracle quarterly patches (ARU catalog). No tests, no lint/typecheck, no package monorepo.

## Structure
- `oracle_quarter_patch_downloader.py` — CLI entrypoint (`main()`), arg parsing, config load, orchestrates downloads. Hardcoded patch numbers: AHF `30166242`, OPatch `6880880`.
- `oraclepatchdownloader.py` — library: `OraclePatchDownloader` class + `OraclePatch` / `OraclePatchFile` / `OraclePatchType` (`ahf` / `opatch` / `quarter_patches`) / `ChecksumMismatch` / `OracleSupportError`.
- `config.json.template`, `patches.csv.template` — copy to `config.json` / `patches.csv` to run. `config.json` is gitignored; never commit real credentials.

## Run
- `pip3 install -r requirements.txt --user` (Dockerfile uses `python:3.12-slim`; README says `>=3.6`).
- `cp config.json.template config.json` + fill `username`, `password`, `target_dir`, `platforms`; then `./oracle_quarter_patch_downloader.py --dry-run` before real runs.
- Safe verification without credentials/download cost: `python3 -m py_compile oracle_quarter_patch_downloader.py oraclepatchdownloader.py` and `./oracle_quarter_patch_downloader.py -h`. There is no test suite.
- Release zip: `./build.sh` (requires a git tag; uses `git describe --tags --abbrev=0` and substitutes `$Id$` in `*.py`).
- Docker image publishes only on git tags via `.github/workflows/docker-publish.yml`.

## Gotchas
- `config.json` defaults to `os.path.join(sys.path[0], "config.json")` (script dir, not cwd); `-c/--config` overrides the path (e.g. separate local vs Docker configs). Docker default mount is `/app/config.json` with `target_dir` set to `/patches`. `target_dir` is a required config key; missing keys and bad `ignored_*` regexes fail fast with exit 1.
- `ignored_releases` / `ignored_description_words` are case-sensitive regexes evaluated with `re.search`; they must be JSON-escaped in `config.json`.
- CSV patch-list mode (`-f`): exactly 5 columns `patch,ignored,description,group,platform`; blank/whitespace-only lines and `#` comments (even indented) are skipped via `_is_data_line()`. Blank platform = generic platform `2000`; numeric string = platform code; otherwise must exactly match `-l` platform name or the line is skipped.
- `em_catalog.zip` in `target_dir` is reused if <24h old; use `-r/--refresh-catalog` (calls `cleanup_downloader_resources()`) to force redownload.
- Oracle auth quirk: login requires `User-Agent: Wget/1.20.3` and manual redirect handling (`allow_redirects=False`). Do not "simplify" to `requests.Session` or `allow_redirects=True`.
- HTML parsing must stay `html5lib` (Oracle HTML is broken); checksum comparison is uppercased SHA-256. Existing file with matching `content-length` size is skipped, then checksummed; on `ChecksumMismatch` the file is kept and only logged — user must delete it manually and rerun.
- `quarter_patches/<version>/<platform>/description.txt` files are appended during run and deduplicated/sorted at the end; password-protected patches are skipped with an error log.
- Parallelism: `-j/--jobs` (default 4, `1` = sequential) fans files out over a `ThreadPoolExecutor`; `jobs<=1` code paths are verbatim sequential (same order, abort-on-network-error). Large files are probed with `Range: bytes=0-0` (probe skipped when the catalog already reports a size below `_SEGMENT_THRESHOLD`, 100 MB) and, on a 206 answer, split into up to `min(jobs, 4)` segments; any non-206 answer falls back to single-stream at runtime. Segmented files download to `*.part` then `os.replace`; `.part` is removed on transient failure, kept-at-final-name on `ChecksumMismatch` (same keep-policy as single-stream). In parallel mode per-file errors (incl. `ChecksumMismatch`) are logged and contribute 0 bytes instead of aborting the batch. Progress: per-file `tqdm` bars via `TqdmProgressManager` in the CLI (one bar per concurrent file, `leave=False`, auto-disabled when not a TTY / `NO_PROGRESS` / `--no-progress`); the library only sees the `(file_name, file_size, total_downloaded)` callback plus optional `close_file`/`close_all` hooks — keep that contract. Probe outcome, branch decision, and segment start/done are `logging.debug` lines — a `--debug` run on a large file shows whether Oracle honors `Range`.

## Release
- Flow is `develop` → merge to `main` → tag `vX.Y.Z` (lightweight, `v`-prefixed) on `main` → `./build.sh` → push branches + tag → `gh release create` with the `build/*.zip` asset. Tag push also triggers Docker publish (`:latest` + version tag).
- `./build.sh` requires the tag to exist first (`git describe --tags --abbrev=0` bakes it into `$Id$` and the zip name); `build/` is gitignored, never committed.
- Exact sequence: commit on `develop`; `git checkout main && git merge develop`; `git tag vX.Y.Z`; `./build.sh`; `git push origin develop main vX.Y.Z`; `gh release create vX.Y.Z --title "vX.Y.Z" --notes "..." "build/oracle_quarter_patch_downloader_vX.Y.Z.zip"`.
