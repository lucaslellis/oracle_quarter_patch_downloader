// Package downloader implements the Oracle patch download engine.
// Go port of oraclepatchdownloader.py (incremental).
package downloader

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Download tuning constants, mirroring oraclepatchdownloader.py.
const (
	// userAgent is mandatory: it is the only way to escape Oracle's
	// JavaScript check.
	userAgent = "Wget/1.20.3"

	// chunkSize is the streaming I/O chunk (2 MB).
	chunkSize = 2 * 1024 * 1024

	// requestTimeout bounds any single HTTP request.
	requestTimeout = 30 * time.Second

	// descFileName is written per quarter_patches/<version>/<platform>/ dir.
	descFileName = "description.txt"

	// segmentThreshold: files at or above this size download in
	// parallel Range segments (when the server honors them).
	segmentThreshold = 100 * 1024 * 1024 // 100 MB

	// maxSegmentsPerFile bounds Range segments per file, so total
	// concurrent connections stay within maxWorkers*maxSegmentsPerFile.
	maxSegmentsPerFile = 4

	// segmentRetries: how often a failed Range segment is retried.
	segmentRetries = 3
)

// dbFamilyReleaseNames is the set of RELEASE component names covered by
// recommended-patches mode. Any other product (WebLogic, Java, Tuxedo,
// ...) must be downloaded via CSV list mode (-f patches.csv).
var dbFamilyReleaseNames = map[string]struct{}{
	"Oracle Database":                  {},
	"RAC One Node":                     {},
	"Oracle Clusterware":               {},
	"Oracle Real Application Clusters": {},
	"Oracle Database Client":           {},
	"Oracle Database Vault":            {},
	"Advanced Networking Option":       {},
	"Advanced Security":                {},
	"Partitioning":                     {},
	"OLAP":                             {},
	"Label Security":                   {},
	"Connection Manager":               {},
	"Oracle Exadata Storage Server":    {},
}

var (
	oracleURLPrefix = regexp.MustCompile(`https://[^.]+\.oracle\.com/([A-Za-z0-9-_]+/)*`)
	// NOTE: `.+` (not `.*`) is verbatim from the Python side: a trailing
	// bare "?" with nothing after it is kept, e.g. "file.zip?" stays.
	urlQuerySuffix = regexp.MustCompile(`\?.+$`)
	contentRangeRe = regexp.MustCompile(`bytes\s+\d+-\d+/(\d+)`)
	normalizeRe    = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)
	trailingUnder  = regexp.MustCompile(`_$`)
	leadingUnder   = regexp.MustCompile(`^_`)
)

// extractFileNameFromURL mirrors
// OraclePatchDownloader.__extract_file_name_from_url.
func extractFileNameFromURL(url string) string {
	name := oracleURLPrefix.ReplaceAllString(url, "")
	return urlQuerySuffix.ReplaceAllString(name, "")
}

// parseTotalFromContentRange mirrors
// OraclePatchDownloader.__parse_total_from_content_range: the total size
// from a Content-Range header value, or 0 when absent/unparseable (the
// caller then falls back to a single-stream download).
func parseTotalFromContentRange(contentRange string) int64 {
	m := contentRangeRe.FindStringSubmatch(contentRange)
	if m == nil {
		return 0
	}
	var total int64
	if _, err := fmt.Sscanf(m[1], "%d", &total); err != nil {
		return 0
	}
	return total
}

// byteRange is one inclusive [start, end] Range segment.
type byteRange struct {
	start, end int64
}

// splitRanges mirrors OraclePatchDownloader.__split_ranges: it splits
// totalSize bytes into numSegments (start, end) ranges, dealing the
// remainder one byte each to the leading segments. Callers must clamp
// like the Python side does: max(1, min(segmentsPerFile, totalSize)).
func splitRanges(totalSize int64, numSegments int) []byteRange {
	ranges := make([]byteRange, 0, numSegments)
	base := totalSize / int64(numSegments)
	remainder := totalSize % int64(numSegments)
	start := int64(0)
	for i := 0; i < numSegments; i++ {
		end := start + base - 1
		if int64(i) < remainder {
			end++
		}
		ranges = append(ranges, byteRange{start: start, end: end})
		start = end + 1
	}
	return ranges
}

