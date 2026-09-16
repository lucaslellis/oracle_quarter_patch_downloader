"""Module to support downloading Oracle Patches

Author: Lucas Pimentel Lellis

Requires:
    - requests
    - beautifulsoup4
    - html5lib

Based on getMOSPatch v2 from Maris Elsins
(https://github.com/MarisElsins/getMOSPatch).

Version: $Id$

"""

import collections
import concurrent.futures
import datetime
from enum import Enum
import hashlib
import logging
import os
import pathlib
import re
import shutil
import threading
import time
import weakref
import xml.etree
import zipfile
from http import HTTPStatus

import requests
from bs4 import BeautifulSoup

# Mandatory as it's the only way to escape Oracle's JavaScript check
_HEADERS = {"User-Agent": "Wget/1.20.3"}

# Mandatory as sometimes Oracle's HTML is broken
_DEFAULT_HTML_PARSER = "html5lib"

_CHUNK_SIZE = 2097152  # 2 MB

_REQUEST_TIMEOUT = 30  # seconds

_DESC_FILE_NAME = "description.txt"

# Files at or above this size are downloaded in parallel Range segments
# (when the server honors them) instead of a single stream.
_SEGMENT_THRESHOLD = 100 * 1024 * 1024  # 100 MB

# Upper bound on Range segments per file. Total concurrent connections
# stay bounded by max_workers * _MAX_SEGMENTS_PER_FILE.
_MAX_SEGMENTS_PER_FILE = 4

# How many times a failed Range segment is retried before the file errors out.
_SEGMENT_RETRIES = 3

# RELEASE component names covered by recommended-patches mode. Any other
# patch (WebLogic, Java, Tuxedo, ...) can still be downloaded via CSV
# list mode (-f patches.csv).
_DB_FAMILY_RELEASE_NAMES = frozenset(
    {
        "Oracle Database",
        "RAC One Node",
        "Oracle Clusterware",
        "Oracle Real Application Clusters",
        "Oracle Database Client",
        "Oracle Database Vault",
        "Advanced Networking Option",
        "Advanced Security",
        "Partitioning",
        "OLAP",
        "Label Security",
        "Connection Manager",
        "Oracle Exadata Storage Server",
    }
)


class _FallbackToSingleStream(Exception):
    """Raised when the server ignores Range; the file is retried single-stream."""


class _DownloadCancelled(BaseException):
    """Raised in worker threads when the user aborts (Ctrl-C).

    BaseException (not Exception) so per-file error handlers and the
    .part-cleanup handler let it through; partial files are kept for
    resume on the next run.
    """


# Live pool registry: the interpreter exit hook joins every thread in
# _threads_queues (daemon or not), so an aborted run would keep
# downloading during shutdown. Abandoning a pool removes its threads
# from that join list before shutting down without waiting.
_LIVE_POOLS = set()
_LIVE_POOLS_LOCK = threading.Lock()


def _register_pool(executor):
    """Tracks a pool for abort-time abandonment. No-op if internals
    are unavailable."""
    if not _HAS_POOL_PRIVATES:
        return
    with _LIVE_POOLS_LOCK:
        _LIVE_POOLS.add(executor)


def _deregister_pool(executor):
    """Stops tracking a cleanly shut down pool."""
    if not _HAS_POOL_PRIVATES:
        return
    with _LIVE_POOLS_LOCK:
        _LIVE_POOLS.discard(executor)


def _abandon_pool(executor):
    """Detaches a pool's threads from interpreter-exit joining and
    shuts it down without waiting. Best effort only."""
    if _HAS_POOL_PRIVATES:
        try:
            for worker_thread in list(executor._threads):
                try:
                    _pool_threads_queues.pop(worker_thread, None)
                except Exception:
                    pass
        except Exception:
            pass
    try:
        executor.shutdown(wait=False)
    except Exception:
        pass


def _abandon_all_pools():
    """Abandons every tracked pool (outer file pool and any in-flight
    inner Range-segment pools)."""
    with _LIVE_POOLS_LOCK:
        pools = list(_LIVE_POOLS)
        _LIVE_POOLS.clear()
    for pool in pools:
        _abandon_pool(pool)


try:
    from concurrent.futures.thread import _worker as _pool_worker
    from concurrent.futures.thread import (
        _threads_queues as _pool_threads_queues,
    )
    _HAS_POOL_PRIVATES = True
except ImportError:  # pragma: no cover - future interpreter internals
    _HAS_POOL_PRIVATES = False


class _DaemonThreadPoolExecutor(concurrent.futures.ThreadPoolExecutor):
    """ThreadPoolExecutor with daemon worker threads.

    Standard pool threads are non-daemon, so a Ctrl-C while workers are
    blocked in requests I/O cannot exit: the interpreter waits for every
    worker even after the main thread is interrupted, forcing extra key
    presses. Daemon workers let a single interrupt abort promptly;
    partial downloads resume on the next run via the existing
    size/checksum logic. Falls back to a regular pool if interpreter
    internals are unavailable.
    """

    def _adjust_thread_count(self):
        if not _HAS_POOL_PRIVATES:
            super()._adjust_thread_count()
            return
        if self._idle_semaphore.acquire(timeout=0):
            return

        def weakref_cb(_, q=self._work_queue):
            q.put(None)

        num_threads = len(self._threads)
        if num_threads < self._max_workers:
            thread_name = "%s_%d" % (
                self._thread_name_prefix or self,
                num_threads,
            )
            # _worker gained (initializer, initargs) after 3.6; pass
            # them through when the running interpreter provides them.
            worker_args = (weakref.ref(self, weakref_cb), self._work_queue)
            if hasattr(self, "_initializer"):
                worker_args += (
                    self._initializer,
                    getattr(self, "_initargs", ()),
                )
            t = threading.Thread(
                name=thread_name,
                target=_pool_worker,
                args=worker_args,
            )
            t.daemon = True
            t.start()
            self._threads.add(t)
            _pool_threads_queues[t] = self._work_queue


