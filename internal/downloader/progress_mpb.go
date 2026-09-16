package downloader

import (
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
)

// barState tracks one file's line: absolute positions (the engine
// reports cumulative bytes, so SetCurrent beats delta bookkeeping).
type barState struct {
	bar   *mpb.Bar
	total int64
}

// BarManager draws one live line per concurrent file, mirroring
// TqdmProgressManager (leave=False semantics via dropped lines).
// Already-finished files never create a bar. The mpb container owns
// line placement, so unlike the previous single-writer backend each
// file keeps its own line instead of redrawing shared output.
type BarManager struct {
	mu           sync.Mutex
	cont         *mpb.Progress
	bars         map[string]*barState
	out          io.Writer
	maxPositions int
	disabled     bool
}

// NewBarManager builds a BarManager for up to maxPositions concurrent
// files. Unless force disables it, bars auto-disable when stderr is not
// a TTY (Docker logs, redirects) or NO_PROGRESS is set — updates then
// become no-ops and the per-file Downloaded log lines remain. Bars render
// on stderr, the same stream as logging (like tqdm's default): sharing
// one stream keeps cursor redraws and log lines coordinated instead of
// interleaving into scrollback soup.
func NewBarManager(maxPositions int, forceDisable bool) *BarManager {
	return newBarManagerWithWriter(os.Stderr, maxPositions, forceDisable || autoDisable())
}

// newBarManagerWithWriter is the test seam (buffer output, explicit
// disable flag, no TTY probing).
func newBarManagerWithWriter(out io.Writer, maxPositions int, disabled bool) *BarManager {
	if maxPositions < 1 {
		maxPositions = 1
	}
	m := &BarManager{
		bars:         map[string]*barState{},
		out:          out,
		maxPositions: maxPositions,
		disabled:     disabled,
	}
	if !disabled {
		// WithAutoRefresh: production stderr is a TTY (auto anyway),
		// but explicit refresh also covers buffer writers in tests.
		m.cont = mpb.New(mpb.WithOutput(out), mpb.WithWidth(100), mpb.WithAutoRefresh())
	}
	return m
}

// Update creates (lazily), advances, and completes per-file lines.
func (m *BarManager) Update(fileName string, fileSize, downloaded int64) {
	if m.disabled {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.bars[fileName]
	if !ok {
		if fileSize > 0 && downloaded >= fileSize {
			return // already complete / skipped file: no flash
		}
		total := fileSize
		if total <= 0 {
			total = 1 // unknown size: rescaled on the final update
		}
		st = &barState{total: total, bar: m.cont.AddBar(total,
			mpb.PrependDecorators(decor.Name(shortName(fileName), decor.WC{W: 42})),
			mpb.AppendDecorators(
				decor.Percentage(),
				decor.CountersKibiByte("%d / %d"),
			),
		)}
		m.bars[fileName] = st
	}
	if fileSize > 0 && st.total != fileSize {
		st.total = fileSize
		st.bar.SetTotal(fileSize, false)
	}
	if fileSize > 0 && downloaded >= fileSize {
		// Drop BEFORE the bar completes: mpb's Abort is a no-op on an
		// already-completed bar, so SetCurrent-to-full first would
		// leave a frozen 100% line rendering forever. Dropping here
		// is true leave=False semantics (the line vanishes at 100%).
		m.dropLocked(fileName)
		return
	}
	st.bar.SetCurrent(downloaded)
}

// CloseFile drops one file's line (failure path).
func (m *BarManager) CloseFile(fileName string) {
	if m.disabled {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropLocked(fileName)
}

// CloseAll drops every line (end of a batch). The container persists
// for the next batch; finished lines stay gone (leave=False).
func (m *BarManager) CloseAll() {
	if m.disabled {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name := range m.bars {
		m.dropLocked(name)
	}
	fmt.Fprintln(m.out)
}

// Reset reopens the display for a new batch. (Lines are always dropped
// at batch end, so this is a no-op structurally — it exists for
// interface parity with the Python reset hook.)
func (m *BarManager) Reset() {}

// Disabled reports whether bars are suppressed (tests).
func (m *BarManager) Disabled() bool { return m.disabled }

// LogWriter returns the writer log lines should go to: straight to
// stderr when bars are disabled, otherwise through the mpb container,
// whose Write prints lines above the running bars. Routing logs through
// the container is what keeps cursor redraws and log lines coordinated
// — writing to the terminal past mpb corrupts its row accounting and
// bars end up painted over log lines.
func (m *BarManager) LogWriter() io.Writer {
	if m.disabled || m.cont == nil {
		return os.Stderr
	}
	return m.cont
}

func (m *BarManager) dropLocked(fileName string) {
	if st, ok := m.bars[fileName]; ok {
		delete(m.bars, fileName)
		st.bar.Abort(true)
	}
}
