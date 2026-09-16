#!/usr/bin/python3

"""Downloads latest version of important Oracle Database and GI Patches
    - CPU and RU patches
    - OPatch
    - Autonomous Health Framework

Author: Lucas Pimentel Lellis

Configuration: modify config.json.template to config.json and fill in the
               required information.

Based on getMOSPatch v2 from Maris Elsins
(https://github.com/MarisElsins/getMOSPatch).

Requires:
    - requests
    - beautifulsoup4
    - html5lib
    - tqdm

Version: $Id$
"""

import argparse
import json
import logging
import csv
import getpass
import math
import os
import re
import sys
import threading

from requests import RequestException

try:
    from tqdm import tqdm
except ImportError:  # pragma: no cover - requirements ensure tqdm
    tqdm = None

from oraclepatchdownloader import (
    OraclePatchDownloader,
    OraclePatchType,
    OracleSupportError,
)

_AHF_PATCH_NUMBER = "30166242"
_OPATCH_PATCH_NUMBER = "6880880"

_CONFIG_FILE = "config.json"

_LOGGER_FORMAT = r"%(asctime)s - %(name)s - %(levelname)s - %(message)s"
_LOGGER_DATE_FMT = r"%Y-%m-%d %H:%M:%S"


def print_progress_function(file_name, file_size, total_downloaded):
    """Prints a progress indicator for the downloads

    Args:
        file_name (str): Name of the file being downloaded
        file_size (int): File's total size in bytes
        total_downloaded (int): Bytes already downloaded
    """
    formatted_file_size_mb = f"{(file_size / 1024 / 1024):.0f}"
    if file_size:
        pct = math.floor(total_downloaded * 100 / file_size)
    else:
        pct = 0

    print(
        f"\rFile Name: {file_name.ljust(40)} "
        f"File Size (MB): {formatted_file_size_mb.ljust(6)} "
        f"Downloaded (%): {str(pct).ljust(3)}",
        end="",
        flush=True,
    )

    if pct == 100:
        print("", flush=True)


class TqdmProgressManager:
    """Per-file tqdm progress bars, thread-safe for ``-j > 1``.

    Implements the ``progress_function(file_name, file_size,
    total_downloaded)`` contract used by ``OraclePatchDownloader`` so it
    can be passed directly as ``progress_function``. One bar per
    concurrent file (``leave=False``); already-finished files never
    create a bar. Automatically disabled when stdout is not a TTY
    (Docker logs, redirects) or when ``NO_PROGRESS`` is set — updates
    then become no-ops and the library's per-file ``Downloaded ...``
    log lines remain the visible record.
    """

    def __init__(self, max_positions=4, disable=None):
        if disable is None:
            disable = (
                tqdm is None
                or not sys.stdout.isatty()
                or os.environ.get("NO_PROGRESS", "").strip() not in ("", "0")
            )
        self.disabled = disable
        self._lock = threading.Lock()
        self._bars = {}
        self._closed = False
        self._free_positions = list(
            range(max(1, max_positions or 1))
        )

    def __call__(self, file_name, file_size, total_downloaded):
        self.update(file_name, file_size, total_downloaded)

    def update(self, file_name, file_size, total_downloaded):
        if self.disabled:
            return
        with self._lock:
            bar = self._bars.get(file_name)
            if bar is None:
                if self._closed:
                    return  # straggler update after close_all: no zombie bar
                if file_size and total_downloaded >= file_size:
                    return  # already complete / skipped file: no flash
                position = (
                    self._free_positions.pop(0)
                    if self._free_positions
                    else 0
                )
                bar = tqdm(
                    total=file_size or None,
                    desc=file_name[:40],
                    unit="B",
                    unit_scale=True,
                    unit_divisor=1024,
                    leave=False,
                    position=position,
                )
                bar._fd_position = position
                self._bars[file_name] = bar
            if file_size and bar.total != file_size:
                bar.total = file_size
                bar.refresh()
            delta = total_downloaded - bar.n
            if delta > 0:
                bar.update(delta)
            if file_size and total_downloaded >= file_size:
                self._close_locked(file_name)

    def close_file(self, file_name):
        if self.disabled:
            return
        with self._lock:
            self._close_locked(file_name)

    def close_all(self):
        if self.disabled:
            return
        with self._lock:
            self._closed = True
            for name in list(self._bars):
                self._close_locked(name)

    def reset(self):
        """Reopens the display for a new download batch.

        Called by the library at the start of each batch; straggler
        updates from an aborted batch are dropped until then.
        """
        if self.disabled:
            return
        with self._lock:
            self._closed = False

    def _close_locked(self, file_name):
        bar = self._bars.pop(file_name, None)
        if bar is None:
            return
        try:
            bar.close()
        finally:
            self._free_positions.append(
                getattr(bar, "_fd_position", 0)
            )
            self._free_positions.sort()


