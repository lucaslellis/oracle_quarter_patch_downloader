package downloader

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestExtractFileNameFromURL(t *testing.T) {
	// Vectors verified against the Python implementation (see probe).
	cases := []struct{ url, want string }{
		{"https://updates.oracle.com/download/em_catalog.zip", "em_catalog.zip"},
		{"https://updates.oracle.com/Orion/Services/download?aru=12345", "download"},
		{"https://edelivery.oracle.com/abc123/patch_19c.zip?aru=99", "patch_19c.zip"},
		{"plainname.zip", "plainname.zip"},
		// Verbatim quirk: `[?].+$` needs a char after "?", so a bare
		// trailing "?" is kept.
		{"https://updates.oracle.com/download/file.zip?", "file.zip?"},
	}
	for _, c := range cases {
		if got := extractFileNameFromURL(c.url); got != c.want {
			t.Errorf("extractFileNameFromURL(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

func TestParseTotalFromContentRange(t *testing.T) {
	cases := []struct {
		header string
		want   int64
	}{
		{"bytes 0-0/123456789", 123456789},
		{"bytes 100-199/500", 500},
		{"", 0},
		{"bytes 0-0", 0},
		{"bytes */123", 0},
		{"nonsense", 0},
	}
	for _, c := range cases {
		if got := parseTotalFromContentRange(c.header); got != c.want {
			t.Errorf("parseTotalFromContentRange(%q) = %d, want %d", c.header, got, c.want)
		}
	}
}

func TestSplitRanges(t *testing.T) {
	cases := []struct {
		total int64
		n     int
		want  []byteRange
	}{
		{10, 3, []byteRange{{0, 3}, {4, 6}, {7, 9}}},
		{100, 4, []byteRange{{0, 24}, {25, 49}, {50, 74}, {75, 99}}},
		{7, 4, []byteRange{{0, 1}, {2, 3}, {4, 5}, {6, 6}}},
		{4, 4, []byteRange{{0, 0}, {1, 1}, {2, 2}, {3, 3}}},
	}
	for _, c := range cases {
		got := splitRanges(c.total, c.n)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("splitRanges(%d, %d) = %v, want %v", c.total, c.n, got, c.want)
		}
		// Contiguity + full coverage invariant.
		var covered int64
		for i, r := range got {
			if i > 0 && r.start != got[i-1].end+1 {
				t.Errorf("splitRanges(%d, %d): gap at segment %d: %v", c.total, c.n, i, got)
			}
			covered += r.end - r.start + 1
		}
		if covered != c.total {
			t.Errorf("splitRanges(%d, %d) covers %d bytes, want %d", c.total, c.n, covered, c.total)
		}
	}
}

// TestCheckContainedPath pins the exact escape boundary.
//
// The subtlety that makes this easy to get wrong: filepath.Join cleans a
// ".." ONLY when a preceding path component absorbs it, so the depth
// matters. "x/../f.zip" collapses back into the directory and is
// contained; "../../f.zip" has nothing to absorb the first ".." and
// escapes. A test that used a single "../escape.zip" to represent "an
// escape" would pass for the wrong reason (it resolves exactly to the
// target dir, which checkContainedPath rejects separately) and would
// stop proving anything if the case were ever trimmed.
func TestCheckContainedPath(t *testing.T) {
	dir := t.TempDir()

	// CONTAINED: must return nil. Nested names are legitimate because
	// the verbatim extractor keeps slashes for non-Oracle URLs.
	contained := []struct{ name, why string }{
		{"f.zip", "plain name"},
		{"sub/dir/f.zip", "nested but inside"},
		{"./f.zip", "leading ./ is cleaned"},
		{"a/b/../c.zip", "a '..' absorbed by the preceding 'b'"},
		{"x/../f.zip", "single '..' with a component to absorb it"},
	}
	for _, tc := range contained {
		if err := checkContainedPath(dir, tc.name); err != nil {
			t.Errorf("checkContainedPath(%q) = %v, want nil (%s)", tc.name, err, tc.why)
		}
	}

	// ESCAPES: must return an error.
	escapes := []struct{ name, why string }{
		{"../../etc/passwd", "two '..' with nothing left to absorb them"},
		{"../../escape.zip", "two '..' with nothing left to absorb them"},
		{"a/../../escape.zip", "'..' consumed 'a', second one escapes"},
		{"sub/../../../../../etc/passwd", "deep traversal"},
		{"..", "resolves to the parent of the target dir"},
		{"", "empty name"},
		{string(os.PathSeparator) + "abs.zip", "absolute path"},
		{"../escape.zip", "resolves exactly to the target dir itself, not a child"},
	}
	for _, tc := range escapes {
		if err := checkContainedPath(dir, tc.name); err == nil {
			t.Errorf("checkContainedPath(%q) = nil, want error (%s)", tc.name, tc.why)
		}
	}
}

// TestCheckSubdir covers the directory side of containment: the CSV
// `group` column and the catalog `version` string both reach
// filepath.Join unsanitized, so a name-only guard would validate a
// harmless file name against an already-escaped directory and pass.
func TestCheckSubdir(t *testing.T) {
	dir := t.TempDir()

	// An empty subdir means "the target dir itself" and is legal.
	for _, ok := range []string{
		"",
		"   ",
		"CriticalPatches/OPatch",
		"ok/sub",
		"a/../b", // '..' absorbed by 'a': stays inside
	} {
		if err := checkSubdir(dir, ok); err != nil {
			t.Errorf("checkSubdir(%q) = %v, want nil", ok, err)
		}
	}

	for _, bad := range []string{
		"..",
		"../escape",
		"../../etc",
		"a/../../etc",
		string(os.PathSeparator) + "abs",
	} {
		if err := checkSubdir(dir, bad); err == nil {
			t.Errorf("checkSubdir(%q) = nil, want error", bad)
		}
	}
}

// TestCheckSubdirDetectsRealEscape is the regression that matters: with
// "../../etc" the resolved directory really is outside the target, and a
// name-only guard pointed at that directory would wrongly approve it.
func TestCheckSubdirDetectsRealEscape(t *testing.T) {
	dir := t.TempDir()
	escaped := filepath.Join(dir, "../../etc")
	if err := checkSubdir(dir, "../../etc"); err == nil {
		t.Fatalf("checkSubdir allowed an escape to %q", escaped)
	}
	// The escaped path must not be reachable through the name guard
	// either: this is the exact hole the subdir check closes.
	if err := containmentError(dir, escaped, "../../etc"); err == nil {
		t.Error("containmentError allowed a path outside the root")
	}
}

func TestNormalizeDirectoryName(t *testing.T) {
	// Vectors verified against the Python implementation (see probe).
	cases := []struct{ in, want string }{
		{"Linux x86-64", "Linux_x86-64"},
		{"Oracle Solaris on SPARC (64-bit)", "Oracle_Solaris_on_SPARC_64-bit"},
		{"  HP-UX Itanium  ", "HP-UX_Itanium"},
		{"A_B", "A_B"},
		{"_lead", "lead"},
		{"trail_", "trail"},
		{"19.26.0.0.0", "19.26.0.0.0"},
		{"", ""},
	}
	for _, c := range cases {
		if got := normalizeDirectoryName(c.in); got != c.want {
			t.Errorf("normalizeDirectoryName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestIsExpressionIgnored(t *testing.T) {
	compiled, err := compileIgnoredExpressions([]string{`19\.2[0-9]`, `OLAP|Partitioning`})
	if err != nil {
		t.Fatalf("compileIgnoredExpressions: %v", err)
	}
	cases := []struct {
		expr string
		want bool
	}{
		{"19.26.0.0.0", true},       // re.search: substring match
		{"Needs OLAP option", true}, // alternation
		{"21.3.0.0.0", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isExpressionIgnored(compiled, c.expr); got != c.want {
			t.Errorf("isExpressionIgnored(%q) = %v, want %v", c.expr, got, c.want)
		}
	}
}

func TestCompileIgnoredExpressionsBadRegex(t *testing.T) {
	// Fail-fast, mirroring the Python config validation.
	if _, err := compileIgnoredExpressions([]string{`19\.2[0-9]`, `([unclosed`}); err == nil {
		t.Error("expected error for bad pattern, got nil")
	}
	// PCRE-only constructs are rejected under RE2: surfaced here at
	// config time, not mid-download.
	if _, err := compileIgnoredExpressions([]string{`(a)\1`}); err == nil {
		t.Error("expected error for backreference pattern, got nil")
	}
}
