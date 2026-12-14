//go:build !linux && !darwin && !freebsd

package tokenizer

import (
	"os/exec"
	"time"
)

func configureChildProcAttr(_ *exec.Cmd) {}

func killChildProcess(proc *childProc) {
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		return
	}
	_ = proc.cmd.Process.Kill()
	select {
	case <-proc.doneCh:
	case <-time.After(2 * time.Second):
	}
}
