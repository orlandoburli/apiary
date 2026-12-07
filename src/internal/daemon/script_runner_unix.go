//go:build !windows

package daemon

import (
	"errors"
	"os/exec"
	"syscall"
)

// configureScriptProcess makes the command killable as a whole. `sh -c` is the
// direct child, but the work usually lives in its descendants — a pipeline, a
// `make` that forks a compiler. Signalling sh alone orphans them: they keep
// running, keep the pipes open, and the step outlives the bound that was
// supposed to stop it. So sh leads its own process group and the group is
// signalled.
func configureScriptProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// A negative pid addresses the process group led by that pid.
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	// Belt and braces for a descendant that escaped the group and still holds a
	// pipe: bound how long Wait may block on it.
	cmd.WaitDelay = scriptWaitDelay
}
