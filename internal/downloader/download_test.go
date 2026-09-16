package downloader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recProgress is a thread-safe recording Progress for tests.
type recProgress struct {
	mu      sync.Mutex
	updates [][3]any // file, size, downloaded
	closed  []string
	all     int
	resets  int
}

func (r *recProgress) Update(file string, size, downloaded int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, [3]any{file, size, downloaded})
}

func (r *recProgress) CloseFile(file string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = append(r.closed, file)
}

func (r *recProgress) CloseAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.all++
}

func (r *recProgress) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resets++
}

func (r *recProgress) last() (string, int64, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u := r.updates[len(r.updates)-1]
	return u[0].(string), u[1].(int64), u[2].(int64)
}

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// stageTaskFile returns the on-disk path for a test URL and ensures its
// parent exists. httptest URLs are not Oracle-shaped, so the verbatim
// filename extractor keeps scheme/host slashes in the name (real Oracle
// URLs always reduce to bare names, as covered in util_test.go); the
// engine logic under test is unaffected.
func stageTaskFile(t *testing.T, dir, url string) string {
	t.Helper()
	p := filepath.Join(dir, extractFileNameFromURL(url))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func testDownloader(dir string, workers int) *Downloader {
	return New("u", "p", nil, dir, workers)
}

// staticServer serves content with optional Range support and a request log.
type staticServer struct {
	content    []byte
	rangeOK    bool
	failCounts map[string]int // exact Range header value → 500s remaining
	mu         sync.Mutex
	rangesSeen []string
	gets       atomic.Int64
	slow       time.Duration // per-write delay, for cancel tests
}

func (s *staticServer) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		s.gets.Add(1)
		rh := r.Header.Get("Range")
		s.mu.Lock()
		s.rangesSeen = append(s.rangesSeen, rh)
		remaining := s.failCounts[rh]
		if remaining > 0 {
			s.failCounts[rh] = remaining - 1
			s.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		if s.slow > 0 {
			w.Header().Set("Content-Length", fmt.Sprint(len(s.content)))
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			for i := 0; i < len(s.content); i += 1024 {
				end := min(i+1024, len(s.content))
				if _, err := w.Write(s.content[i:end]); err != nil {
					return
				}
				if fl != nil {
					fl.Flush()
				}
				time.Sleep(s.slow)
			}
			return
		}
		if rh != "" && !s.rangeOK {
			// Ignores Range: full 200 like a non-supporting server.
			w.Header().Set("Content-Length", fmt.Sprint(len(s.content)))
			_, _ = w.Write(s.content)
			return
		}
		http.ServeContent(w, r, "f.zip", time.Now(), bytes.NewReader(s.content))
	}
}

