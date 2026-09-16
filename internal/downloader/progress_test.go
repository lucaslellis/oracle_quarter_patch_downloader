package downloader

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/acarl005/stripansi"
)

// enabledManager bypasses TTY detection to exercise the bar lifecycle
// deterministically.
func enabledManager(out *bytes.Buffer) *BarManager {
	return newBarManagerWithWriter(out, 4, false)
}

func TestBarManagerDisabledModes(t *testing.T) {
	if m := NewBarManager(4, true); !m.Disabled() {
		t.Error("forceDisable should disable")
	}
	t.Setenv("NO_PROGRESS", "1")
	if m := NewBarManager(4, false); !m.Disabled() {
		t.Error("NO_PROGRESS=1 should disable")
	}
	// Disabled managers are total no-ops (would panic on nil container
	// use otherwise — they return before touching state).
	m := NewBarManager(4, true)
	m.Update("f.zip", 100, 50)
	m.CloseFile("f.zip")
	m.CloseAll()
	m.Reset()
}

func TestBarManagerDefaultsToStderr(t *testing.T) {
	// Bars must share the logging stream (like tqdm's default) so
	// cursor redraws and log lines stay coordinated.
	m := NewBarManager(4, true) // disabled under test, but wired
	if m.out != os.Stderr {
		t.Errorf("bar output is %T, want os.Stderr", m.out)
	}
}

func TestBarManagerLifecycle(t *testing.T) {
	var buf bytes.Buffer
	m := enabledManager(&buf)
	m.Update("f.zip", 100, 0)  // creates
	m.Update("f.zip", 100, 40) // advances
	if len(m.bars) != 1 {
		t.Fatalf("bars = %d, want 1", len(m.bars))
	}
	m.Update("f.zip", 100, 100) // completes → line dropped
	m.CloseAll()
	if len(m.bars) != 0 {
		t.Errorf("bars = %d, want 0 after completion", len(m.bars))
	}
	m2buf := &bytes.Buffer{}
	m2 := enabledManager(m2buf)
	m2.Update("done.zip", 100, 100) // already complete → no flash
	m2.CloseAll()
	if len(m2.bars) != 0 {
		t.Errorf("complete file created a bar")
	}
	m2.Update("g.zip", 0, 30) // unknown size still tracked
	if len(m2.bars) != 1 {
		t.Errorf("bars = %d, want 1", len(m2.bars))
	}
	m2.CloseFile("g.zip") // failure path drops the line
	if len(m2.bars) != 0 {
		t.Errorf("bars = %d, want 0 after CloseFile", len(m2.bars))
	}
	m2.CloseFile("missing") // no-op, no panic
	m2.CloseAll()           // empty CloseAll, no panic
}

func TestBarManagerConcurrentLines(t *testing.T) {
	// The reported bug: with the old single-writer backend, concurrent
	// files redrew one shared line. With mpb, each file owns a line, so
	// both names must appear in the rendered output.
	var buf bytes.Buffer
	m := newBarManagerWithWriter(&buf, 4, false)
	m.Update("alpha.zip", 100, 30)
	m.Update("beta.zip", 100, 60)
	// Give the render loop a beat to draw both lines.
	deadline := time.Now().Add(3 * time.Second)
	for {
		plain := stripansi.Strip(buf.String())
		if strings.Contains(plain, "alpha.zip") && strings.Contains(plain, "beta.zip") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both filenames not rendered, got:\n%q", plain)
		}
		time.Sleep(20 * time.Millisecond)
	}
	m.CloseAll()
}

func TestShortName(t *testing.T) {
	if got := shortName("abc"); got != "abc" {
		t.Errorf("got %q", got)
	}
	if got := shortName(strings.Repeat("x", 50)); len(got) != 40 {
		t.Errorf("len = %d, want 40", len(got))
	}
}

func TestPlainProgressNoop(t *testing.T) {
	var p Progress = PlainProgress{}
	p.Update("f", 1, 1)
	p.CloseFile("f")
	p.CloseAll()
	p.Reset()
}

func TestLogWriterRouting(t *testing.T) {
	// Disabled: straight to stderr.
	m := NewBarManager(4, true)
	if m.LogWriter() != os.Stderr {
		t.Errorf("disabled LogWriter is %T, want os.Stderr", m.LogWriter())
	}
	// Enabled: through the container; lines arrive (flushed on the
	// refresh cycle, so poll briefly).
	var buf bytes.Buffer
	m2 := newBarManagerWithWriter(&buf, 4, false)
	w := m2.LogWriter()
	if w == nil {
		t.Fatal("enabled LogWriter is nil")
	}
	if _, err := io.WriteString(w, "hello-log-line\n"); err != nil {
		t.Fatalf("LogWriter write: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if strings.Contains(stripansi.Strip(buf.String()), "hello-log-line") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log line never flushed, got:\n%q", buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	m2.CloseAll()
}
