//go:build !windows

package pane

import (
	"context"
	"os/exec"
)

func newOneshotCmd(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "/bin/sh", "-c", command)
}

func attachOneshotTree(cmd *exec.Cmd) (killFn func(), cleanupFn func()) {
	if cmd == nil || cmd.Process == nil {
		return nil, nil
	}
	return func() { killLiveProcess(cmd.Process) }, nil
}
