package downloader

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixtureDownloader points a Downloader at the committed testdata dir.
func fixtureDownloader(t *testing.T, wanted []string) *Downloader {
	t.Helper()
	d := New("u", "p", wanted, "testdata", 4)
	if _, err := os.Stat(d.catalogDirPath()); err != nil {
		t.Fatalf("testdata missing: %v", err)
	}
	return d
}

func TestLoadPlatforms(t *testing.T) {
	d := fixtureDownloader(t, []string{"Linux x86-64", "No Such OS"})
	plats, err := d.LoadPlatforms()
	if err != nil {
		t.Fatalf("LoadPlatforms: %v", err)
	}
	if len(plats) != 1 || plats["226"] != "Linux x86-64" {
		t.Errorf("unexpected platforms: %v", plats)
	}
}

func TestLoadDBFamilyComponents(t *testing.T) {
	d := fixtureDownloader(t, nil)
	comps, err := d.LoadDBFamilyComponents()
	if err != nil {
		t.Fatalf("LoadDBFamilyComponents: %v", err)
	}
	// DB-family RELEASE entries kept...
	db, ok := comps["6501"]
	if !ok || db.Name != "Oracle Database" || db.Version == "" {
		t.Errorf("Oracle Database missing/wrong: %+v", db)
	}
	if db.EOLExtended != nil || db.EOLPremium != nil {
		t.Errorf("expected nil EOL dates, got %+v", db)
	}
	rac, ok := comps["880938"]
	if !ok || rac.EOLExtended == nil || rac.EOLPremium == nil {
		t.Errorf("RAC One Node lifecycle missing: %+v", rac)
	} else if rac.EOLExtended.Format("2006-01-02") == "" {
		t.Errorf("bad EOL date parse: %+v", rac)
	}
	if _, ok := comps["856692"]; !ok {
		t.Error("Oracle Database Client missing")
	}
	// ...everything else dropped.
	for _, cid := range []string{"93920", "27745", "1562", "72417"} {
		if _, ok := comps[cid]; ok {
			t.Errorf("cid %s should be filtered out", cid)
		}
	}
}

func TestLoadRecommended(t *testing.T) {
	d := fixtureDownloader(t, nil)
	platforms := map[string]string{
		"23": "Oracle Solaris on SPARC (64-bit)",
		"46": "Linux x86", "226": "Linux x86-64", "2000": "Generic",
	}
	// Fixture standalone cids are 566/567: inject them as components so
	// buckets are exercised (LoadRecommended takes them as a param,
	// exactly like the Python internal state would hold them).
	components := map[string]ReleaseComponent{
		"566": {CID: "566", Version: "v", Name: "Oracle Database"},
		"567": {CID: "567", Version: "v", Name: "Oracle Database"},
		"999": {CID: "999", Version: "v", Name: "Oracle Database"},
	}
	cat, warnings, err := d.LoadRecommended(platforms, components)
	if err != nil {
		t.Fatalf("LoadRecommended: %v", err)
	}
	// All three fixture patches are plat 226 (wanted) with one file each.
	if len(cat.Patches) != 3 {
		t.Errorf("patches = %d, want 3", len(cat.Patches))
	}
	p, ok := cat.Patches["326a6f3e46138324145c01986c4ec657"]
	if !ok {
		t.Fatal("known patch uid missing")
	}
	if p.Number != "39834069" || p.PlatformCode != "226" ||
		p.Description != "GI MRP 23.26.2.0.0 AUG 2026" {
		t.Errorf("unexpected patch: %+v", p)
	}
	if p.AccessLevel != "Password protected" {
		t.Errorf("access level must pass through raw: %q", p.AccessLevel)
	}
	if len(p.Files) != 1 || p.Files[0].Name != "p39834069_2326200DBRU_Linux-x86-64.zip" ||
		p.Files[0].Size != "506660663" ||
		!strings.HasPrefix(p.Files[0].SHA256Sum, "2B06E1D30513C763") {
		t.Errorf("unexpected files: %+v", p.Files)
	}
	if !strings.HasPrefix(p.Files[0].DownloadURL, "https://updates.oracle.com/Orion/Services/download/") {
		t.Errorf("host+path not joined: %q", p.Files[0].DownloadURL)
	}
	// Buckets: 566/23 has 2 uids; em_target_tag contributed nothing;
	// unknown cid 999 has no bucket; group-wrapped 567 recorded.
	b23 := cat.Recommended[RecoKey{CID: "566", Platform: "23"}]
	if len(b23) != 2 {
		t.Errorf("566/23 bucket = %d uids, want 2", len(b23))
	}
	if _, ok := cat.Recommended[RecoKey{CID: "999", Platform: "23"}]; ok {
		t.Error("unknown cid must not create a bucket")
	}
	if len(cat.Recommended[RecoKey{CID: "567", Platform: "46"}]) == 0 {
		t.Error("group-wrapped components release not recorded")
	}
	if len(warnings) != 0 {
		t.Errorf("clean fixture should warn nothing, got %q", warnings)
	}
}

