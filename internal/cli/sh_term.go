package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/term"
)

const maxCSIBufLen = 64

type vtParserState int

const (
	vtGround vtParserState = iota
	vtEscape
	vtEscapeIntermediate
	vtCSI
	vtString
	vtStringEsc
)

// vtStateTracker observes remote terminal output without altering it so that
// abnormal disconnects can emit exact, minimal VT mode resets.
type vtStateTracker struct {
	state         vtParserState
	stringIsOSC   bool
	csiBuf        []byte
	csiOverflow   bool

	altScreen          int
	win32InputMode     bool
	kittyMainPushDepth int
	kittyAltPushDepth  int
	kittyMainBaseFlags int
	kittyAltBaseFlags  int
	modifyOtherKeys    bool
	appKeypad          bool
}

func (t *vtStateTracker) resetTrackedModes() {
	t.altScreen = 0
	t.win32InputMode = false
	t.kittyMainPushDepth = 0
	t.kittyAltPushDepth = 0
	t.kittyMainBaseFlags = 0
	t.kittyAltBaseFlags = 0
	t.modifyOtherKeys = false
	t.appKeypad = false
}

// Observe updates tracked VT emulator state from a chunk of remote output.
// Only 7-bit ESC (0x1b) starts escape sequences so UTF-8 continuation bytes
// such as 0x9b in multibyte characters are never misparsed as CSI.
func (t *vtStateTracker) Observe(data []byte) {
	for _, b := range data {
		switch t.state {
		case vtGround:
			if b == 0x1b {
				t.state = vtEscape
			}
		case vtEscape:
			switch {
			case b == 0x18 || b == 0x1a:
				t.state = vtGround
			case b == 0x1b:
				// Restart escape sequence.
			case b >= 0x20 && b <= 0x2f:
				t.state = vtEscapeIntermediate
			case b == '[':
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = vtCSI
			case b == ']':
				t.stringIsOSC = true
				t.state = vtString
			case b == 'P' || b == 'X' || b == '^' || b == '_':
				t.stringIsOSC = false
				t.state = vtString
			case b >= 0x30 && b <= 0x7e:
				switch b {
				case '=':
					t.appKeypad = true
				case '>':
					t.appKeypad = false
				case 'c':
					t.resetTrackedModes()
				}
				t.state = vtGround
			case b >= 0x80:
				t.state = vtGround
			}
		case vtEscapeIntermediate:
			switch {
			case b == 0x18 || b == 0x1a:
				t.state = vtGround
			case b == 0x1b:
				t.state = vtEscape
			case b >= 0x20 && b <= 0x2f:
				// Collect intermediates.
			case b >= 0x30 && b <= 0x7e:
				t.state = vtGround
			case b >= 0x80:
				t.state = vtGround
			}
		case vtCSI:
			switch {
			case b == 0x18 || b == 0x1a:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = vtGround
			case b == 0x1b:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = vtEscape
			case b >= 0x20 && b <= 0x3f:
				if len(t.csiBuf) < maxCSIBufLen {
					t.csiBuf = append(t.csiBuf, b)
				} else {
					t.csiOverflow = true
				}
			case b >= 0x40 && b <= 0x7e:
				if !t.csiOverflow {
					t.handleCSI(t.csiBuf, b)
				}
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = vtGround
			case b >= 0x80:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = vtGround
			}
		case vtString:
			switch b {
			case 0x18, 0x1a:
				t.state = vtGround
			case 0x1b:
				t.state = vtStringEsc
			case 0x07:
				if t.stringIsOSC {
					t.state = vtGround
				}
			}
		case vtStringEsc:
			switch b {
			case 0x18, 0x1a, '\\':
				t.state = vtGround
			case 0x1b:
				// Stay in vtStringEsc waiting for ST.
			default:
				t.state = vtString
			}
		}
	}
}

