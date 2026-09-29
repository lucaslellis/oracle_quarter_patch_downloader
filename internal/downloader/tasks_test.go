package downloader

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const searchFixture = `<?xml version="1.0"?><results>
<patch><platform id="226"/><files>
<file><name>a.zip</name><size>3</size><download_url host="https://updates.oracle.com">/Orion/Services/download/a.zip?aru=1</download_url><digest type="SHA-1">X</digest><digest type="SHA-256">AAA</digest></file>
<file><name>nosha.zip</name><size>3</size><download_url host="https://updates.oracle.com">/u</download_url><digest type="SHA-1">X</digest></file>
</files></patch>
<patch><platform id="23"/><files>
<file><name>b.zip</name><size>3</size><download_url host="https://updates.oracle.com">/u/b.zip</download_url><digest type="SHA-256">BBB</digest></file>
</files></patch>
</results>`

func TestGetPatchInfo(t *testing.T) {
	var gotBug string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBug = r.URL.Query().Get("bug")
		_, _ = w.Write([]byte(searchFixture))
	}))
	defer ts.Close()

	d := New("u", "p", nil, t.TempDir(), 1)
	infos, err := d.GetPatchInfo(context.Background(), ts.URL, "123", "226")
	if err != nil {
		t.Fatalf("GetPatchInfo: %v", err)
	}
	if gotBug != "123" {
		t.Errorf("bug query = %q", gotBug)
	}
	if len(infos) != 1 {
		t.Fatalf("infos = %+v, want 1 (platform match + SHA-256 present)", infos)
	}
	if infos[0].Name != "a.zip" || infos[0].SHA256Sum != "AAA" ||
		infos[0].DownloadURL != "https://updates.oracle.com/Orion/Services/download/a.zip?aru=1" {
		t.Errorf("unexpected info: %+v", infos[0])
	}
}

// TestDownloadPatchFilesRejectsEscapingGroup is the end-to-end
// regression for the directory-side containment gap: the CSV `group`
// column reaches filepath.Join unsanitized, so "../../etc" resolved the
// destination outside target_dir and the per-file name guard approved a
// harmless file name against an already-escaped directory. The escaping
// group must be refused BEFORE MkdirAll, contribute 0, and leave the
// batch usable for the next (valid) line.
func TestDownloadPatchFilesRejectsEscapingGroup(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(searchFixture))
	}))
	defer ts.Close()

	// The target dir is a SUBDIRECTORY of the temp root, and the escape
	// group is sized to land back inside that temp root. This matters:
	// if the guard were ever removed, "../../etc" from a bare t.TempDir()
	// would create /tmp/etc — a real directory outside anything this test
	// owns. Keeping the blast radius inside t.TempDir() makes a failing
	// mutation self-cleaning.
	root := t.TempDir()
	dir := filepath.Join(root, "work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	d := New("u", "p", nil, dir, 1)

	escapeDir := filepath.Join(root, "escape-marker")
	n, err := d.DownloadPatchFiles(context.Background(), ts.URL, "123", "226",
		"../../escape-marker", nil, false, "desc")
	if err != nil {
		t.Fatalf("an escaping group should be skipped, not error: %v", err)
	}
	if n != 0 {
		t.Errorf("n = %d, want 0", n)
	}
	if _, err := os.Stat(escapeDir); !os.IsNotExist(err) {
		t.Errorf("an escaping group must not create %q", escapeDir)
	}

	// Batch isolation: a valid group immediately afterwards still works.
	// Platform "999" matches no patch in searchFixture, so this exercises
	// the full construction path (including MkdirAll) without any network
	// request to the fixture's hard-coded updates.oracle.com host.
	if _, err := d.DownloadPatchFiles(context.Background(), ts.URL, "123", "999",
		"ok/sub", nil, false, "desc"); err != nil {
		t.Fatalf("a valid group after a rejected one must still work: %v", err)
	}
	if st, err := os.Stat(filepath.Join(dir, "ok", "sub")); err != nil || !st.IsDir() {
		t.Errorf("valid group dir not created: %v", err)
	}
}