def print_platforms(patch_dler):
    """Prints a dictionary of platforms

    Args:
        patch_dler (OraclePatchDownloader): Oracle Patch downloader object
    """
    platforms = patch_dler.list_platforms()
    sorted_platforms = sorted(platforms.items(), key=lambda kv: kv[1])
    if platforms:
        print(
            "CODE   - NAME\n"
            "=========================================================="
        )
        for plat_code, plat_value in sorted_platforms:
            print(f"{plat_code:6} - {plat_value}")


def _is_data_line(line):
    """Returns True for CSV data lines, skipping blanks and comments."""
    stripped = line.strip()
    return bool(stripped) and not stripped.startswith("#")


def handle_file(
    filehandle, patch_dler, dry_run_mode=True, progress_function=None
):
    """Download the patches listed in the passed file
    Arguments:
        filehandle (FILE): The file containing the patch list
        patch_dler: The patch downloader object.
        dry_run_mode (bool): Whether dry run has been passed.
        progress_function: per-file progress callback. Defaults to
            print_progress_function for backward compatibility.

        The file contains a list of patches to download which will end
        up in the patchinfo array as:
        0 - Patch number
        1 - CPU | version (Ignored)
        2 - Description (prepended to per-file log lines as
            "<description> - <filename>")
        3 - Group (Download subdirectory)
        4 - Platform. Needs to be as per the output of -l
    """
    platforms = patch_dler.list_platforms()
    bytes_downloaded = 0

    with filehandle as patch_list_handle:
        patchreader = csv.reader(filter(_is_data_line, patch_list_handle))
        for patchinfo in patchreader:
            if len(patchinfo) != 5:
                logging.warning(
                    "Skipping as line doesn't have 5 columns: %s",
                    ",".join(map(str, patchinfo)),
                )
                continue
            logging.debug(
                "Downloading Patch %s for platform %s",
                patchinfo[0],
                patchinfo[4],
            )
            # Is the platform a number, if not convert it.
            if patchinfo[4].isnumeric():
                platform = int(patchinfo[4])
            # If platform is blank, use generic platform (Hard coded)
            elif not patchinfo[4].strip():
                platform = 2000
            else:
                if patchinfo[4] in platforms.values():
                    platform = list(platforms.keys())[
                        list(platforms.values()).index(patchinfo[4])
                    ]
                else:
                    logging.warning(
                        "Platform (%s) for patch %s} is missing."
                        " Skipping this line.",
                        patchinfo[4],
                        patchinfo[0],
                    )
                    continue

            patchsz = patch_dler.download_patch_files(
                patchinfo[0],
                str(platform),
                patchinfo[3],
                progress_function or print_progress_function,
                dry_run_mode,
                patchinfo[2].strip() or None,
            )
            if patchsz == 0:
                logging.warning('No data downloaded for patch %s platform %s.',
                    patchinfo[0],
                    patchinfo[4])
            bytes_downloaded += patchsz
    return bytes_downloaded


def get_ora_pass(argpass, jsonpass):
    """Returns the password for Oracle support. If specified on the
    command line returns that, if prompt requested on the command line
    prompt and read the password, otherwise returns the password from
    the JSON config.

    Args:
        argpass (str): Password from argument object
        jsonpass (str): Password from json config file

    Returns:
        str: The password to  use
    """
    if argpass:
        if argpass == "*":
            return getpass.getpass(prompt="Oracle Support Password: ")
        return argpass
    return jsonpass


