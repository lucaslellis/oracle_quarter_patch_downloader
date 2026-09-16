package downloader

import (
	"fmt"
	"log/slog"
)

// Printf-style helpers over slog, keeping the Python log-message texts
// verbatim while gaining level control (debug iff --debug in the CLI).
func debugf(format string, args ...any) { slog.Debug(fmt.Sprintf(format, args...)) }
func infof(format string, args ...any)  { slog.Info(fmt.Sprintf(format, args...)) }
func warnf(format string, args ...any)  { slog.Warn(fmt.Sprintf(format, args...)) }
func errorf(format string, args ...any) { slog.Error(fmt.Sprintf(format, args...)) }
