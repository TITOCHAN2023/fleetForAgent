//go:build windows

package pane

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func windowsComSpec() string {
	if v := strings.TrimSpace(os.Getenv("ComSpec")); v != "" {
		return v
	}
	return "cmd.exe"
}

func newOneshotCmd(ctx context.Context, command string) *exec.Cmd {
	exe := windowsComSpec()
	cmd := exec.CommandContext(ctx, exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       BuildWindowsCmdLine(exe, command),
		HideWindow:    true,
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
	}
	return cmd
}

// NewWindowsShellCmd builds an exec.Cmd that runs command via cmd.exe /D /S /C
// using raw SysProcAttr.CmdLine so embedded double quotes survive intact.
func NewWindowsShellCmd(ctx context.Context, command string) *exec.Cmd {
	return newOneshotCmd(ctx, command)
}

type windowsJob struct {
	handle windows.Handle
	pid    int
	once   sync.Once
}

func attachOneshotTree(cmd *exec.Cmd) (killFn func(), cleanupFn func()) {
	if cmd == nil || cmd.Process == nil {
		return nil, nil
	}
	pid := cmd.Process.Pid
	job, err := createKillOnCloseJob(uint32(pid))
	if err != nil {
		var once sync.Once
		kill := func() {
			once.Do(func() {
				killWindowsProcessTree(pid, cmd.Process)
			})
		}
		return kill, nil
	}
	j := &windowsJob{handle: job, pid: pid}
	kill := func() {
		j.once.Do(func() {
			_ = windows.TerminateJobObject(j.handle, 1)
			_ = windows.CloseHandle(j.handle)
			killWindowsProcessTree(j.pid, cmd.Process)
		})
	}
	cleanup := func() {
		j.once.Do(func() {
			_ = windows.CloseHandle(j.handle)
		})
	}
	return kill, cleanup
}

func createKillOnCloseJob(pid uint32) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	defer windows.CloseHandle(proc)
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func killWindowsProcessTree(pid int, proc *os.Process) {
	if pid > 0 {
		tk := exec.Command("taskkill.exe", "/PID", strconv.Itoa(pid), "/T", "/F")
		tk.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = tk.Run()
	}
	if proc != nil {
		_ = proc.Kill()
	}
}
