//go:build !windows

package pane

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/hostaudit"
	"github.com/creack/pty"
)

func (s *Supervisor) spawnOneshotPTY(fingerprint, corr, command string) (*Pane, error) {
	return s.spawnOneshotPTYObserved(fingerprint, corr, command, nil)
}

func (s *Supervisor) spawnOneshotPTYObserved(fingerprint, corr, command string, prepare func(*exec.Cmd) (*exec.Cmd, hostaudit.Session, error)) (*Pane, error) {
	bin, args := shellInvocation(pickShell(), "-c", command)
	cmd := exec.Command(bin, args...)
	if home := userHome(); home != "" {
		cmd.Dir = home
	}
	cmd.Env = append(runCommandEnv(), "FLEET_SESSION_OWNER="+fingerprint)
	var audit hostaudit.Session
	if prepare != nil {
		var err error
		cmd, audit, err = prepare(cmd)
		if err != nil {
			return nil, err
		}
	}

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: livePtyRows, Cols: livePtyCols})
	if err != nil {
		if audit != nil {
			audit.Close("launch_failed")
		}
		return nil, fmt.Errorf("pty start: %w", err)
	}
	disableMasterEcho(ptmx)
	if audit != nil {
		audit.Bind(cmd.Process.Pid)
	}

	p := &Pane{
		id:          "pane-" + corr,
		corr:        corr,
		command:     command,
		fingerprint: fingerprint,
		running:     true,
		stdin:       ptmx,
		cmd:         cmd,
		audit:       audit,
		lines:       []string{""},
		stdout:      newStreamBuf(),
		stderr:      newStreamBuf(),
	}
	p.screen = newVTScreen(livePtyCols, livePtyRows, ptmx)

	s.mu.Lock()
	s.registerLocked(p)
	s.mu.Unlock()

	drained := make(chan struct{})
	go drainLive(ptmx, func(chunk []byte) {
		p.feedPTY(chunk)
	}, func() { close(drained) })

	go func() {
		waitErr := cmd.Wait()
		code := 0
		if waitErr != nil {
			code = 1
			if ee, ok := waitErr.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
		}
		if audit != nil {
			audit.RootCompleted(code)
		}
		select {
		case <-drained:
		case <-time.After(500 * time.Millisecond):
			p.closeStdin(ptmx)
			select {
			case <-drained:
			case <-time.After(50 * time.Millisecond):
			}
		}
		p.closeStdin(ptmx)
		p.finishOneshot(code)
	}()
	return p, nil
}

func (p *Pane) feedPTY(chunk []byte) {
	if p == nil || len(chunk) == 0 {
		return
	}
	p.mu.Lock()
	p.rawOut = appendCappedRaw(p.rawOut, string(chunk))
	p.mu.Unlock()
	if p.screen != nil {
		p.screen.write(chunk)
	}
	if cleaned := stripRunOutput(string(chunk)); cleaned != "" {
		p.append("stdout", cleaned)
	}
}

func keepOneshotStdout(usedAlt, answered, typed bool, out string) bool {
	if usedAlt {
		return false
	}
	if typed && (answered || strings.Contains(out, "\x1b")) {
		return false
	}
	return true
}

func replayOneshotFinish(usedAlt, answered, typed bool) bool {
	return !usedAlt && !answered && !typed
}

func (p *Pane) finishOneshot(code int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		return
	}
	raw := p.rawOut
	typed := p.typed
	command := p.command
	screen := p.screen
	p.mu.Unlock()

	usedAlt := screen != nil && screen.altUsed()
	answered := screen != nil && screen.answered()
	out := stripEchoedCommand(stripRunOutput(raw), command)

	if screen != nil {
		screen.resetPrimary()
		if replayOneshotFinish(usedAlt, answered, typed) {
			screen.replay([]byte(rawOutputBeforePrompt(raw)))
		}
	}
	if !keepOneshotStdout(usedAlt, answered, typed, out) {
		out = ""
		if screen != nil {
			out, _, _ = screen.grid()
		}
	}
	p.finishCommand(out, code)
}
