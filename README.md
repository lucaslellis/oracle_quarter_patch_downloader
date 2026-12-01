# Oracle Quarter Patch Downloader

Downloads latest version of important Oracle Database and GI Patches based on the Automated Release Update (ARU)
catalog (same catalog used by Enterprise Manager).

* CPU and RU patches
* OPatch
* Autonomous Health Framework

Based on [getMOSPatch from Maris Elsins.](https://github.com/MarisElsins/getMOSPatch/)

A single static Go binary. Grab the binary for your
platform from the [releases](../../releases/latest) page and run it.

## Install

* Download the latest [release](../../releases/latest) archive for your platform
  (`oracle_quarter_patch_downloader_<version>_<os>_<arch>.tar.gz`, `.zip` on Windows),
  verify it against `sha256sums.txt`, and extract the `oracle_quarter_patch_downloader` binary.
* Copy [config.json.template](config.json.template) to `config.json` and fill in the required variables.
* Alternatively, build from source (requires Go >= 1.25):

  ```bash
  go build -o oracle_quarter_patch_downloader ./cmd/oracle_quarter_patch_downloader
  ```

* Command-line options

  ```default
  [lucas@vm01 oracle_quarter_patch_downloader]$ ./oracle_quarter_patch_downloader -h
  usage: oracle_quarter_patch_downloader [-h] [--dry-run] [--debug] [-f PATCH_LIST_FILE] [-c CONFIG_FILE] [-p [ORACLE_PASSWORD]] [-u ORACLE_USERNAME] [-l] [-r] [-j JOBS] [--no-progress]

  Downloads Oracle recommended patches for the current quarter. Alternatively download patches specified in a csv file.

  options:
    --dry-run                                  Returns the amount that will be downloaded (in MB) but does not download the patches
    --debug                                    Increases the level of information during the execution
    -f PATCH_LIST_FILE                         Download the list of patches in the specified CSV file. See patches.csv.template for an example. If this is not specified, the recomended patches are downloaded.
    -c CONFIG_FILE, --config CONFIG_FILE       Path to the JSON config file. Defaults to config.json in the executable directory.
    -p [ORACLE_PASSWORD], --password [ORACLE_PASSWORD] Oracle support password. Prompted if not specified on command line. Read from the ORACLE_PASSWORD env var or json config if omitted (prefer the env var in scripts: -p is visible to other processes).
    -u ORACLE_USERNAME, --user ORACLE_USERNAME Username to connect to Oracle Support. Read from json config if omitted.
    -l, --list-platforms-only                  Only prints the list of platform codes and names
    -r, --refresh-catalog                      Forcefully download a new em_catalog.zip
    -j JOBS, --jobs JOBS                       Maximum number of parallel file downloads. Large files are additionally split into parallel Range segments when the server honors them. Use 1 for sequential downloads. Defaults to 4.
    --no-progress                              Disable per-file progress bars and use plain log lines instead (also auto-disabled when stdout is not a TTY or NO_PROGRESS is set).
    -h, --help                                 Show this help message and exit
  [lucas@vm01 oracle_quarter_patch_downloader]$
  ```

* Use `-c/--config` to point at a different config file, e.g. one per
  environment (local vs Docker). If omitted, `config.json` next to the
  executable is used.

* Password precedence: `-p/--password` → `ORACLE_PASSWORD` environment
  variable → `password` in `config.json`. Prefer the environment
  variable in scripts and CI: a password passed with `-p` is visible to
  every process on the host via `ps`. An empty `ORACLE_PASSWORD` is
  treated as unset.

* Downloads use up to 4 parallel files by default (`-j/--jobs`); files of
  100 MB or more are additionally split into parallel Range segments when
  `updates.oracle.com` honors them, otherwise they download single-stream.
  At most one large file downloads in segments at a time (small files still
  use all parallel slots) — this differs from the legacy Python version,
  which allowed up to `jobs×4` concurrent streams and throttled itself
  against Oracle's per-connection limits.
  Use `--jobs 1` for fully sequential downloads. In parallel mode a failed
  file is logged without aborting the remaining downloads.
* Progress display: one live progress bar per concurrent file (up to the
  `-j/--jobs` count); each finished file additionally logs one
  `Downloaded <name> (<MB> MB)` line. Bars are auto-disabled when stderr
  is not a TTY (Docker logs, redirects) or when `NO_PROGRESS` is set /
  `--no-progress` is passed, leaving just the log lines. Run with
  `--debug` to see Range-probe results and per-segment
  activity.
### Recomended Patches Mode

* Recommended-patches mode only covers DB-family `RELEASE` components
  (`Oracle Database`, `RAC One Node`, `Oracle Clusterware`,
  `Oracle Real Application Clusters`, `Oracle Database Client`,
  `Oracle Database Vault`, `Advanced Networking Option`,
  `Advanced Security`, `Partitioning`, `OLAP`, `Label Security`,
  `Connection Manager`, `Oracle Exadata Storage Server`).
  Any other patch (e.g. WebLogic, Java, Tuxedo) can still be downloaded
  via CSV list mode (`-f patches.csv`, see below).

* List the platforms available and choose which ones should have the patches downloaded by filling the `platforms`
  section on `config.json`

  ```bash
  ./oracle_quarter_patch_downloader -l
  ```

* Run in dry-run mode to estimate the space needed

  ```bash
  ./oracle_quarter_patch_downloader --dry-run
  ```

* In case you need to restrict even further the releases for which the patches are downloaded, you can do so by adding
  regular expressions on the `platforms` section of `config.json`

* Options `ignored_releases` and `ignored_description_words` accept case-sensitive regular expressions, which must be
  escaped. Recommended tools to escape the strings:

  * [Free Formatter - Web](https://www.freeformatter.com/json-escape.html)
  * [DevToys - Desktop/Win](https://devtoys.app/)

* After modifying `config.json`, a new dry-run execution is recommended to confirm the changes are effective

* Run in normal mode to download the patches

  ```bash
  nohup ./oracle_quarter_patch_downloader > oracle_quarter_patch_downloader.log 2>&1 &
  tail -100f oracle_quarter_patch_downloader.log
  ```

* For platforms and releases specified on `config.json`, it creates the following
  directory structure:

  ```bash
  [lucas@vm01 patches]$ tree
  .
  ├── ahf
  │   ├── AHF-AIX-PPC64_v22.1.1.zip
  │   ├── AHF-LINUX_v22.1.1.zip
  │   └── AHF-Win_v22.1.1.zip
  ├── opatch
  │   ├── p6880880_101000_AIX64-5L.zip
  │   ├── p6880880_101000_Linux-x86-64.zip
  │   ├── p6880880_101000_MSWIN-x86-64.zip
  │   ├── p6880880_102000_AIX64-5L.zip
  │   ├── p6880880_102000_Linux-x86-64.zip
  │   ├── p6880880_102000_MSWIN-x86-64.zip
  │   ├── p6880880_111000_AIX64-5L.zip
  │   ├── p6880880_111000_Linux-x86-64.zip
  │   ├── p6880880_111000_MSWIN-x86-64.zip
  │   ├── p6880880_112000_AIX64-5L.zip
  │   ├── p6880880_112000_Linux-x86-64.zip
  │   ├── p6880880_112000_MSWIN-x86-64.zip
  │   ├── p6880880_121010_AIX64-5L.zip
  │   ├── p6880880_121010_Linux-x86-64.zip
  │   ├── p6880880_121010_MSWIN-x86-64.zip
  │   ├── p6880880_122010_AIX64-5L.zip
  │   ├── p6880880_122010_Linux-x86-64.zip
  │   ├── p6880880_122010_MSWIN-x86-64.zip
  │   ├── p6880880_131000_Generic.zip
  │   ├── p6880880_132000_Generic.zip
  │   ├── p6880880_139000_Generic.zip
  │   ├── p6880880_180000_AIX64-5L.zip
  │   ├── p6880880_180000_Linux-x86-64.zip
  │   ├── p6880880_180000_MSWIN-x86-64.zip
  │   ├── p6880880_190000_AIX64-5L.zip
  │   ├── p6880880_190000_Linux-x86-64.zip
  │   ├── p6880880_190000_MSWIN-x86-64.zip
  │   ├── p6880880_200000_AIX64-5L.zip
  │   ├── p6880880_200000_Linux-x86-64.zip
  │   ├── p6880880_200000_MSWIN-x86-64.zip
  │   ├── p6880880_210000_AIX64-5L.zip
  │   ├── p6880880_210000_Linux-x86-64.zip
  │   └── p6880880_210000_MSWIN-x86-64.zip
  └── quarter_patches
      ├── 12.1.0.1.0
      │   ├── IBM_AIX_on_POWER_Systems_64-bit
      │   │   ├── description.txt
      │   │   ├── p23054354_121010_AIX64-5L.zip
      │   │   ├── p23177541_121010_AIX64-5L.zip
      │   │   └── p23273958_121010_AIX64-5L.zip
      │   ├── Linux_x86-64
      │   │   ├── description.txt
      │   │   ├── p23054354_121010_Linux-x86-64.zip
      │   │   ├── p23177541_121010_Linux-x86-64.zip
      │   │   └── p23273935_121010_Linux-x86-64.zip
      │   └── Microsoft_Windows_x64_64-bit
      │       ├── description.txt
      │       └── p22839627_121010_MSWIN-x86-64.zip
      ├── 12.1.0.2.0
      │   ├── IBM_AIX_on_POWER_Systems_64-bit
      │   │   ├── description.txt
      │   │   ├── p19141838_121010_AIX64-5L.zip
      │   │   ├── p33711081_121020_AIX64-5L.zip
      │   │   ├── p33808385_121020_AIX64-5L.zip
      │   │   ├── p33829718_121020_AIX64-5L.zip
      │   │   └── p33880550_121020_AIX64-5L.zip
      │   ├── Linux_x86-64
      │   │   ├── description.txt
      │   │   ├── p19141838_121010_Linux-x86-64.zip
      │   │   ├── p20877664_121025DBEngSysandDBIM_Linux-x86-64.zip
      │   │   ├── p21373076_121020_Linux-x86-64.zip
      │   │   ├── p33711081_121020_Linux-x86-64.zip
      │   │   ├── p33808385_121020_Linux-x86-64.zip
      │   │   ├── p33829718_121020_Linux-x86-64.zip
      │   │   └── p33880550_121020_Linux-x86-64.zip
      │   └── Microsoft_Windows_x64_64-bit
      │       ├── description.txt
      │       ├── p33777450_121020_MSWIN-x86-64.zip
      │       └── p33881387_121020_MSWIN-x86-64.zip
      ├── 12.2.0.1.0
      │   ├── IBM_AIX_on_POWER_Systems_64-bit
      │   │   ├── description.txt
      │   │   ├── p24416451_122010_AIX64-5L.zip
      │   │   ├── p27986817_12201171017DBRU_AIX64-5L.zip
      │   │   └── p33561275_122010_AIX64-5L.zip
      │   ├── Linux_x86-64
      │   │   ├── description.txt
      │   │   ├── p24416451_122010_Linux-x86-64.zip
      │   │   └── p33561275_122010_Linux-x86-64.zip
      │   └── Microsoft_Windows_x64_64-bit
      │       ├── description.txt
      │       ├── p33488333_122010_MSWIN-x86-64.zip
      │       └── p33577550_122010_MSWIN-x86-64.zip
      ├── 18.0.0.0.0
      │   ├── IBM_AIX_on_POWER_Systems_64-bit
      │   │   ├── description.txt
      │   │   ├── p32524152_180000_AIX64-5L.zip
      │   │   ├── p32524155_180000_AIX64-5L.zip
      │   │   └── p32552752_180000_AIX64-5L.zip
      │   ├── Linux_x86-64
      │   │   ├── description.txt
      │   │   ├── p32524152_180000_Linux-x86-64.zip
      │   │   ├── p32524155_180000_Linux-x86-64.zip
      │   │   └── p32552752_180000_Linux-x86-64.zip
      │   └── Microsoft_Windows_x64_64-bit
      │       ├── description.txt
      │       ├── p32438481_180000_MSWIN-x86-64.zip
      │       └── p32552752_180000_MSWIN-x86-64.zip
      ├── 19.0.0.0.0
      │   ├── IBM_AIX_on_POWER_Systems_64-bit
      │   │   ├── description.txt
      │   │   ├── p33803476_190000_AIX64-5L.zip
      │   │   ├── p33806152_190000_AIX64-5L.zip
      │   │   └── p33808367_190000_AIX64-5L.zip
      │   ├── Linux_x86-64
      │   │   ├── description.txt
      │   │   ├── p33803476_190000_Linux-x86-64.zip
      │   │   ├── p33806152_190000_Linux-x86-64.zip
      │   │   └── p33808367_190000_Linux-x86-64.zip
      │   └── Microsoft_Windows_x64_64-bit
      │       ├── description.txt
      │       └── p33808367_190000_MSWIN-x86-64.zip
      └── 21.0.0.0.0
          └── Linux_x86-64
              ├── description.txt
              ├── p33843745_210000_Linux-x86-64.zip
              └── p33859395_210000_Linux-x86-64.zip

  25 directories, 97 files
  [lucas@vm01 patches]$
  ```

* Each `description.txt` contains a list of the patches downloaded on that folder with a description of the patch.
  Example:

  ```default
  [lucas@vm01 patches]$ cat quarter_patches/19.0.0.0.0/Linux_x86-64/description.txt
  p33806152_190000_Linux-x86-64.zip - DATABASE RELEASE UPDATE 19.15.0.0.0
  p33808367_190000_Linux-x86-64.zip - OJVM RELEASE UPDATE 19.15.0.0.0
  p33803476_190000_Linux-x86-64.zip - GI RELEASE UPDATE 19.15.0.0.0
  [lucas@vm01 patches]$
  ```

### Patch List Mode

Not all applications have patches listed in the recommeded list (recommended
mode is limited to the DB-family components listed above), so they will
need to be downloaded seperately. To enable this, it is possible to specify a
list of patches and platforms and download the relevant patch zip files. Use
[patches.csv.template](patches.csv.template) as a guide to create (e.g.)
`patches.csv`, then use the following to download the patches:

  ```bash
  ./oracle_quarter_patch_downloader -f patches.csv
  ```

At present this will download every version of a patch file that is available.

The `group` column is a subdirectory relative to `target_dir` (e.g.
`CriticalPatches/OPatch`). It is used to build the destination path, so a
value that would resolve outside `target_dir` — such as `../../etc` — is
refused with a warning and that line is skipped, rather than writing
outside the target directory. The same applies to the `version` segment
in recommended-patches mode. The `CPU`/`version` value in the second
column skips the line entirely.

### Docker

If you already have Docker in place, it's possible to run the downloader the following way
(the image is ~15 MB: a single static binary on `scratch`, no OS userland):

  ```bash
  sudo docker run -it --rm                                     \
    -u "$(id -u):$(id -g)"                                     \
    -v <path of where the patches will be downloaded>:/patches \
    -v <path to config.json file>/config.json:/app/config.json \
    # optional                                                 \
    -v <path to patches.csv file>/patches.csv:/app/patches.csv \
    # using latest image version                               \
    ghcr.io/lucaslellis/oracle_quarter_patch_downloader:latest
  ```

  Remember to set the path on `config.json` to `/patches`.

  Alternatively, keep a separate config for Docker (e.g. `config.docker.json`
  with `target_dir` set to `/patches`) and select it with `-c/--config`
  (extra arguments after the image name are passed to the downloader):

  ```bash
  sudo docker run -it --rm                                             \
    -u "$(id -u):$(id -g)"                                             \
    -v <path of where the patches will be downloaded>:/patches         \
    -v <path to config file>/config.docker.json:/app/config.docker.json \
    ghcr.io/lucaslellis/oracle_quarter_patch_downloader:latest         \
    --config /app/config.docker.json
  ```

## Developing

* Requires Go >= 1.25. The `go.mod` floor is load-bearing: CI builds and
  tests on Go 1.25, and dependencies are pinned to versions compatible with
  it. After any `go get`, reset the floor explicitly and verify:

  ```bash
  go mod edit -go=1.25.0 && go mod tidy && head -3 go.mod
  go vet ./... && go test ./...
  ```

* Layout: `cmd/oracle_quarter_patch_downloader` (CLI), `internal/downloader`
  (engine). Testdata under `internal/downloader/testdata` is sliced from a
  real ARU catalog; the full-catalog golden test is local-only:

  ```bash
  ORACLE_TESTDATA=/path/to/target_with_em_catalog go test ./...
  ```

* Release flow: `develop` → merge to `main` → tag `vX.Y.Z` (lightweight,
  `v`-prefixed) on `main` → `./build.sh` (calls `make dist`, bakes the tag
  into the binary and the archive names) → push branches + tag →
  `gh release create` with the `build/dist/*` assets. Tag push also triggers
  Docker publish (`:latest` + version tag).

  ```bash
  git checkout main && git merge develop
  git tag vX.Y.Z
  ./build.sh
  git push origin develop main vX.Y.Z
  gh release create vX.Y.Z --title "vX.Y.Z" --notes "..." build/dist/*
  ```

## Legacy Python implementation

The original Python implementation was removed on the Go branch; its last
state lives in git history (`develop` at `6446de7`). For behavior questions,
the Go port follows it verbatim — see `docs/GO_REWRITE_PLAN.md` and the
per-function doc comments.

## References

* [Sun patch download options](https://blogs.oracle.com/solaris/post/useful-oracle-sun-patch-download-options-including-metadata-readmes).
  This is also useful for Oracle patches.
* [berxblog](https://berxblog.blogspot.com/2019/10/oracle-patches-some-basics-and-good-to.html)
  Partial list of Oracle APIs
* Connor Mcdonald [Updating Opatch](https://connor-mcdonald.com/2021/07/09/keeping-opatch-updated-with-a-simple-sql-query/)
  and [Updating APEX](https://connor-mcdonald.com/2020/11/06/application-express-the-pse-update/)
* [JLTGordons patch downloader](https://github.com/jltgordon/patch-downloader)
  insipiration for the patch list mode.
* [Oracle support Doc ID 980924.1](https://support.oracle.com/rs?type=doc&id=980924.1)
  provides limited information on automating patch downloads.
