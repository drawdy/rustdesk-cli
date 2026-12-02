package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4nkitd/rustdesk-cli/internal/hbb"
	"golang.org/x/term"
)

type readResult struct {
	data []byte
	err  error
}

type mockInteractiveSession struct {
	reads  chan readResult
	writes chan []byte

	mu               sync.Mutex
	closed           bool
	closeCalls       int
	writesAfterClose int
	writeErr         error
}

func newMockInteractiveSession() *mockInteractiveSession {
	return &mockInteractiveSession{
		reads:  make(chan readResult, 16),
		writes: make(chan []byte, 16),
	}
}

func (m *mockInteractiveSession) Read(p []byte) (int, error) {
	res, ok := <-m.reads
	if !ok {
		return 0, net.ErrClosed
	}
	if len(res.data) > 0 {
		n := copy(p, res.data)
		return n, res.err
	}
	return 0, res.err
}

func (m *mockInteractiveSession) Write(p []byte) (int, error) {
	m.mu.Lock()
	closed := m.closed
	werr := m.writeErr
	if closed {
		m.writesAfterClose++
		m.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	m.mu.Unlock()
	if werr != nil {
		return 0, werr
	}
	cp := append([]byte(nil), p...)
	m.writes <- cp
	return len(p), nil
}

func (m *mockInteractiveSession) Resize(rows, cols uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return io.ErrClosedPipe
	}
	return nil
}

func (m *mockInteractiveSession) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeCalls++
	if !m.closed {
		m.closed = true
		close(m.reads)
	}
	return nil
}

type ttyBuffer struct {
	fd  uintptr
	buf bytes.Buffer
	err error
}

func (w *ttyBuffer) Fd() uintptr { return w.fd }

func (w *ttyBuffer) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	return w.buf.Write(p)
}

func mockTTYOps(stdinFd, stdoutFd int) (terminalOps, *int, *int) {
	makeRawCalls := 0
	restoreCalls := 0
	ops := terminalOps{
		isTerminal: func(fd int) bool { return fd == stdinFd || fd == stdoutFd },
		makeRaw: func(fd int) (*term.State, error) {
			makeRawCalls++
			return &term.State{}, nil
		},
		restore: func(fd int, state *term.State) error {
			restoreCalls++
			return nil
		},
		getSize: func(fd int) (int, int, error) { return 80, 24, nil },
	}
	return ops, &makeRawCalls, &restoreCalls
}

func TestShInteractiveNormalExitRestoresTTYAndVT(t *testing.T) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	defer stdinW.Close()

	stdout := &ttyBuffer{fd: 900}
	ops, rawCalls, restoreCalls := mockTTYOps(int(stdinR.Fd()), int(stdout.fd))

	sess := newMockInteractiveSession()
	sess.reads <- readResult{data: []byte("PS> ")}
	sess.reads <- readResult{err: io.EOF}

	err = runShInteractive(context.Background(), sess, stdinR, stdout, ops)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if *rawCalls != 1 || *restoreCalls != 1 {
		t.Fatalf("raw=%d restore=%d, want 1/1", *rawCalls, *restoreCalls)
	}
	out := stdout.buf.String()
	if !strings.HasPrefix(out, "PS> ") || !strings.Contains(out, "\x1b[?25h") || !strings.Contains(out, "\x1b[0m") {
		t.Fatalf("unexpected stdout: %q", out)
	}
}

func TestShInteractiveAbnormalDisconnectRestoresWin32InputAndAltScreen(t *testing.T) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	defer stdinW.Close()

	stdout := &ttyBuffer{fd: 901}
	ops, _, restoreCalls := mockTTYOps(int(stdinR.Fd()), int(stdout.fd))

	sess := newMockInteractiveSession()
	sess.reads <- readResult{data: []byte("\x1b[?9001h\x1b[?1049h\x1b[?25l\x1b[?2004h")}
	sess.reads <- readResult{err: errors.New("terminal disconnected before close response: EOF")}

	err = runShInteractive(context.Background(), sess, stdinR, stdout, ops)
	if err == nil || !strings.Contains(err.Error(), "terminal disconnected") {
		t.Fatalf("expected disconnect error, got %v", err)
	}
	if *restoreCalls != 1 {
		t.Fatalf("restore calls = %d, want 1", *restoreCalls)
	}
	out := stdout.buf.String()
	for _, want := range []string{"\x1b[?9001l", "\x1b[?1049l", "\x1b[?2004l", "\x1b[?25h", "\x1b[0m"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing VT reset %q in %q", want, out)
		}
	}
}

