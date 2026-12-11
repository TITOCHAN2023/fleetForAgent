//go:build linux

package keepalive

import (
	"log"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// systemd-inhibit --what=idle:sleep is the Linux counterpart of
// caffeinate -i. On Termux/Android where systemd-inhibit is absent, fall back
// to termux-wake-lock / termux-wake-unlock when available.
func StartLoop() {
	go linuxKeepAlive()
}

func linuxKeepAlive() {
	var (
		mu         sync.Mutex
		cmd        *exec.Cmd
		termuxHeld bool
		loggedMiss bool
	)
	stop := func() {
		mu.Lock()
		defer mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
			cmd = nil
		}
		if termuxHeld {
			termuxHeld = false
			if unlockBin, err := exec.LookPath("termux-wake-unlock"); err == nil {
				_ = exec.Command(unlockBin).Run()
			}
		}
	}
	start := func() {
		mu.Lock()
		defer mu.Unlock()
		if (cmd != nil && cmd.Process != nil) || termuxHeld {
			return
		}
		if bin, err := exec.LookPath("systemd-inhibit"); err == nil {
			c := exec.Command(bin,
				"--what=idle:sleep",
				"--who=Fleet Agent",
				"--why=Fleet Agent is enabled",
				"--mode=block",
				"tail", "-f", "/dev/null",
			)
			c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
			if err := c.Start(); err != nil {
				log.Printf("keepalive: systemd-inhibit: %v", err)
				return
			}
			log.Printf("keepalive: holding idle-sleep (systemd-inhibit pid=%d)", c.Process.Pid)
			cmd = c
			go func() {
				_ = c.Wait()
				mu.Lock()
				if cmd == c {
					cmd = nil
				}
				mu.Unlock()
			}()
			return
		}
		if bin, err := exec.LookPath("termux-wake-lock"); err == nil {
			if err := exec.Command(bin).Run(); err != nil {
				log.Printf("keepalive: termux-wake-lock: %v", err)
				return
			}
			log.Printf("keepalive: holding wake lock (termux-wake-lock)")
			termuxHeld = true
			return
		}
		if !loggedMiss {
			loggedMiss = true
			log.Printf("keepalive: neither systemd-inhibit nor termux-wake-lock found")
		}
	}
	for {
		if wantedKeepAlive.Load() {
			start()
		} else {
			stop()
		}
		time.Sleep(2 * time.Second)
	}
}
