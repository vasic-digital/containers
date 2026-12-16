//go:build !linux

package vm

import "os/exec"

// startWithParentDeathSignal has no parent-death guarantee off Linux; callers
// must call Instance.Stop.
func startWithParentDeathSignal(cmd *exec.Cmd, exited func(error)) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { exited(cmd.Wait()) }()
	return nil
}
