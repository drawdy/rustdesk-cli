package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/drawdy/rustdesk-cli/internal/hbb"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	pb "github.com/drawdy/rustdesk-cli/internal/hbb/proto"
)

const oneShotCommandTimeout = 5 * time.Minute

func newShCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sh [<ref>] [command]",
		Short: "remote shell session or command execution",
		Long:  "Open an interactive remote terminal, or run a command using POSIX sh on Linux/macOS.\nOne-shot completion and exit status are confirmed by the command, not output silence.",
		RunE:  runSh,
	}
	cmd.Flags().Duration("idle", 300*time.Millisecond, "ignored; completion requires a command status")
	_ = cmd.Flags().MarkDeprecated("idle", "use --command-timeout; output silence no longer ends commands")
	cmd.Flags().Duration("command-timeout", oneShotCommandTimeout, "maximum one-shot command duration after opening the terminal")
	return cmd
}

func runSh(cmd *cobra.Command, args []string) error {
	peerID, password, remArgs, err := resolveTarget(cmd, args)
	if err != nil {
		return err
	}
	opts := dialOpts(cmd, peerID, password, pb.ConnType_TERMINAL)

	if len(remArgs) > 0 {
		command := strings.Join(remArgs, " ")
		timeout, _ := cmd.Flags().GetDuration("command-timeout")
		if timeout <= 0 {
			return usageErrorf("--command-timeout must be greater than zero")
		}
		return runShOneShotContext(cmd.Context(), opts, command, timeout, cmd.OutOrStdout())
	}

	return runShInteractiveContext(cmd.Context(), opts)
}

type interactiveSession interface {
	io.ReadWriteCloser
	Resize(rows, cols uint32) error
}

type shWriteError struct {
	err error
}

func (e shWriteError) Error() string { return e.err.Error() }
func (e shWriteError) Unwrap() error { return e.err }

type shSessionWriter struct {
	w io.Writer
}

func (sw shSessionWriter) Write(p []byte) (int, error) {
	n, err := sw.w.Write(p)
	if err != nil {
		return n, shWriteError{err: err}
	}
	return n, nil
}

func runShInteractiveContext(ctx context.Context, opts hbb.DialOpts) error {
	stdoutFd := int(os.Stdout.Fd())
	cols, rows, err := defaultTerminalOps.getSize(stdoutFd)
	if err != nil || cols <= 0 || rows <= 0 {
		cols = 80
		rows = 24
	}

	ts, err := hbb.OpenTerminal(opts, uint32(rows), uint32(cols))
	if err != nil {
		return err
	}
	return runShInteractive(ctx, ts, os.Stdin, os.Stdout, defaultTerminalOps)
}

func runShInteractive(ctx context.Context, ts interactiveSession, stdin *os.File, stdout io.Writer, ops terminalOps) error {
	sessionCtx, stopSignals := notifyInteractiveShutdown(ctx)
	defer stopSignals()

	stdoutFd := -1
	if f, ok := stdout.(interface{ Fd() uintptr }); ok {
		stdoutFd = int(f.Fd())
	}

	localTerm := prepareLocalTerminal(stdin, stdout, stdoutFd, ops)
	defer localTerm.Restore()

	loopCtx, cancelLoop := context.WithCancel(sessionCtx)
	stopCloseOnCancel := context.AfterFunc(sessionCtx, func() { _ = ts.Close() })
	defer stopCloseOnCancel()

	sigCh := make(chan os.Signal, 1)
	notifySigwinch(sigCh)

	resizeDone := make(chan struct{})
	go func() {
		defer close(resizeDone)
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-sigCh:
				if stdoutFd >= 0 && ops.getSize != nil {
					if c, r, gerr := ops.getSize(stdoutFd); gerr == nil && c > 0 && r > 0 {
						_ = ts.Resize(uint32(r), uint32(c))
					}
				}
			}
		}
	}()

	inputErrCh := make(chan error, 1)
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		err := copyShInput(loopCtx, stdin, shSessionWriter{w: ts})
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, io.ErrClosedPipe) {
			return
		}
		inputErrCh <- err
		_ = ts.Close()
	}()

	defer func() {
		signal.Stop(sigCh)
		cancelLoop()
		_ = ts.Close()
		<-resizeDone
		if shInputCancellable {
			<-inputDone
		}
		localTerm.Restore()
	}()

	buf := make([]byte, 4096)
	for {
		n, err := ts.Read(buf)
		if n > 0 {
			written, werr := writeAllStdout(stdout, buf[:n])
			if written > 0 {
				localTerm.ObserveOutput(buf[:written])
			}
			if werr != nil {
				return werr
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if sessionCtx.Err() != nil {
				return sessionCtx.Err()
			}
			if err == io.EOF {
				return nil
			}
			var exitErr *hbb.TerminalExitError
			if errors.As(err, &exitErr) {
				return err
			}
			select {
			case ierr := <-inputErrCh:
				var we shWriteError
				if !errors.As(ierr, &we) {
					return ierr
				}
				if errors.Is(err, net.ErrClosed) {
					return we.err
				}
			default:
			}
			return err
		}
	}
}

func writeAllStdout(w io.Writer, p []byte) (int, error) {
	written := 0
	for written < len(p) {
		n, err := w.Write(p[written:])
		if n > 0 {
			written += n
		}
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func runShOneShotContext(ctx context.Context, opts hbb.DialOpts, command string, timeout time.Duration, output io.Writer) error {
	if timeout <= 0 {
		return usageErrorf("--command-timeout must be greater than zero")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cols, rows, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || cols <= 0 || rows <= 0 {
		cols = 80
		rows = 24
	}

	ts, err := hbb.OpenTerminal(opts, uint32(rows), uint32(cols))
	if err != nil {
		return err
	}
	defer ts.Close()
	switch strings.ToLower(ts.Platform()) {
	case "linux", "mac os", "macos":
	default:
		return fmt.Errorf("one-shot commands require a POSIX shell on Linux/macOS; peer platform is %q", ts.Platform())
	}
	if err := ts.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { ts.Close() })
	defer stop()
	err = executeShCommand(ts, output, command)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
