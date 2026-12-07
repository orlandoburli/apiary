package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	aplog "github.com/orlandoburli/apiary/internal/log"
	"github.com/orlandoburli/apiary/internal/runner/execution"
	"github.com/orlandoburli/apiary/internal/workflow"
)

// scriptOutputCap bounds each captured stream. A script's output flows into
// db.StepRun.Output → steps.<id>.output → every later agent prompt, and
// `go test ./...` happily emits megabytes; the tail is what is kept, because
// the tail is where a failure explains itself.
const scriptOutputCap = 256 << 10

// scriptWaitDelay bounds how long Wait may block on pipes a surviving process
// still holds open after the group was signalled. Without it a grandchild that
// escaped the group (setsid, a daemonising wrapper) could pin a worker forever
// on a script whose timeout has already expired.
const scriptWaitDelay = 2 * time.Second

// wfScriptRunner executes `type: script` steps for the workflow engine: one
// deterministic `sh -c` command, bounded in time and in captured output.
type wfScriptRunner struct {
	d *Dispatcher
}

// compile-time interface check.
var _ workflow.ScriptRunner = (*wfScriptRunner)(nil)

func (x *wfScriptRunner) RunScript(ctx context.Context, req workflow.ScriptRequest) workflow.ScriptResult {
	if strings.TrimSpace(req.Run) == "" {
		return workflow.ScriptResult{ExitCode: -1, Err: fmt.Errorf("script step %q has no run command", req.StepID)}
	}
	// The engine resolves the bound before dispatch — the step's own timeout, or
	// the fleet default — so a step reaching here without one bypassed both.
	// Running it unbounded could hang a worker forever, so fail closed rather
	// than guess a bound.
	if req.Timeout <= 0 {
		return workflow.ScriptResult{ExitCode: -1, Err: fmt.Errorf("script step %q has no positive timeout (got %s)", req.StepID, req.Timeout)}
	}

	dir := x.d.config().ResolveScriptWorkingDir(req.WorkflowWorkingDir, req.StepWorkingDir)

	runCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "sh", "-c", req.Run)
	cmd.Dir = dir
	cmd.Env = scriptStepEnv(req)
	configureScriptProcess(cmd)

	stdout := newTailBuffer(scriptOutputCap)
	stderr := newTailBuffer(scriptOutputCap)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	aplog.Info("script step %s: running in %s: %s", req.StepID, dir, req.Run)
	started := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(started)

	res := workflow.ScriptResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: scriptExitCode(runErr),
	}
	switch {
	case runCtx.Err() == context.DeadlineExceeded:
		// A killed process reports only "signal: killed", which is
		// indistinguishable from a crash. Name the bound while it is still known:
		// "the step failed" and "the step was cut off at its bound" call for
		// opposite responses.
		res.Err = fmt.Errorf("script step %q exceeded its %s timeout and was killed after %s",
			req.StepID, req.Timeout, elapsed.Round(time.Millisecond))
	case ctx.Err() != nil:
		res.Err = fmt.Errorf("script step %q was canceled after %s: %w", req.StepID, elapsed.Round(time.Millisecond), ctx.Err())
	case runErr != nil:
		res.Err = fmt.Errorf("script step %q: %w", req.StepID, runErr)
	}
	aplog.Info("script step %s: exit %d after %s", req.StepID, res.ExitCode, elapsed.Round(time.Millisecond))
	return res
}

// scriptStepEnv composes the environment for one script step. Layers, lowest
// precedence first:
//
//	system allowlist (PATH, HOME, locale, TLS, XDG …)
//	  ← workflow env
//	    ← step env
//	      ← run identity (APIARY_TASK_ID / APIARY_INSTANCE_ID / APIARY_STEP_ID / APIARY_INPUT_*)
//
// The identity layer is applied LAST — the opposite of the agent path's
// withInputEnv / withMemoryDir escape hatches — because these values describe
// this particular run: an `env:` block must not be able to forge the step's
// identity, or a script's work would be attributed to another run. Provider
// credential families are deliberately absent from the allowlist; see
// execution.ScriptEnv.
func scriptStepEnv(req workflow.ScriptRequest) []string {
	overlay := make(map[string]string, len(req.WorkflowEnv)+len(req.StepEnv)+len(req.Inputs)+3)
	for k, v := range req.WorkflowEnv {
		overlay[k] = v
	}
	for k, v := range req.StepEnv {
		overlay[k] = v
	}
	overlay["APIARY_TASK_ID"] = req.TaskID
	overlay["APIARY_INSTANCE_ID"] = req.InstanceID
	overlay["APIARY_STEP_ID"] = req.StepID
	for k, v := range req.Inputs {
		overlay["APIARY_INPUT_"+inputEnvKey(k)] = v
	}
	return execution.ScriptEnv(os.Environ(), overlay)
}

// scriptExitCode reports the command's exit status, or -1 when it never got one
// (killed by a signal, or it could not be started at all).
func scriptExitCode(runErr error) int {
	if runErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// tailBuffer keeps the last cap bytes written to it, noting the truncation in
// the value it returns so a cut-off stream is never silent. Writes come from
// os/exec's per-stream copy goroutine, so it guards itself.
type tailBuffer struct {
	mu      sync.Mutex
	cap     int
	buf     []byte
	dropped int
}

func newTailBuffer(capacity int) *tailBuffer {
	return &tailBuffer{cap: capacity}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.cap {
		over := len(t.buf) - t.cap
		t.dropped += over
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// String returns the retained tail plus, when bytes were dropped, a note saying
// how much. A truncated stream no longer parses as JSON, which is honest: a
// step that declared an output schema and printed more than the cap did not
// emit a complete document.
func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dropped == 0 {
		return string(t.buf)
	}
	return fmt.Sprintf("%s\n… [output truncated: showing the last %d of %d bytes]",
		string(t.buf), len(t.buf), len(t.buf)+t.dropped)
}