def get_ora_user(arguser, jsonuser):
    """Returns the username for Oracle support. If specified on the
    command line returns that, otherwise returns the username from
    the JSON config.

    Args:
        arguser (str): User name from argument object
        jsonuser (str): User name from json config file

    Returns:
        str: The username to  use
    """
    if arguser:
        return arguser
    return jsonuser


def read_cli_args():
    """Reads command line interface arguments.

    Returns:
        namespace: the populated namespace of CLI arguments.
    """
    cli_args_parser = argparse.ArgumentParser(
        description="Downloads Oracle recommended patches for the current "
        "quarter. Alternatively download patches specified in a csv file.",
        prefix_chars="+-",
    )
    cli_args_parser.add_argument(
        "--dry-run",
        action="store_true",
        required=False,
        help="Returns the amount that will be downloaded (in MB) "
        "but does not download the patches",
        dest="dry_run_mode",
    )
    cli_args_parser.add_argument(
        "--debug",
        action="store_true",
        required=False,
        help="Increases the level of information during the execution",
        dest="debug_mode",
    )
    cli_args_parser.add_argument(
        "-f",
        type=argparse.FileType("r", encoding="utf-8"),
        action="store",
        required=False,
        help="Download the list of patches in the specified CSV file. "
        "See patches.csv.template for an example. If this is not "
        "specified, the recomended patches are downloaded.",
        dest="patch_list_file",
    )
    cli_args_parser.add_argument(
        "-c",
        "--config",
        type=str,
        action="store",
        required=False,
        help="Path to the JSON config file. Defaults to config.json "
        "in the script directory.",
        dest="config_file",
    )
    cli_args_parser.add_argument(
        "-p",
        "--password",
        type=str,
        nargs="?",
        const="*",
        required=False,
        help="Oracle support password. "
        "Prompted if not specified on command line. "
        "Read from json config if omitted.",
        dest="oracle_password",
    )
    cli_args_parser.add_argument(
        "-u",
        "--user",
        type=str,
        action="store",
        required=False,
        help="Username to connect to Oracle Support. "
        "Read from json config if omitted.",
        dest="oracle_username",
    )
    cli_args_parser.add_argument(
        "-l",
        "--list-platforms-only",
        action="store_true",
        required=False,
        help="Only prints the list of platform codes and names",
        dest="list_platforms_only",
    )
    cli_args_parser.add_argument(
        "-r",
        "--refresh-catalog",
        action="store_true",
        required=False,
        help="Forcefully download a new em_catalog.zip",
        dest="refresh_catalog",
    )
    cli_args_parser.add_argument(
        "-j",
        "--jobs",
        type=int,
        action="store",
        required=False,
        default=4,
        help="Maximum number of parallel file downloads. "
        "Large files are additionally split into parallel "
        "Range segments when the server honors them. "
        "Use 1 for sequential downloads. Defaults to %(default)s.",
        dest="jobs",
    )
    cli_args_parser.add_argument(
        "--no-progress",
        action="store_true",
        required=False,
        help="Disable per-file tqdm progress bars and use plain "
        "log lines instead (also auto-disabled when stdout is "
        "not a TTY or NO_PROGRESS is set).",
        dest="no_progress",
    )

    cli_args = cli_args_parser.parse_args()
    return cli_args


