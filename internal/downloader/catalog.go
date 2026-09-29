package downloader

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Catalog file names inside em_catalog/.
const (
	catalogZipName      = "em_catalog.zip"
	catalogDirName      = "em_catalog"
	platformsFileName   = "aru_platforms.xml"
	componentsFileName  = "components.xml"
	recommendationsFile = "patch_recommendations.xml"
	catalogDownloadPath = "/download/em_catalog.zip"
	catalogMaxAge       = 24 * time.Hour
	lifecycleDateLayout = "2006-01-02"
)

// ReleaseComponent mirrors one DB-family RELEASE component entry:
// cid → {version, name, eol dates}. Nil EOL dates mirror Python None.
type ReleaseComponent struct {
	CID         string
	Version     string
	Name        string
	EOLExtended *time.Time
	EOLPremium  *time.Time
}

// RecoKey identifies one (component, platform) recommendation bucket,
// mirroring the (cid, platform) dict keys.
type RecoKey struct {
	CID      string
	Platform string
}

// Recommended maps each bucket to its patch uids, mirroring
// __recommended_db_patches (a set per bucket here).
type Recommended map[RecoKey]map[string]struct{}

// Catalog holds the parsed em_catalog state.
type Catalog struct {
	// Platforms is code → name, already filtered by wanted platforms.
	Platforms map[string]string
	// Components is cid → DB-family release component.
	Components map[string]ReleaseComponent
	// Patches is uid → patch (wanted platforms only).
	Patches map[string]Patch
	// Recommended buckets; uids resolve via Patches (unknown uids are
	// skipped with a warning at download time, like the Python side).
	Recommended Recommended
}

// catalogZipPath / catalogDirPath live under the target dir.
func (d *Downloader) catalogZipPath() string {
	return filepath.Join(d.targetDir, catalogZipName)
}

// catalogPartPath is where a catalog download is staged. The zip is
// only renamed into place once complete, so an interrupted run can
// never leave a truncated zip whose fresh mtime makes catalogFresh()
// accept it (which used to break the next run on a missing
// aru_platforms.xml).
func (d *Downloader) catalogPartPath() string {
	return filepath.Join(d.targetDir, catalogZipName+".part")
}

func (d *Downloader) catalogDirPath() string {
	return filepath.Join(d.targetDir, catalogDirName)
}

// CleanupResources removes em_catalog.zip and em_catalog/, mirroring
// cleanup_downloader_resources (powers -r/--refresh-catalog and stale
// catalog replacement). Any staged .part goes with it.
func (d *Downloader) CleanupResources() {
	os.RemoveAll(d.catalogDirPath())
	os.Remove(d.catalogZipPath())
	os.Remove(d.catalogPartPath())
}

// catalogFresh reports whether em_catalog.zip exists and is <24h old.
func (d *Downloader) catalogFresh() bool {
	st, err := os.Stat(d.catalogZipPath())
	if err != nil {
		return false
	}
	return time.Since(st.ModTime()) < catalogMaxAge
}

// EnsureCatalog downloads and extracts em_catalog when missing or stale,
// mirroring the initialize_downloader catalog block. baseURL is
// UpdatesBaseURL in production, an httptest URL in tests.
func (d *Downloader) EnsureCatalog(ctx context.Context, baseURL string) error {
	if err := os.MkdirAll(d.targetDir, 0o755); err != nil {
		return err
	}
	if d.catalogFresh() {
		return nil
	}
	d.CleanupResources()
	if err := d.downloadCatalog(ctx, baseURL); err != nil {
		return err
	}
	return extractZip(d.catalogZipPath(), d.catalogDirPath())
}

