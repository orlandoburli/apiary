package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/orlandoburli/apiary/internal/config"
	"github.com/orlandoburli/apiary/internal/workflow"
)

// newScriptRunnerForTest builds the runner without a running daemon: it needs
// only the config, which is what resolves the working directory.
func newScriptRunnerForTest(t *testing.T) *wfScriptRunner {
	t.Helper()
	return &wfScriptRunner{d: dispatcherWithConfig(&config.Config{}, &Dispatcher{})}
}

func TestScriptRunner_RunsCommandAndReturnsStdoutAndExitCode(t *testing.T) {
	r := newScriptRunnerForTest(t)

	res := r.RunScript(context.Background(), workflow.ScriptRequest{
		StepID: "hello", Run: "printf hello", StepWorkingDir: t.TempDir(), Timeout: 30 * time.Second,
	})
	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	if res.Stdout != "hello" {
		t.Errorf("Stdout = %q, want %q", res.Stdout, "hello")
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}

	res = r.RunScript(context.Background(), workflow.ScriptRequest{
		StepID: "fail", Run: "printf oops >&2; exit 3", StepWorkingDir: t.TempDir(), Timeout: 30 * time.Second,
	})
	if res.ExitCode != 3 {
		t.Errorf("ExitCode = %d, want 3", res.ExitCode)
	}
	if res.Err == nil {
		t.Fatal("expected an error for a non-zero exit")
	}
	if !strings.Contains(res.Err.Error(), "exit status 3") {
		t.Errorf("Err = %q, want it to name the exit status", res.Err)
	}
	if !strings.Contains(res.Stderr, "oops") {
		t.Errorf("Stderr = %q, want %q", res.Stderr, "oops")
	}
}

func TestScriptRunner_RunsInTheResolvedWorkingDir(t *testing.T) {
	r := newScriptRunnerForTest(t)
	dir := t.TempDir()

	res := r.RunScript(context.Background(), workflow.ScriptRequest{
		StepID: "pwd", Run: "pwd", StepWorkingDir: dir, Timeout: 30 * time.Second,
	})
	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	// macOS reports /private/var for /var, so compare on the suffix the temp dir
	// shares rather than the exact string.
	if !strings.HasSuffix(strings.TrimSpace(res.Stdout), strings.TrimPrefix(dir, "/private")) {
		t.Errorf("pwd = %q, want it to run in %q", strings.TrimSpace(res.Stdout), dir)
	}
}

// TestScriptRunner_EnvironmentIsScoped asserts the script sees less than the
// daemon: the system allowlist and the explicit scopes, nothing else — in
// particular no provider credential family.
func TestScriptRunner_EnvironmentIsScoped(t *testing.T) {
	t.Setenv("APIARY_TEST_HOST_SECRET", "leaked")
	t.Setenv("ANTHROPIC_API_KEY", "sk-not-for-scripts")

	r := newScriptRunnerForTest(t)
	res := r.RunScript(context.Background(), workflow.ScriptRequest{
		StepID: "env",
		Run: `printf '%s|%s|%s|%s' "${APIARY_TEST_HOST_SECRET:-absent}" "${ANTHROPIC_API_KEY:-absent}" ` +
			`"${PATH:+path-set}" "${EXPLICIT:-absent}"`,
		StepEnv:        map[string]string{"EXPLICIT": "yes"},
		StepWorkingDir: t.TempDir(),
		Timeout:        30 * time.Second,
	})
	if res.Err != nil {
		t.Fatalf("unexpected error: %v (stderr %q)", res.Err, res.Stderr)
	}
	if want := "absent|absent|path-set|yes"; res.Stdout != want {
		t.Errorf("Stdout = %q, want %q", res.Stdout, want)
	}
}

// TestScriptRunner_IdentityVarsCannotBeForged pins the precedence: workflow env,
// then step env, then the run identity last, so an `env:` block can never
// attribute a script's work to another run.
func TestScriptRunner_IdentityVarsCannotBeForged(t *testing.T) {
	r := newScriptRunnerForTest(t)
	res := r.RunScript(context.Background(), workflow.ScriptRequest{
		StepID:     "identity",
		TaskID:     "task-1",
		InstanceID: "inst-1",
		Run: `printf '%s %s %s %s %s %s' "$APIARY_TASK_ID" "$APIARY_INSTANCE_ID" "$APIARY_STEP_ID" ` +
			`"$APIARY_INPUT_DRY_RUN" "$SHARED" "$WF_ONLY"`,
		WorkflowEnv: map[string]string{
			"APIARY_TASK_ID":       "forged-by-workflow",
			"APIARY_INPUT_DRY_RUN": "forged-by-workflow",
			"SHARED":               "workflow",
			"WF_ONLY":              "wf",
		},
		StepEnv: map[string]string{
			"APIARY_INSTANCE_ID": "forged-by-step",
			"APIARY_STEP_ID":     "forged-by-step",
			"SHARED":             "step",
		},
		Inputs:         map[string]string{"dry_run": "no"},
		StepWorkingDir: t.TempDir(),
		Timeout:        30 * time.Second,
	})
	if res.Err != nil {
		t.Fatalf("unexpected error: %v (stderr %q)", res.Err, res.Stderr)
	}
	// Identity wins; the explicit scopes keep their own precedence below it.
	if want := "task-1 inst-1 identity no step wf"; res.Stdout != want {
		t.Errorf("Stdout = %q, want %q", res.Stdout, want)
	}
}