// TestDownloadQuarterPatchesRejectsEscapingVersion covers the same hole
// on the recommended-patches path: platName is normalized but
// comp.Version is the raw catalog string, so a version containing ".."
// would resolve patchDir outside the quarter_patches tree.
func TestDownloadQuarterPatchesRejectsEscapingVersion(t *testing.T) {
	// Same containment discipline as the group test: the escape target
	// stays inside t.TempDir() so a failing mutation cannot write
	// anywhere real.
	root := t.TempDir()
	dir := filepath.Join(root, "work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	d := New("u", "p", nil, dir, 1)
	cat := walkCatalog("https://example.invalid/f.zip", "AAA")
	cat.Components["6501"] = ReleaseComponent{
		CID: "6501", Version: "../../escape-marker", Name: "Oracle Database",
	}
	d.catalog = cat

	// Dry run: it must skip the bucket rather than create the dir.
	if _, err := d.DownloadQuarterPatches(context.Background(), "https://example.invalid",
		nil, nil, nil, true); err != nil {
		t.Fatalf("DownloadQuarterPatches: %v", err)
	}
	escapeDir := filepath.Join(root, "escape-marker")
	if _, err := os.Stat(escapeDir); !os.IsNotExist(err) {
		t.Errorf("an escaping version must not create %q", escapeDir)
	}
}

const simpleSearchFixture = `<html><head><title>x</title></head><body>
<p>broken <a href="/download/p1_Linux-x86-64.zip?aru=10">p1</a> tail
<a href="/docs/readme.exe">nope</a>
<a href="/download/p2.zipy">substring match</a>
<a>no href</a>
</body></html>`

func TestBuildDownloadLinks(t *testing.T) {
	var gotQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		if !strings.Contains(r.URL.RawQuery, "plat_lang=226P") {
			t.Errorf("plat_lang query: %q", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(simpleSearchFixture))
	}))
	defer ts.Close()

	d := New("u", "p", nil, t.TempDir(), 1)
	links, err := d.BuildDownloadLinks(context.Background(), ts.URL, "999", []string{"226"})
	if err != nil {
		t.Fatalf("BuildDownloadLinks: %v", err)
	}
	_ = gotQuery
	want := []string{"/download/p1_Linux-x86-64.zip?aru=10", "/download/p2.zipy"}
	if len(links) != len(want) {
		t.Fatalf("links = %q, want %q", links, want)
	}
	for i := range want {
		if links[i] != want[i] {
			t.Errorf("links = %q, want %q", links, want)
		}
	}
}

// walkCatalog builds a synthetic catalog whose file URLs point at mux.
func walkCatalog(fileURL, sha string) *Catalog {
	return &Catalog{
		Platforms:  map[string]string{"226": "Linux x86-64"},
		Components: map[string]ReleaseComponent{"6501": {CID: "6501", Version: "19.26.0.0.0", Name: "Oracle Database"}},
		Patches: map[string]Patch{
			"u1": {UID: "u1", Number: "111", PlatformCode: "226", ReleaseName: "r",
				Description: "GI RU 19.26", AccessLevel: "",
				Files: []PatchFile{{DownloadURL: fileURL, SHA256Sum: sha, Name: "f1.zip", Size: "10"}}},
			"u2": {UID: "u2", Number: "222", PlatformCode: "226", ReleaseName: "r",
				Description: "Locked patch", AccessLevel: "Password Protected",
				Files: []PatchFile{{DownloadURL: fileURL, SHA256Sum: sha, Name: "f2.zip", Size: "20"}}},
			"u3": {UID: "u3", Number: "333", PlatformCode: "226", ReleaseName: "r",
				Description: "Bad size", AccessLevel: "",
				Files: []PatchFile{{DownloadURL: fileURL, SHA256Sum: sha, Name: "f3.zip", Size: "notanumber"}}},
		},
		Recommended: Recommended{
			{CID: "6501", Platform: "226"}: {"u1": {}, "u2": {}, "u3": {}, "ghost": {}},
			{CID: "0000", Platform: "226"}: {"u1": {}},
		},
	}
}