// downloadCatalog fetches em_catalog.zip with jar cookies (no Basic
// auth, like the Python path through __download_link). The idle
// watchdog covers the 60MB body; a stall surfaces as a transient error.
func (d *Downloader) downloadCatalog(ctx context.Context, baseURL string) error {
	w := newIdleWatchdog(ctx, d.idleTimeout, catalogZipName)
	defer w.stop()
	// Bound to the watchdog context so a stalled body aborts the
	// transport (there is no total deadline by design).
	req, err := newRequest(w.ctx, http.MethodGet, baseURL+catalogDownloadPath)
	if err != nil {
		return err
	}
	resp, err := d.client.http.Do(req)
	if err != nil {
		if w.ctx.Err() != nil {
			return w.loopErr()
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return NewSupportError(fmt.Sprintf("catalog download: unexpected HTTP status %d", resp.StatusCode))
	}
	// Stage into a .part and rename on success (same convention as the
	// segmented patch downloads): a partial zip must never sit at the
	// final name with a fresh mtime.
	partPath := d.catalogPartPath()
	out, err := os.Create(partPath)
	if err != nil {
		return err
	}
	defer out.Close()
	_, copyErr := io.Copy(out, &watchReader{r: resp.Body, w: w})
	if copyErr != nil {
		if w.ctx.Err() != nil {
			os.Remove(partPath)
			return w.loopErr()
		}
		// Transient failure: drop the staging file so the next run
		// starts clean.
		os.Remove(partPath)
		return copyErr
	}
	if err := out.Close(); err != nil {
		os.Remove(partPath)
		return err
	}
	if err := os.Rename(partPath, d.catalogZipPath()); err != nil {
		os.Remove(partPath)
		return err
	}
	return nil
}

// extractZip unpacks src into dst, guarding against zip-slip entries
// (stricter than Python's extractall, same result on well-formed zips).
func extractZip(src, dst string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, f := range zr.File {
		target := filepath.Join(dst, filepath.Clean("/"+f.Name))
		if !strings.HasPrefix(target, filepath.Clean(dst)+string(os.PathSeparator)) {
			return fmt.Errorf("catalog zip: illegal entry %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		out.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// platformsDoc maps aru_platforms.xml.
type platformsDoc struct {
	Platforms []struct {
		ID   string `xml:"id,attr"`
		Name string `xml:",chardata"`
	} `xml:"platform"`
}

// LoadPlatforms returns code → name filtered by wanted platforms,
// mirroring __build_dict_platform_codes.
func (d *Downloader) LoadPlatforms() (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(d.catalogDirPath(), platformsFileName))
	if err != nil {
		return nil, err
	}
	var doc platformsDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, w := range d.wantedPlatforms {
		wanted[w] = true
	}
	platforms := map[string]string{}
	for _, p := range doc.Platforms {
		name := strings.TrimSpace(p.Name)
		if wanted[name] {
			platforms[p.ID] = name
		}
	}
	return platforms, nil
}

// componentsDoc maps the RELEASE ctypes of components.xml.
type componentsDoc struct {
	CTypes []struct {
		Name       string `xml:"name,attr"`
		Components []struct {
			CID       string `xml:"cid,attr"`
			Name      string `xml:"name"`
			Version   string `xml:"version"`
			Lifecycle *struct {
				Dates []struct {
					Type string `xml:"type,attr"`
					Date string `xml:",chardata"`
				} `xml:"date"`
			} `xml:"lifecycle"`
		} `xml:"component"`
	} `xml:"components>ctype"`
}

// LoadDBFamilyComponents returns cid → component for DB-family RELEASE
// entries only, mirroring __build_dict_database_release_components.
func (d *Downloader) LoadDBFamilyComponents() (map[string]ReleaseComponent, error) {
	data, err := os.ReadFile(filepath.Join(d.catalogDirPath(), componentsFileName))
	if err != nil {
		return nil, err
	}
	var doc componentsDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	components := map[string]ReleaseComponent{}
	for _, ct := range doc.CTypes {
		if ct.Name != "RELEASE" {
			continue
		}
		for _, c := range ct.Components {
			if _, ok := dbFamilyReleaseNames[c.Name]; !ok {
				continue
			}
			rc := ReleaseComponent{CID: c.CID, Version: c.Version, Name: c.Name}
			if c.Lifecycle != nil {
				for _, dt := range c.Lifecycle.Dates {
					parsed, err := time.Parse(lifecycleDateLayout, strings.TrimSpace(dt.Date))
					if err != nil {
						return nil, fmt.Errorf("component %s: bad lifecycle date %q: %w", c.CID, dt.Date, err)
					}
					// parsed is fresh per iteration, so sharing its
					// address is safe.
					switch dt.Type {
					case "eol_extended":
						rc.EOLExtended = &parsed
					case "eol_premium":
						rc.EOLPremium = &parsed
					}
				}
			}
			components[c.CID] = rc
		}
	}
	return components, nil
}

// patchXML maps one <patch> element of patch_recommendations.xml.
type patchXML struct {
	UID      string `xml:"uid,attr"`
	Number   string `xml:"name"`
	Access   string `xml:"access"`
	Platform struct {
		ID string `xml:"id,attr"`
	} `xml:"platform"`
	Release struct {
		Name string `xml:"name,attr"`
	} `xml:"release"`
	Bug struct {
		Abstract string `xml:"abstract"`
	} `xml:"bug"`
	Files []patchFileXML `xml:"files>file"`
}

// patchFileXML maps one <file> entry (catalog recommendations and the
// Orion search service share the shape).
type patchFileXML struct {
	Name        string `xml:"name"`
	Size        string `xml:"size"`
	DownloadURL struct {
		Host string `xml:"host,attr"`
		URL  string `xml:",chardata"`
	} `xml:"download_url"`
	Digests []struct {
		Type   string `xml:"type,attr"`
		Digest string `xml:",chardata"`
	} `xml:"digest"`
}

// releaseXML maps one recommendation <release> (standalone sections and
// the <release> nested in components <group> wrappers alike — the group
// layer is transparent to the streaming decoder and ignored, exactly
// like the Python side, which never reads group attributes).
type releaseXML struct {
	CID       string `xml:"cid,attr"`
	Platforms []struct {
		ID       string `xml:"id,attr"`
		PatchUID []struct {
			UID string `xml:"uid,attr"`
		} `xml:"patch"`
	} `xml:"platform"`
}

// LoadRecommended parses patch_recommendations.xml with a streaming
// decoder (the file is ~270MB), mirroring
// __process_patch_recommendations_file and its three helpers. It returns
// the catalog plus warning strings for skipped entries.
//
// Section handling: <patches> feeds the patch table (wanted platforms
// only); <standalone_recommendations> and <components_recommendations>
// feed the recommendation buckets through one unified walker — the inner
// <release>/<platform>/<patch> shape is identical, and the Python
// components helper is line-for-line the standalone one.
func (d *Downloader) LoadRecommended(platforms map[string]string, components map[string]ReleaseComponent) (*Catalog, []string, error) {
	f, err := os.Open(filepath.Join(d.catalogDirPath(), recommendationsFile))
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	cat := &Catalog{
		Platforms:   platforms,
		Components:  components,
		Patches:     map[string]Patch{},
		Recommended: Recommended{},
	}
	var warnings []string

	dec := xml.NewDecoder(f)
	section := ""
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch {
			case section == "" && (t.Name.Local == "patches" ||
				t.Name.Local == "standalone_recommendations" ||
				t.Name.Local == "components_recommendations"):
				section = t.Name.Local
				depth = 1
			case section != "":
				depth++
				switch {
				case section == "patches" && t.Name.Local == "patch":
					var px patchXML
					if err := dec.DecodeElement(&px, &t); err != nil {
						return nil, nil, err
					}
					depth-- // DecodeElement consumed the end tag
					warnings = append(warnings, storePatch(cat, platforms, px)...)
				case (section == "standalone_recommendations" ||
					section == "components_recommendations") && t.Name.Local == "release":
					var rx releaseXML
					if err := dec.DecodeElement(&rx, &t); err != nil {
						return nil, nil, err
					}
					depth-- // DecodeElement consumed the end tag
					storeRecommendation(cat, platforms, components, rx)
				}
			}
		case xml.EndElement:
			if section != "" {
				depth--
				if depth <= 0 {
					section = ""
					depth = 0
				}
			}
		}
	}
	return cat, warnings, nil
}

// storePatch validates one parsed patch and stores it, returning warnings.
// Mirrors __process_patches_tag (nil-safe, warn-and-skip).
func storePatch(cat *Catalog, platforms map[string]string, px patchXML) []string {
	var warnings []string
	warn := func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}
	uid := px.UID
	platID := px.Platform.ID
	// Raw text, verbatim: the Python side stores element text unstripped
	// and only treats missing (None) fields as absent. Empty strings are
	// treated as absent too — a superset that only diverges on
	// present-but-empty fields, which have no valid download use.
	number := px.Number
	abstract := px.Bug.Abstract
	releaseName := px.Release.Name
	if uid == "" || platID == "" || number == "" || abstract == "" || releaseName == "" {
		warn("Skipping patch with missing metadata: uid=%q", px.UID)
		return warnings
	}
	if _, ok := platforms[platID]; !ok {
		return warnings // other platform: silent skip, like Python
	}
	files := []PatchFile{}
	for _, fx := range px.Files {
		dl := fx.DownloadURL.URL
		name := fx.Name
		size := fx.Size
		sha := ""
		for _, dg := range fx.Digests {
			if dg.Type == "SHA-256" {
				sha = dg.Digest
			}
		}
		if dl == "" || name == "" || size == "" || sha == "" {
			warn("Skipping file with missing metadata in patch uid=%q", uid)
			continue
		}
		files = append(files, PatchFile{
			DownloadURL: fx.DownloadURL.Host + dl,
			SHA256Sum:   sha,
			Name:        name,
			Size:        size,
		})
	}
	if len(files) == 0 {
		warn("Skipping patch with no valid files: uid=%q", uid)
		return warnings
	}
	cat.Patches[uid] = Patch{
		UID:          uid,
		Number:       number,
		PlatformCode: platID,
		ReleaseName:  releaseName,
		Description:  abstract,
		AccessLevel:  px.Access,
		Files:        files,
	}
	return warnings
}

// storeRecommendation files one recommendation release into the buckets,
// mirroring __process_standalone_recommendations_tag (and its identical
// components twin): unknown cids and non-wanted platforms are skipped
// silently; patch uids — even empty ones — are recorded and resolved
// (with a warning) at download time.
func storeRecommendation(cat *Catalog, platforms map[string]string, components map[string]ReleaseComponent, rx releaseXML) {
	if _, ok := components[rx.CID]; !ok {
		return
	}
	for _, pl := range rx.Platforms {
		if _, ok := platforms[pl.ID]; !ok {
			continue
		}
		key := RecoKey{CID: rx.CID, Platform: pl.ID}
		bucket := cat.Recommended[key]
		if bucket == nil {
			bucket = map[string]struct{}{}
			cat.Recommended[key] = bucket
		}
		for _, p := range pl.PatchUID {
			bucket[p.UID] = struct{}{}
		}
	}
}
