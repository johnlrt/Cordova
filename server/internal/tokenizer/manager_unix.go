//go:build linux || darwin || freebsd

package tokenizer

import (
	"os/exec"
	"syscall"
	"time"
)

func configureChildProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func killChildProcess(proc *childProc) {
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		return
	}
	pid := proc.cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = proc.cmd.Process.Kill()
	select {
	case <-proc.doneCh:
	case <-time.After(2 * time.Second):
	}
}