func TestDownloadSingleStream(t *testing.T) {
	content := bytes.Repeat([]byte("abcdef0123456789"), 65536) // 1MB
	srv := &staticServer{content: content, rangeOK: true}
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	rec := &recProgress{}
	url := ts.URL + "/download/patch.zip?aru=1"
	final := stageTaskFile(t, dir, url)
	task := DownloadTask{URL: url, OracleChecksum: shaOf(content), TargetDir: dir}
	n, err := d.DownloadLink(context.Background(), task, rec, false, 1, "")
	if err != nil {
		t.Fatalf("DownloadLink: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("n = %d, want %d", n, len(content))
	}
	got, _ := os.ReadFile(final)
	if !bytes.Equal(got, content) {
		t.Error("file content mismatch")
	}
	file, size, done := rec.last()
	if file != extractFileNameFromURL(url) || size != int64(len(content)) || done != int64(len(content)) {
		t.Errorf("final progress = (%q,%d,%d)", file, size, done)
	}
}

func TestDownloadSkipExisting(t *testing.T) {
	content := []byte("0123456789abcdef")
	srv := &staticServer{content: content}
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	dir := t.TempDir()
	url := ts.URL + "/download/f.zip"
	final := stageTaskFile(t, dir, url)
	// Same size, different bytes: must be kept (size match wins).
	if err := os.WriteFile(final, []byte("XXXXXXXXXXXXXXXX"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := testDownloader(dir, 1)
	rec := &recProgress{}
	task := DownloadTask{URL: url, OracleChecksum: "", TargetDir: dir}
	n, err := d.DownloadLink(context.Background(), task, rec, false, 1, "")
	if err != nil {
		t.Fatalf("DownloadLink: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("n = %d, want %d", n, len(content))
	}
	kept, _ := os.ReadFile(final)
	if string(kept) != "XXXXXXXXXXXXXXXX" {
		t.Error("existing file should be kept on size match")
	}
	if srv.gets.Load() != 1 {
		t.Errorf("gets = %d, want 1 (size check still GETs once)", srv.gets.Load())
	}
}

func TestChecksumMismatchKeepsFile(t *testing.T) {
	content := []byte("real-bytes")
	srv := &staticServer{content: content}
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	url := ts.URL + "/download/f.zip"
	final := stageTaskFile(t, dir, url)
	_, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, OracleChecksum: shaOf([]byte("other")), TargetDir: dir,
	}, nil, false, 1, "")
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("want ErrChecksumMismatch, got %v", err)
	}
	if _, err := os.Stat(final); err != nil {
		t.Error("mismatched file must be kept at its final name")
	}
	if _, err := os.Stat(final + ".part"); !os.IsNotExist(err) {
		t.Error("no .part should remain for single-stream")
	}
}

func TestSegmentedDownload(t *testing.T) {
	if testing.Short() {
		t.Skip("100MB segmented assembly skipped in -short")
	}
	size := int64(segmentThreshold) // exactly at the threshold: segmented
	content := make([]byte, size)   // zeros; ~100MB RAM, localhost-fast
	srv := &staticServer{content: content, rangeOK: true}
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 4)
	rec := &recProgress{}
	url := ts.URL + "/download/big.zip"
	final := stageTaskFile(t, dir, url)
	n, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, OracleChecksum: shaOf(content), TargetDir: dir,
	}, rec, false, 4, "")
	if err != nil {
		t.Fatalf("DownloadLink: %v", err)
	}
	if n != size {
		t.Errorf("n = %d, want %d", n, size)
	}
	st, err := os.Stat(final)
	if err != nil || st.Size() != size {
		t.Errorf("final file: %v size=%d", err, st.Size())
	}
	if _, err := os.Stat(final + ".part"); !os.IsNotExist(err) {
		t.Error(".part must be renamed away on success")
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	probe := false
	segRanges := map[string]bool{}
	for _, rh := range srv.rangesSeen {
		if rh == "bytes=0-0" {
			probe = true
		} else if rh != "" {
			segRanges[rh] = true
		}
	}
	if !probe {
		t.Error("no Range probe seen")
	}
	if len(segRanges) != 4 {
		t.Errorf("segment ranges = %v, want 4 distinct", segRanges)
	}
}

func TestProbeFallbackSingleStream(t *testing.T) {
	content := bytes.Repeat([]byte("x"), 1<<20)
	srv := &staticServer{content: content, rangeOK: false}
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 4)
	url := ts.URL + "/download/f.zip"
	final := stageTaskFile(t, dir, url)
	n, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, OracleChecksum: shaOf(content), TargetDir: dir,
	}, nil, false, 4, "")
	if err != nil {
		t.Fatalf("DownloadLink: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("n = %d, want %d", n, len(content))
	}
	got, _ := os.ReadFile(final)
	if !bytes.Equal(got, content) {
		t.Error("fallback content mismatch")
	}
}

