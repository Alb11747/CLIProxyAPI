//go:build !windows

package cmd

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
)

func watchDrainSignal(ctx context.Context, service *cliproxy.Service) func() {
	drain := make(chan os.Signal, 1)
	// SIGUSR1 preserves in-flight responses during a slot swap; SIGTERM remains immediate.
	signal.Notify(drain, syscall.SIGUSR1)
	stopped := make(chan struct{})
	go func() {
		select {
		case <-drain:
			service.RequestDrain()
		case <-ctx.Done():
		case <-stopped:
		}
	}()
	return func() { signal.Stop(drain); close(stopped) }
}
