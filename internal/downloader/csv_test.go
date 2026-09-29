package downloader

import (
	"strings"
	"testing"
)

func TestIsDataLine(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"35643192,foo,desc,group,809", true},
		{"", false},
		{"   ", false},
		{"# comment", false},
		{"   # indented comment", false},
		{"\t# tabbed comment", false},
	}
	for _, c := range cases {
		if got := isDataLine(c.line); got != c.want {
			t.Errorf("isDataLine(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestParseCSVList(t *testing.T) {
	body := `# a comment

35643192,foo,GIRU 19.26,gi,Linux x86-64
   # indented comment
bad,only,three,cols
6880880,bar,OPatch tool,opatch,
`
	entries, warnings, err := ParseCSVList(strings.NewReader(body))
	if err != nil {
		t.Fatalf("ParseCSVList: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(entries), entries)
	}
	if entries[0].PatchNumber != "35643192" || entries[0].Group != "gi" ||
		entries[0].PlatformField != "Linux x86-64" {
		t.Errorf("unexpected first entry: %+v", entries[0])
	}
	if entries[1].Description != "OPatch tool" || entries[1].PlatformField != "" {
		t.Errorf("blank platform must be preserved raw: %+v", entries[1])
	}
	if len(warnings) != 1 || warnings[0] != "Skipping as line doesn't have 5 columns: bad,only,three,cols" {
		t.Errorf("unexpected warnings: %q", warnings)
	}
}

// TestIsIgnored covers the `ignored` column (column 2): `CPU` and
// `version` skip the line, blank downloads it.
func TestIsIgnored(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"", false},
		{"   ", false},
		{"CPU", true},
		{"cpu", true},
		{" CPU ", true},
		{"Version", true},
		{"VERSION", true},
		{"no", false},
		{"yes", false},
	} {
		e := CSVPatchEntry{Ignored: tc.val}
		if got := e.IsIgnored(); got != tc.want {
			t.Errorf("IsIgnored(%q) = %v, want %v", tc.val, got, tc.want)
		}
	}
}

func TestResolveCSVPlatform(t *testing.T) {
	platforms := map[string]string{"809": "Linux x86-64", "912": "Oracle Solaris on SPARC (64-bit)"}
	cases := []struct {
		field    string
		wantCode string
		wantSkip bool
	}{
		{"809", "809", false},
		{"0809", "809", false}, // int()-normalized, verbatim
		{"Linux x86-64", "809", false},
		{"", "2000", false},         // blank -> generic
		{"   ", "2000", false},      // whitespace-only -> generic
		{" 809 ", "", true},         // padded numerics are NOT numeric, verbatim
		{"Linux x86-64 ", "", true}, // name match is on the raw field
		{"+809", "", true},
		{"No Such OS", "", true},
	}
	for _, c := range cases {
		code, skip := ResolveCSVPlatform(platforms, c.field)
		if code != c.wantCode || skip != c.wantSkip {
			t.Errorf("ResolveCSVPlatform(%q) = (%q, %v), want (%q, %v)",
				c.field, code, skip, c.wantCode, c.wantSkip)
		}
	}
}

func TestCSVPlatformWarning(t *testing.T) {
	// Verbatim message, stray `}` included.
	want := "Platform (No Such OS) for patch 123} is missing. Skipping this line."
	if got := CSVPlatformWarning("No Such OS", "123"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