func (t *vtStateTracker) handleCSI(raw []byte, final byte) {
	intermStart := len(raw)
	for i, b := range raw {
		if b >= 0x20 && b <= 0x2f {
			intermStart = i
			break
		}
	}
	paramsPart := raw[:intermStart]
	intermPart := raw[intermStart:]
	for _, b := range intermPart {
		if b < 0x20 || b > 0x2f {
			return
		}
	}

	if len(intermPart) == 1 && intermPart[0] == '!' && final == 'p' && len(paramsPart) == 0 {
		t.win32InputMode = false
		t.modifyOtherKeys = false
		t.appKeypad = false
		return
	}
	if len(intermPart) > 0 || len(paramsPart) == 0 {
		if len(intermPart) == 0 && len(paramsPart) == 0 && final == 'u' {
			return
		}
		return
	}

	prefix := paramsPart[0]
	if prefix >= 0x3c && prefix <= 0x3f {
		params := parseCSIParams(paramsPart[1:])
		switch {
		case prefix == '?' && (final == 'h' || final == 'l'):
			set := final == 'h'
			for _, p := range params {
				switch p {
				case 47, 1047, 1049:
					if set {
						t.altScreen = p
					} else {
						t.altScreen = 0
					}
				case 9001:
					t.win32InputMode = set
				}
			}
		case prefix == '>' && final == 'u':
			t.pushKitty()
		case prefix == '<' && final == 'u':
			count := 1
			if len(params) > 0 && params[0] > 0 {
				count = params[0]
			}
			t.popKitty(count)
		case prefix == '=' && final == 'u':
			flags := 0
			if len(params) > 0 {
				flags = params[0]
			}
			mode := 1
			if len(params) > 1 && params[1] > 0 {
				mode = params[1]
			}
			t.setKittyBase(flags, mode)
		case prefix == '>' && final == 'm':
			if len(params) > 0 && params[0] == 4 {
				if len(params) >= 2 {
					t.modifyOtherKeys = params[1] > 0
				} else {
					t.modifyOtherKeys = false
				}
			}
		}
	}
}

func (t *vtStateTracker) pushKitty() {
	if t.altScreen != 0 {
		t.kittyAltPushDepth++
		return
	}
	t.kittyMainPushDepth++
}

func (t *vtStateTracker) popKitty(count int) {
	if count <= 0 {
		count = 1
	}
	depth := &t.kittyMainPushDepth
	if t.altScreen != 0 {
		depth = &t.kittyAltPushDepth
	}
	if *depth <= count {
		*depth = 0
		return
	}
	*depth -= count
}

func (t *vtStateTracker) setKittyBase(flags, mode int) {
	depth := t.kittyMainPushDepth
	base := &t.kittyMainBaseFlags
	if t.altScreen != 0 {
		depth = t.kittyAltPushDepth
		base = &t.kittyAltBaseFlags
	}
	if depth > 0 {
		return
	}
	switch mode {
	case 1:
		*base = flags
	case 2:
		*base |= flags
	case 3:
		*base &^= flags
	}
}

func parseCSIParams(b []byte) []int {
	if len(b) == 0 {
		return nil
	}
	var params []int
	val := 0
	hasDigit := false
	skipSub := false
	for _, ch := range b {
		switch {
		case ch == ';':
			if hasDigit {
				params = append(params, val)
			} else {
				params = append(params, 0)
			}
			val = 0
			hasDigit = false
			skipSub = false
		case ch == ':':
			skipSub = true
		case skipSub:
			// Ignore sub-parameters after ':'.
		case ch >= '0' && ch <= '9':
			hasDigit = true
			if val < 1_000_000 {
				val = val*10 + int(ch-'0')
			}
		}
	}
	if hasDigit {
		params = append(params, val)
	} else if len(b) > 0 && b[len(b)-1] == ';' {
		params = append(params, 0)
	}
	return params
}

