//go:build windows

package daemon

import "os/exec"

// configureScriptProcess leaves exec's defaults in place. Windows has no
// process groups in the POSIX sense and no syscall.SysProcAttr{Setpgid}, so the
// timeout can only terminate the direct child; descendants of a pipeline may
// survive it. Shelling out to `sh -c` is itself a Unix-shaped step, so this is
// the platform's honest limit rather than something to paper over with
// CREATE_NEW_PROCESS_GROUP plumbing no test here can exercise.
func configureScriptProcess(cmd *exec.Cmd) {
	cmd.WaitDelay = scriptWaitDelay
}