func TestScriptRunner_TimeoutKillsTheScriptAndNamesTheBound(t *testing.T) {
	r := newScriptRunnerForTest(t)

	started := time.Now()
	res := r.RunScript(context.Background(), workflow.ScriptRequest{
		StepID: "slow", Run: "sleep 30", StepWorkingDir: t.TempDir(), Timeout: 200 * time.Millisecond,
	})
	elapsed := time.Since(started)

	if res.Err == nil {
		t.Fatal("expected an error when the timeout expires")
	}
	if !strings.Contains(res.Err.Error(), "200ms") {
		t.Errorf("Err = %q, want it to name the timeout bound", res.Err)
	}
	// A killed process otherwise reports only "signal: killed", which is
	// indistinguishable from a crash.
	if strings.Contains(res.Err.Error(), "signal: killed") {
		t.Errorf("Err = %q, want the cause named rather than the raw signal", res.Err)
	}
	if res.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1 (killed by a signal)", res.ExitCode)
	}
	if elapsed > 10*time.Second {
		t.Errorf("the script outlived its bound: ran for %s", elapsed)
	}
}

// TestScriptRunner_TimeoutKillsTheProcessGroup covers the pipeline case: killing
// only sh would leave `cat` running and holding the pipe open, so the run would
// not return at its bound — it would sit until the WaitDelay backstop.
func TestScriptRunner_TimeoutKillsTheProcessGroup(t *testing.T) {
	r := newScriptRunnerForTest(t)

	started := time.Now()
	res := r.RunScript(context.Background(), workflow.ScriptRequest{
		StepID: "pipeline", Run: "sleep 30 | cat", StepWorkingDir: t.TempDir(), Timeout: 200 * time.Millisecond,
	})
	elapsed := time.Since(started)
	if elapsed > time.Second {
		t.Errorf("a pipeline descendant survived the timeout: ran for %s", elapsed)
	}
	if res.Err == nil || !strings.Contains(res.Err.Error(), "200ms") {
		t.Errorf("Err = %v, want it to name the timeout bound", res.Err)
	}
}

func TestScriptRunner_OutputIsCappedAndNoted(t *testing.T) {
	r := newScriptRunnerForTest(t)

	res := r.RunScript(context.Background(), workflow.ScriptRequest{
		StepID:         "chatty",
		Run:            `i=0; while [ $i -lt 20000 ]; do printf 'line %s padding padding padding padding\n' "$i"; i=$((i+1)); done`,
		StepWorkingDir: t.TempDir(),
		Timeout:        60 * time.Second,
	})
	if res.Err != nil {
		t.Fatalf("unexpected error: %v (stderr %q)", res.Err, res.Stderr)
	}
	if len(res.Stdout) > scriptOutputCap+512 {
		t.Errorf("len(Stdout) = %d, want it capped near %d", len(res.Stdout), scriptOutputCap)
	}
	if !strings.Contains(res.Stdout, "output truncated") {
		t.Error("truncation must be noted in the captured output, not silent")
	}
	if !strings.Contains(res.Stdout, "line 19999 ") {
		t.Error("the tail must be kept: the last line is missing")
	}
	if strings.Contains(res.Stdout, "line 0 padding") {
		t.Error("the head must be dropped, not the tail")
	}
}

func TestScriptRunner_FailsClosedWithoutACommandOrTimeout(t *testing.T) {
	r := newScriptRunnerForTest(t)

	res := r.RunScript(context.Background(), workflow.ScriptRequest{StepID: "empty", Run: "  ", Timeout: time.Second})
	if res.Err == nil || !strings.Contains(res.Err.Error(), "no run command") {
		t.Errorf("Err = %v, want a missing-command error", res.Err)
	}

	res = r.RunScript(context.Background(), workflow.ScriptRequest{StepID: "unbounded", Run: "true"})
	if res.Err == nil || !strings.Contains(res.Err.Error(), "timeout") {
		t.Errorf("Err = %v, want a missing-timeout error (never run unbounded)", res.Err)
	}
}
