//go:build !windows && !linux

package llama

import (
	"os/exec"
	"syscall"
)

func PrepareSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}
