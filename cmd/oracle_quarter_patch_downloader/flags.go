// Package main is the CLI entrypoint. Go port of
// oracle_quarter_patch_downloader.py (incremental: flag parsing, config
// load and credential resolution work; actual downloads arrive with the
// downloader engine).
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	flag "github.com/spf13/pflag"
)

// Options mirrors read_cli_args().
type Options struct {
	DryRunMode        bool
	DebugMode         bool
	PatchListFile     string
	ConfigFile        string
	OraclePassword    string
	OracleUsername    string
	ListPlatformsOnly bool
	RefreshCatalog    bool
	Jobs              int
	NoProgress        bool
}

const cliDescription = "Downloads Oracle recommended patches for the current " +
	"quarter. Alternatively download patches specified in a csv file."

// usage mirrors the argparse layout (usage line + description + options).
func usage(fs *flag.FlagSet) {
	// prog name matches the Python script for a familiar -h.
	fmt.Fprintf(fs.Output(), "usage: %s [-h] [--dry-run] [--debug] "+
		"[-f PATCH_LIST_FILE] [-c CONFIG_FILE] [-p [ORACLE_PASSWORD]] "+
		"[-u ORACLE_USERNAME] [-l] [-r] [-j JOBS] [--no-progress]\n\n%s\n\noptions:\n",
		"oracle_quarter_patch_downloader", cliDescription)
	printFlag(fs, "--dry-run", "Returns the amount that will be downloaded (in MB) but does not download the patches")
	printFlag(fs, "--debug", "Increases the level of information during the execution")
	printFlag(fs, "-f PATCH_LIST_FILE", "Download the list of patches in the specified CSV file. See patches.csv.template for an example. If this is not specified, the recomended patches are downloaded.")
	printFlag(fs, "-c CONFIG_FILE, --config CONFIG_FILE", "Path to the JSON config file. Defaults to config.json in the executable directory.")
	printFlag(fs, "-p [ORACLE_PASSWORD], --password [ORACLE_PASSWORD]", "Oracle support password. Prompted if not specified on command line. Read from the ORACLE_PASSWORD env var or json config if omitted (prefer the env var in scripts: -p is visible to other processes).")
	printFlag(fs, "-u ORACLE_USERNAME, --user ORACLE_USERNAME", "Username to connect to Oracle Support. Read from json config if omitted.")
	printFlag(fs, "-l, --list-platforms-only", "Only prints the list of platform codes and names")
	printFlag(fs, "-r, --refresh-catalog", "Forcefully download a new em_catalog.zip")
	printFlag(fs, "-j JOBS, --jobs JOBS", "Maximum number of parallel file downloads. Large files are additionally split into parallel Range segments when the server honors them. Use 1 for sequential downloads. Defaults to 4.")
	printFlag(fs, "--no-progress", "Disable per-file progress bars and use plain log lines instead (also auto-disabled when stdout is not a TTY or NO_PROGRESS is set).")
	printFlag(fs, "-h, --help", "Show this help message and exit")
}

func printFlag(fs *flag.FlagSet, spec, help string) {
	fmt.Fprintf(fs.Output(), "  %-42s %s\n", spec, help)
}

// ParseOptions parses CLI args, mirroring read_cli_args(). The returned
// error covers flag-syntax failures (exit 2, like argparse) and
// flag.ErrHelp for -h (exit 0, like argparse); semantic validation
// (Jobs >= 1) is ValidateOptions.
func ParseOptions(args []string, output io.Writer) (*Options, error) {
	opts := &Options{}
	fs := flag.NewFlagSet("oracle_quarter_patch_downloader", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() { usage(fs) }
	fs.BoolVar(&opts.DryRunMode, "dry-run", false, "")
	fs.BoolVar(&opts.DebugMode, "debug", false, "")
	// -f has no long form on the Python side, so the pflag long name is
	// "f" too: the visible surface stays exactly "-f".
	fs.StringVarP(&opts.PatchListFile, "f", "f", "", "")
	fs.StringVarP(&opts.ConfigFile, "config", "c", "", "")
	fs.StringVarP(&opts.OraclePassword, "password", "p", "", "")
	// argparse nargs="?" const="*": a bare -p/--password (end of args, or
	// followed by another flag) means "prompt". pflag's NoOptDefVal cannot
	// express this — it would also stop `-p secret` consuming its value —
	// so the single unsupported spelling is rewritten up front (below).
	fs.StringVarP(&opts.OracleUsername, "user", "u", "", "")
	fs.BoolVarP(&opts.ListPlatformsOnly, "list-platforms-only", "l", false, "")
	fs.BoolVarP(&opts.RefreshCatalog, "refresh-catalog", "r", false, "")
	fs.IntVarP(&opts.Jobs, "jobs", "j", 4, "")
	fs.BoolVar(&opts.NoProgress, "no-progress", false, "")
	if err := fs.Parse(rewriteBarePasswordFlag(args)); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments: %s", joinArgs(fs.Args()))
	}
	return opts, nil
}

// rewriteBarePasswordFlag emulates argparse nargs="?" const="*": a bare
// -p/--password (end of args, or followed by another flag token) means
// "prompt" and is rewritten to the explicit --password=* spelling, which
// pflag parses natively. A following "-" still counts as a value.
func rewriteBarePasswordFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for i, a := range args {
		if (a == "-p" || a == "--password") &&
			(i+1 >= len(args) || isFlagToken(args[i+1])) {
			out = append(out, "--password=*")
			continue
		}
		out = append(out, a)
	}
	return out
}

// isFlagToken reports whether s looks like another flag (a lone "-"
// counts as a value, mirroring argparse).
func isFlagToken(s string) bool {
	return len(s) > 1 && strings.HasPrefix(s, "-")
}

func joinArgs(args []string) string {
	out := ""
	for i, a := range args {
		if i > 0 {
			out += " "
		}
		out += a
	}
	return out
}

// ValidateOptions mirrors main()'s jobs check.
func ValidateOptions(opts *Options) error {
	if opts.Jobs < 1 {
		return fmt.Errorf("Invalid --jobs value: must be an integer >= 1")
	}
	return nil
}

// DefaultConfigPath mirrors the sys.path[0]/config.json default: the
// config lives next to the executable unless -c overrides it.
func DefaultConfigPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "config.json"
	}
	return filepath.Join(filepath.Dir(exe), "config.json")
}