func TestMidDownloadFallback(t *testing.T) {
	// Probe 206s, but every segment GET answers 200 → each segment raises
	// fallback and the file completes single-stream.
	var mu sync.Mutex
	probed := false
	content := bytes.Repeat([]byte("y"), 1<<20)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Range") == "bytes=0-0" && !probed {
			probed = true
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", segmentThreshold))
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 4)
	url := ts.URL + "/download/f.zip"
	final := stageTaskFile(t, dir, url)
	n, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, OracleChecksum: shaOf(content), TargetDir: dir,
	}, nil, false, 4, "")
	if err != nil {
		t.Fatalf("DownloadLink: %v", err)
	}
	if n != int64(segmentThreshold) {
		t.Errorf("n = %d, want probe total %d", n, segmentThreshold)
	}
	got, _ := os.ReadFile(final)
	if !bytes.Equal(got, content) {
		t.Error("fallback content mismatch")
	}
}

func TestSegmentRetryThenSuccess(t *testing.T) {
	if testing.Short() {
		t.Skip("100MB retry test skipped in -short")
	}
	size := int64(segmentThreshold)
	content := make([]byte, size)
	srv := &staticServer{content: content, rangeOK: true, failCounts: map[string]int{}}
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	// Fail one segment range twice with 500s; discover its header below
	// via a dry probe of splitRanges math: first segment is bytes=0-N.
	ranges := splitRanges(size, 4)
	first := fmt.Sprintf("bytes=%d-%d", ranges[0].start, ranges[0].end)
	srv.failCounts[first] = 2

	dir := t.TempDir()
	d := testDownloader(dir, 4)
	url := ts.URL + "/download/f.zip"
	stageTaskFile(t, dir, url)
	n, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, OracleChecksum: shaOf(content), TargetDir: dir,
	}, nil, false, 4, "")
	if err != nil {
		t.Fatalf("DownloadLink after retries: %v", err)
	}
	if n != size {
		t.Errorf("n = %d, want %d", n, size)
	}
}

func TestCancelKeepsPart(t *testing.T) {
	content := bytes.Repeat([]byte("z"), 1<<20)
	srv := &staticServer{content: content, slow: 2 * time.Millisecond}
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	url := ts.URL + "/download/f.zip"
	final := stageTaskFile(t, dir, url)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := d.DownloadLink(ctx, DownloadTask{URL: url, TargetDir: dir}, nil, false, 1, "")
		done <- err
	}()
	// Wait for the download to actually start flowing (1MB at 2ms/KB
	// takes ~2s; cancelling blind risks racing startup).
	deadline := time.Now().Add(10 * time.Second)
	for srv.gets.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not abort the download")
	}
	if _, err := os.Stat(final); err != nil {
		t.Error("cancelled single-stream must keep the partial file for resume")
	}
	// Cancellation is sticky: done received context.Canceled.
}

func TestDryRun(t *testing.T) {
	content := []byte("hello-dry-run")
	srv := &staticServer{content: content}
	ts := httptest.NewServer(srv.handler(t))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	url := ts.URL + "/download/f.zip"
	final := stageTaskFile(t, dir, url)
	n, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, TargetDir: dir, DisplayName: "My Patch - f.zip",
	}, nil, true, 4, "")
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("n = %d, want %d", n, len(content))
	}
	if _, err := os.Stat(final); !os.IsNotExist(err) {
		t.Error("dry run must not write files")
	}
}

