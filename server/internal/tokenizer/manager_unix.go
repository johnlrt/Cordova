//go:build linux || darwin || freebsd

package tokenizer

import (
	"os"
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
		if proc != nil && proc.slotDir != "" {
			_ = os.RemoveAll(proc.slotDir) // #nosec G703 -- created solely via os.MkdirTemp in spawnChildLocked
		}
		return
	}
	pid := proc.cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = proc.cmd.Process.Kill()
	select {
	case <-proc.doneCh:
	case <-time.After(2 * time.Second):
	}
	if proc.slotDir != "" {
		_ = os.RemoveAll(proc.slotDir) // #nosec G703 -- created solely via os.MkdirTemp in spawnChildLocked
	}
}
