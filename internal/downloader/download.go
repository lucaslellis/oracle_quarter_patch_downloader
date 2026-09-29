package downloader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
)

// errFallbackToSingleStream signals that the server stopped honoring
// Range mid-download; the file is retried single-stream. Mirrors
// _FallbackToSingleStream.
var errFallbackToSingleStream = errors.New("range not honored, falling back to single stream")

// errIdleTimeout marks watchdog expiry (the cause attached to the
// derived context). It surfaces as a transient failure — the Go
// equivalent of requests' ReadTimeout — never as a user cancel.
var errIdleTimeout = errors.New("idle timeout")

// idleWatchdog cancels its derived context after limit of silence;
// touch() resets the timer on every received chunk. This mirrors
// requests' read timeout (idle between bytes), which is what the Python
// timeout=30 enforces — a total deadline would kill slow large files.
type idleWatchdog struct {
	parent context.Context
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	limit  time.Duration
	armed  bool
}

func newIdleWatchdog(parent context.Context, limit time.Duration, label string) *idleWatchdog {
	w := &idleWatchdog{parent: parent, limit: limit}
	if limit <= 0 {
		w.ctx = parent
		return w
	}
	w.ctx, w.cancel = context.WithCancelCause(parent)
	w.timer = time.AfterFunc(limit, func() {
		debugf("%s: idle timeout after %s without data", label, limit)
		w.cancel(errIdleTimeout)
	})
	w.armed = true
	return w
}

func (w *idleWatchdog) touch() {
	if w.armed {
		w.timer.Reset(w.limit)
	}
}

func (w *idleWatchdog) stop() {
	if w.armed {
		w.timer.Stop()
	}
}

// loopErr maps a tripped chunk loop to the right error: real user
// interrupts propagate as context errors (exit 130, partials kept);
// watchdog stalls become transient timeouts (like ReadTimeout: .part
// removed for segmented files, per-file failure, retryable on rerun).
func (w *idleWatchdog) loopErr() error {
	if w.parent.Err() != nil {
		return w.parent.Err()
	}
	return fmt.Errorf("%w: no data received for %s", errIdleTimeout, w.limit)
}

// watchReader touches the watchdog on every successful read (for
// io.Copy-style consumers that cannot hook per-chunk progress).
type watchReader struct {
	r io.Reader
	w *idleWatchdog
}

func (wr *watchReader) Read(p []byte) (int, error) {
	n, err := wr.r.Read(p)
	if n > 0 {
		wr.w.touch()
	}
	return n, err
}