func TestObtainChecksum(t *testing.T) {
	hexStr := strings.Repeat("ab12", 16) // 64 hex chars
	mux := http.NewServeMux()
	mux.HandleFunc("/Orion/ViewDigest/get_form", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("aru") != "123" {
			t.Errorf("aru = %q", r.URL.Query().Get("aru"))
		}
		fmt.Fprintf(w, "<html>SHA-256: %s</html>", hexStr)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := testDownloader(t.TempDir(), 1)
	got, err := d.ObtainChecksum(context.Background(), ts.URL, ts.URL+"/download/f.zip?aru=123")
	if err != nil {
		t.Fatalf("ObtainChecksum: %v", err)
	}
	if got != strings.ToUpper(hexStr) {
		t.Errorf("got %q", got)
	}
	got, err = d.ObtainChecksum(context.Background(), ts.URL, ts.URL+"/download/em_catalog.zip")
	if err != nil || got != "" {
		t.Errorf("non-aru URL: got %q, %v", got, err)
	}
}

func TestBatchIsolation(t *testing.T) {
	good := []byte("good-bytes")
	mux := http.NewServeMux()
	serve := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(good)))
		_, _ = w.Write(good)
	}
	mux.HandleFunc("/a.zip", serve)
	mux.HandleFunc("/c.zip", serve)
	mux.HandleFunc("/b.zip", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 4)
	rec := &recProgress{}
	mkTask := func(path, sum, label string) DownloadTask {
		url := ts.URL + path
		stageTaskFile(t, dir, url)
		return DownloadTask{URL: url, OracleChecksum: sum, TargetDir: dir, DisplayName: label}
	}
	tasks := []DownloadTask{
		mkTask("/a.zip", shaOf(good), "a.zip"),
		mkTask("/b.zip", shaOf([]byte("wrong")), "b.zip"),
		mkTask("/c.zip", shaOf([]byte("wrong")), "c.zip"),
	}
	total, err := d.RunDownloadTasks(context.Background(), tasks, rec, false)
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if total != int64(len(good)) {
		t.Errorf("total = %d, want %d (only the good file)", total, len(good))
	}
	if rec.resets != 1 || rec.all != 1 {
		t.Errorf("resets=%d closeAll=%d, want 1/1", rec.resets, rec.all)
	}
	if len(rec.closed) != 2 {
		t.Errorf("closeFile calls = %d, want 2 (bad + mismatch)", len(rec.closed))
	}
}

func TestSequentialAbortVsParallelIsolation(t *testing.T) {
	good := []byte("good-bytes")
	mux := http.NewServeMux()
	mux.HandleFunc("/a.zip", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(good)))
		_, _ = w.Write(good)
	})
	mux.HandleFunc("/c.zip", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(good)))
		_, _ = w.Write(good)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Dead server: connection refused = true network error (a bare 500
	// with a body would surface as checksum mismatch instead).
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	mkTasks := func(dir string) []DownloadTask {
		mk := func(path string) DownloadTask {
			url := ts.URL + path
			stageTaskFile(t, dir, url)
			return DownloadTask{URL: url, OracleChecksum: shaOf(good), TargetDir: dir}
		}
		dead := deadURL + "/b.zip"
		stageTaskFile(t, dir, dead)
		return []DownloadTask{
			mk("/a.zip"),
			{URL: dead, OracleChecksum: shaOf(good), TargetDir: dir},
			mk("/c.zip"),
		}
	}
	// Sequential aborts on the network error: only the first file counts.
	dSeq := testDownloader(t.TempDir(), 1)
	total, err := dSeq.RunDownloadSequential(context.Background(), mkTasks(dSeq.targetDir), &recProgress{}, false)
	if err == nil {
		t.Fatal("sequential: expected network error, got nil")
	}
	if total != int64(len(good)) {
		t.Errorf("sequential total = %d, want %d", total, len(good))
	}
	// Parallel isolates it: the other two files still land.
	dPar := testDownloader(t.TempDir(), 4)
	total, err = dPar.RunDownloadTasks(context.Background(), mkTasks(dPar.targetDir), &recProgress{}, false)
	if err != nil {
		t.Fatalf("parallel: %v", err)
	}
	if total != 2*int64(len(good)) {
		t.Errorf("parallel total = %d, want %d", total, 2*len(good))
	}
}

func TestNoContentLength(t *testing.T) {
	content := []byte("chunked-body-no-length")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content) // no Content-Length: chunked encoding
	}))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	url := ts.URL + "/f.zip"
	stageTaskFile(t, dir, url)
	n, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, OracleChecksum: shaOf(content), TargetDir: dir,
	}, nil, false, 1, "")
	if err != nil {
		t.Fatalf("DownloadLink: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("n = %d, want bytes written %d", n, len(content))
	}
}

