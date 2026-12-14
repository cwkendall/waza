//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package execution

import (
	"os/exec"
	"syscall"
)

// configureAmpProcess starts amp in its own process group so cancellation
// also stops the shell commands and subprocesses it launched.
func configureAmpProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		killAmpProcessGroup(cmd)
		return nil
	}
}

func killAmpProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
