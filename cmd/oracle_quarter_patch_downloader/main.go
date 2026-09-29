// Command oracle_quarter_patch_downloader downloads Oracle quarterly
// patches (ARU catalog). Go port of oracle_quarter_patch_downloader.py.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sort"

	flag "github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/lucaslellis/oracle_quarter_patch_downloader/internal/downloader"
)

// version is stamped at release time via:
//
//	go build -ldflags "-X main.version=vX.Y.Z" ./...
var version = "dev"

// ahfPatchNumber / opatchPatchNumber mirror _AHF_PATCH_NUMBER /
// _OPATCH_PATCH_NUMBER.
const (
	ahfPatchNumber    = "30166242"
	opatchPatchNumber = "6880880"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	opts, err := ParseOptions(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0 // -h, like argparse
	}
	if err != nil {
		// flag package already printed the error + usage; exit 2
		// like argparse.
		return 2
	}
	if err := ValidateOptions(opts); err != nil {
		slog.Error(err.Error())
		return 1
	}

	level := slog.LevelInfo
	if opts.DebugMode {
		level = slog.LevelDebug
	}
	// Phase 1: log straight to stderr (logon/catalog run before any
	// bar exists, so there is nothing to coordinate with yet).
	setupLogging(level, os.Stderr)

	configPath := opts.ConfigFile
	if configPath == "" {
		configPath = DefaultConfigPath()
	}
	slog.Debug(fmt.Sprintf("Using config file: %s", configPath))
	patchListMode := opts.PatchListFile != ""
	cfg, err := downloader.LoadConfig(configPath, patchListMode)
	if err != nil {
		slog.Error(err.Error())
		return 1
	}

	username := downloader.ResolveUsername(opts.OracleUsername, cfg.Username)
	password, err := downloader.ResolvePassword(opts.OraclePassword, cfg.Password, promptPassword)
	if err != nil {
		slog.Error(fmt.Sprintf("Not able to read Oracle Support password: %s", err))
		return 1
	}

	dler := downloader.New(username, password, cfg.Platforms, cfg.TargetDir, opts.Jobs)

	if opts.RefreshCatalog {
		slog.Debug("Cleaning up the em_catalog* files")
		dler.CleanupResources()
		slog.Debug("Finished")
	}

	fmt.Println("Initializing Downloader.")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	total, err := dler.InitializeDownloader(ctx, downloader.UpdatesBaseURL, patchListMode)
	if err != nil {
		return failInit(ctx, err)
	}

	if opts.ListPlatformsOnly {
		return listPlatforms(dler)
	}

	prog := downloader.NewBarManager(opts.Jobs, opts.NoProgress)
	// No deferred CloseAll: RunDownloadTasks/RunDownloadSequential own
	// the batch lifecycle and close their own display. A second
	// CloseAll here emitted an extra blank separator line per run.
	// Phase 2: route logs through the bar container so lines print
	// above the running bars (a no-op returning stderr when disabled).
	setupLogging(level, prog.LogWriter())
	if patchListMode {
		slog.Debug(fmt.Sprintf("File %s passed", opts.PatchListFile))
		n, err := runPatchList(ctx, dler, opts, prog)
		total += n
		if err != nil {
			return failRun(ctx, err)
		}
	} else {
		n, err := runRecommended(ctx, dler, cfg, opts, prog)
		total += n
		if err != nil {
			return failRun(ctx, err)
		}
	}

	fmt.Printf("Total downloaded ~ %s MB\n", formatMB(total))
	return 0
}

// setupLogging installs the default slog handler at level writing to
// out (see the two-phase setup in run()).
func setupLogging(level slog.Level, out io.Writer) {
	slog.SetDefault(slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level})))
}

// failInit mirrors main()'s init error handling: interrupts → 130,
// connect failures → fatal + 1.
func failInit(ctx context.Context, err error) int {
	if ctx.Err() != nil {
		return interrupted()
	}
	slog.Error(fmt.Sprintf("Not able to connect to updates.oracle.com\nError message: %s", err))
	return 1
}

// failRun maps run-phase errors: interrupts → 130, anything else → 1
// (the Python side would traceback out with exit 1).
func failRun(ctx context.Context, err error) int {
	if ctx.Err() != nil {
		return interrupted()
	}
	slog.Error(err.Error())
	return 1
}

