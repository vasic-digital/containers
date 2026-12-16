//go:build linux

package vm

import (
	"os/exec"
	"runtime"
	"syscall"
)

// startWithParentDeathSignal starts cmd so the kernel kills it if this
// process dies. PR_SET_PDEATHSIG is bound to the starting thread, so that
// thread stays locked until the child has been reaped.
func startWithParentDeathSignal(cmd *exec.Cmd, exited func(error)) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		exited(cmd.Wait())
	}()
	return <-started
}