func TestDownloadQuarterPatchesWalk(t *testing.T) {
	content := []byte("0123456789")
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	d := New("u", "p", []string{"Linux x86-64"}, dir, 1)
	d.loggedIn = true
	fileURL := ts.URL + "/f1.zip"
	final := stageTaskFile(t, filepath.Join(dir, "quarter_patches", "19.26.0.0.0", "Linux_x86-64"), fileURL)
	d.catalog = walkCatalog(fileURL, shaOf(content))

	total, err := d.DownloadQuarterPatches(context.Background(), ts.URL, nil, nil, &recProgress{}, false)
	if err != nil {
		t.Fatalf("DownloadQuarterPatches: %v", err)
	}
	// Only u1's file counts: u2 password-protected, u3 invalid size,
	// ghost unknown uid, cid 0000 unknown component.
	if total != 10 {
		t.Errorf("total = %d, want 10", total)
	}
	patchDir := filepath.Join(dir, "quarter_patches", "19.26.0.0.0", "Linux_x86-64")
	if _, err := os.Stat(final); err != nil {
		t.Errorf("f1.zip not downloaded: %v", err)
	}
	desc, err := os.ReadFile(filepath.Join(patchDir, descFileName))
	if err != nil {
		t.Fatalf("description.txt: %v", err)
	}
	// Deduped + sorted: f1 twice? No — u1 listed once; ghost/others add
	// no lines. u3's line IS written before its size parse fails
	// (verbatim: print happens before int(size)).
	want := "f1.zip - GI RU 19.26\nf3.zip - Bad size\n"
	if string(desc) != want {
		t.Errorf("description.txt = %q, want %q", desc, want)
	}
}

func TestDownloadQuarterPatchesDryRun(t *testing.T) {
	dir := t.TempDir()
	d := New("u", "p", nil, dir, 4)
	d.loggedIn = true
	// URLs that would fail if touched: dry-run must still total sizes.
	// Use an unroutable URL; dry-run GETs headers only... against a dead
	// server it errors. Instead point at a live server but assert no file.
	content := []byte("0123456789")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	}))
	defer ts.Close()
	d.catalog = walkCatalog(ts.URL+"/f1.zip", shaOf(content))

	total, err := d.DownloadQuarterPatches(context.Background(), ts.URL, []string{`19\.99`}, nil, &recProgress{}, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if total != 10 {
		t.Errorf("dry total = %d, want 10", total)
	}
	// ignored_releases filters the whole bucket.
	total, err = d.DownloadQuarterPatches(context.Background(), ts.URL, []string{`19\.26`}, nil, &recProgress{}, true)
	if err != nil || total != 0 {
		t.Errorf("filtered: total=%d err=%v, want 0/<nil>", total, err)
	}
}

