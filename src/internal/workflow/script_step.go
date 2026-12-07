package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/orlandoburli/apiary/internal/config"
	"github.com/orlandoburli/apiary/internal/db"
	aplog "github.com/orlandoburli/apiary/internal/log"
	"github.com/orlandoburli/apiary/internal/model"
)

// scriptStderrTailBytes bounds how much stderr rides along in a failed script
// step's output. The runner already caps what it captures; this second, much
// tighter bound exists because the step output is what steps.<id>.output, the
// dashboard and an on_fail loop target read — a whole build log belongs in the
// step run row, not in a later agent's prompt.
const scriptStderrTailBytes = 8 << 10

// runScriptStep executes one `type: script` step: a deterministic shell command
// in place of a model call. It mirrors executeSubWorkflowStep in persisting a
// step run, and touches no dagRun, so it is safe to call from a worker
// goroutine.
//
// The command's stdout becomes the step output, which is what
// steps.<id>.output resolves to for later conditions and prompts. Structured
// output is stdout parsed as a JSON object, and only when the step declared an
// output schema: a script that prints prose must not silently become memory
// keys. Unparseable stdout leaves it nil and lets applyMissingOutput apply the
// step's on_missing_output policy — the same contract an agent step gets.
//
// A script step never publishes, spawns, or memorizes. It has no write-back
// channel to the source: that is a deliberate security property of running
// operator-authored shell rather than a model's output, not an omission.
func (e *Engine) runScriptStep(
	ctx context.Context, instID string,
	step config.StepConfig, task model.InternalTask, bindings []model.SourceBinding, scope wfScope,
) StepResult {
	started := e.now()
	sr := &db.StepRun{
		ID:                 e.newID("sr"),
		WorkflowInstanceID: instID,
		StepID:             step.ID,
		State:              db.StepStateRunning,
		StartedAt:          &started,
	}
	_ = e.store.CreateStepRun(ctx, sr)

	finish := func(res StepResult) StepResult {
		// WithoutCancel: a step cancelled mid-command must still record what it
		// produced, or the dashboard shows a run that never finished and no output
		// to explain why (same reasoning as the sub-workflow step).
		persistCtx := context.WithoutCancel(ctx)
		finished := e.now()
		sr.FinishedAt = &finished
		sr.Output = res.Output
		sr.Summary = res.Summary
		sr.ExitCode = res.ExitCode
		if res.Success {
			sr.State = db.StepStatePassed
		} else {
			sr.State = db.StepStateFailed
		}
		if len(res.StructuredOutput) > 0 {
			if data, err := json.Marshal(res.StructuredOutput); err == nil {
				sr.StructuredOutput = string(data)
			}
		}
		_ = e.store.UpdateStepRun(persistCtx, sr)
		res.StepRunID = sr.ID
		return res
	}

	// Fail closed. The alternative — letting an unhandled step type reach the
	// agent arm — would run a script step as an agent with an empty agent id,
	// which fails in milliseconds with no diagnostic and still looks like the
	// step ran.
	if e.scriptRunner == nil {
		aplog.Error("script step %q: no script runner wired — failing closed rather than running the step as an agent", step.ID)
		return finish(StepResult{Success: false, Output: "script step requires a script runner"})
	}

	out := e.scriptRunner.RunScript(ctx, ScriptRequest{
		InstanceID:         instID,
		TaskID:             task.ID,
		StepID:             step.ID,
		Run:                step.Run,
		WorkflowEnv:        scope.Env,
		StepEnv:            step.Env,
		WorkflowWorkingDir: scope.WorkingDir,
		StepWorkingDir:     step.WorkingDir,
		Timeout:            e.scriptTimeout(step),
		Inputs:             inputValues(task.Input),
	})

	// Summary stays empty on purpose: it is rendered into the memory document
	// injected into every later agent prompt, and a build log there would poison
	// every downstream prompt. PublishPayload / SpawnRequest / SpawnRequests /
	// MemorizeRequests stay empty for the same reason the step type exists — a
	// script has no write-back channel to the source.
	res := StepResult{
		Success:  out.Err == nil && out.ExitCode == 0,
		Output:   scriptStepOutput(out),
		ExitCode: out.ExitCode,
	}
	if step.OutputSchema != nil {
		res.StructuredOutput = parseScriptJSONObject(out.Stdout)
	}
	if !res.Success {
		res.Err = scriptStepError(out)
		aplog.Error("script step %q failed: %v", step.ID, res.Err)
	} else {
		aplog.Info("script step %q passed (exit 0)", step.ID)
	}

	e.recordStepExecutionEventFor(ctx, runIDs{taskID: task.ID, instID: instID}, step.ID, "step.script", map[string]any{
		"command":   step.Run,
		"exit_code": out.ExitCode,
		"success":   res.Success,
	})

	// A script that opened a pull request reports it in its output, and the
	// link is what makes a following `wait_for {kind: ci}` able to find it —
	// for a task whose source cannot enumerate pull requests on its own (a
	// Jira- or Plane-sourced task). linkPullRequest reads the named output
	// field and is best-effort by design, exactly as it is for an agent step.
	e.linkPullRequest(ctx, task, bindings, step, res)

	return finish(res)
}

