package downloader

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
)

// CSVPatchEntry is one validated 5-column data row from a -f patch list:
// patch, ignored (CPU|version), description, group (subdir), platform.
type CSVPatchEntry struct {
	PatchNumber   string
	Ignored       string
	Description   string
	Group         string
	PlatformField string
}

// isDataLine mirrors _is_data_line: blank/whitespace-only lines and `#`
// comments (even indented) are skipped.
func isDataLine(line string) bool {
	stripped := strings.TrimSpace(line)
	return stripped != "" && !strings.HasPrefix(stripped, "#")
}

// ParseCSVList reads a -f patch-list file, mirroring handle_file's
// parsing: physical lines are filtered with isDataLine *before* CSV
// parsing (so a `#` at the start of a physical line is dropped even
// inside a quoted multi-line field — verbatim quirk), rows without
// exactly 5 columns are skipped with a warning. It returns the entries
// plus the warning strings (the CLI logs them).
func ParseCSVList(r io.Reader) (entries []CSVPatchEntry, warnings []string, err error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, nil, err
	}
	// Pre-filter physical lines, then CSV-parse the survivors.
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		if isDataLine(line) {
			kept = append(kept, line)
		}
	}
	reader := csv.NewReader(strings.NewReader(strings.Join(kept, "\n")))
	reader.FieldsPerRecord = -1 // variable arity: we warn on != 5 ourselves
	records, err := reader.ReadAll()
	if err != nil {
		return nil, nil, err
	}
	for _, rec := range records {
		if len(rec) != 5 {
			joined := strings.Join(rec, ",")
			warnings = append(warnings, fmt.Sprintf("Skipping as line doesn't have 5 columns: %s", joined))
			continue
		}
		entries = append(entries, CSVPatchEntry{
			PatchNumber:   rec[0],
			Ignored:       rec[1],
			Description:   rec[2],
			Group:         rec[3],
			PlatformField: rec[4],
		})
	}
	return entries, warnings, nil
}

// IsIgnored reports whether the CSV `ignored` column (column 2) marks
// this line as deliberately skipped. The column accepts `CPU` or
// `version` (case-insensitive, trimmed) to skip a line; blank means
// download it.
//
// The Python implementation parsed this column and then ignored it;
// honoring it is a deliberate improvement. Entries carrying CPU are
// usually superseded by the recommendation set, and `version` rows
// pin an old release that a user typically wants left out.
func (e CSVPatchEntry) IsIgnored() bool {
	switch strings.ToLower(strings.TrimSpace(e.Ignored)) {
	case "cpu", "version":
		return true
	}
	return false
}

// ResolveCSVPlatform maps a CSV platform field to a platform code,
// mirroring handle_file: a numeric field is the code itself, a blank
// field means the generic platform (2000), otherwise the field must
// exactly match a platform name (comparison on the raw, untrimmed
// field — verbatim quirk) or the line is skipped.
func ResolveCSVPlatform(platforms map[string]string, field string) (code string, skip bool) {
	if n, ok := parsePlatformCode(field); ok {
		return n, false
	}
	if strings.TrimSpace(field) == "" {
		return GenericPlatformCode, false
	}
	for platCode, platName := range platforms {
		if field == platName {
			return platCode, false
		}
	}
	return "", true
}

// CSVPlatformWarning reproduces handle_file's skip message verbatim,
// stray `}` included.
func CSVPlatformWarning(field, patchNumber string) string {
	return fmt.Sprintf("Platform (%s) for patch %s} is missing. Skipping this line.", field, patchNumber)
}

// parsePlatformCode mirrors the `patchinfo[4].isnumeric()` branch:
// the RAW field must be non-blank with every rune a Unicode number
// (so " 809 " is NOT numeric — verbatim quirk — and falls through to
// the skip path), and the returned code is the int()-normalized form
// (so "0809" becomes "809"). A final Atoi gate keeps only ASCII-digit
// codes: exotic Unicode digits pass the rune scan but cannot be platform
// codes, so they fall through to the failed-name-match path and are
// skipped with a warning.
func parsePlatformCode(field string) (string, bool) {
	if field == "" {
		return "", false
	}
	for _, r := range field {
		if !unicode.IsNumber(r) {
			return "", false
		}
	}
	n, err := strconv.Atoi(field)
	if err != nil {
		return "", false
	}
	return strconv.Itoa(n), true
}
