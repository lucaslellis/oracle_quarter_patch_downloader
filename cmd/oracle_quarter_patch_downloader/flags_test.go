package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func parse(t *testing.T, args ...string) *Options {
	t.Helper()
	opts, err := ParseOptions(args, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("ParseOptions(%q): %v", args, err)
	}
	return opts
}

func TestFlagDefaults(t *testing.T) {
	opts := parse(t)
	if opts.DryRunMode || opts.DebugMode || opts.ListPlatformsOnly ||
		opts.RefreshCatalog || opts.NoProgress {
		t.Errorf("bools default false: %+v", opts)
	}
	if opts.Jobs != 4 {
		t.Errorf("Jobs = %d, want 4", opts.Jobs)
	}
	if opts.PatchListFile != "" || opts.ConfigFile != "" ||
		opts.OraclePassword != "" || opts.OracleUsername != "" {
		t.Errorf("strings default empty: %+v", opts)
	}
}

func TestFlagForms(t *testing.T) {
	if got := parse(t, "--dry-run", "--debug", "-l", "-r", "--no-progress"); !got.DryRunMode ||
		!got.DebugMode || !got.ListPlatformsOnly || !got.RefreshCatalog || !got.NoProgress {
		t.Errorf("long/short bools: %+v", got)
	}
	if got := parse(t, "--list-platforms-only", "--refresh-catalog"); !got.ListPlatformsOnly || !got.RefreshCatalog {
		t.Errorf("long bool aliases: %+v", got)
	}
	if got := parse(t, "-f", "p.csv", "-c", "c.json", "-u", "user", "-j", "2"); got.PatchListFile != "p.csv" ||
		got.ConfigFile != "c.json" || got.OracleUsername != "user" || got.Jobs != 2 {
		t.Errorf("short values: %+v", got)
	}
	if got := parse(t, "--config=c.json", "--user=user", "--jobs=1"); got.ConfigFile != "c.json" ||
		got.OracleUsername != "user" || got.Jobs != 1 {
		t.Errorf("long=value: %+v", got)
	}
	if got := parse(t, "-p", "secret"); got.OraclePassword != "secret" {
		t.Errorf("-p secret: %+v", got)
	}
	if got := parse(t, "--password=hunter2"); got.OraclePassword != "hunter2" {
		t.Errorf("--password=: %+v", got)
	}
}

func TestBarePasswordMeansPrompt(t *testing.T) {
	// argparse nargs="?" const="*": bare -p prompts.
	for _, args := range [][]string{{"-p"}, {"--password"}, {"-p", "-l"}, {"--debug", "-p"}} {
		if got := parse(t, args...); got.OraclePassword != "*" {
			t.Errorf("ParseOptions(%q).OraclePassword = %q, want *", args, got.OraclePassword)
		}
	}
	// A "-" value is still a value, not a flag.
	if got := parse(t, "-p", "-"); got.OraclePassword != "-" {
		t.Errorf("-p -: got %q", got.OraclePassword)
	}
}

func TestFlagErrors(t *testing.T) {
	var buf bytes.Buffer
	if _, err := ParseOptions([]string{"--bogus"}, &buf); err == nil {
		t.Error("unknown flag: expected error")
	}
	if _, err := ParseOptions([]string{"extra-positional"}, &buf); err == nil {
		t.Error("positional arg: expected error")
	}
}

func TestValidateJobs(t *testing.T) {
	if err := ValidateOptions(&Options{Jobs: 1}); err != nil {
		t.Errorf("jobs=1 valid: %v", err)
	}
	if err := ValidateOptions(&Options{Jobs: 0}); err == nil ||
		!strings.Contains(err.Error(), "Invalid --jobs value") {
		t.Errorf("jobs=0: got %v", err)
	}
}

func TestHelpListsAllFlags(t *testing.T) {
	var buf bytes.Buffer
	_, _ = ParseOptions([]string{"-h"}, &buf)
	out := buf.String()
	for _, want := range []string{
		"usage:", "--dry-run", "--debug", "-f PATCH_LIST_FILE",
		"-c CONFIG_FILE", "--config", "-p [ORACLE_PASSWORD]", "--password",
		"-u ORACLE_USERNAME", "--user", "-l", "--list-platforms-only",
		"-r", "--refresh-catalog", "-j JOBS", "--jobs", "--no-progress",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("help missing %q:\n%s", want, out)
		}
	}
}

func TestDefaultConfigPath(t *testing.T) {
	if base := filepath.Base(DefaultConfigPath()); base != "config.json" {
		t.Errorf("base = %q, want config.json", base)
	}
}