// interrupted mirrors the three `except KeyboardInterrupt` sites: blank
// line, warning, exit 130.
func interrupted() int {
	fmt.Println()
	slog.Warn("Interrupted by user")
	return 130
}

func listPlatforms(dler *downloader.Downloader) int {
	platforms, err := dler.ListAllPlatforms()
	if err != nil {
		slog.Error(err.Error())
		return 1
	}
	type entry struct{ code, name string }
	entries := make([]entry, 0, len(platforms))
	for code, name := range platforms {
		entries = append(entries, entry{code, name})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	if len(entries) > 0 {
		fmt.Println("CODE   - NAME")
		fmt.Println("==========================================================")
		for _, e := range entries {
			fmt.Printf("%-6s - %s\n", e.code, e.name)
		}
	}
	return 0
}

// runPatchList mirrors handle_file's download loop: CSV parsing,
// platform resolution, per-line downloads. Warnings mirror the Python
// log lines.
func runPatchList(ctx context.Context, dler *downloader.Downloader, opts *Options, prog downloader.Progress) (int64, error) {
	fh, err := os.Open(opts.PatchListFile)
	if err != nil {
		return 0, err
	}
	defer fh.Close()
	entries, warnings, err := downloader.ParseCSVList(fh)
	if err != nil {
		return 0, err
	}
	for _, w := range warnings {
		slog.Warn(w)
	}
	platforms, err := dler.ListAllPlatforms()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, e := range entries {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		slog.Debug(fmt.Sprintf("Downloading Patch %s for platform %s", e.PatchNumber, e.PlatformField))
		if e.IsIgnored() {
			slog.Debug(fmt.Sprintf("Skipping patch %s: ignored column is %q", e.PatchNumber, e.Ignored))
			continue
		}
		code, skip := downloader.ResolveCSVPlatform(platforms, e.PlatformField)
		if skip {
			slog.Warn(downloader.CSVPlatformWarning(e.PlatformField, e.PatchNumber))
			continue
		}
		n, err := dler.DownloadPatchFiles(ctx, downloader.UpdatesBaseURL, e.PatchNumber, code, e.Group, prog, opts.DryRunMode, e.Description)
		if err != nil {
			return total, err
		}
		if n == 0 {
			slog.Warn(fmt.Sprintf("No data downloaded for patch %s platform %s.", e.PatchNumber, e.PlatformField))
		}
		total += n
	}
	return total, nil
}

// runRecommended mirrors main()'s recommended-patches flow: AHF, OPatch,
// then the quarter walk.
func runRecommended(ctx context.Context, dler *downloader.Downloader, cfg *downloader.Config, opts *Options, prog downloader.Progress) (int64, error) {
	var total int64
	n, err := dler.DownloadOraclePatch(ctx, downloader.UpdatesBaseURL, ahfPatchNumber, downloader.PatchTypeAHF, prog, opts.DryRunMode)
	if err != nil {
		return total, err
	}
	total += n
	n, err = dler.DownloadOraclePatch(ctx, downloader.UpdatesBaseURL, opatchPatchNumber, downloader.PatchTypeOPatch, prog, opts.DryRunMode)
	if err != nil {
		return total, err
	}
	total += n
	n, err = dler.DownloadQuarterPatches(ctx, downloader.UpdatesBaseURL, cfg.IgnoredReleases, cfg.IgnoredDescriptionWords, prog, opts.DryRunMode)
	if err != nil {
		return total, err
	}
	total += n
	return total, nil
}

// formatMB mirrors Python's f"{bytes/1024/1024:,.2f}" (thousands
// separators included).
func formatMB(total int64) string {
	s := fmt.Sprintf("%.2f", float64(total)/1024/1024)
	intPart, frac := s, ""
	if i := len(s) - 3; i > 0 {
		intPart, frac = s[:i], s[i:]
	}
	var b []byte
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b = append(b, ',')
		}
		b = append(b, byte(c))
	}
	return string(b) + frac
}

// promptPassword reads the Oracle Support password without echo,
// mirroring getpass.getpass(prompt="Oracle Support Password: ").
func promptPassword() (string, error) {
	fmt.Fprint(os.Stderr, "Oracle Support Password: ")
	pass, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	return string(pass), nil
}