func TestRemoveDuplicateDescLines(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "quarter_patches", "v", "p")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sub, descFileName)
	if err := os.WriteFile(path, []byte("b - x\na - y\nb - x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := New("u", "p", nil, dir, 1)
	if err := d.removeDuplicateDescLines(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "a - y\nb - x\n" {
		t.Errorf("got %q", got)
	}
}

func TestDownloadOraclePatchFlow(t *testing.T) {
	content := []byte("ahf-bytes!")
	mux := http.NewServeMux()
	mux.HandleFunc("/Orion/SimpleSearch/process_form", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.RawQuery, "plat_lang=226P") {
			t.Errorf("plat_lang: %q", r.URL.RawQuery)
		}
		fmt.Fprintf(w, `<html><body><a href="%s/download/ahf.zip?aru=5">x</a></body></html>`, "http://"+r.Host)
	})
	mux.HandleFunc("/Orion/ViewDigest/get_form", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "sha %s", strings.ToUpper(shaOf(content)))
	})
	mux.HandleFunc("/download/ahf.zip", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	ahfURL := ts.URL + "/download/ahf.zip"
	final := stageTaskFile(t, filepath.Join(dir, "ahf"), ahfURL)
	d := New("u", "p", []string{"Linux x86-64"}, dir, 1)
	d.loggedIn = true
	d.catalog = &Catalog{
		Platforms:   map[string]string{"226": "Linux x86-64"},
		Components:  map[string]ReleaseComponent{},
		Patches:     map[string]Patch{},
		Recommended: Recommended{},
	}
	n, err := d.DownloadOraclePatch(context.Background(), ts.URL, "30166242", PatchTypeAHF, &recProgress{}, false)
	if err != nil {
		t.Fatalf("DownloadOraclePatch: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("n = %d, want %d", n, len(content))
	}
	got, err := os.ReadFile(final)
	if err != nil || string(got) != string(content) {
		t.Errorf("ahf.zip: %v %q", err, got)
	}
}

func TestDownloadOraclePatchCompletionLabel(t *testing.T) {
	// Regression: completion lines must show the bare filename, never
	// the raw URL (the Python side logs bare names for AHF/OPatch).
	content := []byte("ahf-bytes!")
	mux := http.NewServeMux()
	mux.HandleFunc("/Orion/SimpleSearch/process_form", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<html><body><a href="%s/download/ahf.zip?aru=5">x</a></body></html>`, "http://"+r.Host)
	})
	mux.HandleFunc("/Orion/ViewDigest/get_form", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "sha %s", strings.ToUpper(shaOf(content)))
	})
	mux.HandleFunc("/download/ahf.zip", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	dir := t.TempDir()
	stageTaskFile(t, filepath.Join(dir, "ahf"), ts.URL+"/download/ahf.zip")
	d := New("u", "p", []string{"Linux x86-64"}, dir, 1)
	d.loggedIn = true
	d.catalog = &Catalog{
		Platforms:   map[string]string{"226": "Linux x86-64"},
		Components:  map[string]ReleaseComponent{},
		Patches:     map[string]Patch{},
		Recommended: Recommended{},
	}
	if _, err := d.DownloadOraclePatch(context.Background(), ts.URL, "30166242", PatchTypeAHF, &recProgress{}, false); err != nil {
		t.Fatalf("DownloadOraclePatch: %v", err)
	}
	out := buf.String()
	// DisplayName plumbing: the completion line must show the extracted
	// filename (query stripped), never the raw task URL. (With real
	// Oracle URLs the extractor yields bare basenames; with httptest
	// URLs the scheme/host slashes remain — see stageTaskFile.)
	stripped := extractFileNameFromURL(ts.URL + "/download/ahf.zip?aru=5")
	if !strings.Contains(out, "Downloaded "+stripped) {
		t.Errorf("completion line missing extracted filename %q, got:\n%s", stripped, out)
	}
	if strings.Contains(out, "?aru=5") {
		t.Errorf("completion line leaks raw URL:\n%s", out)
	}
}

func TestInitFlowWithTestdata(t *testing.T) {
	// Copy the committed fixture catalog into a temp target dir with a
	// fresh zip marker (content unused when fresh).
	src := "testdata/em_catalog"
	dir := t.TempDir()
	dst := filepath.Join(dir, catalogDirName)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"aru_platforms.xml", "components.xml", "patch_recommendations.xml"} {
		data, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, f), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, catalogZipName), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/Orion/Services/download", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	d := New("u", "p", []string{"Linux x86-64"}, dir, 1)
	n, err := d.InitializeDownloader(context.Background(), ts.URL, false)
	if err != nil {
		t.Fatalf("InitializeDownloader: %v", err)
	}
	if n != 0 {
		t.Errorf("fresh catalog: bytes = %d, want 0", n)
	}
	if len(d.catalog.Patches) != 3 {
		t.Errorf("patches = %d, want 3", len(d.catalog.Patches))
	}
	if len(d.catalog.Recommended) != 0 {
		t.Errorf("buckets = %d, want 0 (fixture cids unknown)", len(d.catalog.Recommended))
	}

	d2 := New("u", "p", []string{"Linux x86-64"}, dir, 1)
	if _, err := d2.InitializeDownloader(context.Background(), ts.URL, true); err != nil {
		t.Fatal(err)
	}
	if len(d2.catalog.Patches) != 0 {
		t.Error("downloadFromFile must skip recommendations")
	}
}