class OraclePatchDownloader:
    """Class that enables downloading Oracle patches

    Author: Lucas Pimentel Lellis
    """

    def __init__(
        self, username, password, wanted_platforms, target_dir=".", max_workers=4
    ):
        """Creates an instance of OraclePatchDownloader

        Args:
            username (str): Oracle Support Username
            password (str): Oracle Support Password
            wanted_platform (list): A list of platform names, as defined by
                Oracle, that the user wants patches to be downloaded.
            target_dir (str): The target directory where patches are downloaded
                Defaults to ".".
            max_workers (int): Maximum number of parallel file downloads.
                1 means sequential (previous behavior). Defaults to 4.
        """
        self.__cookie_jar = None
        self.__all_platforms = None
        self.__download_links = None
        self.__db_release_components = None
        self.__all_db_patches = None
        self.__recommended_db_patches = None
        self.username = username
        self.password = password
        self.target_dir = target_dir
        self.wanted_platforms = wanted_platforms
        self.max_workers = (
            max_workers if max_workers and max_workers > 0 else 1
        )
        self.__progress_lock = threading.RLock()

    def initialize_downloader(self, download_from_file):
        """Initializes the downloader.

        Performs the logon to Oracle Support and downloads the catalog files.

        Args:
            platform_names (_type_): A list of platform names as defined by
                Oracle.
            target_dir (str): The target directory where patches are downloaded
                Defaults to ".".
            username (str): Oracle Support Username
            password (str): Oracle Support Password

        Raises:
            OracleSupportError: when not able to log on to Oracle Support
        """

        if self.__cookie_jar is None:
            logging.debug("Starting Oracle Support logon")
            ret = self.__logon_oracle_support()
            if not ret:
                logging.debug("Successfully logged on to Oracle Support")
            else:
                raise OracleSupportError("Status code 401")

        pathlib.Path(self.target_dir).mkdir(parents=True, exist_ok=True)

        total_downloaded_bytes = 0
        # Catalogue is needed to build the platform code list.
        # See if we have one from within the last 24 hours.
        try:
            catfile = self.target_dir + os.path.sep + "em_catalog.zip"
            logging.debug("Expected catalog location: %s", catfile)
            catfilestat = os.stat(catfile)
            if catfilestat.st_mtime < time.time() - 60 * 60 * 24:
                logging.info("Catalog too old. Redownloading %s.", catfile)
                self.cleanup_downloader_resources()
                total_downloaded_bytes += self.__download_em_catalog()
            else:
                logging.info("Catalog file found at %s", catfile)
        except FileNotFoundError:
            logging.info("No catalog found. Downloading %s.", catfile)
            total_downloaded_bytes += self.__download_em_catalog()

        if self.__all_platforms is None:
            self.__build_dict_platform_codes()

        if not self.__db_release_components:
            self.__build_dict_database_release_components()

        if not self.__recommended_db_patches and not download_from_file:
            logging.info("Process patch_recommendations.xml - Beginning")
            self.__process_patch_recommendations_file()
            logging.info("Process patch_recommendations.xml - Ended")
        return total_downloaded_bytes

    def list_platforms(self) -> list:
        """Returns a dictionary of all platforms containing a tuple for each
        line with a code and a description.

        Returns:
            dict: Dictionary of platforms
        """
        aru_platforms_doc = xml.etree.ElementTree.parse(
            self.target_dir
            + os.path.sep
            + "em_catalog"
            + os.path.sep
            + "aru_platforms.xml"
        )
        aru_platforms_doc_root = aru_platforms_doc.getroot()

        platforms = {
            tag.get("id"): tag.text.strip()
            for tag in aru_platforms_doc_root.iterfind("./platform")
        }

        return platforms

    def download_oracle_patch(
        self,
        patch_number,
        patch_type,
        progress_function=None,
        dry_run_mode=True,
    ) -> int:
        """Downloads an Oracle Patch for the downloader platforms
        given a patch number,
        a target directory (optional) and a function to display
        download progress (optional).

        Args:
            patch_number (str): an Oracle patch number
            patch_type (OraclePatchType): type of the patch being downloaded
            progress_function (function): a function that will be called with
                the following parameters:
                    - (str): file name
                    - (int): file size in bytes
                    - (int): total downloaded in bytes
                Defaults to None.
            dry_run_mode: Returns the amount downloaded in bytes without
            actually downloading the files. Defaults to True.

        Returns:
            int: Total downloaded in bytes
        """
        if not self.__cookie_jar:
            logging.fatal("Please call initialize_downloader() first")
            return 1

        if self.__download_links:
            self.__download_links.clear()

        self.__build_list_download_links(patch_number)

        dest_dir = self.target_dir + os.path.sep + patch_type.value

        pathlib.Path(dest_dir).mkdir(parents=True, exist_ok=True)

        tasks = [
            (
                dl_link,
                None,
                dest_dir,
                0,
                self.__extract_file_name_from_url(dl_link),
            )
            for dl_link in self.__download_links
        ]

        total_downloaded_bytes = 0
        if self.max_workers <= 1:
            for dl_link, _, task_dir, _, label in tasks:
                try:
                    oracle_checksum = (
                        self.__obtain_sha256_checksum_oracle(dl_link)
                    )
                    downloaded = self.__download_link(
                        dl_link,
                        oracle_checksum,
                        task_dir,
                        progress_function,
                        dry_run_mode,
                        self.__segments_per_file(),
                        0,
                        label,
                    )
                    total_downloaded_bytes += downloaded
                    if not dry_run_mode:
                        logging.info(
                            "Downloaded %s (%.2f MB)",
                            label,
                            downloaded / 1024 / 1024,
                        )
                except ChecksumMismatch:
                    file_name = self.__extract_file_name_from_url(dl_link)
                    self.__close_progress(
                        progress_function,
                        file_name,
                    )
                    error_str = (
                        f"{file_name}"
                        " checksum does not match Oracle's checksum. "
                        "Please remove it manually and download it again."
                    )
                    logging.error(error_str)
        else:
            total_downloaded_bytes = self.__run_download_tasks(
                tasks, progress_function, dry_run_mode
            )

        return total_downloaded_bytes

    def download_oracle_quarter_patches(
        self,
        patch_type,
        ignored_releases,
        ignored_description_words,
        progress_function,
        dry_run_mode=True,
    ) -> int:
        """Downloads all Oracle DB and GI recommended patches for the
        current quarter.

        Args:
            patch_type (OraclePatchType): type of the patch being downloaded
            ignored_releases (list): A list containing regexes of versions to
            be ignored for downloads.
            ignored_description_words (list): A list containing regexes of
            words to be matched for descriptions of patches that must not be
            downloaded.
            progress_function (function): a function that will be called with
            the following parameters:
                - (str): file name
                - (int): file size in bytes
                - (int): total downloaded in bytes
            Defaults to None.

        Returns:
            int: Total downloaded in bytes
        """
        dest_dir = self.target_dir + os.path.sep + patch_type.value
        desc_file_path_counter = collections.Counter()
        total_downloaded_bytes = 0
        tasks = []
        for (
            reco_patch_comp_id,
            reco_patch_plat,
        ) in self.__recommended_db_patches:
            platform_name = self.__all_platforms.get(reco_patch_plat)
            component = self.__db_release_components.get(
                reco_patch_comp_id
            )
            if platform_name is None or component is None:
                logging.warning(
                    "Skipping recommendation with unknown "
                    "component/platform: cid=%r plat=%r",
                    reco_patch_comp_id,
                    reco_patch_plat,
                )
                continue
            normalized_plat_dir_name = self.__normalize_directory_name(
                platform_name
            )
            version = component["version"]
            if self.__is_expression_ignored(ignored_releases, version):
                continue

            patch_dest_path = (
                dest_dir
                + os.path.sep
                + version
                + os.path.sep
                + normalized_plat_dir_name
            )
            pathlib.Path(patch_dest_path).mkdir(parents=True, exist_ok=True)
            desc_file_path = patch_dest_path + os.path.sep + _DESC_FILE_NAME

            desc_file_open_mode = "at"

            with open(
                desc_file_path, encoding="utf-8", mode=desc_file_open_mode
            ) as desc_file:
                for patch_uid in self.__recommended_db_patches[
                    (reco_patch_comp_id, reco_patch_plat)
                ]:
                    patch = self.__all_db_patches.get(patch_uid)
                    if patch is None:
                        logging.warning(
                            "Skipping unknown recommended patch uid=%r",
                            patch_uid,
                        )
                        continue
                    if self.__is_expression_ignored(
                        ignored_description_words,
                        patch.description or "",
                    ):
                        continue
                    if (patch.access_level or "").upper() == (
                        "PASSWORD PROTECTED"
                    ):
                        error_str = (
                            f'Patch "{patch.number} - {patch.description}"'
                            " is password-protected. Download it manually"
                            " if you need it."
                        )
                        logging.warning(error_str)
                        continue

                    if dry_run_mode:
                        logging.info(patch.description)

                    for file in patch.files:
                        print(
                            f"{file.name} - {patch.description}",
                            file=desc_file,
                        )
                        try:
                            file_size = int(file.size)
                        except (TypeError, ValueError):
                            logging.warning(
                                "Skipping file with invalid size %r: %s",
                                file.size,
                                file.name,
                            )
                            continue
                        total_downloaded_bytes += file_size
                        display_name = (
                            f"{patch.description} - {file.name}"
                            if (patch.description or "").strip()
                            else file.name
                        )
                        tasks.append(
                            (
                                file.download_url,
                                file.sha256sum,
                                patch_dest_path,
                                file_size,
                                display_name,
                            )
                        )

                desc_file_path_counter[desc_file_path] += 1

        if self.max_workers <= 1:
            for url, checksum, task_dir, _, label in tasks:
                try:
                    downloaded = self.__download_link(
                        url,
                        checksum,
                        task_dir,
                        progress_function,
                        dry_run_mode,
                        self.__segments_per_file(),
                        0,
                        label,
                    )
                    if not dry_run_mode:
                        logging.info(
                            "Downloaded %s (%.2f MB)",
                            label,
                            downloaded / 1024 / 1024,
                        )
                except ChecksumMismatch:
                    self.__close_progress(progress_function, label)
                    self.__close_progress(
                        progress_function,
                        self.__extract_file_name_from_url(url),
                    )
                    error_str = (
                        f"{label}"
                        " checksum does not match Oracle's checksum. "
                        "Please remove it manually and download it "
                        "again."
                    )
                    logging.error(error_str)
        else:
            # Per-task byte counts are discarded to keep accounting
            # identical to sequential mode (sums of catalog sizes).
            self.__run_download_tasks(tasks, progress_function, dry_run_mode)

        self.__remove_duplicate_lines_desc_files()

        return total_downloaded_bytes

    def __remove_duplicate_lines_desc_files(self):
        """Removes duplicate lines from description.txt files."""
        desc_file_list = pathlib.Path(self.target_dir).glob(
            f"**/{_DESC_FILE_NAME}"
        )
        for desc_file in desc_file_list:
            with open(desc_file, "r+t", encoding="utf-8") as desc_file_handler:
                desc_lines_set = sorted(set(desc_file_handler.readlines()))
                desc_file_handler.seek(os.SEEK_SET)
                desc_file_handler.truncate(0)
                desc_file_handler.writelines(desc_lines_set)

    @staticmethod
    def __is_expression_ignored(ignored_expressions, expression) -> bool:
        """Checks if a word is on the list of ignored.

        Args:
            ignored_expressions (list): List of ignored expressions.
            expression (str): expression to be tested.

        Returns:
            bool: True if the expression is ignored.
        """
        for ignored_release_regex in ignored_expressions:
            match = re.search(ignored_release_regex, expression)
            if match is not None:
                return True

        return False

    def cleanup_downloader_resources(self):
        """Cleans up the em_catalog files."""
        catalog_file_path = self.target_dir + os.path.sep + "em_catalog.zip"
        catalog_directory_path = self.target_dir + os.path.sep + "em_catalog"

        shutil.rmtree(catalog_directory_path, ignore_errors=True)
        catalog_file = pathlib.Path(catalog_file_path)
        try:
            catalog_file.unlink()
        except FileNotFoundError:
            pass

    def __logon_oracle_support(
        self,
    ):
        """Fills a cookie jar with logon information to Oracle Support

        Oracle Support login does not work with using requests.Session. It also
        does not work with allow_redirects=True, so we have to treat each
        redirect manually while also updating the cookie_jar.

        Setting the headers to Wget/X.X.X is also mandatory, as it's the only
        way to authenticate without JavaScript support.

        """

        login_response = requests.get(
            "https://updates.oracle.com/Orion/Services/download",
            auth=(self.username, self.password),
            allow_redirects=False,
            headers=_HEADERS,
            timeout=_REQUEST_TIMEOUT,
        )
        self.__cookie_jar = login_response.cookies

        status_code = login_response.status_code
        while True:
            if status_code == HTTPStatus.UNAUTHORIZED:
                self.__cookie_jar = None
                break

            if (
                status_code == HTTPStatus.FOUND
                or status_code == HTTPStatus.TEMPORARY_REDIRECT
                or status_code == HTTPStatus.MOVED_PERMANENTLY
            ):
                location = login_response.headers["Location"]
                if location.startswith("/"):
                    new_url = "https://updates.oracle.com" + location
                else:
                    new_url = location
                login_response = requests.get(
                    new_url,
                    auth=(self.username, self.password),
                    allow_redirects=False,
                    headers=_HEADERS,
                    cookies=self.__cookie_jar,
                    timeout=_REQUEST_TIMEOUT,
                )
                self.__cookie_jar.update(login_response.cookies)
                status_code = login_response.status_code

            elif status_code == HTTPStatus.OK:
                self.__cookie_jar.update(login_response.cookies)
                break
                
            else:
                self.__cookie_jar = None
                raise OracleSupportError(
                    f"Unexpected HTTP status code from login: {status_code}"
                )

        if login_response.status_code == HTTPStatus.UNAUTHORIZED:
            return 1

        return 0

    def __build_dict_platform_codes(self):
        """Returns a dictionary of Oracle platforms codes
        and names, filtered by the input platform names.

        Returns:
            dict: A dictionary of platform codes and names.
        """
        platform_codes_file_path = (
            self.target_dir
            + os.path.sep
            + "em_catalog"
            + os.path.sep
            + "aru_platforms.xml"
        )
        aru_platforms_doc = xml.etree.ElementTree.parse(
            platform_codes_file_path
        )
        aru_platforms_doc_root = aru_platforms_doc.getroot()

        self.__all_platforms = {
            tag.get("id"): tag.text.strip()
            for tag in aru_platforms_doc_root.iterfind("./platform")
            if tag.text.strip() in self.wanted_platforms
        }

    def get_patch_info(self, patch_number, platform):
        """Get a list of files listing a patch number and (numeric) platform
        code.

        Args:
            patch_number (str): Patch to download the files for.
            platform (int): Platform to download the patch for.

        Returns:
            A list of dictionaries. Each entry contains the url and sha
            of the file to download.
        """
        downloads = []
        logging.debug(
            "Getting patch information for %s on %s.", patch_number, platform
        )
        resp = requests.get(
            "https://updates.oracle.com/Orion/Services/search",
            params={"bug": patch_number},
            headers=_HEADERS,
            cookies=self.__cookie_jar,
            timeout=_REQUEST_TIMEOUT,
        )

        root = xml.etree.ElementTree.fromstring(resp.text)

        # If required we can keep the XML in a file as follows:
        # infofile = open(f"{patch_number}.xml","w")
        # n = infofile.write(resp.text)
        # infofile.close()

        # We want all the files which match our architecture. This
        # document lists all files. So we need to search the XML

        # for patchinfo.findall(
        #   f"//patch[platform[@id={platform}]]/files/file/download_url/text()"
        # )
        for patch in root.iter("patch"):
            patch_platform = patch.find("platform").attrib["id"]
            logging.debug(
                "Patch platform: %s, Wanted platform: %s",
                patch_platform,
                platform,
            )
            if patch_platform == platform:
                # We want these files
                logging.debug("Platform match")
                files = patch.find("files")
                for patch_file in files.findall("file"):
                    patch_download_host = patch_file.find(
                        "download_url"
                    ).attrib["host"]
                    patch_download_url = patch_file.find("download_url").text
                    patch_file_name = patch_file.find("name").text
                    logging.debug("URL: %s", patch_download_url)
                    for patch_digest in patch_file.findall("digest"):
                        if patch_digest.attrib["type"] == "SHA-256":
                            patch_sha = patch_digest.text
                    downloads.append(
                        {
                            "url": patch_download_host + patch_download_url,
                            "sha": patch_sha,
                            "name": patch_file_name,
                        }
                    )
                    logging.debug("URL: %s", patch_download_url)
                    logging.debug("SHA: %s", patch_sha)
                    logging.debug("NAME: %s", patch_file_name)
        return downloads

    def download_patch_files(
        self,
        patch_number,
        platform,
        subdir,
        progress_function=None,
        dry_run_mode=True,
        patch_description=None,
    ):
        """Download files for a given patch number and numeric platform
        code.

        Args:
            patch_description (str): Human-readable description (e.g. the
                CSV text column) prepended to per-file log lines as
                "<description> - <filename>". Defaults to None, which
                logs the bare file name.

        Returns:
           int: Bytes downloaded.
        """
        dldir = os.path.join(self.target_dir, subdir)
        bytes_downloaded = 0
        files_to_download = self.get_patch_info(patch_number, platform)
        description_prefix = (patch_description or "").strip()
        tasks = [
            (
                file_to_download["url"],
                file_to_download.get("sha"),
                dldir,
                0,
                (
                    f"{description_prefix} - "
                    f"{file_to_download.get('name')}"
                    if description_prefix
                    else file_to_download.get("name")
                ),
            )
            for file_to_download in files_to_download
        ]
        if self.max_workers <= 1:
            for file_to_download in files_to_download:
                pathlib.Path(dldir).mkdir(parents=True, exist_ok=True)
                logging.debug(
                    "Downloading file %s", file_to_download["url"]
                )
                logging.debug("              to %s", dldir)
                label = (
                    f"{description_prefix} - "
                    f"{file_to_download.get('name')}"
                    if description_prefix
                    else file_to_download.get("name")
                )
                try:
                    downloaded = self.__download_link(
                        file_to_download["url"],
                        file_to_download["sha"],
                        dldir,
                        progress_function,
                        dry_run_mode,
                        self.__segments_per_file(),
                        0,
                        label,
                    )
                    bytes_downloaded += downloaded
                    if not dry_run_mode:
                        logging.info(
                            "Downloaded %s (%.2f MB)",
                            label,
                            downloaded / 1024 / 1024,
                        )
                except ChecksumMismatch:
                    self.__close_progress(
                        progress_function, file_to_download.get("name")
                    )
                    self.__close_progress(
                        progress_function,
                        self.__extract_file_name_from_url(
                            file_to_download["url"]
                        ),
                    )
                    error_str = (
                        f"{label}"
                        " checksum does not match Oracle's checksum. "
                        "Please remove it manually and download it "
                        "again."
                    )
                    logging.error(error_str)
        else:
            pathlib.Path(dldir).mkdir(parents=True, exist_ok=True)
            bytes_downloaded = self.__run_download_tasks(
                tasks, progress_function, dry_run_mode
            )
        return bytes_downloaded

    def __build_list_download_links(self, patch_number):
        """Returns a list containing download links for a given patch number
        and a list of platforms.

        Returns:
            list: A list of links to be downloaded
        """

        self.__download_links = []

        for platform in self.__all_platforms:
            resp = requests.get(
                "https://updates.oracle.com/Orion/SimpleSearch/process_form",
                params={
                    "search_type": "patch",
                    "patch_number": patch_number,
                    "plat_lang": platform + "P",
                },
                headers=_HEADERS,
                cookies=self.__cookie_jar,
                timeout=_REQUEST_TIMEOUT,
            )
            resp_soup = BeautifulSoup(resp.text, _DEFAULT_HTML_PARSER)
            links = resp_soup.find_all(
                "a", attrs={"href": re.compile(r"\.zip")}
            )
            for link in links:
                self.__download_links.append(link["href"])

    def __report_progress(
        self, progress_function, file_name, file_size, total_downloaded
    ):
        """Thread-safe wrapper around the user progress callback.

        Must only be called when the progress lock is NOT held
        (it acquires the lock itself).
        """
        if progress_function:
            with self.__progress_lock:
                progress_function(file_name, file_size, total_downloaded)

    @staticmethod
    def __close_progress(progress_function, file_name):
        """Closes the progress bar for file_name after a failure.

        No-op for plain-function callbacks (e.g. print_progress_function)
        that expose no close hook.
        """
        close_fn = getattr(progress_function, "close_file", None)
        if callable(close_fn):
            try:
                close_fn(file_name)
            except Exception:
                pass

    @staticmethod
    def __close_all_progress(progress_function):
        """Closes all progress bars (end of a batch)."""
        close_fn = getattr(progress_function, "close_all", None)
        if callable(close_fn):
            try:
                close_fn()
            except Exception:
                pass

    @staticmethod
    def __reset_progress(progress_function):
        """Reopens progress display for a new batch (start of a batch).

        No-op for callbacks without a reset hook.
        """
        reset_fn = getattr(progress_function, "reset", None)
        if callable(reset_fn):
            try:
                reset_fn()
            except Exception:
                pass

    def __segments_per_file(self) -> int:
        """Number of Range segments used for large files."""
        if self.max_workers <= 1:
            return 1
        return min(self.max_workers, _MAX_SEGMENTS_PER_FILE)

    def __run_download_tasks(
        self, tasks, progress_function, dry_run_mode
    ) -> int:
        """Downloads files in parallel using a thread pool.

        Args:
            tasks (list): tuples of
                (url, oracle_checksum, target_dir, known_size,
                display_name). A checksum of None is fetched from Oracle
                inside the task. known_size of 0 means unknown.
            progress_function: passed through to each download.
            dry_run_mode: passed through to each download.

        Returns:
            int: Total downloaded in bytes. Failed files contribute 0;
            errors are logged per file without aborting the rest.

        Raises:
            KeyboardInterrupt: re-raised after cancelling pending files
                so a single Ctrl-C aborts promptly (exit 130 in the CLI).
        """
        self.__reset_progress(progress_function)
        total_downloaded_bytes = 0
        cancelled = threading.Event()
        executor = _DaemonThreadPoolExecutor(
            max_workers=self.max_workers
        )
        _register_pool(executor)
        futures = []
        try:
            futures = [
                executor.submit(
                    self.__download_task,
                    url,
                    oracle_checksum,
                    task_target_dir,
                    progress_function,
                    dry_run_mode,
                    known_size,
                    display_name,
                    cancelled,
                )
                for (
                    url,
                    oracle_checksum,
                    task_target_dir,
                    known_size,
                    display_name,
                ) in tasks
            ]
            for future in concurrent.futures.as_completed(futures):
                total_downloaded_bytes += future.result()
        except KeyboardInterrupt:
            cancelled.set()
            for future in futures:
                future.cancel()
            _abandon_all_pools()
            raise
        else:
            executor.shutdown(wait=True)
        finally:
            _deregister_pool(executor)
            self.__close_all_progress(progress_function)
        return total_downloaded_bytes

    def __download_task(
        self,
        url,
        oracle_checksum,
        target_dir,
        progress_function,
        dry_run_mode,
        known_size=0,
        display_name=None,
        cancelled=None,
    ) -> int:
        """Downloads a single file, logging (not raising) per-file errors.

        Isolates failures so one bad file does not abort a parallel batch.
        Per-chunk progress is forwarded to progress_function, which must
        be thread-safe (e.g. TqdmProgressManager); one completion line is
        additionally logged per file.
        """
        label = display_name or url
        try:
            if oracle_checksum is None:
                oracle_checksum = self.__obtain_sha256_checksum_oracle(url)
            downloaded = self.__download_link(
                url,
                oracle_checksum,
                target_dir,
                progress_function,
                dry_run_mode,
                self.__segments_per_file(),
                known_size,
                label,
                cancelled,
            )
            if not dry_run_mode:
                logging.info(
                    "Downloaded %s (%.2f MB)",
                    label,
                    downloaded / 1024 / 1024,
                )
            return downloaded
        except ChecksumMismatch:
            self.__close_progress(
                progress_function,
                self.__extract_file_name_from_url(url),
            )
            logging.error(
                "%s checksum does not match Oracle's checksum. "
                "Please remove it manually and download it again.",
                label,
            )
        except Exception as excep:
            # One bad file must not kill the batch (e.g. transient
            # network errors, malformed catalog entries).
            self.__close_progress(
                progress_function,
                self.__extract_file_name_from_url(url),
            )
            logging.error("Failed to download %s: %s", label, excep)
        return 0

    @staticmethod
    def __parse_total_from_content_range(content_range) -> int:
        """Parses the total size from a Content-Range header value."""
        if not content_range:
            return 0
        match = re.search(r"bytes\s+\d+-\d+/(\d+)", content_range)
        if not match:
            return 0
        return int(match.group(1))

    @staticmethod
    def __split_ranges(total_size, num_segments) -> list:
        """Splits total_size bytes into num_segments (start, end) ranges."""
        base, remainder = divmod(total_size, num_segments)
        ranges = []
        start = 0
        for i in range(num_segments):
            end = start + base - 1
            if i < remainder:
                end += 1
            ranges.append((start, end))
            start = end + 1
        return ranges

    def __probe_range_support(self, url) -> int:
        """Probes whether the server honors Range requests for url.

        Returns:
            int: Total file size if the server answered 206 with a
            parseable Content-Range, else 0 (caller falls back to a
            single-stream download, which surfaces any real error).
        """
        headers = dict(_HEADERS)
        headers["Range"] = "bytes=0-0"
        try:
            resp = requests.get(
                url,
                cookies=self.__cookie_jar,
                headers=headers,
                stream=True,
                timeout=_REQUEST_TIMEOUT,
            )
        except requests.RequestException as excep:
            logging.debug("Range probe for %s failed: %s", url, excep)
            return 0
        try:
            if resp.status_code == HTTPStatus.PARTIAL_CONTENT:
                total = self.__parse_total_from_content_range(
                    resp.headers.get("Content-Range")
                )
                logging.debug(
                    "Range probe for %s: 206, Content-Range=%r, total=%d",
                    url,
                    resp.headers.get("Content-Range"),
                    total,
                )
                return total
            logging.debug(
                "Range probe for %s: status %s, no Range support",
                url,
                resp.status_code,
            )
        finally:
            resp.close()
        return 0

    def __download_range(
        self,
        url,
        start,
        end,
        part_path,
        state,
        file_name,
        file_size,
        progress_function,
        cancelled=None,
    ):
        """Downloads one Range segment into part_path at its offset.

        Retries transient errors; raises _FallbackToSingleStream if the
        server answers anything other than 206. Raises
        _DownloadCancelled when the user aborts.
        """
        headers = dict(_HEADERS)
        headers["Range"] = f"bytes={start}-{end}"
        logging.debug(
            "Segment start for %s: bytes=%d-%d", file_name, start, end
        )
        last_error = None
        for _ in range(_SEGMENT_RETRIES):
            try:
                resp = requests.get(
                    url,
                    cookies=self.__cookie_jar,
                    headers=headers,
                    stream=True,
                    timeout=_REQUEST_TIMEOUT,
                )
                if resp.status_code != HTTPStatus.PARTIAL_CONTENT:
                    raise _FallbackToSingleStream(
                        f"Range bytes={start}-{end} answered "
                        f"{resp.status_code}"
                    )
                with open(part_path, "r+b") as part_file:
                    part_file.seek(start)
                    for chunk in resp.iter_content(_CHUNK_SIZE):
                        if cancelled is not None and cancelled.is_set():
                            raise _DownloadCancelled()
                        if not chunk:
                            continue
                        part_file.write(chunk)
                        with self.__progress_lock:
                            state["done"] += len(chunk)
                            if progress_function:
                                progress_function(
                                    file_name, file_size, state["done"]
                                )
                logging.debug(
                    "Segment done for %s: bytes=%d-%d",
                    file_name,
                    start,
                    end,
                )
                return
            except _FallbackToSingleStream:
                raise
            except requests.RequestException as excep:
                last_error = excep
        raise last_error

    def __download_single_stream(
        self,
        url,
        dest_path,
        file_name,
        progress_function,
        response=None,
        cancelled=None,
    ) -> int:
        """Streams url to dest_path in one connection.

        Args:
            response: an in-flight streaming response to consume, or None
                to issue a new GET.
            cancelled: optional threading.Event; raises _DownloadCancelled
                between chunks when set.

        Returns:
            int: File size from content-length, or actual bytes written
            when the length is unknown.
        """
        resp_dl = response
        if resp_dl is None:
            resp_dl = requests.get(
                url,
                cookies=self.__cookie_jar,
                headers=_HEADERS,
                stream=True,
                timeout=_REQUEST_TIMEOUT,
            )
        file_size = resp_dl.headers.get("content-length")
        if file_size is None:
            file_size = 0
        else:
            file_size = int(file_size)

        self.__report_progress(progress_function, file_name, file_size, 0)
        total_dl = 0
        with open(dest_path, "wb") as dl_file:
            for chunk in resp_dl.iter_content(_CHUNK_SIZE):
                if cancelled is not None and cancelled.is_set():
                    raise _DownloadCancelled()
                if not chunk:
                    continue
                total_dl += len(chunk)
                dl_file.write(chunk)
                if file_size:
                    self.__report_progress(
                        progress_function, file_name, file_size, total_dl
                    )
                else:
                    self.__report_progress(
                        progress_function, file_name, 0, total_dl
                    )
        if not file_size:
            self.__report_progress(
                progress_function, file_name, total_dl, total_dl
            )
        return file_size or total_dl

    def __verify_checksum(self, target_dir, file_name, oracle_file_checksum):
        """Raises ChecksumMismatch if the file differs from Oracle's SHA-256."""
        downloaded_file_checksum = self.__calculate_file_checksum(
            target_dir, file_name
        )
        if (
            oracle_file_checksum
            and oracle_file_checksum != downloaded_file_checksum
        ):
            raise ChecksumMismatch

    def __download_segmented(
        self,
        url,
        file_name,
        total_size,
        target_dir,
        progress_function,
        cancelled=None,
    ) -> int:
        """Downloads a large file in parallel Range segments.

        Falls back to a single stream if the server stops honoring Range
        mid-download. Partial .part files are removed on transient failure;
        on checksum mismatch the completed file is kept at its final name
        (same policy as single-stream downloads) and ChecksumMismatch
        is raised. On user abort (_DownloadCancelled) the .part file is
        kept for resume on the next run.
        """
        part_path = target_dir + os.path.sep + file_name + ".part"
        final_path = target_dir + os.path.sep + file_name
        num_segments = max(
            1, min(self.__segments_per_file(), total_size)
        )
        logging.debug(
            "Downloading %s in %d segments (%d bytes)",
            file_name,
            num_segments,
            total_size,
        )
        try:
            with open(part_path, "wb") as part_file:
                part_file.truncate(total_size)
            self.__report_progress(
                progress_function, file_name, total_size, 0
            )
            ranges = self.__split_ranges(total_size, num_segments)
            state = {"done": 0}
            seg_executor = _DaemonThreadPoolExecutor(
                max_workers=num_segments
            )
            _register_pool(seg_executor)
            try:
                seg_futures = [
                    seg_executor.submit(
                        self.__download_range,
                        url,
                        start,
                        end,
                        part_path,
                        state,
                        file_name,
                        total_size,
                        progress_function,
                        cancelled,
                    )
                    for start, end in ranges
                ]
                for future in concurrent.futures.as_completed(seg_futures):
                    future.result()
            finally:
                _deregister_pool(seg_executor)
                seg_executor.shutdown(wait=True)
        except _FallbackToSingleStream as excep:
            logging.debug(
                "Range not honored for %s (%s); retrying single-stream",
                file_name,
                excep,
            )
            self.__download_single_stream(
                url, part_path, file_name, progress_function, None, cancelled
            )
        except Exception:
            try:
                pathlib.Path(part_path).unlink()
            except OSError:
                pass
            raise
        os.replace(part_path, final_path)
        return total_size

    def __download_link(
        self,
        url,
        oracle_file_checksum,
        target_dir,
        progress_function,
        dry_run_mode=True,
        max_segments=1,
        known_size=0,
        display_name=None,
        cancelled=None,
    ):
        """Downloads to the target_dir the file specified by the url.

        Args:
            url (str): the link to be downloaded
            oracle_file_checksum: SHA-256 checksum obtained from the download
                source
            cookie_jar (requests.RequestsCookieJar): a cookie jar containing
                Oracle Support connection information
            target_dir (str): The target directory where patches are downloaded
            progress_function (function): a function that will be called with
                the following parameters:
                    - (str): file name
                    - (int): file size in bytes
                    - (int): total downloaded in bytes
            dry_run_mode: Returns the amount downloaded in bytes without
            actually downloading the files. Defaults to True.
            max_segments (int): Upper bound on parallel Range segments for
                large files. 1 disables segmentation. Defaults to 1.
            known_size (int): File size known upfront (e.g. from the
                catalog), used to skip the Range probe for small files.
                0 means unknown. Defaults to 0.
            display_name (str): Human-readable label for log lines
                (e.g. "<description> - <filename>"). Defaults to None,
                which logs the bare file name.
            cancelled (threading.Event): when set, in-flight chunk loops
                raise _DownloadCancelled so Ctrl-C aborts promptly.
                Defaults to None (no cooperative cancellation).

        Returns:
            int: Total downloaded in bytes
        """
        file_name = self.__extract_file_name_from_url(url)

        if dry_run_mode:
            resp_dl = requests.get(
                url,
                cookies=self.__cookie_jar,
                headers=_HEADERS,
                stream=True,
                timeout=_REQUEST_TIMEOUT,
            )
            try:
                file_size = int(resp_dl.headers.get("content-length") or 0)
            finally:
                resp_dl.close()
            logging.info(display_name or file_name)
            return file_size

        ranged_total = 0
        if max_segments > 1 and (
            known_size == 0 or known_size >= _SEGMENT_THRESHOLD
        ):
            ranged_total = self.__probe_range_support(url)
        if ranged_total >= _SEGMENT_THRESHOLD:
            logging.debug(
                "Segmented download for %s: %d bytes in up to %d segments",
                file_name,
                ranged_total,
                self.__segments_per_file(),
            )
            if self.__check_file_exists(
                target_dir, file_name, ranged_total
            ):
                self.__report_progress(
                    progress_function,
                    file_name,
                    ranged_total,
                    ranged_total,
                )
            else:
                self.__download_segmented(
                    url,
                    file_name,
                    ranged_total,
                    target_dir,
                    progress_function,
                    cancelled,
                )
                self.__report_progress(
                    progress_function,
                    file_name,
                    ranged_total,
                    ranged_total,
                )
            self.__verify_checksum(
                target_dir, file_name, oracle_file_checksum
            )
            return ranged_total

        if max_segments > 1:
            logging.debug(
                "Single-stream download for %s (probe total %d)",
                file_name,
                ranged_total,
            )
        resp_dl = requests.get(
            url,
            cookies=self.__cookie_jar,
            headers=_HEADERS,
            stream=True,
            timeout=_REQUEST_TIMEOUT,
        )
        file_size = resp_dl.headers.get("content-length")

        if file_size is None:
            file_size = 0
        else:
            file_size = int(file_size)

        if self.__check_file_exists(target_dir, file_name, file_size):
            resp_dl.close()
            self.__report_progress(
                progress_function, file_name, file_size, file_size
            )
        else:
            file_size = self.__download_single_stream(
                url,
                target_dir + os.path.sep + file_name,
                file_name,
                progress_function,
                resp_dl,
                cancelled,
            )

        self.__verify_checksum(target_dir, file_name, oracle_file_checksum)

        return file_size

    @staticmethod
    def __extract_file_name_from_url(url) -> str:
        """Extracts the file name from url.

        Args:
            url (str): the link to be downloaded

        Returns:
            str: the file name as defined on the URL
        """

        file_name = re.sub(
            r"https://[^.]+\.oracle\.com/([A-Za-z0-9-_]+/){0,}", "", url
        )
        file_name = re.sub("[?].+$", "", file_name)

        return file_name

    @staticmethod
    def __check_file_exists(target_dir, file_name, file_size) -> bool:
        """Check if a file exists and has the correct size.

        Args:
            target_dir (str): The target directory where patches are downloaded
            file_name (str): Name of the file being downloaded.
            file_size (_type_): Size in bytes of the original file.
        """
        target_file = pathlib.Path(target_dir + os.path.sep + file_name)
        if target_file.is_file():
            if target_file.stat().st_size == file_size:
                return True
            else:
                return False
        else:
            return False

    def __obtain_sha256_checksum_oracle(self, url) -> str:
        """Obtains the SHA-256 checksum from Oracle for a patch file.

        Args:
            url (str): the link to be downloaded

        Returns:
            str: SHA-256 for the file on Oracle Support
        """
        checksum = ""
        aru_matches = re.search("[?]aru=[0-9]+", url)
        if aru_matches:
            aru = aru_matches.group(0).split("=")[1]
            resp_chksum = requests.get(
                "https://updates.oracle.com/Orion/ViewDigest/get_form",
                params={"aru": aru},
                cookies=self.__cookie_jar,
                headers=_HEADERS,
                timeout=_REQUEST_TIMEOUT,
            )
            if resp_chksum.text:
                sha256_matches = re.search(
                    r"\b[A-Fa-f0-9]{64}\b", resp_chksum.text
                )
                if sha256_matches:
                    checksum = sha256_matches.group(0)

        return checksum.upper()

    @staticmethod
    def __calculate_file_checksum(target_dir, file_name) -> str:
        """Calculates the SHA-256 checksum of the downloaded file.

        Args:
            target_dir (str): The target directory where patches are downloaded
            file_name (str): patch file name

        Returns:
            str: SHA-256 checksum of the downloaded file
        """
        hash_chunk_size = 128 * 1024
        with open(target_dir + os.path.sep + file_name, "rb") as checked_file:
            file_hash = hashlib.sha256()
            file_chunk = checked_file.read(hash_chunk_size)
            while file_chunk:
                file_hash.update(file_chunk)
                file_chunk = checked_file.read(hash_chunk_size)

        if file_hash:
            return file_hash.hexdigest().upper()
        else:
            return ""

    def __download_em_catalog(self):
        """Downloads em_catalog.zip from Oracle Support.

        This zipped file contains xml files with the latest patches and
        platform codes.

        The zipped file will be extracted to a subdirectory of target_dir named
        em_catalog.

        """
        total_downloaded_bytes = 0
        local_file_path = self.target_dir + os.path.sep + "em_catalog.zip"
        local_directory_path = self.target_dir + os.path.sep + "em_catalog"

        if not pathlib.Path(local_file_path).is_file():
            total_downloaded_bytes += self.__download_link(
                "https://updates.oracle.com/download/em_catalog.zip",
                None,
                self.target_dir,
                None,
                dry_run_mode=False,
                max_segments=self.__segments_per_file(),
            )

        pathlib.Path(self.target_dir + os.path.sep + "em_catalog").mkdir(
            parents=True, exist_ok=True
        )
        logging.debug("Extract em_catalog.zip - Beginning")
        with zipfile.ZipFile(local_file_path, "r") as cat_zip_file:
            cat_zip_file.extractall(local_directory_path)
        logging.debug("Extract em_catalog.zip - Ended")
        return total_downloaded_bytes

    def __build_dict_database_release_components(self):
        """Builds a dict of all DB-family release components from the
        em_catalog/components.xml file.

        Only RELEASE components whose name is in
        _DB_FAMILY_RELEASE_NAMES are kept. All other products must be
        downloaded via CSV list mode (-f patches.csv).

        Format:
            db_releases = {
                "cid": component.get("cid"),
                {"version": component.find("version").text,
                 "name": component.find("name").text
                 "eol_extended": eol_extended,
                 "eol_premium": eol_premium}
            }

        """
        components_file_path = (
            self.target_dir
            + os.path.sep
            + "em_catalog"
            + os.path.sep
            + "components.xml"
        )
        components_doc = xml.etree.ElementTree.parse(components_file_path)

        components_root = components_doc.getroot()

        self.__db_release_components = {}
        for component in components_root.iterfind(
            "./components/ctype[@name='RELEASE']/component"
        ):
            component_name = component.find("name").text
            if component_name in _DB_FAMILY_RELEASE_NAMES:
                lifecycle_tag = component.find("lifecycle")
                eol_extended = None
                eol_premium = None
                if lifecycle_tag:
                    eol_extended_tag = lifecycle_tag.find(
                        "./date[@type='eol_extended']"
                    )
                    if eol_extended_tag is not None:
                        eol_extended = datetime.datetime.strptime(
                            eol_extended_tag.text, r"%Y-%m-%d"
                        )

                    eol_premium_tag = lifecycle_tag.find(
                        "./date[@type='eol_premium']"
                    )
                    if eol_premium_tag is not None:
                        eol_premium = datetime.datetime.strptime(
                            eol_premium_tag.text, r"%Y-%m-%d"
                        )

                self.__db_release_components[component.get("cid")] = {
                    "version": component.find("version").text,
                    "name": component_name,
                    "eol_extended": eol_extended,
                    "eol_premium": eol_premium,
                }

    def __process_patch_recommendations_file(self):
        """Processes the patch_recommendations.xml file."""
        recommendations_file_path = (
            self.target_dir
            + os.path.sep
            + "em_catalog"
            + os.path.sep
            + "patch_recommendations.xml"
        )
        path_counter = collections.Counter()

        self.__all_db_patches = {}

        # format - {(cid, platform): {patch_1, patch_2, ..., patch_n},}
        self.__recommended_db_patches = {}
        for evt, elem in xml.etree.ElementTree.iterparse(
            recommendations_file_path, events=("start", "end")
        ):
            self.__process_patches_tag(path_counter, evt, elem)

            self.__process_standalone_recommendations_tag(
                path_counter, self.__recommended_db_patches, evt, elem
            )

            self.__process_components_recommendations_tag(
                path_counter, self.__recommended_db_patches, evt, elem
            )

    def __process_patches_tag(self, path_counter, evt, elem):
        """Processes the "patches" tags for the patch_recommendations.xml file.

        Args:
            elem (ElementTag): an ElementTag with tag == patch.
            path_counter (Counter): a counter collection to keep track of the
            parent section.
        """
        if evt == "start" and elem.tag == "patches":
            path_counter["patches"] += 1

        if evt == "start" and elem.tag == "fixed_bugs":
            elem.clear()

        if (
            evt == "end"
            and path_counter["patches"] > 0
            and elem.tag == "patch"
        ):
            patch_uid = elem.get("uid")
            access_level_tag = elem.find("access")
            access_level = (
                access_level_tag.text
                if access_level_tag is not None
                else ""
            )
            platform_tag = elem.find("platform")
            platform_id = (
                platform_tag.get("id")
                if platform_tag is not None
                else None
            )
            name_tag = elem.find("name")
            bug_tag = elem.find("bug")
            abstract_tag = (
                bug_tag.find("abstract") if bug_tag is not None else None
            )
            release_tag = elem.find("release")
            if (
                patch_uid is None
                or platform_id is None
                or name_tag is None
                or name_tag.text is None
                or abstract_tag is None
                or abstract_tag.text is None
                or release_tag is None
                or release_tag.get("name") is None
            ):
                logging.warning(
                    "Skipping patch with missing metadata: uid=%r",
                    patch_uid,
                )
            elif platform_id in self.__all_platforms:
                patch_files = []
                for file in elem.iterfind("./files/file"):
                    download_url_tag = file.find("download_url")
                    digest_tag = file.find("./digest[@type='SHA-256']")
                    name_file_tag = file.find("name")
                    size_tag = file.find("size")
                    if (
                        download_url_tag is None
                        or download_url_tag.text is None
                        or digest_tag is None
                        or digest_tag.text is None
                        or name_file_tag is None
                        or name_file_tag.text is None
                        or size_tag is None
                        or size_tag.text is None
                    ):
                        logging.warning(
                            "Skipping file with missing metadata "
                            "in patch uid=%r",
                            patch_uid,
                        )
                        continue
                    patch_files.append(
                        OraclePatchFile(
                            (download_url_tag.get("host") or "")
                            + download_url_tag.text,
                            sha256sum=digest_tag.text,
                            name=name_file_tag.text,
                            size=size_tag.text,
                        )
                    )

                if not patch_files:
                    logging.warning(
                        "Skipping patch with no valid files: uid=%r",
                        patch_uid,
                    )
                else:
                    self.__all_db_patches[patch_uid] = OraclePatch(
                        uid=patch_uid,
                        number=name_tag.text,
                        description=abstract_tag.text,
                        platform_code=platform_id,
                        release_name=release_tag.get("name"),
                        access_level=access_level,
                        files=patch_files,
                    )

            elem.clear()

        if evt == "end" and elem.tag == "patches":
            path_counter["patches"] -= 1
            elem.clear()

    def __process_standalone_recommendations_tag(
        self, path_counter, recommended_patches, evt, elem
    ):
        """Processes the "standalone_recommendations" tags for the
        patch_recommendations.xml file.

        Args:
            path_counter (Counter): a counter collection to keep track of the
            parent section.
            recommended_patches (set): an existing set of recommended patches
            that will receive the recommendations for the standalone section.
            evt (str): which event is being processed at the moment.
            elem (ElementTag): an ElementTag with tag == patch.
        """
        if evt == "start" and elem.tag == "standalone_recommendations":
            path_counter["standalone_recommendations"] += 1

        if (
            evt == "end"
            and path_counter["standalone_recommendations"] > 0
            and elem.tag == "release"
        ):
            if elem.get("cid") in self.__db_release_components:
                component_id = elem.get("cid")
                for platform in elem:
                    # release also contains em_target_tag: only platforms
                    # carry recommendations. group parent_cid/child_cid,
                    # isMandatory, em_target_tag and system_* sections are
                    # intentionally ignored (DB-family download-all policy).
                    if platform.tag != "platform":
                        continue
                    platform_id = platform.get("id")
                    if platform_id in self.__all_platforms:
                        if (
                            component_id,
                            platform_id,
                        ) not in recommended_patches:
                            recommended_patches[
                                (component_id, platform_id)
                            ] = set()
                        for patch in platform:
                            if patch.tag != "patch":
                                continue
                            patch_uid = patch.get("uid")
                            if patch_uid is None:
                                continue
                            recommended_patches[
                                (component_id, platform_id)
                            ].add(patch_uid)
            elem.clear()

        if evt == "end" and elem.tag == "standalone_recommendations":
            path_counter["standalone_recommendations"] -= 1
            elem.clear()

    def __process_components_recommendations_tag(
        self, path_counter, recommended_patches, evt, elem
    ):
        """Processes the "components_recommendations" tags for the
        patch_recommendations.xml file.

        Args:
            path_counter (Counter): a counter collection to keep track of the
            parent section.
            recommended_patches (set): an existing set of recommended patches
            that will receive the recommendations for the standalone section.
            evt (str): which event is being processed at the moment.
            elem (ElementTag): an ElementTag with tag == patch.
        """
        if evt == "start" and elem.tag == "components_recommendations":
            path_counter["components_recommendations"] += 1

        if (
            evt == "end"
            and path_counter["components_recommendations"] > 0
            and elem.tag == "release"
        ):
            if elem.get("cid") in self.__db_release_components:
                component_id = elem.get("cid")
                for platform in elem:
                    # See standalone handler: only platform children hold
                    # recommendations; other axes are intentionally ignored.
                    if platform.tag != "platform":
                        continue
                    platform_id = platform.get("id")
                    if platform_id in self.__all_platforms:
                        if (
                            component_id,
                            platform_id,
                        ) not in recommended_patches:
                            recommended_patches[
                                (component_id, platform_id)
                            ] = set()
                        for patch in platform:
                            if patch.tag != "patch":
                                continue
                            patch_uid = patch.get("uid")
                            if patch_uid is None:
                                continue
                            recommended_patches[
                                (component_id, platform_id)
                            ].add(patch_uid)
            elem.clear()

        if evt == "end" and elem.tag == "components_recommendations":
            path_counter["components_recommendations"] -= 1
            elem.clear()

    @staticmethod
    def __normalize_directory_name(orig_name) -> str:
        """Replaces undesirable characters from a planned directory name
        with underscore characters.

        Args:
            orig_name (str): The original directory name.

        Returns:
            str: the normalized name.
        """
        normalized_name = re.sub("[^a-zA-Z0-9_.-]+", "_", orig_name)
        normalized_name = re.sub("_$", "", normalized_name)
        normalized_name = re.sub("^_", "", normalized_name)

        return normalized_name