func TestDownloadFollowsRedirect(t *testing.T) {
	content := []byte("redirected-bytes")
	var mu sync.Mutex
	var authHeaders []string
	var userAgents []string
	mux := http.NewServeMux()
	mux.HandleFunc("/start.zip", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		userAgents = append(userAgents, r.Header.Get("User-Agent"))
		mu.Unlock()
		w.Header().Set("Location", "/real.zip")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/real.zip", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		userAgents = append(userAgents, r.Header.Get("User-Agent"))
		mu.Unlock()
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	url := ts.URL + "/start.zip"
	final := stageTaskFile(t, dir, url)
	n, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, OracleChecksum: shaOf(content), TargetDir: dir,
	}, nil, false, 1, "")
	if err != nil {
		t.Fatalf("redirected download: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("n = %d, want %d", n, len(content))
	}
	got, _ := os.ReadFile(final)
	if !bytes.Equal(got, content) {
		t.Error("redirected content mismatch")
	}
	for _, h := range authHeaders {
		if h != "" {
			t.Errorf("download sent Authorization %q, want none (cookies only)", h)
		}
	}
	for _, ua := range userAgents {
		if ua != userAgent {
			t.Errorf("User-Agent = %q, want %q", ua, userAgent)
		}
	}
}

func TestDownloadServerErrorSurfaces(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	url := ts.URL + "/broke.zip"
	stageTaskFile(t, dir, url)
	_, err := d.DownloadLink(context.Background(), DownloadTask{
		URL: url, OracleChecksum: shaOf([]byte("x")), TargetDir: dir,
	}, nil, false, 1, "")
	if err == nil {
		t.Fatal("expected error on 500, got nil")
	}
	var sup *SupportError
	if !errors.As(err, &sup) {
		t.Fatalf("want *SupportError, got %T (%v)", err, err)
	}
}

func TestIdleWatchdogTrickleSucceeds(t *testing.T) {
	// Slow but steady: 50 chunks x 20ms = ~1s total with only 20ms
	// silence between chunks. A 300ms idle limit must NOT fire even
	// though the whole download takes far longer.
	var chunks int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "50")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for i := 0; i < 50; i++ {
			chunks++
			_, _ = w.Write([]byte("x"))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	d.idleTimeout = 300 * time.Millisecond
	url := ts.URL + "/trickle.zip"
	final := stageTaskFile(t, dir, url)
	n, err := d.DownloadLink(context.Background(), DownloadTask{URL: url, TargetDir: dir}, nil, false, 1, "")
	if err != nil {
		t.Fatalf("trickle download: %v", err)
	}
	if n != 50 {
		t.Errorf("n = %d, want 50", n)
	}
	if st, _ := os.Stat(final); st.Size() != 50 {
		t.Errorf("size = %d, want 50", st.Size())
	}
}

func TestIdleWatchdogStallAborts(t *testing.T) {
	// Headers + a few bytes, then total silence: must abort at the idle
	// limit as a transient error (like requests' ReadTimeout), keeping
	// the partial for resume.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("stalled"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		// Hold the connection until the client goes away, then return
		// so ts.Close() does not hang on the leaked handler.
		<-r.Context().Done()
	}))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 1)
	d.idleTimeout = 200 * time.Millisecond
	url := ts.URL + "/stall.zip"
	final := stageTaskFile(t, dir, url)
	start := time.Now()
	_, err := d.DownloadLink(context.Background(), DownloadTask{URL: url, TargetDir: dir}, nil, false, 1, "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected idle-timeout error, got nil")
	}
	if !errors.Is(err, errIdleTimeout) {
		t.Fatalf("want errIdleTimeout, got %T (%v)", err, err)
	}
	if errors.Is(err, context.Canceled) {
		t.Errorf("stall must not report as user cancel: %v", err)
	}
	if elapsed > 10*time.Second {
		t.Errorf("aborted after %s, want ~200ms", elapsed)
	}
	if _, serr := os.Stat(final); serr != nil {
		t.Error("stalled single-stream must keep the partial for resume")
	}
}

