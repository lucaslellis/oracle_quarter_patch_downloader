package downloader

import "errors"

// PatchType lists the kinds of patches the tool downloads. Each type
// goes to its own subdirectory of the target dir. Mirrors
// OraclePatchType.
type PatchType string

const (
	PatchTypeAHF     PatchType = "ahf"
	PatchTypeOPatch  PatchType = "opatch"
	PatchTypeQuarter PatchType = "quarter_patches"
)

// ErrChecksumMismatch is returned when a downloaded file's SHA-256 does
// not match Oracle's. Policy (mirroring ChecksumMismatch): the file is
// kept at its final name, the error is logged, and the user must delete
// it manually and rerun.
var ErrChecksumMismatch = errors.New("checksum mismatch")

// SupportError is returned when the tool cannot talk to Oracle Support
// (logon failure, unexpected login status). Mirrors OracleSupportError.
type SupportError struct {
	msg string
}

func (e *SupportError) Error() string { return e.msg }

// NewSupportError builds a *SupportError.
func NewSupportError(msg string) *SupportError {
	return &SupportError{msg: msg}
}

// PatchFile groups the attributes of one downloadable Oracle patch file.
// Mirrors OraclePatchFile. Size is the raw catalog string; callers parse
// it and skip files whose size is invalid (same warn-and-skip policy).
type PatchFile struct {
	DownloadURL string
	SHA256Sum   string
	Name        string
	Size        string
}

// Patch groups the attributes of an Oracle patch. Mirrors OraclePatch.
type Patch struct {
	UID          string
	Number       string
	PlatformCode string
	ReleaseName  string
	Description  string
	AccessLevel  string
	Files        []PatchFile
}

// DownloadTask is one file download: the URL, Oracle's checksum for it
// (empty means "fetch from Oracle inside the task"), the destination
// directory, the size known upfront (0 means unknown, e.g. from the
// catalog), and the display label for logs/progress.
type DownloadTask struct {
	URL            string
	OracleChecksum string
	TargetDir      string
	KnownSize      int64
	DisplayName    string
	// BaseURL scopes checksum fetching (and only that) to a test
	// server; empty means the production updates host.
	BaseURL string
}

// checksumBaseURL resolves the ViewDigest host for this task.
func (t DownloadTask) checksumBaseURL() string {
	if t.BaseURL != "" {
		return t.BaseURL
	}
	return UpdatesBaseURL
}

// displayOr falls back to the URL when no display name is set,
// mirroring `display_name or url`.
func (t DownloadTask) displayOr(fallback string) string {
	if t.DisplayName != "" {
		return t.DisplayName
	}
	return fallback
}

// knownAHFPatchNumber and knownOPatchPatchNumber are the hardcoded patch
// numbers from the CLI (_AHF_PATCH_NUMBER / _OPATCH_PATCH_NUMBER).
const (
	knownAHFPatchNumber    = "30166242"
	knownOPatchPatchNumber = "6880880"
)

// GenericPlatformCode is used when a CSV line leaves the platform blank.
const GenericPlatformCode = "2000"