func TestLoadRecommendedSkips(t *testing.T) {
	dir := t.TempDir()
	reco := `<?xml version="1.0"?><results><patches>` +
		`<patch uid="good"><name>1</name><access>x</access><platform id="226"/><release name="r"/><bug><abstract>d</abstract></bug>` +
		`<files><file><name>f.zip</name><size>9</size><download_url host="h">/u</download_url><digest type="SHA-256">ABC</digest></file></files></patch>` +
		`<patch><name>nouid</name><access>x</access><platform id="226"/><release name="r"/><bug><abstract>d</abstract></bug><files><file><name>f</name><size>1</size><download_url host="h">/u</download_url><digest type="SHA-256">A</digest></file></files></patch>` +
		`<patch uid="noname"><access>x</access><platform id="226"/><release name="r"/><bug><abstract>d</abstract></bug><files><file><name>f</name><size>1</size><download_url host="h">/u</download_url><digest type="SHA-256">A</digest></file></files></patch>` +
		`<patch uid="nofiles"><name>1</name><access>x</access><platform id="226"/><release name="r"/><bug><abstract>d</abstract></bug><files><file><name>f</name><size>1</size><download_url host="h">/u</download_url><digest type="SHA-1">A</digest></file></files></patch>` +
		`<patch uid="otherplat"><name>1</name><access>x</access><platform id="9999"/><release name="r"/><bug><abstract>d</abstract></bug><files><file><name>f</name><size>1</size><download_url host="h">/u</download_url><digest type="SHA-256">A</digest></file></files></patch>` +
		`</patches><standalone_recommendations>` +
		`<release cid="unknown"><platform id="226"><patch uid="good"/></platform></release>` +
		`<release cid="566"><platform id="9999"><patch uid="good"/></platform></release>` +
		`</standalone_recommendations></results>`
	if err := os.MkdirAll(filepath.Join(dir, catalogDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, catalogDirName, recommendationsFile), []byte(reco), 0o644); err != nil {
		t.Fatal(err)
	}
	d := New("u", "p", nil, dir, 1)
	platforms := map[string]string{"226": "Linux x86-64"}
	components := map[string]ReleaseComponent{"566": {CID: "566"}}
	cat, warnings, err := d.LoadRecommended(platforms, components)
	if err != nil {
		t.Fatalf("LoadRecommended: %v", err)
	}
	if len(cat.Patches) != 1 {
		t.Errorf("patches = %d, want 1 (good)", len(cat.Patches))
	}
	if len(cat.Recommended) != 0 {
		t.Errorf("buckets = %v, want none", cat.Recommended)
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{
		`Skipping patch with missing metadata: uid=""`,
		`Skipping patch with missing metadata: uid="noname"`,
		`Skipping file with missing metadata in patch uid="nofiles"`,
		`Skipping patch with no valid files: uid="nofiles"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q, got:\n%s", want, joined)
		}
	}
	if len(warnings) != 4 {
		t.Errorf("warnings = %d, want exactly 4 (otherplat/cid/plat skips are silent):\n%s",
			len(warnings), joined)
	}
}

// serveZipFunc serves path→content from memory for EnsureCatalog tests.
func serveZip(t *testing.T, files map[string]string) *httptest.Server {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != catalogDownloadPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(buf.Bytes())
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		if requests == 0 {
			t.Error("catalog server saw no requests")
		}
	})
	return srv
}

func TestEnsureCatalogDownloadExtractReuse(t *testing.T) {
	plats, err := os.ReadFile("testdata/em_catalog/aru_platforms.xml")
	if err != nil {
		t.Fatal(err)
	}
	srv := serveZip(t, map[string]string{"aru_platforms.xml": string(plats)})
	// Count requests via a wrapping server is awkward; assert behavior:
	// download → extract → LoadPlatforms works, second call is a no-op.
	dir := t.TempDir()
	d := New("u", "p", []string{"Linux x86-64"}, dir, 1)
	if err := d.EnsureCatalog(context.Background(), srv.URL); err != nil {
		t.Fatalf("EnsureCatalog: %v", err)
	}
	got, err := d.LoadPlatforms()
	if err != nil || got["226"] != "Linux x86-64" {
		t.Errorf("after ensure: %v %v", got, err)
	}
	st1, _ := os.Stat(d.catalogZipPath())
	if err := d.EnsureCatalog(context.Background(), srv.URL); err != nil {
		t.Fatalf("reuse EnsureCatalog: %v", err)
	}
	st2, _ := os.Stat(d.catalogZipPath())
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Error("fresh catalog should be reused, not redownloaded")
	}
	// Stale catalog is replaced.
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(d.catalogZipPath(), old, old); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureCatalog(context.Background(), srv.URL); err != nil {
		t.Fatalf("stale EnsureCatalog: %v", err)
	}
	if st, _ := os.Stat(d.catalogZipPath()); time.Since(st.ModTime()) > time.Hour {
		t.Error("stale catalog was not redownloaded")
	}
}

func TestEnsureCatalogServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	d := New("u", "p", nil, t.TempDir(), 1)
	if err := d.EnsureCatalog(context.Background(), srv.URL); err == nil {
		t.Error("expected error on 500, got nil")
	}
}

// TestGoldenRealCatalog parses the full real catalog. Local-only: set
// ORACLE_TESTDATA to a target dir containing em_catalog/ (e.g.
// ORACLE_TESTDATA=/tmp/patches). Skipped otherwise and never in CI.
// Nothing under ORACLE_TESTDATA is read except the public ARU metadata.
func TestGoldenRealCatalog(t *testing.T) {
	base := os.Getenv("ORACLE_TESTDATA")
	if base == "" {
		t.Skip("ORACLE_TESTDATA not set")
	}
	d := New("u", "p", nil, base, 1)
	plats, err := d.LoadPlatforms()
	if err != nil {
		t.Fatalf("LoadPlatforms: %v", err)
	}
	_ = plats
	// Unfiltered count straight from the file.
	dAll := New("u", "p", allPlatformNames(t, base), base, 1)
	all, err := dAll.LoadPlatforms()
	if err != nil {
		t.Fatalf("LoadPlatforms(all): %v", err)
	}
	if len(all) != 104 {
		t.Errorf("platforms = %d, want 104", len(all))
	}
	comps, err := dAll.LoadDBFamilyComponents()
	if err != nil {
		t.Fatalf("LoadDBFamilyComponents: %v", err)
	}
	if len(comps) == 0 {
		t.Fatal("no DB-family components")
	}
	cat, warnings, err := dAll.LoadRecommended(all, comps)
	if err != nil {
		t.Fatalf("LoadRecommended: %v", err)
	}
	t.Logf("patches=%d buckets=%d warnings=%d", len(cat.Patches), len(cat.Recommended), len(warnings))
	// Exact counts for the 2026-09-15 catalog (verified identical to the
	// Python parser: 6537 raw <patch> elements collapse to 2874 by uid).
	// A catalog refresh may move these; update them deliberately, and
	// re-verify parity with probe_pyparse.py, if they do.
	if len(cat.Patches) != 2874 {
		t.Errorf("patches = %d, want 2874", len(cat.Patches))
	}
	if len(cat.Recommended) != 267 {
		t.Errorf("buckets = %d, want 267", len(cat.Recommended))
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %d, want 0:\n%s", len(warnings), strings.Join(warnings, "\n"))
	}
	spot, ok := cat.Patches["326a6f3e46138324145c01986c4ec657"]
	if !ok || spot.Number != "39834069" || len(spot.Files) != 1 ||
		spot.Files[0].Size != "506660663" ||
		!strings.HasPrefix(spot.Files[0].SHA256Sum, "2B06E1D30513C763") {
		t.Errorf("spot-check patch wrong: %+v", spot)
	}
	found566 := false
	for k := range cat.Recommended {
		if k.CID == "566" {
			found566 = true
		}
	}
	if !found566 {
		t.Error("no bucket for standalone cid 566")
	}
}

// allPlatformNames returns every platform name so the golden test loads
// the catalog unfiltered.
func allPlatformNames(t *testing.T, base string) []string {
	t.Helper()
	d := New("u", "p", nil, base, 1)
	data, err := os.ReadFile(filepath.Join(d.catalogDirPath(), platformsFileName))
	if err != nil {
		t.Fatal(err)
	}
	var dd struct {
		Plats []struct {
			Name string `xml:",chardata"`
		} `xml:"platform"`
	}
	if err := xml.Unmarshal(data, &dd); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, p := range dd.Plats {
		if n := strings.TrimSpace(p.Name); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// TestCatalogPartialNotAccepted verifies a truncated catalog download
// is never left at the final name. A partial zip with a fresh mtime
// would satisfy catalogFresh() and break the next run with a missing
// aru_platforms.xml.
func TestCatalogPartialNotAccepted(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/download/em_catalog.zip", func(w http.ResponseWriter, r *http.Request) {
		// Announce more than we send, then hang up: io.Copy sees a
		// short body -> an error -> no rename.
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
			}
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	d := New("u", "p", nil, dir, 1)
	if err := d.EnsureCatalog(context.Background(), srv.URL); err == nil {
		t.Fatal("expected a truncated catalog download to fail")
	}
	if _, err := os.Stat(d.catalogZipPath()); !os.IsNotExist(err) {
		t.Error("a partial catalog must not exist at the final path")
	}
	if _, err := os.Stat(d.catalogPartPath()); !os.IsNotExist(err) {
		t.Error("a failed catalog download must clean up its .part staging file")
	}
}

// TestDownloadOraclePatchRequiresLogon guards the InitializeDownloader
// precondition: it must return an error, not a silent 1-byte "success".
func TestDownloadOraclePatchRequiresLogon(t *testing.T) {
	dir := t.TempDir()
	d := New("u", "p", nil, dir, 1)
	n, err := d.DownloadOraclePatch(context.Background(), "http://example.invalid",
		knownAHFPatchNumber, PatchTypeAHF, nil, true)
	var sup *SupportError
	if !errors.As(err, &sup) {
		t.Fatalf("want SupportError without logon, got %v (n=%d)", err, n)
	}
	if n != 0 {
		t.Errorf("n = %d, want 0", n)
	}
}
