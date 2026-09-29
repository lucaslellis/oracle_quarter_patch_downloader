package downloader

import (
	"os"
	"unicode/utf8"

	"golang.org/x/term"
)

// Progress is the per-file progress contract, mirroring the
// progress_function(file_name, file_size, total_downloaded) callback
// plus the close_file/close_all/reset hooks the library probes for.
// Implementations must be safe for concurrent use.
type Progress interface {
	Update(fileName string, fileSize, downloaded int64)
	CloseFile(fileName string)
	CloseAll()
	Reset()
}

// PlainProgress logs completion lines only, for --no-progress runs.
// Mirrors the log-line output that remains when bars are disabled.
type PlainProgress struct{}

func (PlainProgress) Update(string, int64, int64) {}
func (PlainProgress) CloseFile(string)            {}
func (PlainProgress) CloseAll()                   {}
func (PlainProgress) Reset()                      {}

func autoDisable() bool {
	return notIn(os.Getenv("NO_PROGRESS"), "", "0") ||
		!term.IsTerminal(int(os.Stderr.Fd()))
}

func notIn(s string, opts ...string) bool {
	for _, o := range opts {
		if s == o {
			return false
		}
	}
	return true
}

// shortName mirrors the tqdm desc=file_name[:40] truncation, but cuts
// on a rune boundary: a raw byte prefix can split a multi-byte rune
// and render as mojibake in the bar name.
func shortName(fileName string) string {
	if len(fileName) <= 40 {
		return fileName
	}
	// Truncate to at most 40 bytes, then drop any trailing partial rune.
	cut := fileName[:40]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}