// checkContainedPath reports an error when name would resolve outside
// dir. The verbatim filename extractor strips only the
// `https://*.oracle.com/` prefix, so any other URL keeps its
// scheme/host slashes in the name (a documented Python-parity quirk
// that the httptest-based tests rely on). filepath.Join then cleans
// `..` segments, so a link like `https://host/../../etc/x.zip` would
// write outside the target dir.
//
// The check is deliberately on the RESOLVED path rather than on the
// presence of a slash: a nested-but-contained name is legitimate, so
// only genuine escapes are refused.
func checkContainedPath(dir, name string) error {
	if name == "" {
		return errors.New("empty file name")
	}
	if filepath.IsAbs(name) {
		return fmt.Errorf("absolute file name %q", name)
	}
	cleanDir := filepath.Clean(dir)
	resolved := filepath.Clean(filepath.Join(cleanDir, name))
	if resolved == cleanDir {
		return fmt.Errorf("file name %q resolves to the target directory itself", name)
	}
	return containmentError(cleanDir, resolved, name)
}

// checkSubdir reports an error when joining subdir onto dir would
// resolve outside dir. This is the directory-side counterpart of
// checkContainedPath, and it matters because the CSV `group` column
// reaches filepath.Join unsanitized: with group="../../etc" the
// resolved directory is already outside target_dir, and a
// checkContainedPath call pointed at THAT directory would happily
// approve a harmless file name. Guarding only the file name therefore
// leaves the directory itself unchecked.
//
// An empty subdir is allowed: it means "the target dir itself", which
// is a legitimate destination and is the one case where the resolved
// path equals dir.
func checkSubdir(dir, subdir string) error {
	if strings.TrimSpace(subdir) == "" {
		return nil
	}
	if filepath.IsAbs(subdir) {
		return fmt.Errorf("subdirectory %q is an absolute path", subdir)
	}
	cleanDir := filepath.Clean(dir)
	resolved := filepath.Clean(filepath.Join(cleanDir, subdir))
	if resolved == cleanDir {
		// Only reachable when subdir is a no-op such as "x/..";
		// that is the target dir itself, which checkSubdir allows.
		return nil
	}
	return containmentError(cleanDir, resolved, subdir)
}

// containmentError returns the escape error for a resolved path that
// sits outside root, or nil when it is contained. Shared by
// checkContainedPath and checkSubdir so the "is this an escape?"
// decision exists in exactly one place.
func containmentError(root, resolved, name string) error {
	// filepath.Rel errors when the two paths cannot be related at all
	// (different volumes), which is itself an escape.
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return fmt.Errorf("path %q escapes the target directory", name)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("path %q escapes the target directory", name)
	}
	return nil
}

// normalizeDirectoryName mirrors
// OraclePatchDownloader.__normalize_directory_name.
func normalizeDirectoryName(orig string) string {
	normalized := normalizeRe.ReplaceAllString(orig, "_")
	normalized = trailingUnder.ReplaceAllString(normalized, "")
	return leadingUnder.ReplaceAllString(normalized, "")
}

// compileIgnoredExpressions compiles user-supplied ignore regexes,
// mirroring the fail-fast config validation in main(): a bad pattern is
// an error naming the pattern. NOTE: Go uses RE2, so PCRE-only
// constructs (backreferences, lookahead/lookbehind) are rejected here
// even though Python's `re` would accept them.
func compileIgnoredExpressions(patterns []string) ([]*regexp.Regexp, error) {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("bad regex %q: %w", p, err)
		}
		compiled = append(compiled, re)
	}
	return compiled, nil
}

// isExpressionIgnored mirrors
// OraclePatchDownloader.__is_expression_ignored: true when any pattern
// matches anywhere in expression (re.search semantics).
func isExpressionIgnored(compiled []*regexp.Regexp, expression string) bool {
	for _, re := range compiled {
		if re.MatchString(expression) {
			return true
		}
	}
	return false
}
