//go:build !linux && !darwin && !freebsd

package tokenizer

import (
	"os"
	"os/exec"
	"time"
)

func configureChildProcAttr(_ *exec.Cmd) {}

func killChildProcess(proc *childProc) {
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		if proc != nil && proc.slotDir != "" {
			_ = os.RemoveAll(proc.slotDir) // #nosec G703 -- created solely via os.MkdirTemp in spawnChildLocked
		}
		return
	}
	_ = proc.cmd.Process.Kill()
	select {
	case <-proc.doneCh:
	case <-time.After(2 * time.Second):
	}
	if proc.slotDir != "" {
		_ = os.RemoveAll(proc.slotDir) // #nosec G703 -- created solely via os.MkdirTemp in spawnChildLocked
	}
}