func TestShInteractiveDisconnectWhileTypingReturnsDisconnectError(t *testing.T) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	defer stdinW.Close()

	stdout := &ttyBuffer{fd: 902}
	ops, _, restoreCalls := mockTTYOps(int(stdinR.Fd()), int(stdout.fd))

	sess := newMockInteractiveSession()
	sess.reads <- readResult{data: []byte("\x1b[?9001h")}

	errCh := make(chan error, 1)
	go func() {
		errCh <- runShInteractive(context.Background(), sess, stdinR, stdout, ops)
	}()

	if _, err := stdinW.Write([]byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sess.writes:
		if string(got) != "ls\n" {
			t.Fatalf("unexpected write %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for forwarded input")
	}

	// Simulate remote disconnect followed by typing during teardown.
	sess.reads <- readResult{err: errors.New("terminal disconnected before close response: EOF")}
	_, _ = stdinW.Write([]byte("more"))

	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "terminal disconnected") {
			t.Fatalf("expected disconnect error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runShInteractive hung after disconnect")
	}

	if *restoreCalls != 1 {
		t.Fatalf("restore calls = %d, want 1", *restoreCalls)
	}
	if !strings.Contains(stdout.buf.String(), "\x1b[?9001l") {
		t.Fatalf("missing win32 reset: %q", stdout.buf.String())
	}
}

func TestShInteractiveErrorsAndCancellation(t *testing.T) {
	t.Run("stdin read error", func(t *testing.T) {
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = stdinW.Close()
		_ = stdinR.Close() // Force immediate EBADF on Poll/Read.

		stdout := &ttyBuffer{fd: 903}
		ops, _, restoreCalls := mockTTYOps(-1, int(stdout.fd))
		sess := newMockInteractiveSession()

		err = runShInteractive(context.Background(), sess, stdinR, stdout, ops)
		if err == nil {
			t.Fatal("expected stdin error, got nil")
		}
		if *restoreCalls != 0 {
			t.Fatalf("unexpected TTY restore when stdin wasn't raw: %d", *restoreCalls)
		}
		if !strings.Contains(stdout.buf.String(), "\x1b[0m") {
			t.Fatalf("expected VT reset on stdout, got %q", stdout.buf.String())
		}
	})

	t.Run("stdout write error", func(t *testing.T) {
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdinR.Close()
		defer stdinW.Close()

		stdout := &ttyBuffer{fd: 904, err: errors.New("stdout broken")}
		ops, _, restoreCalls := mockTTYOps(int(stdinR.Fd()), int(stdout.fd))
		sess := newMockInteractiveSession()
		sess.reads <- readResult{data: []byte("hello")}

		err = runShInteractive(context.Background(), sess, stdinR, stdout, ops)
		if err == nil || !strings.Contains(err.Error(), "stdout broken") {
			t.Fatalf("expected stdout error, got %v", err)
		}
		if *restoreCalls != 1 {
			t.Fatalf("restore calls = %d, want 1", *restoreCalls)
		}
	})

	t.Run("context cancel", func(t *testing.T) {
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdinR.Close()
		defer stdinW.Close()

		stdout := &ttyBuffer{fd: 905}
		ops, _, restoreCalls := mockTTYOps(int(stdinR.Fd()), int(stdout.fd))
		sess := newMockInteractiveSession()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runShInteractive(ctx, sess, stdinR, stdout, ops)
		}()
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runShInteractive hung on context cancel")
		}
		if *restoreCalls != 1 {
			t.Fatalf("restore calls = %d, want 1", *restoreCalls)
		}
	})

	t.Run("exit status error", func(t *testing.T) {
		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdinR.Close()
		defer stdinW.Close()

		stdout := &ttyBuffer{fd: 906}
		ops, _, restoreCalls := mockTTYOps(int(stdinR.Fd()), int(stdout.fd))
		sess := newMockInteractiveSession()
		sess.reads <- readResult{err: &hbb.TerminalExitError{Code: 42}}

		err = runShInteractive(context.Background(), sess, stdinR, stdout, ops)
		var exitErr *hbb.TerminalExitError
		if !errors.As(err, &exitErr) || exitErr.Code != 42 {
			t.Fatalf("expected TerminalExitError(42), got %v", err)
		}
		if *restoreCalls != 1 {
			t.Fatalf("restore calls = %d, want 1", *restoreCalls)
		}
	})
}