func TestSegmentedDownloadsSerialized(t *testing.T) {
	if testing.Short() {
		t.Skip("200MB serialization test skipped in -short")
	}
	// Two threshold-size files with 2 workers (2 segments each): the
	// gate must cap in-flight SEGMENT streams at one file's worth (2),
	// never 4. Without the gate this fails.
	size := int64(segmentThreshold)
	content := make([]byte, size)
	var mu sync.Mutex
	inflight, peak := 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(content)))
			_, _ = w.Write([]byte("probe-unexpected"))
			return
		}
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", size))
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		mu.Lock()
		inflight++
		if inflight > peak {
			peak = inflight
		}
		mu.Unlock()
		// Stretch each segment so concurrent files would observably
		// overlap without the gate (ungated peak would be 4, not 2).
		time.Sleep(200 * time.Millisecond)
		http.ServeContent(w, r, "f", time.Now(), bytes.NewReader(content))
		mu.Lock()
		inflight--
		mu.Unlock()
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 2)
	mkTask := func(path string) DownloadTask {
		url := ts.URL + path
		stageTaskFile(t, dir, url)
		return DownloadTask{URL: url, OracleChecksum: shaOf(content), TargetDir: dir, KnownSize: size}
	}
	tasks := []DownloadTask{mkTask("/big1.zip"), mkTask("/big2.zip")}
	total, err := d.RunDownloadTasks(context.Background(), tasks, nil, false)
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if total != 2*size {
		t.Errorf("total = %d, want %d", total, 2*size)
	}
	mu.Lock()
	defer mu.Unlock()
	if peak != 2 {
		t.Errorf("peak segment concurrency = %d, want 2 (one file at a time)", peak)
	}
}

func TestQueuedFileWatchdogStartsAfterGate(t *testing.T) {
	if testing.Short() {
		t.Skip("200MB gate/watchdog test skipped in -short")
	}
	// Regression: the idle watchdog must arm when the download starts,
	// not when DownloadLink is entered. File 2 queues behind file 1
	// longer than the idle limit; arming on entry dooms it before its
	// first byte (instant idle-timeout on gate acquire, as seen live).
	size := int64(segmentThreshold)
	content := make([]byte, size)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		rh := r.Header.Get("Range")
		if rh == "bytes=0-0" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", size))
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(rh, "bytes=%d-%d", &start, &end); err != nil {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		fl, _ := w.(http.Flusher)
		// Trickle: frequent small chunks (client touches its watchdog
		// each one) but a long total — file 1 takes ~0.8s, file 2
		// queues well past the 300ms idle limit.
		for off := start; off <= end; {
			n := min(off+256*1024-1, end) - off + 1
			if _, err := w.Write(content[off : off+n]); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			off += n
			time.Sleep(2 * time.Millisecond)
		}
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 2)
	d.idleTimeout = 300 * time.Millisecond
	mkTask := func(path string) DownloadTask {
		url := ts.URL + path
		stageTaskFile(t, dir, url)
		return DownloadTask{URL: url, OracleChecksum: shaOf(content), TargetDir: dir, KnownSize: size}
	}
	total, err := d.RunDownloadTasks(context.Background(),
		[]DownloadTask{mkTask("/q1.zip"), mkTask("/q2.zip")}, nil, false)
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if total != 2*size {
		t.Errorf("total = %d, want %d (both files, watchdog armed post-gate)", total, 2*size)
	}
}

func TestPreCancelledSkipsFollowupRequest(t *testing.T) {
	// A ctx that is already done must fail fast: probe only, no second
	// GET (shutdown-noise otherwise).
	var mu sync.Mutex
	hits := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer ts.Close()

	dir := t.TempDir()
	d := testDownloader(dir, 4)
	url := ts.URL + "/c.zip"
	stageTaskFile(t, dir, url)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := d.DownloadLink(ctx, DownloadTask{URL: url, TargetDir: dir}, nil, false, 4, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Errorf("server hits = %d, want 0 (cancelled transport never dials)", hits)
	}
}
