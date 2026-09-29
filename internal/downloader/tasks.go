package downloader

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// searchDoc maps the Orion/Services/search response.
type searchDoc struct {
	Patches []struct {
		Platform struct {
			ID string `xml:"id,attr"`
		} `xml:"platform"`
		Files []patchFileXML `xml:"files>file"`
	} `xml:"patch"`
}

// GetPatchInfo lists downloadable files for a patch number and numeric
// platform code, mirroring get_patch_info. Files without a SHA-256
// digest are skipped with a debug log (the Python side would crash with
// UnboundLocalError — crash parity has no value).
func (d *Downloader) GetPatchInfo(ctx context.Context, baseURL, patchNumber, platformCode string) ([]PatchFile, error) {
	debugf("Getting patch information for %s on %s.", patchNumber, platformCode)
	req, err := newRequest(ctx, http.MethodGet, baseURL+"/Orion/Services/search")
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("bug", patchNumber)
	req.URL.RawQuery = q.Encode()
	req.SetBasicAuth(d.username, d.password)
	resp, err := d.client.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// An expired session answers with an error/login page, which would
	// otherwise surface as a confusing XML parse error.
	if resp.StatusCode != http.StatusOK {
		return nil, NewSupportError(fmt.Sprintf("patch search for %s: unexpected HTTP status %d", patchNumber, resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	var doc searchDoc
	if err := xml.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var downloads []PatchFile
	for _, p := range doc.Patches {
		debugf("Patch platform: %s, Wanted platform: %s", p.Platform.ID, platformCode)
		if p.Platform.ID != platformCode {
			continue
		}
		debugf("Platform match")
		for _, f := range p.Files {
			debugf("URL: %s", f.DownloadURL.URL)
			sha := ""
			for _, dg := range f.Digests {
				if dg.Type == "SHA-256" {
					sha = dg.Digest
				}
			}
			if sha == "" {
				debugf("Skipping file without SHA-256 digest: %s", f.Name)
				continue
			}
			downloads = append(downloads, PatchFile{
				DownloadURL: f.DownloadURL.Host + f.DownloadURL.URL,
				SHA256Sum:   sha,
				Name:        f.Name,
			})
			debugf("URL: %s", f.DownloadURL.URL)
			debugf("SHA: %s", sha)
			debugf("NAME: %s", f.Name)
		}
	}
	return downloads, nil
}

// BuildDownloadLinks collects zip links for a patch number across
// platform codes, mirroring __build_list_download_links: one
// SimpleSearch/process_form request per platform with plat_lang=<code>P,
// every <a> whose href merely contains ".zip" (substring, like
// re.compile(r"\.zip")) collected verbatim.
func (d *Downloader) BuildDownloadLinks(ctx context.Context, baseURL, patchNumber string, platformCodes []string) ([]string, error) {
	var links []string
	for _, code := range platformCodes {
		req, err := newRequest(ctx, http.MethodGet, baseURL+"/Orion/SimpleSearch/process_form")
		if err != nil {
			return nil, err
		}
		q := url.Values{}
		q.Set("search_type", "patch")
		q.Set("patch_number", patchNumber)
		q.Set("plat_lang", code+"P")
		req.URL.RawQuery = q.Encode()
		req.SetBasicAuth(d.username, d.password)
		resp, err := d.client.http.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, NewSupportError(fmt.Sprintf("link search for patch %s platform %s: unexpected HTTP status %d",
				patchNumber, code, resp.StatusCode))
		}
		pageLinks, err := zipLinks(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		links = append(links, pageLinks...)
	}
	return links, nil
}

// zipLinks extracts hrefs containing ".zip" from leniently-parsed HTML,
// mirroring BeautifulSoup(html5lib)+find_all(href=re .zip).
func zipLinks(r io.Reader) ([]string, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, err
	}
	var links []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			for _, a := range n.Attr {
				if a.Key == "href" && strings.Contains(a.Val, ".zip") {
					links = append(links, a.Val)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return links, nil
}

// InitializeDownloader logs on once, ensures the catalog, and loads
// platforms/components (+recommendations unless downloadFromFile),
// mirroring initialize_downloader. Returns catalog bytes downloaded
// (0 when the catalog was reused).
func (d *Downloader) InitializeDownloader(ctx context.Context, baseURL string, downloadFromFile bool) (int64, error) {
	if !d.loggedIn {
		debugf("Starting Oracle Support logon")
		if err := d.client.Logon(ctx, baseURL, d.username, d.password); err != nil {
			return 0, err
		}
		debugf("Successfully logged on to Oracle Support")
		d.loggedIn = true
	}
	if err := os.MkdirAll(d.targetDir, 0o755); err != nil {
		return 0, err
	}

	var total int64
	zipPath := d.catalogZipPath()
	wasFresh := d.catalogFresh()
	if wasFresh {
		infof("Catalog file found at %s", zipPath)
	} else if _, err := os.Stat(zipPath); err == nil {
		infof("Catalog too old. Redownloading %s.", zipPath)
	} else {
		infof("No catalog found. Downloading %s.", zipPath)
	}
	if err := d.EnsureCatalog(ctx, baseURL); err != nil {
		return 0, err
	}
	if !wasFresh {
		if st, err := os.Stat(zipPath); err == nil {
			total = st.Size()
		}
	}

	if d.catalog == nil {
		d.catalog = &Catalog{
			Platforms:   map[string]string{},
			Components:  map[string]ReleaseComponent{},
			Patches:     map[string]Patch{},
			Recommended: Recommended{},
		}
	}
	if len(d.catalog.Platforms) == 0 {
		plats, err := d.LoadPlatforms()
		if err != nil {
			return 0, err
		}
		d.catalog.Platforms = plats
	}
	if len(d.catalog.Components) == 0 {
		comps, err := d.LoadDBFamilyComponents()
		if err != nil {
			return 0, err
		}
		d.catalog.Components = comps
	}
	if len(d.catalog.Recommended) == 0 && !downloadFromFile {
		infof("Process patch_recommendations.xml - Beginning")
		cat, warnings, err := d.LoadRecommended(d.catalog.Platforms, d.catalog.Components)
		if err != nil {
			return 0, err
		}
		for _, w := range warnings {
			warnf("%s", w)
		}
		d.catalog.Patches = cat.Patches
		d.catalog.Recommended = cat.Recommended
		infof("Process patch_recommendations.xml - Ended")
	}
	return total, nil
}

// ListAllPlatforms returns every catalog platform (code → name),
// mirroring list_platforms (unfiltered; the CLI sorts for display).
func (d *Downloader) ListAllPlatforms() (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(d.catalogDirPath(), platformsFileName))
	if err != nil {
		return nil, err
	}
	var doc platformsDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	platforms := map[string]string{}
	for _, p := range doc.Platforms {
		platforms[p.ID] = strings.TrimSpace(p.Name)
	}
	return platforms, nil
}

// DownloadOraclePatch downloads one patch number (AHF/OPatch flow),
// mirroring download_oracle_patch: link scraping, bare-filename labels,
// checksum fetched per link inside the task.
func (d *Downloader) DownloadOraclePatch(ctx context.Context, baseURL, patchNumber string, patchType PatchType, prog Progress, dryRun bool) (int64, error) {
	if !d.loggedIn {
		// A real error, not a byte count: returning a silent 1 with a
		// nil error let a failed AHF/OPatch flow report success and
		// still contribute 1 byte to the total.
		return 0, NewSupportError("Please call InitializeDownloader() first")
	}
	codes := make([]string, 0, len(d.catalog.Platforms))
	for code := range d.catalog.Platforms {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	links, err := d.BuildDownloadLinks(ctx, baseURL, patchNumber, codes)
	if err != nil {
		return 0, err
	}
	// patchType is one of the internal PatchType constants
	// (ahf/opatch), never user input, so this join cannot escape and
	// needs no checkSubdir guard.
	destDir := filepath.Join(d.targetDir, string(patchType))
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return 0, err
	}
	tasks := make([]DownloadTask, 0, len(links))
	for _, link := range links {
		tasks = append(tasks, DownloadTask{
			URL:         link,
			TargetDir:   destDir,
			BaseURL:     baseURL,
			DisplayName: extractFileNameFromURL(link),
		})
	}
	if d.maxWorkers <= 1 {
		return d.RunDownloadSequential(ctx, tasks, prog, dryRun)
	}
	return d.RunDownloadTasks(ctx, tasks, prog, dryRun)
}

// DownloadQuarterPatches downloads all recommended patches, mirroring
// download_oracle_quarter_patches. Byte accounting comes from catalog
// sizes in both modes (runner returns are used for error propagation
// only). description.txt files are appended during the run — including
// dry runs — and deduplicated at the end.
func (d *Downloader) DownloadQuarterPatches(ctx context.Context, baseURL string, ignoredReleases, ignoredWords []string, prog Progress, dryRun bool) (int64, error) {
	if d.catalog == nil {
		return 0, NewSupportError("Please call InitializeDownloader() first")
	}
	relRes, err := compileIgnoredExpressions(ignoredReleases)
	if err != nil {
		return 0, err
	}
	wordRes, err := compileIgnoredExpressions(ignoredWords)
	if err != nil {
		return 0, err
	}
	// PatchTypeQuarter is an internal constant: safe by construction.
	destDir := filepath.Join(d.targetDir, string(PatchTypeQuarter))
	var total int64
	var tasks []DownloadTask

	// Sorted bucket order for deterministic runs (Python follows catalog
	// document order; sorted is stable across runs and totals match).
	keys := make([]RecoKey, 0, len(d.catalog.Recommended))
	for k := range d.catalog.Recommended {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].CID != keys[j].CID {
			return keys[i].CID < keys[j].CID
		}
		return keys[i].Platform < keys[j].Platform
	})

	for _, key := range keys {
		platName, ok := d.catalog.Platforms[key.Platform]
		comp, cok := d.catalog.Components[key.CID]
		if !ok || !cok {
			warnf("Skipping recommendation with unknown component/platform: cid=%q plat=%q", key.CID, key.Platform)
			continue
		}
		if isExpressionIgnored(relRes, comp.Version) {
			continue
		}
		// platName goes through normalizeDirectoryName (every
		// non-[A-Za-z0-9_.-] run collapses to "_", so it cannot
		// escape), but comp.Version is the raw catalog string and is
		// not normalized. Validate it for the same reason the CSV
		// group column is validated: a components.xml version
		// containing ".." would otherwise resolve patchDir outside
		// the quarter_patches tree.
		if err := checkSubdir(destDir, comp.Version); err != nil {
			warnf("Skipping recommendation with unsafe version %q (cid=%q plat=%q): %s",
				comp.Version, key.CID, key.Platform, err)
			continue
		}
		patchDir := filepath.Join(destDir, comp.Version, normalizeDirectoryName(platName))
		if err := os.MkdirAll(patchDir, 0o755); err != nil {
			return 0, err
		}
		descPath := filepath.Join(patchDir, descFileName)
		descFile, err := os.OpenFile(descPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return 0, err
		}
		for _, uid := range sortedSet(d.catalog.Recommended[key]) {
			patch, ok := d.catalog.Patches[uid]
			if !ok {
				warnf("Skipping unknown recommended patch uid=%q", uid)
				continue
			}
			if isExpressionIgnored(wordRes, patch.Description) {
				continue
			}
			if strings.ToUpper(patch.AccessLevel) == "PASSWORD PROTECTED" {
				warnf("Patch %q - %q is password-protected. Download it manually if you need it.", patch.Number, patch.Description)
				continue
			}
			if dryRun {
				infof("%s", patch.Description)
			}
			for _, file := range patch.Files {
				fmt.Fprintf(descFile, "%s - %s\n", file.Name, patch.Description)
				size, err := strconv.ParseInt(strings.TrimSpace(file.Size), 10, 64)
				if err != nil {
					warnf("Skipping file with invalid size %q: %s", file.Size, file.Name)
					continue
				}
				// A dry run reports only what is still missing, so an
				// already-downloaded file contributes 0. The listing
				// itself is emitted by DownloadLink (and the patch
				// description just above), and is unaffected.
				if dryRun {
					total += dryRunContribution(patchDir, file.Name, size)
				} else {
					total += size
				}
				label := file.Name
				if strings.TrimSpace(patch.Description) != "" {
					label = fmt.Sprintf("%s - %s", patch.Description, file.Name)
				}
				tasks = append(tasks, DownloadTask{
					URL:            file.DownloadURL,
					OracleChecksum: file.SHA256Sum,
					TargetDir:      patchDir,
					KnownSize:      size,
					DisplayName:    label,
					BaseURL:        baseURL,
				})
			}
		}
		descFile.Close()
	}

	if d.maxWorkers <= 1 {
		if _, err := d.RunDownloadSequential(ctx, tasks, prog, dryRun); err != nil {
			return total, err
		}
	} else {
		if _, err := d.RunDownloadTasks(ctx, tasks, prog, dryRun); err != nil {
			return total, err
		}
	}
	return total, d.removeDuplicateDescLines()
}

// DownloadPatchFiles downloads one CSV-listed patch for a numeric
// platform code into subdir, mirroring download_patch_files. description
// (the CSV text column) prefixes log labels as "<desc> - <file>".
//
// subdir is the CSV `group` column and reaches filepath.Join unsanitized,
// so it is validated BEFORE MkdirAll: without this check a group of
// "../../etc" resolves the destination outside target_dir, and the
// per-file name guard in DownloadLink would approve a harmless file name
// against an already-escaped directory. An escaping group is refused
// with a warning and contributes 0, matching the per-line isolation
// policy used elsewhere; the batch continues.
func (d *Downloader) DownloadPatchFiles(ctx context.Context, baseURL, patchNumber, platformCode, subdir string, prog Progress, dryRun bool, description string) (int64, error) {
	dldir := filepath.Join(d.targetDir, subdir)
	if err := checkSubdir(d.targetDir, subdir); err != nil {
		warnf("Skipping patch %s: group %q is not a valid subdirectory of the target dir (%s)", patchNumber, subdir, err)
		return 0, nil
	}
	if err := os.MkdirAll(dldir, 0o755); err != nil {
		return 0, err
	}
	infos, err := d.GetPatchInfo(ctx, baseURL, patchNumber, platformCode)
	if err != nil {
		return 0, err
	}
	prefix := strings.TrimSpace(description)
	tasks := make([]DownloadTask, 0, len(infos))
	for _, info := range infos {
		debugf("Downloading file %s", info.DownloadURL)
		debugf("              to %s", dldir)
		label := info.Name
		if prefix != "" {
			label = fmt.Sprintf("%s - %s", prefix, info.Name)
		}
		tasks = append(tasks, DownloadTask{
			URL:            info.DownloadURL,
			OracleChecksum: info.SHA256Sum,
			TargetDir:      dldir,
			DisplayName:    label,
			BaseURL:        baseURL,
		})
	}
	if d.maxWorkers <= 1 {
		return d.RunDownloadSequential(ctx, tasks, prog, dryRun)
	}
	return d.RunDownloadTasks(ctx, tasks, prog, dryRun)
}

// removeDuplicateDescLines sorts/dedups every description.txt under the
// target dir, mirroring __remove_duplicate_lines_desc_files.
func (d *Downloader) removeDuplicateDescLines() error {
	var files []string
	err := filepath.WalkDir(d.targetDir, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && e.Name() == descFileName {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		var lines []string
		for _, line := range strings.Split(string(data), "\n") {
			if line == "" || seen[line] {
				continue
			}
			seen[line] = true
			lines = append(lines, line)
		}
		sort.Strings(lines)
		out := ""
		if len(lines) > 0 {
			out = strings.Join(lines, "\n") + "\n"
		}
		if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// sortedSet flattens a uid set into sorted order (deterministic task order).
func sortedSet(set map[string]struct{}) []string {
	uids := make([]string, 0, len(set))
	for u := range set {
		uids = append(uids, u)
	}
	sort.Strings(uids)
	return uids
}