// cancelled reports cooperative cancellation like the Python
// `cancelled` threading.Event: chunk loops check it between chunks so a
// single Ctrl-C aborts promptly.
func cancelled(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

// authenticatedGet issues a streaming GET with the mandatory User-Agent
// and jar cookies. Like the Python download path (plain requests.get,
// no auth argument) it carries no Basic credentials — those are
// logon-only. Redirects are followed by the shared client.
func (c *Client) authenticatedGet(ctx context.Context, url string, extra map[string]string) (*http.Response, error) {
	req, err := newRequest(ctx, http.MethodGet, url)
	if err != nil {
		return nil, err
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	return c.http.Do(req)
}

var (
	aruParamRe = regexp.MustCompile(`[?]aru=[0-9]+`)
	sha256Re   = regexp.MustCompile(`\b[A-Fa-f0-9]{64}\b`)
)

// ObtainChecksum fetches Oracle's SHA-256 for a patch file URL, mirroring
// __obtain_sha256_checksum_oracle: only ?aru= URLs have checksums; the
// first 64-hex token in the ViewDigest form wins, uppercased. URLs
// without aru= yield "" (callers then skip verification, like Python's
// falsy-checksum path).
func (d *Downloader) ObtainChecksum(ctx context.Context, baseURL, url string) (string, error) {
	m := aruParamRe.FindString(url)
	if m == "" {
		return "", nil
	}
	aru := strings.SplitN(m, "=", 2)[1]
	req, err := newRequest(ctx, http.MethodGet, baseURL+"/Orion/ViewDigest/get_form?aru="+aru)
	if err != nil {
		return "", err
	}
	// Cookies only, like the Python checksum fetch (no auth argument).
	resp, err := d.client.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// An expired session or an Oracle error page must not read as
		// "no checksum available" — that silently downgrades the
		// download to unverified. Fail fast instead.
		return "", NewSupportError(fmt.Sprintf("checksum for aru=%s: unexpected HTTP status %d", aru, resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if sha := sha256Re.FindString(string(body)); sha != "" {
		return strings.ToUpper(sha), nil
	}
	// 200 but no digest: Oracle served a page we do not understand.
	// Warn loudly — the file still downloads, but unverified.
	warnf("No SHA-256 digest found for aru=%s in the ViewDigest response; downloading %s without checksum verification", aru, url)
	return "", nil
}

// FileChecksum returns the uppercased SHA-256 hex of targetDir/fileName,
// mirroring __calculate_file_checksum.
func FileChecksum(targetDir, fileName string) (string, error) {
	f, err := os.Open(filepath.Join(targetDir, fileName))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 128*1024)); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(h.Sum(nil))), nil
}

// VerifyChecksum raises ErrChecksumMismatch on difference, mirroring
// __verify_checksum (empty oracleHex skips verification).
func VerifyChecksum(targetDir, fileName, oracleHex string) error {
	if oracleHex == "" {
		return nil
	}
	actual, err := FileChecksum(targetDir, fileName)
	if err != nil {
		return err
	}
	if actual != oracleHex {
		return ErrChecksumMismatch
	}
	return nil
}

// fileExistsWithSize mirrors __check_file_exists.
func fileExistsWithSize(targetDir, fileName string, size int64) bool {
	st, err := os.Stat(filepath.Join(targetDir, fileName))
	return err == nil && st.Size() == size
}

// dryRunContribution returns the byte count a dry run should report for
// one file: 0 when it is already on disk at the right size, otherwise
// its full size. This is what makes the dry-run TOTAL reflect only what
// a real run would still fetch.
//
// It deliberately does NOT suppress the file's log line. The listing is
// what the dry run is for: it reports what the catalog RECOMMENDS.
// Skipping the line for already-present files made a missing line
// indistinguishable from an ignore-regex drop, a platform mismatch, or a
// password-protected patch.
func dryRunContribution(targetDir, fileName string, size int64) int64 {
	if size > 0 && fileExistsWithSize(targetDir, fileName, size) {
		debugf("Dry run: %s already present, 0 bytes", fileName)
		return 0
	}
	return size
}

// contentLength parses a Content-Length header value; absent/invalid → 0.
func contentLength(resp *http.Response) int64 {
	v := resp.Header.Get("Content-Length")
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ProbeRangeSupport mirrors __probe_range_support: total size when the
// server answers 206 to bytes=0-0 with a parseable Content-Range, else 0
// (the caller falls back to single-stream, which surfaces real errors).
func (d *Downloader) ProbeRangeSupport(ctx context.Context, url string) int64 {
	resp, err := d.client.authenticatedGet(ctx, url,
		map[string]string{"Range": "bytes=0-0"})
	if err != nil {
		debugf("Range probe for %s failed: %s", url, err)
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPartialContent {
		total := parseTotalFromContentRange(resp.Header.Get("Content-Range"))
		debugf("Range probe for %s: 206, Content-Range=%q, total=%d",
			url, resp.Header.Get("Content-Range"), total)
		return total
	}
	debugf("Range probe for %s: status %d, no Range support", url, resp.StatusCode)
	return 0
}

// downloadRange fetches one [start, end] segment into the preallocated
// part file, mirroring __download_range: transient errors retry
// segmentRetries times; anything but 206 raises
// errFallbackToSingleStream; cancellation aborts between chunks.
func (d *Downloader) downloadRange(url string, start, end int64, part *os.File, done *atomic.Int64, fileName string, fileSize int64, prog Progress, w *idleWatchdog) error {
	debugf("Segment start for %s: bytes=%d-%d", fileName, start, end)
	var lastErr error
	// counted is how many bytes of THIS segment have already been
	// added to the shared progress counter, measured from the
	// segment's own start. A retried attempt rewinds `off` back to
	// start and re-reads bytes it already delivered, so adding raw
	// per-chunk sizes across attempts double-counted them and the bar
	// could exceed 100%, tripping the completion check early. Only
	// the delta past `counted` is added. The baseline is deliberately
	// relative to `start` (not 0): off is an absolute file offset, so
	// a segment starting at 78 MB would otherwise add its start offset
	// on its first chunk.
	var counted int64
	for range segmentRetries {
		if cancelled(w.ctx) {
			return w.loopErr()
		}
		resp, err := d.client.authenticatedGet(w.ctx, url,
			map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", start, end)})
		if err != nil {
			if w.ctx.Err() != nil {
				return w.loopErr()
			}
			lastErr = err
			continue
		}
		err = func() error {
			defer resp.Body.Close()
			// Status classification matters here. Only a 200 to a
			// ranged request means the server ignored Range (fall
			// back to single-stream). A transient error status (5xx,
			// 429, 408) says nothing about Range support and must be
			// retried instead: treating it as "not honored" aborted
			// the whole segmented download and re-fetched the file
			// single-stream, while sibling segments were still
			// writing and adding to the shared progress counter.
			switch {
			case resp.StatusCode == http.StatusPartialContent:
				// Proceed with the ranged body below.
			case resp.StatusCode == http.StatusOK:
				// The server answered a ranged request with the full
				// body: Range is not honored.
				return fmt.Errorf("%w: bytes=%d-%d answered %s",
					errFallbackToSingleStream, start, end, resp.Status)
			default:
				return NewSupportError(fmt.Sprintf("segment %s bytes=%d-%d answered %s",
					fileName, start, end, resp.Status))
			}
			buf := make([]byte, chunkSize)
			off := start
			for {
				if cancelled(w.ctx) {
					return w.loopErr()
				}
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					w.touch()
					if _, werr := part.WriteAt(buf[:n], off); werr != nil {
						return werr
					}
					off += int64(n)
					if prog != nil {
						if delta := (off - start) - counted; delta > 0 {
							counted = off - start
							prog.Update(fileName, fileSize, done.Add(delta))
						}
					}
				}
				if rerr != nil {
					if rerr == io.EOF {
						return nil
					}
					if w.ctx.Err() != nil {
						return w.loopErr()
					}
					return rerr
				}
			}
		}()
		if errors.Is(err, errFallbackToSingleStream) || cancelled(w.ctx) {
			return err
		}
		if err == nil {
			debugf("Segment done for %s: bytes=%d-%d", fileName, start, end)
			return nil
		}
		lastErr = err
	}
	return lastErr
}

// downloadSingleStream mirrors __download_single_stream: resp may be an
// in-flight response to consume or nil to issue a fresh GET. Returns the
// Content-Length size, or actual bytes written when unknown. Unlike the
// Python side (which would save an error page as the file and only fail
// at checksum time), non-200 answers surface immediately as an error.
func (d *Downloader) downloadSingleStream(ctx context.Context, url, destPath, fileName string, prog Progress, resp *http.Response, w *idleWatchdog) (int64, error) {
	if resp == nil {
		var err error
		resp, err = d.client.authenticatedGet(w.ctx, url, nil)
		if err != nil {
			if w.ctx.Err() != nil {
				return 0, w.loopErr()
			}
			return 0, err
		}
		defer resp.Body.Close()
	}
	if resp.StatusCode != http.StatusOK {
		return 0, NewSupportError(fmt.Sprintf("download %s: unexpected HTTP status %d", url, resp.StatusCode))
	}
	size := contentLength(resp)
	if prog != nil {
		prog.Update(fileName, size, 0)
	}
	out, err := os.Create(destPath)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	var total int64
	buf := make([]byte, chunkSize)
	for {
		if cancelled(w.ctx) {
			// Keep the partial file for resume on the next run,
			// like the Python side (no cleanup on abort).
			out.Close()
			return 0, w.loopErr()
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			w.touch()
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				return 0, werr
			}
			total += int64(n)
			if prog != nil {
				if size != 0 {
					prog.Update(fileName, size, total)
				} else {
					prog.Update(fileName, 0, total)
				}
			}
		}
		if rerr != nil {
			out.Close()
			if rerr == io.EOF {
				break
			}
			// Transport errors caused by cancellation or watchdog
			// stalls report as such; the partial file is still
			// kept for resume.
			if w.ctx.Err() != nil {
				return 0, w.loopErr()
			}
			return 0, rerr
		}
	}
	if size == 0 && prog != nil {
		prog.Update(fileName, total, total)
	}
	if size != 0 {
		return size, nil
	}
	return total, nil
}

// downloadSegmented mirrors __download_segmented: parallel Range
// segments into fileName.part then rename; mid-run fallback to
// single-stream; .part removed on transient failure but kept on
// cancellation (resume on next run); checksum mismatch keeps the
// completed file at its final name via the caller.
func (d *Downloader) downloadSegmented(ctx context.Context, url, fileName string, totalSize int64, targetDir string, prog Progress, w *idleWatchdog) (int64, error) {
	partPath := filepath.Join(targetDir, fileName+".part")
	finalPath := filepath.Join(targetDir, fileName)
	numSegments := max(1, min(d.segmentsPerFile(), int(totalSize)))
	debugf("Downloading %s in %d segments (%d bytes)", fileName, numSegments, totalSize)
	part, err := os.Create(partPath)
	if err != nil {
		return 0, err
	}
	if err := part.Truncate(totalSize); err != nil {
		part.Close()
		return 0, err
	}
	if prog != nil {
		prog.Update(fileName, totalSize, 0)
	}
	var done atomic.Int64
	grp, _ := errgroup.WithContext(ctx)
	grp.SetLimit(numSegments)
	for _, r := range splitRanges(totalSize, numSegments) {
		grp.Go(func() error {
			return d.downloadRange(url, r.start, r.end, part, &done, fileName, totalSize, prog, w)
		})
	}
	serr := grp.Wait()
	part.Close()
	if serr == nil {
		if err := os.Rename(partPath, finalPath); err != nil {
			return 0, err
		}
		return totalSize, nil
	}
	if errors.Is(serr, errFallbackToSingleStream) {
		debugf("Range not honored for %s (%s); retrying single-stream", fileName, serr)
		// Report what the fallback body actually delivered, not the
		// probe's totalSize: if the server's Content-Range total was
		// stale, the accounting and the file on disk would disagree.
		written, serr := d.downloadSingleStream(ctx, url, partPath, fileName, prog, nil, w)
		if serr != nil {
			return 0, serr
		}
		if err := os.Rename(partPath, finalPath); err != nil {
			return 0, err
		}
		return written, nil
	}
	// User cancel (or any context error): keep .part for resume.
	// Anything else — transient failures including idle stalls, like
	// requests' ReadTimeout — removes .part.
	if errors.Is(serr, context.Canceled) || ctx.Err() != nil {
		return 0, ctx.Err()
	}
	os.Remove(partPath)
	return 0, serr
}

// DownloadLink mirrors __download_link: downloads url into targetDir,
// verifying against oracleChecksum ("" skips verification). maxSegments
// bounds Range fan-out (1 disables); knownSize skips the probe for small
// files; label is the display name ("" falls back to the file name).
func (d *Downloader) DownloadLink(ctx context.Context, task DownloadTask, prog Progress, dryRun bool, maxSegments int, label string) (int64, error) {
	fileName := extractFileNameFromURL(task.URL)
	if label == "" {
		label = fileName
	}

	// The verbatim extractor keeps scheme/host slashes for non-Oracle
	// URLs, so a malformed or crafted link can name a path that
	// resolves outside the target dir. Refuse it here, at the single
	// choke point where every download's destination is derived, and
	// skip the file (0 bytes) rather than aborting the batch.
	if err := checkContainedPath(task.TargetDir, fileName); err != nil {
		warnf("Skipping %s: %s", task.URL, err)
		if prog != nil {
			prog.CloseFile(fileName)
		}
		return 0, nil
	}

	if dryRun {
		// The label is listed for EVERY task, including files already
		// on disk (see dryRunContribution). The byte count, not the
		// presence of the line, says what is still missing.
		//
		// Prefer the catalog size: it is already known, so the probe
		// request is pure overhead on a dry run.
		if task.KnownSize > 0 {
			infof("%s", task.displayOr(fileName))
			return dryRunContribution(task.TargetDir, fileName, task.KnownSize), nil
		}
		resp, err := d.client.authenticatedGet(ctx, task.URL, nil)
		if err != nil {
			return 0, err
		}
		// Non-200 bodies are error pages; their Content-Length is not
		// a patch size, so reporting it would over-state the run.
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			return 0, NewSupportError(fmt.Sprintf("dry run %s: unexpected HTTP status %d", task.URL, resp.StatusCode))
		}
		size := contentLength(resp)
		resp.Body.Close()
		infof("%s", task.displayOr(fileName))
		return dryRunContribution(task.TargetDir, fileName, size), nil
	}

	var rangedTotal int64
	if maxSegments > 1 && (task.KnownSize == 0 || task.KnownSize >= segmentThreshold) {
		rangedTotal = d.ProbeRangeSupport(ctx, task.URL)
		if ctx.Err() != nil {
			// Cancelled during/after the probe: exit before issuing
			// another request (shutdown noise otherwise).
			return 0, ctx.Err()
		}
	}
	if rangedTotal >= segmentThreshold {
		debugf("Segmented download for %s: %d bytes in up to %d segments",
			fileName, rangedTotal, d.segmentsPerFile())
		if fileExistsWithSize(task.TargetDir, fileName, rangedTotal) {
			if prog != nil {
				prog.Update(fileName, rangedTotal, rangedTotal)
			}
		} else {
			// Serialized: at most one segmented download in flight
			// (see segmentedSem). The exists-check above and the
			// checksum below stay outside the gate — no connection
			// involved. Queued files wait on the parent ctx, not the
			// watchdog: queueing is not data silence, but Ctrl-C
			// must still abort the wait. The watchdog arms only
			// AFTER the gate is acquired — arming on entry would
			// doom any file queued longer than the idle limit
			// (its timer would already be dead at first byte).
			select {
			case d.segmentedSem <- struct{}{}:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
			w := newIdleWatchdog(ctx, d.idleTimeout, fileName)
			_, err := d.downloadSegmented(ctx, task.URL, fileName, rangedTotal, task.TargetDir, prog, w)
			w.stop()
			<-d.segmentedSem
			if err != nil {
				return 0, err
			}
			if prog != nil {
				prog.Update(fileName, rangedTotal, rangedTotal)
			}
		}
		if err := VerifyChecksum(task.TargetDir, fileName, task.OracleChecksum); err != nil {
			return 0, err
		}
		return rangedTotal, nil
	}

	if maxSegments > 1 {
		debugf("Single-stream download for %s (probe total %d)", fileName, rangedTotal)
	}
	// Idle watchdog for the body read below (never a total deadline:
	// slow large files must survive, matching requests' read timeout).
	w := newIdleWatchdog(ctx, d.idleTimeout, fileName)
	defer w.stop()
	// The body read below runs under the watchdog context so stalls
	// abort the transport (a parent-only context would leave Read
	// blocked forever with no total deadline set).
	resp, err := d.client.authenticatedGet(w.ctx, task.URL, nil)
	if err != nil {
		if w.ctx.Err() != nil {
			return 0, w.loopErr()
		}
		return 0, err
	}
	size := contentLength(resp)
	if fileExistsWithSize(task.TargetDir, fileName, size) {
		resp.Body.Close()
		if prog != nil {
			prog.Update(fileName, size, size)
		}
	} else {
		var err error
		size, err = d.downloadSingleStream(ctx, task.URL, filepath.Join(task.TargetDir, fileName), fileName, prog, resp, w)
		resp.Body.Close()
		if err != nil {
			return 0, err
		}
	}
	if err := VerifyChecksum(task.TargetDir, fileName, task.OracleChecksum); err != nil {
		return 0, err
	}
	return size, nil
}

// downloadTask mirrors __download_task: one file with per-file error
// isolation — checksum mismatches and other failures are logged and
// contribute 0 instead of aborting the batch. Cancellation propagates.
func (d *Downloader) downloadTask(ctx context.Context, task DownloadTask, prog Progress, dryRun bool) (int64, error) {
	label := task.displayOr(task.URL)
	checksum := task.OracleChecksum
	// A checksum of "" is fetched from Oracle inside the task, like the
	// Python None path. baseURL is threaded from the batch entry point.
	if task.OracleChecksum == "" && !dryRun {
		fetched, err := d.ObtainChecksum(ctx, task.checksumBaseURL(), task.URL)
		if err != nil {
			if prog != nil {
				prog.CloseFile(extractFileNameFromURL(task.URL))
			}
			infof("Failed to download %s: %s", label, err)
			return 0, nil
		}
		checksum = fetched
	}
	downloaded, err := d.DownloadLink(ctx, DownloadTask{
		URL:            task.URL,
		OracleChecksum: checksum,
		TargetDir:      task.TargetDir,
		KnownSize:      task.KnownSize,
		DisplayName:    task.DisplayName,
	}, prog, dryRun, d.segmentsPerFile(), label)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if prog != nil {
			prog.CloseFile(extractFileNameFromURL(task.URL))
		}
		if errors.Is(err, ErrChecksumMismatch) {
			infof("%s checksum does not match Oracle's checksum. Please remove it manually and download it again.", label)
		} else {
			infof("Failed to download %s: %s", label, err)
		}
		return 0, nil
	}
	if !dryRun {
		infof("Downloaded %s (%.2f MB)", label, float64(downloaded)/1024/1024)
	}
	return downloaded, nil
}

// RunDownloadTasks mirrors __run_download_tasks: parallel downloads over
// a bounded errgroup; failed files contribute 0 without aborting the
// rest; ctx cancellation aborts the batch (CLI maps it to exit 130).
func (d *Downloader) RunDownloadTasks(ctx context.Context, tasks []DownloadTask, prog Progress, dryRun bool) (int64, error) {
	if prog != nil {
		prog.Reset()
	}
	var total atomic.Int64
	grp, gctx := errgroup.WithContext(ctx)
	grp.SetLimit(max(1, d.maxWorkers))
	for _, task := range tasks {
		grp.Go(func() error {
			n, err := d.downloadTask(gctx, task, prog, dryRun)
			total.Add(n)
			return err
		})
	}
	serr := grp.Wait()
	if prog != nil {
		prog.CloseAll()
	}
	if serr != nil {
		return total.Load(), serr
	}
	return total.Load(), nil
}

// RunDownloadSequential mirrors the max_workers<=1 paths: same order,
// abort on first network error; checksum mismatches are logged with 0
// contribution like the parallel runner.
func (d *Downloader) RunDownloadSequential(ctx context.Context, tasks []DownloadTask, prog Progress, dryRun bool) (int64, error) {
	if prog != nil {
		prog.Reset()
	}
	var total int64
	defer func() {
		if prog != nil {
			prog.CloseAll()
		}
	}()
	for _, task := range tasks {
		label := task.displayOr(task.URL)
		checksum := task.OracleChecksum
		if checksum == "" && !dryRun {
			fetched, err := d.ObtainChecksum(ctx, task.checksumBaseURL(), task.URL)
			if err != nil {
				return total, err
			}
			checksum = fetched
		}
		inner := DownloadTask{
			URL:            task.URL,
			OracleChecksum: checksum,
			TargetDir:      task.TargetDir,
			KnownSize:      task.KnownSize,
			DisplayName:    task.DisplayName,
		}
		n, err := d.DownloadLink(ctx, inner, prog, dryRun, d.segmentsPerFile(), label)
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return total, ctx.Err()
			}
			if prog != nil {
				// One key only: bars are registered under the file
				// name, not the display label.
				prog.CloseFile(extractFileNameFromURL(task.URL))
			}
			if errors.Is(err, ErrChecksumMismatch) {
				infof("%s checksum does not match Oracle's checksum. Please remove it manually and download it again.", label)
				continue
			}
			return total, err
		}
		total += n
		if !dryRun {
			infof("Downloaded %s (%.2f MB)", label, float64(n)/1024/1024)
		}
	}
	return total, nil
}
