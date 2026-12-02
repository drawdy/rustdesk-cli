//go:build unix

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func notifyInteractiveShutdown(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}
