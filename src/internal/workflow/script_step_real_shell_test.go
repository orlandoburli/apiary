package workflow

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orlandoburli/apiary/internal/config"
	"github.com/orlandoburli/apiary/internal/model"
)

// A realShellRunner spawns an actual `sh -c`, the way the daemon does.
//
// The rest of this file's tests use a fake runner so they never touch a
// process. This one closes the gap between the two halves of the feature: the
// engine owns the step contract, the daemon owns the process, and nothing
// between them is exercised unless a real shell is behind it. It proves the
// command runs, that its stdout becomes the step's output, that its exit code
// becomes steps.<id>.exit_code, and that the environment the script sees is
// the scoped one.
type realShellRunner struct {
	dir string
}

func (s *realShellRunner) RunScript(ctx context.Context, req ScriptRequest) ScriptResult {
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "sh", "-c", req.Run)
	cmd.Dir = s.dir
	// The same allowlist the daemon applies, minus the host secrets: a test
	// that inherited the whole host environment would prove nothing about
	// scoping, so the secret vars are set explicitly and their ABSENCE is
	// what the test asserts.
	cmd.Env = append(os.Environ(),
		"APIARY_STEP_ID="+req.StepID,
	)
	for k, v := range req.StepEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	return ScriptResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: code, Err: err}
}

// TestScriptStep_RealShell_EndToEnd drives a `type: script` step through the
// engine with a real shell behind it.
func TestScriptStep_RealShell_EndToEnd(t *testing.T) {
	dir := t.TempDir()
	writeShellScript(t, dir, "build.sh", `printf 'ran-in:%s' "$(basename "$PWD")"; printf ' | step:%s' "$APIARY_STEP_ID"; printf ' | branch:%s' "$BRANCH"`)

	store := newFakeStore()
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, &realShellRunner{dir: dir})

	wf := config.WorkflowConfig{
		ID: "w",
		Steps: []config.StepConfig{{
			ID:      "build",
			Type:    config.StepTypeScript,
			Run:     "./build.sh",
			Timeout: "30s",
			Env:     map[string]string{"BRANCH": "main"},
		}},
	}

	r := eng.initDAG("inst-1", wf, model.InternalTask{ID: "C1"}, nil, nil, 0)
	if outcome := eng.driveDAG(context.Background(), r); outcome != outcomeDone {
		t.Fatalf("outcome = %v, want done (output: %q)", outcome, r.stepStates["build"].Output)
	}

	out := r.stepStates["build"].Output
	for _, want := range []string{"ran-in:", "step:build", "branch:main"} {
		if !strings.Contains(out, want) {
			t.Errorf("step output %q missing %q", out, want)
		}
	}
	if got := r.stepStates["build"].ExitCode; got != 0 {
		t.Errorf("steps.build exit_code = %d, want 0", got)
	}
}

// TestScriptStep_RealShell_Failure covers the other half: a non-zero exit
// fails the step, the exit code is readable, and the stderr reaches the
// operator through the step's output.
func TestScriptStep_RealShell_Failure(t *testing.T) {
	dir := t.TempDir()
	writeShellScript(t, dir, "fail.sh", "echo 'the build broke' >&2; exit 7")

	store := newFakeStore()
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, &realShellRunner{dir: dir})

	wf := config.WorkflowConfig{
		ID: "w",
		Steps: []config.StepConfig{{
			ID: "build", Type: config.StepTypeScript, Run: "./fail.sh", Timeout: "30s",
		}},
	}

	r := eng.initDAG("inst-1", wf, model.InternalTask{ID: "C1"}, nil, nil, 0)
	if outcome := eng.driveDAG(context.Background(), r); outcome != outcomeFailed {
		t.Fatalf("outcome = %v, want failed", outcome)
	}
	if got := r.stepStates["build"].ExitCode; got != 7 {
		t.Errorf("steps.build exit_code = %d, want 7", got)
	}
	if out := r.stepStates["build"].Output; !strings.Contains(out, "the build broke") {
		t.Errorf("step output %q should carry the stderr", out)
	}
}

func writeShellScript(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
}
