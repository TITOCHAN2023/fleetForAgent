//go:build windows

package main

import (
	"context"
	"os/exec"

	"github.com/TITOCHAN2023/fleetForAgent/internal/pane"
)

func buildShellCmd(ctx context.Context, command string) *exec.Cmd {
	return pane.NewWindowsShellCmd(ctx, command)
}