func appendKittyReset(b *strings.Builder, pushDepth, baseFlags int) {
	if pushDepth == 1 {
		b.WriteString("\x1b[<u")
	} else if pushDepth > 1 {
		fmt.Fprintf(b, "\x1b[<%du", pushDepth)
	}
	if baseFlags != 0 {
		b.WriteString("\x1b[=0u")
	}
}

// ResetSequence returns an explicit, idempotent VT cleanup sequence for the
// observed session state without sending a destructive full RIS (\x1bc) reset.
func (t *vtStateTracker) ResetSequence() string {
	var b strings.Builder
	if t.state != vtGround {
		b.WriteString("\x1b\\")
	}
	if t.win32InputMode {
		b.WriteString("\x1b[?9001l")
	}
	if t.altScreen != 0 {
		appendKittyReset(&b, t.kittyAltPushDepth, t.kittyAltBaseFlags)
	}
	switch t.altScreen {
	case 1049:
		b.WriteString("\x1b[?1049l")
	case 47:
		b.WriteString("\x1b[?47l")
	default:
		b.WriteString("\x1b[?1047l")
	}
	appendKittyReset(&b, t.kittyMainPushDepth, t.kittyMainBaseFlags)
	if t.modifyOtherKeys {
		b.WriteString("\x1b[>4;0m")
	}
	if t.appKeypad {
		b.WriteString("\x1b>")
	}
	// Mouse tracking modes, focus events, bracketed paste, synchronized output,
	// application cursor keys, cursor visibility, and SGR attributes.
	b.WriteString("\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1015l")
	b.WriteString("\x1b[?1004l")
	b.WriteString("\x1b[?2004l")
	b.WriteString("\x1b[?2026l")
	b.WriteString("\x1b[?1l")
	b.WriteString("\x1b[?25h")
	b.WriteString("\x1b[0m")
	return b.String()
}

type terminalOps struct {
	isTerminal func(fd int) bool
	makeRaw    func(fd int) (*term.State, error)
	restore    func(fd int, state *term.State) error
	getSize    func(fd int) (width, height int, err error)
}

var defaultTerminalOps = terminalOps{
	isTerminal: term.IsTerminal,
	makeRaw:    term.MakeRaw,
	restore:    term.Restore,
	getSize:    term.GetSize,
}

type localTerminal struct {
	stdinFd   int
	rawState  *term.State
	stdout    io.Writer
	stdoutTTY bool
	ops       terminalOps
	vt        vtStateTracker
	once      sync.Once
}

func prepareLocalTerminal(stdin *os.File, stdout io.Writer, stdoutFd int, ops terminalOps) *localTerminal {
	lt := &localTerminal{
		stdinFd:   -1,
		stdout:    stdout,
		stdoutTTY: stdoutFd >= 0 && ops.isTerminal != nil && ops.isTerminal(stdoutFd),
		ops:       ops,
	}
	if stdin != nil {
		stdinFd := int(stdin.Fd())
		if stdinFd >= 0 && ops.isTerminal != nil && ops.isTerminal(stdinFd) && ops.makeRaw != nil {
			if state, err := ops.makeRaw(stdinFd); err == nil {
				lt.stdinFd = stdinFd
				lt.rawState = state
			}
		}
	}
	return lt
}

func (lt *localTerminal) ObserveOutput(p []byte) {
	if lt.stdoutTTY && len(p) > 0 {
		lt.vt.Observe(p)
	}
}

// Restore resets tracked and common VT modes on TTY stdout and restores raw
// mode TTY attributes. Safe to call multiple times; executes at most once.
func (lt *localTerminal) Restore() {
	lt.once.Do(func() {
		if lt.stdoutTTY && lt.stdout != nil {
			_, _ = io.WriteString(lt.stdout, lt.vt.ResetSequence())
		}
		if lt.rawState != nil && lt.ops.restore != nil {
			_ = lt.ops.restore(lt.stdinFd, lt.rawState)
		}
	})
}
