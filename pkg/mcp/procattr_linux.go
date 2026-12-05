package mcp

import (
	"os/exec"
	"syscall"
)

// setParentDeathSignal stops the sidecar if the node process dies without
// shutting it down, so a restarted node never finds the port taken.
func setParentDeathSignal(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
