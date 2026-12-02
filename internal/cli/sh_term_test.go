package cli

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"golang.org/x/term"
)

func TestVTStateTrackerBaseline(t *testing.T) {
	var vt vtStateTracker
	seq := vt.ResetSequence()

	for _, want := range []string{
		"\x1b[?9l",
		"\x1b[?1000l",
		"\x1b[?1002l",
		"\x1b[?1003l",
		"\x1b[?1006l",
		"\x1b[?1015l",
		"\x1b[?1004l",
		"\x1b[?2004l",
		"\x1b[?2026l",
		"\x1b[?1l",
		"\x1b[?1047l",
		"\x1b[?25h",
		"\x1b[0m",
	} {
		if !strings.Contains(seq, want) {
			t.Fatalf("baseline reset missing %q in %q", want, seq)
		}
	}

	for _, unwanted := range []string{
		"\x1bc",
		"\x1b[?9001l",
		"\x1b[<u",
		"\x1b[=0u",
		"\x1b[>4;0m",
		"\x1b[?1049l",
		"\x1b>",
	} {
		if strings.Contains(seq, unwanted) {
			t.Fatalf("baseline reset unexpectedly contained %q in %q", unwanted, seq)
		}
	}
}

func TestVTStateTrackerWin32InputMode(t *testing.T) {
	t.Run("single chunk enable", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[?9001h"))
		if !strings.Contains(vt.ResetSequence(), "\x1b[?9001l") {
			t.Fatalf("expected win32 input reset, got %q", vt.ResetSequence())
		}
	})

	t.Run("split across chunks", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[?90"))
		vt.Observe([]byte("01h"))
		if !strings.Contains(vt.ResetSequence(), "\x1b[?9001l") {
			t.Fatalf("expected split win32 input reset, got %q", vt.ResetSequence())
		}
	})

	t.Run("combined private params", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[?1004;9001h"))
		if !strings.Contains(vt.ResetSequence(), "\x1b[?9001l") {
			t.Fatalf("expected combined win32 input reset, got %q", vt.ResetSequence())
		}
	})

	t.Run("disabled cleanly", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[?9001h\x1b[?9001l"))
		if strings.Contains(vt.ResetSequence(), "\x1b[?9001l") {
			t.Fatalf("unexpected win32 input reset after disable: %q", vt.ResetSequence())
		}
	})
}

func TestVTStateTrackerKittyKeyboardProtocol(t *testing.T) {
	t.Run("single push", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[>1u"))
		if !strings.Contains(vt.ResetSequence(), "\x1b[<u") {
			t.Fatalf("expected single kitty pop, got %q", vt.ResetSequence())
		}
	})

	t.Run("multiple pushes and partial pop", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[>1u\x1b[>3u\x1b[>7u\x1b[<2u"))
		seq := vt.ResetSequence()
		if !strings.Contains(seq, "\x1b[<u") || strings.Contains(seq, "\x1b[<3u") {
			t.Fatalf("expected single remaining kitty pop, got %q", seq)
		}

		vt.Observe([]byte("\x1b[>1u\x1b[>2u"))
		seq = vt.ResetSequence()
		if !strings.Contains(seq, "\x1b[<3u") {
			t.Fatalf("expected 3 kitty pops, got %q", seq)
		}
	})

	t.Run("base flags", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[=1;1u"))
		if !strings.Contains(vt.ResetSequence(), "\x1b[=0u") {
			t.Fatalf("expected kitty base flags reset, got %q", vt.ResetSequence())
		}
		vt.Observe([]byte("\x1b[=1;3u"))
		if strings.Contains(vt.ResetSequence(), "\x1b[=0u") {
			t.Fatalf("unexpected kitty base flags reset after clearing flags: %q", vt.ResetSequence())
		}
	})

	t.Run("separate main and alt screen stacks", func(t *testing.T) {
		var vt vtStateTracker
		// Push once on main, enter alt 1049, push twice on alt and set base on alt.
		vt.Observe([]byte("\x1b[>1u\x1b[?1049h\x1b[=3;1u\x1b[>2u\x1b[>4u"))
		seq := vt.ResetSequence()
		altPopIdx := strings.Index(seq, "\x1b[<2u")
		altExitIdx := strings.Index(seq, "\x1b[?1049l")
		mainPopIdx := strings.Index(seq, "\x1b[<u")
		if altPopIdx < 0 || altExitIdx < 0 || mainPopIdx < 0 {
			t.Fatalf("missing expected kitty/alt sequences in %q", seq)
		}
		if !(altPopIdx < altExitIdx && altExitIdx < mainPopIdx) {
			t.Fatalf("unexpected order in %q: altPop=%d altExit=%d mainPop=%d", seq, altPopIdx, altExitIdx, mainPopIdx)
		}
	})
}

func TestVTStateTrackerModifyOtherKeys(t *testing.T) {
	var vt vtStateTracker
	vt.Observe([]byte("\x1b[>4;2m"))
	if !strings.Contains(vt.ResetSequence(), "\x1b[>4;0m") {
		t.Fatalf("expected modifyOtherKeys reset, got %q", vt.ResetSequence())
	}

	vt.Observe([]byte("\x1b[>4;0m"))
	if strings.Contains(vt.ResetSequence(), "\x1b[>4;0m") {
		t.Fatalf("unexpected modifyOtherKeys reset after level 0: %q", vt.ResetSequence())
	}

	vt.Observe([]byte("\x1b[>4;1m\x1b[>4m"))
	if strings.Contains(vt.ResetSequence(), "\x1b[>4;0m") {
		t.Fatalf("unexpected modifyOtherKeys reset after CSI > 4 m: %q", vt.ResetSequence())
	}
}

func TestVTStateTrackerAltScreenAndAppKeypad(t *testing.T) {
	t.Run("1049", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[?1049h"))
		if !strings.Contains(vt.ResetSequence(), "\x1b[?1049l") {
			t.Fatalf("expected 1049l, got %q", vt.ResetSequence())
		}
	})

	t.Run("47", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[?47h"))
		if !strings.Contains(vt.ResetSequence(), "\x1b[?47l") {
			t.Fatalf("expected 47l, got %q", vt.ResetSequence())
		}
	})

	t.Run("entered then exited", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b[?1049h\x1b[?1049l"))
		seq := vt.ResetSequence()
		if strings.Contains(seq, "\x1b[?1049l") || !strings.Contains(seq, "\x1b[?1047l") {
			t.Fatalf("expected safe 1047l fallback after exiting alt screen, got %q", seq)
		}
	})

	t.Run("app keypad", func(t *testing.T) {
		var vt vtStateTracker
		vt.Observe([]byte("\x1b="))
		if !strings.Contains(vt.ResetSequence(), "\x1b>") {
			t.Fatalf("expected app keypad reset, got %q", vt.ResetSequence())
		}
		vt.Observe([]byte("\x1b>"))
		if strings.Contains(vt.ResetSequence(), "\x1b>") {
			t.Fatalf("unexpected app keypad reset after exit: %q", vt.ResetSequence())
		}
	})
}

func TestVTStateTrackerInterruptedSequences(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chunk []byte
	}{
		{"escape", []byte("hello\x1b")},
		{"csi", []byte("hello\x1b[?90")},
		{"osc", []byte("hello\x1b]0;title")},
		{"dcs", []byte("hello\x1bPqdata")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var vt vtStateTracker
			vt.Observe(tc.chunk)
			seq := vt.ResetSequence()
			if !strings.HasPrefix(seq, "\x1b\\") {
				t.Fatalf("expected ST prefix for %s, got %q", tc.name, seq)
			}
		})
	}
}

func TestVTStateTrackerUTF8Safety(t *testing.T) {
	// 'ț' is 0xc8 0x9b, '中' is 0xe4 0xb8 0xad; also include raw 0x9b continuation byte.
	// Neither may enter CSI state or trigger an interrupted ST prefix.
	var vt vtStateTracker
	data := []byte("中文输入測試 \xc8\x9b \xe2\x9b\x84 ?9001h")
	if !bytes.Contains(data, []byte{0x9b}) {
		t.Fatal("test fixture missing 0x9b byte")
	}
	vt.Observe(data)
	seq := vt.ResetSequence()
	if strings.HasPrefix(seq, "\x1b\\") {
		t.Fatalf("UTF-8 0x9b falsely entered escape/CSI state: %q", seq)
	}
	if strings.Contains(seq, "\x1b[?9001l") {
		t.Fatalf("UTF-8 0x9b falsely parsed '?9001h': %q", seq)
	}
}

type shTermFailingWriter struct{}

func (shTermFailingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestLocalTerminalRestoreIdempotentAndFaultTolerant(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	stdinFd := int(r.Fd())
	stdoutFd := 999
	restoreCalls := 0
	ops := terminalOps{
		isTerminal: func(fd int) bool { return fd == stdinFd || fd == stdoutFd },
		makeRaw:    func(fd int) (*term.State, error) { return &term.State{}, nil },
		restore: func(fd int, state *term.State) error {
			restoreCalls++
			return nil
		},
	}

	var out bytes.Buffer
	lt := prepareLocalTerminal(r, &out, stdoutFd, ops)
	lt.ObserveOutput([]byte("\x1b[?9001h"))
	lt.Restore()
	lt.Restore()

	if restoreCalls != 1 {
		t.Fatalf("restore calls = %d, want 1", restoreCalls)
	}
	if !strings.Contains(out.String(), "\x1b[?9001l") {
		t.Fatalf("missing VT reset on TTY stdout: %q", out.String())
	}

	// Even when stdout fails, TTY restore must still run.
	restoreCalls = 0
	ltFail := prepareLocalTerminal(r, shTermFailingWriter{}, stdoutFd, ops)
	ltFail.Restore()
	if restoreCalls != 1 {
		t.Fatalf("restore calls after stdout write failure = %d, want 1", restoreCalls)
	}

	// Non-TTY stdout must receive zero escape bytes.
	var nonTTY bytes.Buffer
	ltNonTTY := prepareLocalTerminal(r, &nonTTY, -1, ops)
	ltNonTTY.ObserveOutput([]byte("\x1b[?9001h"))
	ltNonTTY.Restore()
	if nonTTY.Len() != 0 {
		t.Fatalf("non-TTY stdout received unexpected bytes: %q", nonTTY.String())
	}
}