class OraclePatch:
    """Structure grouping attributes of an Oracle Patch."""

    def __init__(
        self,
        uid,
        number,
        platform_code,
        release_name,
        description,
        access_level,
        files,
    ):
        self.uid = uid
        self.number = number
        self.platform_code = platform_code
        self.release_name = release_name
        self.description = description
        self.access_level = access_level
        self.files = files

    def __str__(self):
        return str(self.__dict__)

    def __repr__(self):
        repr_str = (
            f'OraclePatch("{self.uid}", "{self.number}", '
            f'"{self.platform_code}", "{self.release_name}", '
            f'"{self.description}", "{self.access_level}", "{self.files}")'
        )
        return repr_str

    def __eq__(self, other):
        return self.uid == other.uid

    def __lt__(self, other):
        return self.uid < other.uid


class OraclePatchFile:
    """Structure grouping attributes of an Oracle Patch file."""

    def __init__(self, download_url, sha256sum, name, size):
        self.download_url = download_url
        self.sha256sum = sha256sum
        self.name = name
        self.size = size

    def __str__(self):
        return str(self.__dict__)

    def __repr__(self):
        repr_str = (
            f'OraclePatchFile("{self.download_url}",'
            f'"{self.sha256sum}", "{self.name}", "{self.size})'
        )
        return repr_str


class OraclePatchType(Enum):
    """Enum to list possible types of patches supported by the module.

    Each type is downloaded to an specific folder.
    """

    AHF = "ahf"
    OPATCH = "opatch"
    QUARTER = "quarter_patches"


class ChecksumMismatch(Exception):
    """Raised when the downloaded file checksum does not match Oracle's."""


class OracleSupportError(Exception):
    """Raised when not able to log on to Oracle Support."""
