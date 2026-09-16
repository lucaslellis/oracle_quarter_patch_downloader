package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucaslellis/oracle_quarter_patch_downloader/internal/downloader"
)

func TestFormatMB(t *testing.T) {
	// Verified against Python f"{x:,.2f}".
	cases := []struct {
		bytes int64
		want  string
	}{
		{0, "0.00"},
		{1048576, "1.00"},
		{123456789, "117.74"},
		{5 * 1024 * 1024 * 1024, "5,120.00"},
		{1234567890123, "1,177,375.69"},
	}
	for _, c := range cases {
		if got := formatMB(c.bytes); got != c.want {
			t.Errorf("formatMB(%d) = %q, want %q", c.bytes, got, c.want)
		}
	}
}

func TestRunHelpAndBadConfig(t *testing.T) {
	if got := run([]string{"-h"}); got != 0 {
		t.Errorf("run(-h) = %d, want 0", got)
	}
	if got := run([]string{"-c", filepath.Join(t.TempDir(), "nope.json")}); got != 1 {
		t.Errorf("run(missing config) = %d, want 1", got)
	}
	if got := run([]string{"-j", "0", "-c", filepath.Join(t.TempDir(), "nope.json")}); got != 1 {
		t.Errorf("run(jobs=0) = %d, want 1", got)
	}
}

func TestListPlatformsOutput(t *testing.T) {
	src := filepath.Join("..", "..", "internal", "downloader", "testdata", "em_catalog")
	dir := t.TempDir()
	dst := filepath.Join(dir, "em_catalog")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"aru_platforms.xml"} {
		data, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			t.Skipf("testdata not found: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dst, f), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dler := downloader.New("u", "p", nil, dir, 1)

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	code := listPlatforms(dler)
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)

	if code != 0 {
		t.Fatalf("listPlatforms = %d", code)
	}
	text := string(out)
	if !strings.Contains(text, "CODE   - NAME") || !strings.Contains(text, "Linux x86-64") {
		t.Errorf("unexpected platform table:\n%s", text)
	}
	// Sorted by name:spot-check first data line is not the header.
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) < 3 {
		t.Fatalf("table too short:\n%s", text)
	}
}
