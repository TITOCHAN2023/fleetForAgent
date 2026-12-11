//go:build !windows

package pane

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

func shellInvocation(shell string, args ...string) (string, []string) {
	linker := strings.TrimSpace(os.Getenv("FLEET_ANDROID_LINKER"))
	if linker != "" && strings.HasPrefix(shell, "/data/") {
		out := make([]string, 0, len(args)+1)
		out = append(out, shell)
		out = append(out, args...)
		return linker, out
	}
	return shell, args
}

func newOneshotCmd(ctx context.Context, command string) *exec.Cmd {
	bin, args := shellInvocation(pickShell(), "-c", command)
	return exec.CommandContext(ctx, bin, args...)
}

func attachOneshotTree(cmd *exec.Cmd) (killFn func(), cleanupFn func()) {
	if cmd == nil || cmd.Process == nil {
		return nil, nil
	}
	return func() { killLiveProcess(cmd.Process) }, nil
}