// scriptTimeout is the bound a script step runs under: its own timeout when it
// declares one, and the fleet default (settings.script_timeout) when it does
// not. A script step always has a bound — an unbounded shell command can hang
// a worker forever — so the default is what makes "timeout" optional to write
// rather than optional to have.
func (e *Engine) scriptTimeout(step config.StepConfig) time.Duration {
	if d := step.ParsedTimeout(); d > 0 {
		return d
	}
	if e.cfgProvider != nil {
		if cfg := e.cfgProvider(); cfg != nil {
			return cfg.Settings.ScriptTimeoutDuration()
		}
	}
	return config.DefaultScriptTimeout
}

// scriptStepOutput is the command's stdout with trailing whitespace trimmed,
// plus a bounded stderr tail on failure so the diagnostics that explain the
// failure reach steps.<id>.output, the dashboard and the on_fail loop target
// rather than only the daemon log.
func scriptStepOutput(out ScriptResult) string {
	stdout := strings.TrimRight(out.Stdout, " \t\r\n")
	if out.Err == nil && out.ExitCode == 0 {
		return stdout
	}
	tail := scriptStderrTail(out.Stderr)
	if tail == "" {
		return stdout
	}
	if stdout == "" {
		return "--- stderr ---\n" + tail
	}
	return stdout + "\n\n--- stderr ---\n" + tail
}

// scriptStderrTail returns the last scriptStderrTailBytes of stderr, trimmed.
func scriptStderrTail(stderr string) string {
	trimmed := strings.TrimRight(stderr, " \t\r\n")
	if len(trimmed) <= scriptStderrTailBytes {
		return trimmed
	}
	return "…(earlier stderr omitted)…\n" + tailBytes(trimmed, scriptStderrTailBytes)
}

// tailBytes returns the last max bytes of s, cut on a rune boundary so the
// result never starts mid-rune.
func tailBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := len(s) - max
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}

// parseScriptJSONObject reads stdout as a JSON object. Anything else — prose, a
// JSON array, output the runner truncated — yields nil rather than an error:
// applyMissingOutput already owns what happens when a step that declared an
// output schema produced no structured output.
func parseScriptJSONObject(stdout string) map[string]any {
	var obj map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &obj); err != nil {
		return nil
	}
	return obj
}

// scriptStepError names the cause while it is still known: the exit status and
// the stderr tail. A bare "exit status 1" with an empty stderr is the same
// opacity cli.go refuses to record for an agent run.
func scriptStepError(out ScriptResult) error {
	detail := scriptStderrTail(out.Stderr)
	switch {
	case out.Err != nil && detail != "":
		return fmt.Errorf("%w (exit code %d): %s", out.Err, out.ExitCode, detail)
	case out.Err != nil:
		return fmt.Errorf("%w (exit code %d)", out.Err, out.ExitCode)
	case detail != "":
		return fmt.Errorf("script exited with code %d: %s", out.ExitCode, detail)
	default:
		return fmt.Errorf("script exited with code %d", out.ExitCode)
	}
}
