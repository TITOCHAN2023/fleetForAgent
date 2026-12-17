//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"sync"
)

// posixShell is /bin/sh, or Android's /system/bin/sh where there is no
// /bin (an app process outside Termux).
var posixShell = sync.OnceValue(func() string {
	for _, p := range []string{"/bin/sh", "/system/bin/sh"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return "/bin/sh"
})

func buildShellCmd(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, posixShell(), "-c", command)
}
