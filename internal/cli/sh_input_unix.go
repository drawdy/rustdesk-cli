//go:build unix

package cli

import (
	"context"
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

const shInputCancellable = true

func copyShInput(ctx context.Context, input *os.File, output io.Writer) error {
	if input == nil {
		return os.ErrInvalid
	}
	inputFd := int(input.Fd())
	if inputFd < 0 {
		return os.ErrClosed
	}
	fds := []unix.PollFd{{Fd: int32(inputFd), Events: unix.POLLIN}}
	pollTimeout := 100
	if wakeR, wakeW, err := os.Pipe(); err == nil {
		closeWakeW := sync.OnceFunc(func() { _ = wakeW.Close() })
		stopWake := context.AfterFunc(ctx, closeWakeW)
		defer wakeR.Close()
		defer func() {
			stopWake()
			closeWakeW()
		}()
		fds = append(fds, unix.PollFd{Fd: int32(wakeR.Fd()), Events: unix.POLLIN})
		pollTimeout = -1
	}

	buf := make([]byte, 1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := unix.Poll(fds, pollTimeout)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if fds[0].Revents&unix.POLLNVAL != 0 {
			return unix.EBADF
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) == 0 {
			continue
		}
		n, err = input.Read(buf)
		if n > 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			written, werr := output.Write(buf[:n])
			if werr != nil {
				return werr
			}
			if written != n {
				return io.ErrShortWrite
			}
		}
		if err != nil {
			return err
		}
	}
}
