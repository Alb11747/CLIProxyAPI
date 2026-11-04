//go:build windows

package cmd

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
)

func watchDrainSignal(context.Context, *cliproxy.Service) func() { return func() {} }