def main(argv=None):
    """Entry point."""

    if argv is None:
        argv = sys.argv

    total_downloaded_bytes = 0
    cli_args = read_cli_args()

    logging_level = logging.DEBUG if cli_args.debug_mode else logging.INFO

    logging.basicConfig(
        format=_LOGGER_FORMAT,
        level=logging_level,
        datefmt=_LOGGER_DATE_FMT,
    )

    config_json = []
    config_path = cli_args.config_file or os.path.join(
        sys.path[0], _CONFIG_FILE
    )
    logging.debug("Using config file: %s", config_path)
    try:
        with open(config_path, encoding="utf-8") as config_file:
            config_json = json.load(config_file)
    except (FileNotFoundError, json.decoder.JSONDecodeError) as excep:
        error_str = f"Invalid config file '{config_path}' - {str(excep)}"
        logging.fatal(error_str)
        return 1

    if config_json is None:
        logging.fatal("Invalid config file")
        return 1

    if cli_args.jobs is None or cli_args.jobs < 1:
        logging.fatal("Invalid --jobs value: must be an integer >= 1")
        return 1

    for key in ("username", "password", "platforms", "target_dir"):
        if key not in config_json:
            logging.fatal("Invalid config file - missing key: %s", key)
            return 1
    if not isinstance(config_json["platforms"], list) or not all(
        isinstance(p, str) for p in config_json["platforms"]
    ):
        logging.fatal("Invalid config file - 'platforms' must be a list of strings")
        return 1
    if not isinstance(config_json["target_dir"], str) or not config_json[
        "target_dir"
    ].strip():
        logging.fatal("Invalid config file - 'target_dir' must be a non-empty string")
        return 1

    if not cli_args.patch_list_file:
        for key in ("ignored_releases", "ignored_description_words"):
            if key not in config_json or not isinstance(
                config_json[key], list
            ):
                logging.fatal(
                    "Invalid config file - '%s' must be a list of regex strings",
                    key,
                )
                return 1
            for pattern in config_json[key]:
                try:
                    re.compile(pattern)
                except re.error as excep:
                    logging.fatal(
                        "Invalid config file - bad regex in '%s': %s (%s)",
                        key,
                        pattern,
                        excep,
                    )
                    return 1

    patch_dler = OraclePatchDownloader(
        username=get_ora_user(
            cli_args.oracle_username, config_json["username"]
        ),
        password=get_ora_pass(
            cli_args.oracle_password, config_json["password"]
        ),
        wanted_platforms=config_json["platforms"],
        target_dir=config_json["target_dir"],
        max_workers=cli_args.jobs,
    )

    if cli_args.refresh_catalog:
        logging.debug("Cleaning up the em_catalog* files")
        patch_dler.cleanup_downloader_resources()
        logging.debug("Finished")

    print("Initializing Downloader.")
    try:
        total_downloaded_bytes = patch_dler.initialize_downloader(
            cli_args.patch_list_file
        )
    except (RequestException, OracleSupportError) as excep:
        error_str = (
            f"Not able to connect to updates.oracle.com\n"
            f"Error message: {str(excep)}"
        )
        logging.fatal(error_str)
        return 1
    except KeyboardInterrupt:
        print("", flush=True)
        logging.warning("Interrupted by user")
        return 130

    if cli_args.list_platforms_only:
        print_platforms(patch_dler)
        return 0

    progress = TqdmProgressManager(
        max_positions=cli_args.jobs, disable=cli_args.no_progress or None
    )
    try:
        if cli_args.patch_list_file:
            logging.debug("File %s passed", cli_args.patch_list_file)
            total_downloaded_bytes += handle_file(
                cli_args.patch_list_file,
                patch_dler,
                cli_args.dry_run_mode,
                progress,
            )

        else:
            total_downloaded_bytes += patch_dler.download_oracle_patch(
                patch_number=_AHF_PATCH_NUMBER,
                patch_type=OraclePatchType.AHF,
                progress_function=progress,
                dry_run_mode=cli_args.dry_run_mode,
            )

            total_downloaded_bytes += patch_dler.download_oracle_patch(
                patch_number=_OPATCH_PATCH_NUMBER,
                patch_type=OraclePatchType.OPATCH,
                progress_function=progress,
                dry_run_mode=cli_args.dry_run_mode,
            )

            total_downloaded_bytes += (
                patch_dler.download_oracle_quarter_patches(
                    patch_type=OraclePatchType.QUARTER,
                    ignored_releases=config_json["ignored_releases"],
                    ignored_description_words=config_json[
                        "ignored_description_words"
                    ],
                    progress_function=progress,
                    dry_run_mode=cli_args.dry_run_mode,
                )
            )
    except KeyboardInterrupt:
        print("", flush=True)
        logging.warning("Interrupted by user")
        return 130
    finally:
        progress.close_all()

    # Looks like original idea was to indicate file size rather than
    # download amount.
    ## em_catalog.zip and em_catalog directory occupy around 300 MB
    # total_downloaded_bytes += 300 * 1024 * 1024
    print(f"Total downloaded ~ {total_downloaded_bytes/1024/1024:,.2f} MB")

    return 0


if __name__ == "__main__":
    sys.exit(main())
